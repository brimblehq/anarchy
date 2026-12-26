package nodeinstall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodenetguard"
)

// GuardrailResult says which customer network rules were proven on the live cluster and which could not be,
// because nothing answers behind them even for the node itself (for example a provider without a metadata service).
type GuardrailResult struct {
	Proven  []string
	Skipped []string
}

// The check namespace is a customer namespace on purpose: the rules exempt exact Brimble names, not a prefix.
const guardrailNamespacePrefix = "brimble-guardrail-check-"

const tcpProbe = `if ! nc 2>&1 | grep -q -- '-z'; then printf missing-nc; exit 0; fi
if nc -z -w 3 "$1" "$2" </dev/null >/dev/null 2>&1; then printf connected; else printf unreachable; fi`

const dnsProbe = `if nslookup kubernetes.default >/dev/null 2>&1; then printf resolved; else printf failed; fi`

// VerifyGuardrails proves Brimble's customer network rules with disposable pods. Every "blocked" result is compared
// with a host-network pod on a control plane, which the rules don't apply to: a target the node itself can't reach
// proves nothing and is reported as skipped (etcd must always be reachable from its own control plane).
// A transport or exec error is never read as a denial.
func VerifyGuardrails(ctx context.Context, k NetworkKubernetes, image string, poll time.Duration) (result GuardrailResult, err error) {
	if k == nil || !testImage.MatchString(image) {
		return result, fmt.Errorf("kubectl and a digest-pinned BusyBox-compatible image are required")
	}
	if poll <= 0 {
		poll = time.Second
	}
	data, err := k.Run(ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return result, err
	}
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct{ Type, Status string }  `json:"conditions"`
				Addresses  []struct{ Type, Address string } `json:"addresses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err = json.Unmarshal(data, &nodes); err != nil {
		return result, err
	}
	var controlPlanes, workers []string
	addresses := map[string]string{}
	for _, n := range nodes.Items {
		ready := false
		for _, c := range n.Status.Conditions {
			ready = ready || (c.Type == "Ready" && c.Status == "True")
		}
		if !ready {
			continue
		}
		if _, cp := n.Metadata.Labels["node-role.kubernetes.io/control-plane"]; cp {
			for _, a := range n.Status.Addresses {
				if a.Type == "InternalIP" && net.ParseIP(a.Address) != nil {
					addresses[n.Metadata.Name] = a.Address
					controlPlanes = append(controlPlanes, n.Metadata.Name)
					break
				}
			}
		} else {
			workers = append(workers, n.Metadata.Name)
		}
	}
	sort.Strings(controlPlanes)
	sort.Strings(workers)
	if len(controlPlanes) == 0 {
		return result, fmt.Errorf("no Ready control plane with an internal address for guardrail verification")
	}
	cp := controlPlanes[0]
	clientNode := cp
	if len(workers) > 0 {
		clientNode = workers[0]
	}
	random := make([]byte, 8)
	if _, err = rand.Read(random); err != nil {
		return result, err
	}
	namespace := guardrailNamespacePrefix + hex.EncodeToString(random)
	ns, _ := json.Marshal(
		map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata":   map[string]any{"name": namespace, "labels": map[string]string{"app.kubernetes.io/managed-by": "brimble-network-check"}},
		},
	)
	if _, err = k.Run(ctx, ns, "create", "-f", "-"); err != nil {
		return result, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		if _, cleanupErr := k.Run(cleanup, nil, "delete", "namespace", namespace, "--wait=false"); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean up verification namespace %s: %w", namespace, cleanupErr))
		}
	}()
	pod := func(name, node string, hostNetwork bool) map[string]any {
		spec := map[string]any{
			"nodeName":                     node,
			"restartPolicy":                "Never",
			"automountServiceAccountToken": false,
			"tolerations":                  []any{map[string]string{"operator": "Exists"}},
			"containers": []any{
				map[string]any{
					"name":      name,
					"image":     image,
					"command":   []string{"sh", "-c", "sleep 3600"},
					"resources": map[string]any{"requests": map[string]string{"cpu": "10m", "memory": "8Mi"}, "limits": map[string]string{"memory": "32Mi"}},
				},
			},
		}
		if hostNetwork {
			spec["hostNetwork"] = true
			spec["dnsPolicy"] = "ClusterFirstWithHostNet"
		}
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": name, "namespace": namespace, "labels": map[string]string{"app": "brimble-check-" + name}},
			"spec":       spec,
		}
	}
	manifest, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{pod("node", cp, true), pod("client", clientNode, false)}})
	if _, err = k.Run(ctx, manifest, "create", "-f", "-"); err != nil {
		return result, err
	}
	if _, err = k.Run(ctx, nil, "wait", "--for=condition=Ready", "pod/node", "pod/client", "-n", namespace, "--timeout=120s"); err != nil {
		return result, err
	}
	exec := func(from, script string, args ...string) (string, error) {
		command := append([]string{"exec", "-n", namespace, from, "--", "sh", "-c", script, "brimble-check"}, args...)
		out, err := k.Run(ctx, nil, command...)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	tcp := func(from, host, port string) (bool, error) {
		out, err := exec(from, tcpProbe, host, port)
		if err != nil {
			return false, err
		}
		switch out {
		case "connected":
			return true, nil
		case "unreachable":
			return false, nil
		case "missing-nc":
			return false, fmt.Errorf("the check image needs BusyBox nc with -z")
		default:
			return false, fmt.Errorf("unexpected network probe response")
		}
	}
	// await repeats a probe until it gives the wanted answer: policy changes take a moment to reach every agent.
	await := func(probe func() (bool, error), want bool) error {
		for {
			got, err := probe()
			if err != nil {
				return err
			}
			if got == want {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(poll):
			}
		}
	}
	targets := []struct {
		name, host, port string
		required         bool
	}{
		{"cloud metadata " + strings.TrimSuffix(nodenetguard.MetadataCIDR, "/32"), strings.TrimSuffix(nodenetguard.MetadataCIDR, "/32"), "80", false},
		{"etcd on " + cp, addresses[cp], "2379", true},
		{"load-balancer listener on " + cp, addresses[cp], "10443", false},
	}
	for _, target := range targets {
		reachable, err := tcp("node", target.host, target.port)
		if err != nil {
			return result, err
		}
		if !reachable {
			if target.required {
				return result, fmt.Errorf("%s is not reachable from its own control plane, so the rule cannot be proven", target.name)
			}
			result.Skipped = append(result.Skipped, target.name+": nothing answers there even for the node")
			continue
		}
		if err := await(func() (bool, error) { return tcp("client", target.host, target.port) }, false); err != nil {
			return result, fmt.Errorf("customer pod still reaches %s: %w", target.name, err)
		}
		result.Proven = append(result.Proven, target.name+" blocked for customer pods")
	}
	service, err := exec("client", `printf %s "$KUBERNETES_SERVICE_HOST:$KUBERNETES_SERVICE_PORT"`)
	if err != nil {
		return result, err
	}
	apiHost, apiPort, splitErr := net.SplitHostPort(service)
	if splitErr != nil || net.ParseIP(apiHost) == nil {
		return result, fmt.Errorf("client pod has no kubernetes Service address")
	}
	api := func() (bool, error) { return tcp("client", apiHost, apiPort) }
	dns := func() (bool, error) {
		out, err := exec("client", dnsProbe)
		if err != nil {
			return false, err
		}
		switch out {
		case "resolved":
			return true, nil
		case "failed":
			return false, nil
		default:
			return false, fmt.Errorf("unexpected DNS probe response")
		}
	}
	// The rules must only add denies: ordinary traffic and the Kubernetes API keep working.
	if err = await(api, true); err != nil {
		return result, fmt.Errorf("customer pod lost the Kubernetes API (default deny switched on?): %w", err)
	}
	if err = await(dns, true); err != nil {
		return result, fmt.Errorf("baseline DNS: %w", err)
	}
	result.Proven = append(result.Proven, "Kubernetes API still reachable for customer pods")
	denyAll, _ := json.Marshal(
		map[string]any{
			"apiVersion": "networking.k8s.io/v1",
			"kind":       "NetworkPolicy",
			"metadata":   map[string]string{"name": "deny-all-egress", "namespace": namespace},
			"spec": map[string]any{
				"podSelector": map[string]any{"matchLabels": map[string]string{"app": "brimble-check-client"}},
				"policyTypes": []string{"Egress"},
				"egress":      []any{},
			},
		},
	)
	if _, err = k.Run(ctx, denyAll, "create", "-f", "-"); err != nil {
		return result, err
	}
	// The API going dark proves the customer's policy is in force before DNS surviving it means anything.
	if err = await(api, false); err != nil {
		return result, fmt.Errorf("customer deny-all egress policy not enforced: %w", err)
	}
	if err = await(dns, true); err != nil {
		return result, fmt.Errorf("cluster DNS blocked by a customer deny-all policy: %w", err)
	}
	result.Proven = append(result.Proven, "cluster DNS survives a customer deny-all egress policy")
	return result, nil
}

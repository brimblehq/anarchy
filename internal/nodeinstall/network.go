package nodeinstall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"
)

type NetworkKubernetes interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

var testImage = regexp.MustCompile(`^[a-zA-Z0-9./:_-]+@sha256:[a-f0-9]{64}$`)

// VerifyNetwork uses disposable pods and requires allow -> deny -> allow to prove policy enforcement.
// It never drains or modifies an existing node or namespace.
func VerifyNetwork(ctx context.Context, k NetworkKubernetes, image string, poll time.Duration) (err error) {
	return verifyNetwork(ctx, k, image, poll, false)
}

// VerifyCrossNodeNetwork refuses a single-node fallback when proving cross-node connectivity.
func VerifyCrossNodeNetwork(ctx context.Context, k NetworkKubernetes, image string, poll time.Duration) error {
	return verifyNetwork(ctx, k, image, poll, true)
}

func verifyNetwork(ctx context.Context, k NetworkKubernetes, image string, poll time.Duration, requireCrossNode bool) (err error) {
	if k == nil || !testImage.MatchString(image) {
		return fmt.Errorf("kubectl and a digest-pinned BusyBox-compatible image are required")
	}
	if poll <= 0 {
		poll = time.Second
	}
	data, err := k.Run(ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return err
	}
	var nodes struct {
		Items []nodeView `json:"items"`
	}
	if err = json.Unmarshal(data, &nodes); err != nil {
		return err
	}
	var ready []string
	for _, n := range nodes.Items {
		for _, condition := range n.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				ready = append(ready, n.Metadata.Name)
				break
			}
		}
	}
	sort.Strings(ready)
	if len(ready) == 0 {
		return fmt.Errorf("no Ready nodes for network verification")
	}
	if requireCrossNode && len(ready) < 2 {
		return fmt.Errorf("cross-node verification requires at least two Ready nodes")
	}
	random := make([]byte, 8)
	if _, err = rand.Read(random); err != nil {
		return err
	}
	namespace := "brimble-network-check-" + hex.EncodeToString(random)
	ns, _ := json.Marshal(
		map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata":   map[string]any{"name": namespace, "labels": map[string]string{"app.kubernetes.io/managed-by": "brimble-network-check"}},
		},
	)
	if _, err = k.Run(ctx, ns, "create", "-f", "-"); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		_, cleanupErr := k.Run(cleanup, nil, "delete", "namespace", namespace, "--wait=false")
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean up verification namespace %s: %w", namespace, cleanupErr))
		}
	}()
	clientNode := ready[0]
	if len(ready) > 1 {
		clientNode = ready[1]
	}
	pod := func(name, node string, command []string) map[string]any {
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]any{"name": name, "namespace": namespace, "labels": map[string]string{"app": "brimble-check-" + name}},
			"spec": map[string]any{
				"nodeName":                     node,
				"restartPolicy":                "Never",
				"automountServiceAccountToken": false,
				"tolerations":                  []any{map[string]string{"operator": "Exists"}},
				"containers": []any{
					map[string]any{
						"name":    name,
						"image":   image,
						"command": command,
						"resources": map[string]any{
							"requests": map[string]string{"cpu": "10m", "memory": "8Mi"},
							"limits":   map[string]string{"memory": "32Mi"},
						},
					},
				},
			},
		}
	}
	manifest, _ := json.Marshal(
		map[string]any{
			"apiVersion": "v1",
			"kind":       "List",
			"items": []any{
				pod("server", ready[0], []string{"sh", "-c", "mkdir -p /www; printf ok > /www/index.html; exec httpd -f -p 8080 -h /www"}),
				pod("client", clientNode, []string{"sh", "-c", "sleep 3600"}),
			},
		},
	)
	if _, err = k.Run(ctx, manifest, "create", "-f", "-"); err != nil {
		return err
	}
	if _, err = k.Run(ctx, nil, "wait", "--for=condition=Ready", "pod/server", "pod/client", "-n", namespace, "--timeout=120s"); err != nil {
		return err
	}
	data, err = k.Run(ctx, nil, "get", "pod", "server", "-n", namespace, "-o", "json")
	if err != nil {
		return err
	}
	var server struct {
		Status struct {
			PodIP string `json:"podIP"`
		} `json:"status"`
	}
	if err = json.Unmarshal(data, &server); err != nil {
		return err
	}
	ip := net.ParseIP(server.Status.PodIP)
	if ip == nil {
		return fmt.Errorf("verification server has no valid pod IP")
	}
	target := "http://" + net.JoinHostPort(ip.String(), "8080") + "/"
	probe := func() (bool, error) {
		data, err := k.Run(
			ctx,
			nil,
			"exec",
			"-n",
			namespace,
			"client",
			"--",
			"sh",
			"-c",
			`if [ "$(wget -q -T 2 -O - "$1")" = ok ]; then printf allowed; else printf blocked; fi`,
			"brimble-check",
			target,
		)
		if err != nil {
			return false, err
		}
		switch strings.TrimSpace(string(data)) {
		case "allowed":
			return true, nil
		case "blocked":
			return false, nil
		default:
			return false, fmt.Errorf("unexpected network probe response")
		}
	}
	await := func(want bool) error {
		for {
			allowed, err := probe()
			if err != nil {
				return err
			}
			if allowed == want {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(poll):
			}
		}
	}
	if err = await(true); err != nil {
		return fmt.Errorf("baseline pod connectivity: %w", err)
	}
	policy, _ := json.Marshal(
		map[string]any{
			"apiVersion": "networking.k8s.io/v1",
			"kind":       "NetworkPolicy",
			"metadata":   map[string]string{"name": "deny-server", "namespace": namespace},
			"spec": map[string]any{
				"podSelector": map[string]any{"matchLabels": map[string]string{"app": "brimble-check-server"}},
				"policyTypes": []string{"Ingress"},
				"ingress":     []any{},
			},
		},
	)
	if _, err = k.Run(ctx, policy, "create", "-f", "-"); err != nil {
		return err
	}
	if err = await(false); err != nil {
		return fmt.Errorf("network policy denial: %w", err)
	}
	if _, err = k.Run(ctx, nil, "delete", "networkpolicy", "deny-server", "-n", namespace); err != nil {
		return err
	}
	if err = await(true); err != nil {
		return fmt.Errorf("connectivity after removing policy: %w", err)
	}
	return nil
}

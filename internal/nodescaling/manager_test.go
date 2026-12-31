package nodescaling

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func fixtureConfig(t *testing.T) *Config {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "cluster-1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	for name, data := range map[string][]byte{"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), "client.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), "client.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})} {
		if err := os.WriteFile(filepath.Join(directory, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return &Config{
		ClusterID:       "cluster-1",
		ProviderAddress: "scaling.example:443",
		CAFile:          filepath.Join(directory, "ca.crt"),
		CertificateFile: filepath.Join(directory, "client.crt"),
		KeyFile:         filepath.Join(directory, "client.key"),
	}
}

func scalingPlan() *nodepb.InstallPlan {
	return &nodepb.InstallPlan{
		Phase:             "components",
		AssignmentId:      "assignment-1",
		ClusterId:         "cluster-1",
		KubernetesVersion: "1.36.6",
		Components: []*nodepb.Component{
			{Name: Autoscaler, Version: "1.36.2", Image: "registry.k8s.io/autoscaling/cluster-autoscaler:v1.36.2@sha256:" + strings.Repeat("a", 64)},
			{Name: Headroom, Version: "3.10.2", Image: "docker.io/rancher/mirrored-pause:3.10.2", Bundled: true},
		},
		NodePools: []*nodepb.NodePool{{Name: "workers", Min: 1, Max: 3, HeadroomPods: 1, HeadroomCpuMillis: 1000, HeadroomMemoryMib: 1024}},
	}
}

type kubeFake struct {
	resources   map[string]map[string]any
	mutations   int
	failApply   bool
	nodeUnready bool
}

func encodedList(items []map[string]any) ([]byte, error) {
	return json.Marshal(map[string]any{"kind": "List", "apiVersion": "v1", "items": items})
}
func clone(item map[string]any) map[string]any {
	raw, _ := json.Marshal(item)
	var result map[string]any
	_ = json.Unmarshal(raw, &result)
	return result
}

func (k *kubeFake) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	if k.resources == nil {
		k.resources = map[string]map[string]any{}
	}
	if args[0] == "apply" {
		k.mutations++
		if k.failApply {
			return nil, fmt.Errorf("admission echoed PRIVATE KEY contents")
		}
		items, err := readList(input)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item["kind"] == "Deployment" {
				objectMap(item["metadata"])["generation"] = float64(1)
				count := number(objectMap(item["spec"])["replicas"])
				item["status"] = map[string]any{"observedGeneration": float64(1), "replicas": count, "updatedReplicas": count, "availableReplicas": count}
			}
			k.resources[resourceID(item)] = item
		}
		return []byte(`{}`), nil
	}
	if args[0] == "delete" {
		k.mutations++
		delete(k.resources, "Deployment/"+Namespace+"/"+args[2])
		return []byte(`{}`), nil
	}
	if args[1] == "-f" {
		desired, err := readList(input)
		if err != nil {
			return nil, err
		}
		var actual []map[string]any
		for _, item := range desired {
			found := k.resources[resourceID(item)]
			if found == nil {
				return nil, fmt.Errorf("not found")
			}
			actual = append(actual, found)
		}
		return encodedList(actual)
	}
	var items []map[string]any
	if args[1] == "deployments" {
		for _, item := range k.resources {
			if item["kind"] == "Deployment" {
				items = append(items, item)
			}
		}
	} else if args[1] == "pods" {
		for _, item := range k.resources {
			if item["kind"] != "Deployment" {
				continue
			}
			template := objectMap(objectMap(item["spec"])["template"])
			for i := 0; i < int(number(objectMap(item["spec"])["replicas"])); i++ {
				pod := clone(template)
				pod["kind"] = "Pod"
				objectMap(pod["metadata"])["name"] = fmt.Sprintf("pod-%d", i)
				objectMap(pod["spec"])["nodeName"] = "node-1"
				pod["status"] = map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
				items = append(items, pod)
			}
		}
	} else if args[1] == "nodes" {
		ready := "True"
		if k.nodeUnready {
			ready = "False"
		}
		items = []map[string]any{{"kind": "Node", "metadata": map[string]any{"name": "node-1"}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}}}}
	} else {
		return nil, fmt.Errorf("unexpected command %v", args)
	}
	return encodedList(items)
}

func allReady(results []*nodepb.ComponentStatus) bool {
	if len(results) != 2 {
		return false
	}
	for _, result := range results {
		if !result.GetReady() {
			return false
		}
	}
	return true
}

func TestApplyObserveAndDrift(t *testing.T) {
	k := &kubeFake{}
	m := Manager{Kubectl: k, Config: fixtureConfig(t), Poll: time.Millisecond}
	plan := scalingPlan()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results, err := m.Apply(ctx, plan)
	if err != nil || !allReady(results) {
		t.Fatalf("apply: %v %+v", err, results)
	}
	before := k.mutations
	results, err = m.Observe(ctx, plan)
	if err != nil || !allReady(results) || k.mutations != before {
		t.Fatalf("observe mutated or failed: %v", err)
	}
	key := "Deployment/" + Namespace + "/" + controllerName
	deployment := k.resources[key]
	template := objectMap(objectMap(deployment["spec"])["template"])
	containers := objectMap(template["spec"])["containers"].([]any)
	objectMap(containers[0])["image"] = "wrong:latest"
	results, err = m.Observe(ctx, plan)
	if err != nil || allReady(results) {
		t.Fatalf("image drift accepted: %v", err)
	}
	objectMap(containers[0])["image"] = plan.Components[0].Image
	objectMap(deployment["status"])["observedGeneration"] = float64(0)
	results, err = m.Observe(ctx, plan)
	if err != nil || allReady(results) {
		t.Fatalf("stale generation accepted: %v", err)
	}
	objectMap(deployment["status"])["observedGeneration"] = float64(1)
	k.nodeUnready = true
	results, err = m.Observe(ctx, plan)
	if err != nil || allReady(results) {
		t.Fatalf("NotReady hosting node accepted: %v", err)
	}
	k.nodeUnready = false
	delete(k.resources, "ClusterRole//"+controllerName)
	if _, err = m.Observe(ctx, plan); err == nil {
		t.Fatal("deleted RBAC was ignored")
	}
}

func TestExplicitHeadroomAndCredentialRotation(t *testing.T) {
	k := &kubeFake{}
	m := Manager{Kubectl: k, Config: fixtureConfig(t), Poll: time.Millisecond}
	plan := scalingPlan()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	priority := k.resources["PriorityClass//"+priorityName]
	if number(priority["value"]) != -1 || priority["preemptionPolicy"] != "Never" {
		t.Fatal("headroom can preempt workloads")
	}
	priority["globalDefault"] = true
	drift, err := m.Observe(ctx, plan)
	if err != nil || allReady(drift) {
		t.Fatalf("default-priority drift accepted: %v", err)
	}
	delete(priority, "globalDefault")
	m.Config = fixtureConfig(t)
	observed, err := m.Observe(ctx, plan)
	if err != nil || allReady(observed) {
		t.Fatalf("credential rotation was not detected: %v", err)
	}
	if _, err := m.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	pool := plan.NodePools[0]
	pool.HeadroomPods, pool.HeadroomCpuMillis, pool.HeadroomMemoryMib = 0, 0, 0
	if _, err := m.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if k.resources["Deployment/"+Namespace+"/"+headroomName(pool.Name)] != nil {
		t.Fatal("old headroom still reserves capacity")
	}
}

func TestCanonicalIntegerQuantities(t *testing.T) {
	if integerQuantity(1048576, 1024, []string{"Mi", "Gi", "Ti", "Pi"}) != "1Ti" {
		t.Fatal("large memory request is not canonical")
	}
	if integerQuantity(1000, 1000, []string{"", "k", "M"}) != "1k" {
		t.Fatal("large CPU request is not canonical")
	}
}

func TestRejectInvalidScalingBeforeMutation(t *testing.T) {
	for _, change := range []func(*nodepb.InstallPlan){
		func(p *nodepb.InstallPlan) { p.Components[0].Version = "1.35.2" },
		func(p *nodepb.InstallPlan) { p.Components[0].Image = "autoscaler:latest" },
		func(p *nodepb.InstallPlan) { p.NodePools[0].HeadroomCpuMillis = 0 },
		func(p *nodepb.InstallPlan) { p.NodePools[0].Max = 1 },
		func(p *nodepb.InstallPlan) { p.NodePools = append(p.NodePools, p.NodePools[0]) },
	} {
		k := &kubeFake{}
		m := Manager{Kubectl: k, Config: fixtureConfig(t)}
		plan := scalingPlan()
		change(plan)
		if _, err := m.Apply(context.Background(), plan); err == nil || k.mutations != 0 {
			t.Fatal("invalid scaling mutated Kubernetes")
		}
	}
	k := &kubeFake{}
	m := Manager{Kubectl: k}
	if _, err := m.Apply(context.Background(), scalingPlan()); err == nil || k.mutations != 0 {
		t.Fatal("missing mTLS accepted")
	}
	m.Config = fixtureConfig(t)
	k.failApply = true
	if _, err := m.Apply(context.Background(), scalingPlan()); err == nil || strings.Contains(err.Error(), "PRIVATE KEY") {
		t.Fatalf("secret leaked: %v", err)
	}
}

package ciliumegress

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func fixture() Snapshot {
	return Snapshot{
		ClusterID:   "cluster-one",
		Revision:    1,
		GuardImage:  "registry.example/brimble@sha256:" + strings.Repeat("a", 64),
		ObserverURL: "https://observer.example/source",
		Assignments: []Assignment{
			{
				ID:            "payments",
				Namespace:     "acme",
				MatchLabels:   map[string]string{"app": "payments"},
				PublicIP:      "203.0.113.10",
				EgressIP:      "10.250.1.10",
				GatewayLabels: map[string]string{"egress.brimble.io/gateway": "primary"},
				ExcludedCIDRs: []string{"10.42.0.0/16", "10.43.0.0/16"},
				State:         "active",
			},
		},
	}
}
func cached(t *testing.T, s Snapshot) *Cache {
	t.Helper()
	c := &Cache{}
	data, _ := json.Marshal(s)
	if err := c.Update(data); err != nil {
		t.Fatal(err)
	}
	return c
}
func request(t *testing.T, raw string) AdmissionRequest {
	t.Helper()
	var r AdmissionRequest
	r.UID = "request-1"
	r.Namespace = "acme"
	r.Operation = "CREATE"
	r.Resource.Resource = "pods"
	r.UserInfo.Username = "customer"
	r.Object = json.RawMessage(raw)
	return r
}

const podJSON = `{"metadata":{"labels":{"app":"payments"}},"spec":{"containers":[{"name":"app","image":"payments"}],"initContainers":[{"name":"customer-init","image":"customer"}]}}`

func mutate(t *testing.T, a Admission, r AdmissionRequest) json.RawMessage {
	t.Helper()
	response, err := a.evaluate(r, true)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := base64.StdEncoding.DecodeString(response.Patch)
	if err != nil {
		t.Fatal(err)
	}
	var operations []patchOperation
	if err = json.Unmarshal(patch, &operations); err != nil {
		t.Fatal(err)
	}
	var pod map[string]any
	_ = json.Unmarshal(r.Object, &pod)
	for _, op := range operations {
		switch op.Path {
		case "/metadata/labels":
			pod["metadata"].(map[string]any)["labels"] = op.Value
		case "/spec/initContainers":
			pod["spec"].(map[string]any)["initContainers"] = op.Value
		default:
			t.Fatal("unexpected patch", op.Path)
		}
	}
	result, _ := json.Marshal(pod)
	return result
}

func TestCustomerCreationStampedAndGuardFirst(t *testing.T) {
	s := fixture()
	a := Admission{Cache: cached(t, s), ControllerUsername: "controller"}
	r := request(t, podJSON)
	r.Object = mutate(t, a, r)
	if _, err := a.evaluate(r, false); err != nil {
		t.Fatal("validator rejected webhook stamping under customer identity", err)
	}
	pod, labels, err := decodePod(r.Object)
	if err != nil {
		t.Fatal(err)
	}
	if labels[AssignmentLabel] != "payments" {
		t.Fatal(labels)
	}
	init := pod.Spec.InitContainers
	if len(init) != 2 || init[0]["name"] != GuardName || init[1]["name"] != "customer-init" {
		t.Fatal("guard did not precede customer init", init)
	}
}

func TestUnselectedPodUntouchedAndMissingEmptyLabelDoesNotMatch(t *testing.T) {
	s := fixture()
	s.Assignments[0].MatchLabels = map[string]string{"enabled": ""}
	a := Admission{Cache: cached(t, s)}
	r := request(t, `{"metadata":{},"spec":{"containers":[{"name":"app"}]}}`)
	response, err := a.evaluate(r, true)
	if err != nil || response.Patch != "" {
		t.Fatal("unselected pod changed", response, err)
	}
}

func TestForgedLabelHostNetworkAndReservedContainerDenied(t *testing.T) {
	a := Admission{Cache: cached(t, fixture())}
	for _, raw := range []string{
		`{"metadata":{"labels":{"app":"payments","egress.brimble.io/assignment":"payments"}},"spec":{"containers":[]}}`,
		`{"metadata":{"labels":{"app":"payments"}},"spec":{"hostNetwork":true,"containers":[]}}`,
		`{"metadata":{"labels":{"app":"payments"}},"spec":{"containers":[{"name":"brimble-egress-check"}]}}`,
	} {
		if _, err := a.evaluate(request(t, raw), true); err == nil {
			t.Fatal("unsafe admission accepted", raw)
		}
	}
}

func TestAssignmentStickyAndGuardCannotBeChanged(t *testing.T) {
	a := Admission{Cache: cached(t, fixture())}
	r := request(t, podJSON)
	old := mutate(t, a, r)
	r.Operation = "UPDATE"
	r.OldObject = old
	var pod map[string]any
	_ = json.Unmarshal(old, &pod)
	labels := pod["metadata"].(map[string]any)["labels"].(map[string]any)
	labels["app"] = "other"
	r.Object, _ = json.Marshal(pod)
	if _, err := a.evaluate(r, false); err != nil {
		t.Fatal("customer label edit silently unbound protected app", err)
	}
	delete(labels, AssignmentLabel)
	r.Object, _ = json.Marshal(pod)
	if _, err := a.evaluate(r, false); err == nil {
		t.Fatal("protected label removed")
	}
	labels[AssignmentLabel] = "payments"
	pod["spec"].(map[string]any)["initContainers"].([]any)[0].(map[string]any)["image"] = "customer"
	r.Object, _ = json.Marshal(pod)
	if _, err := a.evaluate(r, false); err == nil {
		t.Fatal("startup guard image could be changed")
	}
}

func TestProtectedPolicyDeleteUsesOldObject(t *testing.T) {
	a := Admission{Cache: cached(t, fixture()), ControllerUsername: "controller"}
	r := request(t, `{}`)
	r.Resource.Group = "cilium.io"
	r.Resource.Resource = "ciliumegressgatewaypolicies"
	r.Operation = "DELETE"
	r.OldObject = json.RawMessage(`{"metadata":{"name":"brimble-app-payments"}}`)
	if _, err := a.evaluate(r, false); err == nil {
		t.Fatal("customer could delete policy")
	}
	r.UserInfo.Username = "controller"
	if _, err := a.evaluate(r, false); err != nil {
		t.Fatal(err)
	}
}

func TestStaleControlPlaneCannotRecreateOrDeleteCurrentPolicy(t *testing.T) {
	s := fixture()
	s.Revision = 3
	a := Admission{Cache: cached(t, fixture()), ControllerUsername: "controller", AuthoritativeSnapshot: func() (Snapshot, error) { return s, nil }}
	r := request(t, `{"metadata":{"name":"brimble-app-payments","annotations":{"egress.brimble.io/revision":"2"}}}`)
	r.UserInfo.Username = "controller"
	r.Resource.Group = "cilium.io"
	r.Resource.Resource = "ciliumegressgatewaypolicies"
	if _, err := a.evaluate(r, false); err == nil {
		t.Fatal("old replica overwrote latest policy")
	}
	r.Object = WithRevision(r.Object, 3)
	if _, err := a.evaluate(r, false); err != nil {
		t.Fatal(err)
	}
	r.Operation = "DELETE"
	r.OldObject = r.Object
	if _, err := a.evaluate(r, false); err == nil {
		t.Fatal("live policy deleted by stale controller")
	}
	s.Assignments = nil
	if _, err := a.evaluate(r, false); err != nil {
		t.Fatal("explicit retirement could not delete old policy", err)
	}
	r.Operation = "CREATE"
	if _, err := a.evaluate(r, false); err == nil {
		t.Fatal("retired application policy resurrected")
	}
}

func TestSnapshotRejectsRollbackAndRetainsLastGoodState(t *testing.T) {
	s := fixture()
	s.Revision = 5
	c := cached(t, s)
	for _, input := range []string{`{}`, `not-json`} {
		if c.Update([]byte(input)) == nil {
			t.Fatal("bad update accepted")
		}
	}
	s.Revision = 4
	data, _ := json.Marshal(s)
	if c.Update(data) == nil {
		t.Fatal("rollback accepted")
	}
	s.Revision = 5
	s.Assignments = nil
	data, _ = json.Marshal(s)
	if c.Update(data) == nil {
		t.Fatal("same revision changed")
	}
	last, err := c.Get()
	if err != nil || len(last.Assignments) != 1 {
		t.Fatal("valid assignments were lost", err)
	}
	last.Assignments[0].MatchLabels["app"] = "corrupted"
	again, _ := c.Get()
	if again.Assignments[0].MatchLabels["app"] != "payments" {
		t.Fatal("snapshot mutated outside cache")
	}
}

type captureKubectl struct{ manifests [][]byte }

func (c *captureKubectl) Run(_ context.Context, data []byte, _ ...string) ([]byte, error) {
	c.manifests = append(c.manifests, data)
	return nil, nil
}
func TestLocalRepairUsesOwnedAssignmentPolicy(t *testing.T) {
	k := &captureKubectl{}
	s := fixture()
	if err := Reconcile(context.Background(), k, s); err != nil {
		t.Fatal(err)
	}
	if len(k.manifests) != 2 || !strings.Contains(string(k.manifests[0]), `"io.kubernetes.pod.namespace":"acme"`) ||
		!strings.Contains(string(k.manifests[0]), `"egressIP":"10.250.1.10"`) {
		t.Fatal("incorrect policy", k.manifests)
	}
}

func TestObserverIgnoresForwardedHeaders(t *testing.T) {
	r := httptest.NewRequest("GET", "https://observer/source", nil)
	r.RemoteAddr = "203.0.113.33:4567"
	r.Header.Set("X-Forwarded-For", "203.0.113.10")
	w := httptest.NewRecorder()
	SourceObserver(w, r)
	var o Observation
	if err := json.Unmarshal(w.Body.Bytes(), &o); err != nil {
		t.Fatal(err)
	}
	if o.IP != "203.0.113.33" || o.Port != 4567 {
		t.Fatal("observer trusted proxy data", o)
	}
}

func TestAdmissionRegistrationScopesClassificationBeforeStamping(t *testing.T) {
	s := fixture()
	data, err := s.AdmissionConfigurations("egress-webhook", Namespace, []byte("operator-provided-ca"))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Kind     string
			Webhooks []map[string]any
		}
	}
	if err = json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || len(list.Items[0].Webhooks) != 1 || len(list.Items[1].Webhooks) != 3 {
		t.Fatal("incomplete admission registration")
	}
	m := list.Items[0].Webhooks[0]
	if m["objectSelector"].(map[string]any)["matchLabels"].(map[string]any)["app"] != "payments" {
		t.Fatal("initial classification requires a label not yet stamped")
	}
	if m["namespaceSelector"].(map[string]any)["matchLabels"].(map[string]any)["kubernetes.io/metadata.name"] != "acme" {
		t.Fatal("unselected namespaces depend on webhook")
	}
	if m["failurePolicy"] != "Fail" {
		t.Fatal("selected admission fails open")
	}
}

func TestLocalAdmissionTargets(t *testing.T) {
	data, err := fixture().LocalAdmissionConfigurations([]byte("test-ca"))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Webhooks []struct {
				ClientConfig struct {
					URL      string
					Service  json.RawMessage
					CABundle []byte
				}
			}
		}
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 {
		t.Fatal("missing local webhook configurations")
	}
	for i, path := range []string{"/mutate", "/validate"} {
		if len(list.Items[i].Webhooks) == 0 {
			t.Fatal("missing webhook", path)
		}
		for _, webhook := range list.Items[i].Webhooks {
			client := webhook.ClientConfig
			if client.URL != "https://127.0.0.1:9443"+path || client.Service != nil || string(client.CABundle) != "test-ca" {
				t.Fatalf("wrong webhook destination for %s", path)
			}
		}
	}
}

package ciliumegress

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Cache keeps the last valid, monotonically versioned cluster snapshot. The
// backing file must be a durable ConfigMap projection, not a Heracle response.
type Cache struct {
	mu       sync.RWMutex
	snapshot *Snapshot
	encoded  []byte
}

func (c *Cache) Update(data []byte) error {
	if len(data) > 4<<20 {
		return errors.New("assignment snapshot exceeds 4 MiB")
	}
	var s Snapshot
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("assignment snapshot has trailing JSON")
	}
	if err := s.Validate(); err != nil {
		return err
	}
	canonical, _ := json.Marshal(s)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snapshot != nil {
		if s.ClusterID != c.snapshot.ClusterID || s.Revision < c.snapshot.Revision {
			return errors.New("stale or foreign assignment snapshot")
		}
		if s.Revision == c.snapshot.Revision && !bytes.Equal(canonical, c.encoded) {
			return errors.New("assignment changed without a new revision")
		}
	}
	c.snapshot = &s
	c.encoded = canonical
	return nil
}

func (c *Cache) ReadFile(filename string) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
	if err != nil {
		return err
	}
	return c.Update(data)
}

func (c *Cache) Get() (Snapshot, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.snapshot == nil {
		return Snapshot{}, errors.New("cluster assignment state is not initialized")
	}
	// Do not expose mutable maps/slices to handlers or callers.
	var copy Snapshot
	if err := json.Unmarshal(c.encoded, &copy); err != nil {
		return Snapshot{}, err
	}
	return copy, nil
}

type AdmissionRequest struct {
	UID         string `json:"uid"`
	Operation   string `json:"operation"`
	Namespace   string `json:"namespace"`
	SubResource string `json:"subResource"`
	Resource    struct {
		Group    string `json:"group"`
		Resource string `json:"resource"`
	} `json:"resource"`
	UserInfo struct {
		Username string `json:"username"`
	} `json:"userInfo"`
	Object    json.RawMessage `json:"object"`
	OldObject json.RawMessage `json:"oldObject"`
}

type admissionReview struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	Request    *AdmissionRequest  `json:"request,omitempty"`
	Response   *admissionResponse `json:"response,omitempty"`
}
type admissionResponse struct {
	UID       string           `json:"uid"`
	Allowed   bool             `json:"allowed"`
	Status    *admissionStatus `json:"status,omitempty"`
	Patch     string           `json:"patch,omitempty"`
	PatchType string           `json:"patchType,omitempty"`
}
type admissionStatus struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}
type patchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

type Admission struct {
	Cache                 *Cache
	ControllerUsername    string
	AuthoritativeSnapshot func() (Snapshot, error)
}

func (a Admission) currentSnapshot() (Snapshot, error) {
	if a.AuthoritativeSnapshot != nil {
		return a.AuthoritativeSnapshot()
	}
	return a.Cache.Get()
}

type admissionPod struct {
	Metadata *struct {
		Namespace string         `json:"namespace"`
		Labels    map[string]any `json:"labels"`
	} `json:"metadata"`
	Spec *struct {
		HostNetwork         bool            `json:"hostNetwork"`
		Containers          []containerName `json:"containers"`
		EphemeralContainers []containerName `json:"ephemeralContainers"`
		// The patch must preserve every field on customer init containers.
		InitContainers []map[string]any `json:"initContainers"`
	} `json:"spec"`
}

type containerName struct {
	Name string `json:"name"`
}

func decodePod(data []byte) (admissionPod, map[string]string, error) {
	var pod admissionPod
	if json.Unmarshal(data, &pod) != nil {
		return pod, nil, errors.New("invalid pod")
	}
	if pod.Metadata == nil {
		return pod, nil, errors.New("pod metadata required")
	}
	if pod.Spec == nil {
		return pod, nil, errors.New("pod spec required")
	}
	labels := make(map[string]string, len(pod.Metadata.Labels))
	for k, v := range pod.Metadata.Labels {
		label, ok := v.(string)
		if !ok {
			return pod, nil, errors.New("invalid pod label value")
		}
		labels[k] = label
	}
	return pod, labels, nil
}

func (a Admission) evaluate(r AdmissionRequest, mutate bool) (*admissionResponse, error) {
	response := &admissionResponse{UID: r.UID, Allowed: true}
	controller := a.ControllerUsername != "" && r.UserInfo.Username == a.ControllerUsername
	if r.Resource.Group == "cilium.io" && (r.Resource.Resource == "ciliumegressgatewaypolicies" || r.Resource.Resource == "ciliumnetworkpolicies") {
		// Scope the validating webhook to Brimble policies, including DELETE
		// (oldObject); do not protect only the object's current removable label.
		var obj struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		raw := r.Object
		if r.Operation == "DELETE" {
			raw = r.OldObject
		}
		if json.Unmarshal(raw, &obj) != nil {
			return nil, errors.New("invalid egress policy")
		}
		if len(obj.Metadata.Name) >= 12 && obj.Metadata.Name[:12] == "brimble-app-" && !controller {
			return nil, errors.New("Brimble egress policies can only be changed by the managed controller")
		}
		if strings.HasPrefix(obj.Metadata.Name, "brimble-app-") && controller && a.AuthoritativeSnapshot != nil {
			snapshot, err := a.currentSnapshot()
			if err != nil {
				return nil, err
			}
			id := strings.TrimPrefix(obj.Metadata.Name, "brimble-app-")
			if r.Resource.Resource == "ciliumnetworkpolicies" {
				id = strings.TrimSuffix(strings.TrimSuffix(id, "-withdraw"), "-ipv6")
			}
			selected := snapshot.Find(id)
			if r.Operation == "DELETE" {
				if selected != nil && selected.State != "draining" {
					return nil, errors.New("cannot delete a live application's egress policy")
				}
			} else {
				if obj.Metadata.Annotations[RevisionAnnotation] != strconv.FormatUint(snapshot.Revision, 10) {
					return nil, errors.New("stale controller policy revision")
				}
				if selected == nil && (r.Resource.Resource != "ciliumnetworkpolicies" || !strings.HasSuffix(obj.Metadata.Name, "-withdraw")) {
					return nil, errors.New("retired assignment cannot recreate a policy")
				}
			}
		}
		return response, nil
	}
	if r.Resource.Group != "" || r.Resource.Resource != "pods" || r.SubResource != "" || r.Operation != "CREATE" && r.Operation != "UPDATE" {
		return response, nil
	}
	snapshot, err := a.currentSnapshot()
	if err != nil {
		return nil, err
	}
	pod, labels, err := decodePod(r.Object)
	if err != nil {
		return nil, err
	}
	if ns := pod.Metadata.Namespace; ns != "" && ns != r.Namespace {
		return nil, errors.New("pod namespace differs from admission request")
	}
	var previous admissionPod
	var oldID string
	if r.Operation == "UPDATE" {
		var old map[string]string
		previous, old, err = decodePod(r.OldObject)
		if err != nil {
			return nil, err
		}
		oldID = old[AssignmentLabel]
	}
	matched := snapshot.Match(r.Namespace, labels)
	selected := matched
	if oldID != "" {
		selected = snapshot.Find(oldID)
		if selected == nil || selected.Namespace != r.Namespace {
			return nil, errors.New("protected assignment requires explicit retirement before label changes")
		}
		if matched != nil && matched.ID != oldID {
			return nil, errors.New("moving a pod between assignments requires a controlled restart")
		}
		if labels[AssignmentLabel] != oldID && !controller {
			return nil, errors.New("protected assignment label cannot be changed or removed")
		}
	} else if labels[AssignmentLabel] != "" && mutate && !controller {
		return nil, errors.New("customers cannot supply a Brimble assignment label")
	}
	if r.Operation == "UPDATE" && oldID == "" && selected != nil {
		return nil, errors.New("adding egress to a running pod requires a controlled restart")
	}
	if selected == nil {
		if labels[AssignmentLabel] != "" {
			return nil, errors.New("unknown or forged assignment label")
		}
		return response, nil
	}
	if selected.State == "draining" && r.Operation == "CREATE" {
		return nil, errors.New("application egress is being withdrawn; retry after the transition")
	}
	if pod.Spec.HostNetwork {
		return nil, errors.New("application dedicated egress does not support hostNetwork pods")
	}
	init := pod.Spec.InitContainers
	if r.Operation == "UPDATE" {
		oldInit := previous.Spec.InitContainers
		if len(oldInit) == 0 || len(init) == 0 {
			return nil, errors.New("protected pod is missing its startup guard")
		}
		if !sameGuard(oldInit[0], init[0]) {
			return nil, errors.New("the existing application startup guard cannot be edited")
		}
		return response, nil
	}
	guard := snapshot.Guard(*selected)
	if !mutate {
		if labels[AssignmentLabel] != selected.ID || len(init) == 0 {
			return nil, errors.New("protected application is missing its assignment label or startup guard")
		}
		if !sameGuard(guard, init[0]) {
			return nil, errors.New("application egress guard must run first with the pinned configuration")
		}
		return response, nil
	}
	for _, entries := range [][]containerName{pod.Spec.Containers, pod.Spec.EphemeralContainers} {
		for _, container := range entries {
			if container.Name == GuardName {
				return nil, errors.New("reserved startup guard name already exists")
			}
		}
	}
	for _, container := range init {
		if container["name"] == GuardName {
			return nil, errors.New("reserved startup guard name already exists")
		}
	}
	labels[AssignmentLabel] = selected.ID
	patch := []patchOperation{
		{Op: "add", Path: "/metadata/labels", Value: labels},
		{Op: "add", Path: "/spec/initContainers", Value: append([]map[string]any{guard}, init...)},
	}
	encoded, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	response.Patch = base64.StdEncoding.EncodeToString(encoded)
	response.PatchType = "JSONPatch"
	return response, nil
}

func (a Admission) Handler(mutate bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		var review admissionReview
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
		if decoder.Decode(&review) != nil || review.Request == nil || review.Request.UID == "" || review.APIVersion != "admission.k8s.io/v1" ||
			review.Kind != "AdmissionReview" {
			http.Error(w, "invalid admission review", 400)
			return
		}
		response, err := a.evaluate(*review.Request, mutate)
		if err != nil {
			response = &admissionResponse{UID: review.Request.UID, Allowed: false, Status: &admissionStatus{Code: 403, Message: err.Error()}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(admissionReview{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview", Response: response})
	}
}

func sameGuard(a, b map[string]any) bool {
	expected, err := json.Marshal(a)
	if err != nil {
		return false
	}
	actual, err := json.Marshal(b)
	return err == nil && bytes.Equal(expected, actual)
}

// Package nodeaudit delivers metadata-only customer activity from the local control plane.
package nodeaudit

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

const logDirectory = "/var/lib/rancher/k3s/server/logs"
const checkpointFile = "brimble-audit-checkpoint.json"
const memberAccountPrefix = "system:serviceaccount:" + nodeaccess.Namespace + ":member-"

// The API server accepts up to 1 MiB of request headers, and JSON escaping can make a byte six times longer.
// The request URI and the object name can both carry that text, so a smaller limit would let a caller pad a
// request until its record is skipped.
const maxRecord = 16 << 20

type Reporter interface {
	ReportCustomerAudit(context.Context, *nodepb.ReportCustomerAuditRequest, ...grpc.CallOption) (*nodepb.ReportCustomerAuditResponse, error)
}

type Reader struct {
	Agent Reporter
	Logf  func(string, ...any)
}

type event struct {
	AuditID   string    `json:"auditID"`
	Stage     string    `json:"stage"`
	Timestamp time.Time `json:"requestReceivedTimestamp"`
	Verb      string    `json:"verb"`
	UserAgent string    `json:"userAgent"`
	User      struct {
		Username string `json:"username"`
	} `json:"user"`
	ImpersonatedUser *struct {
		Username string `json:"username"`
	} `json:"impersonatedUser"`
	Object struct {
		Namespace   string `json:"namespace"`
		Resource    string `json:"resource"`
		Name        string `json:"name"`
		APIGroup    string `json:"apiGroup"`
		Subresource string `json:"subresource"`
	} `json:"objectRef"`
	Status struct {
		Code uint32 `json:"code"`
	} `json:"responseStatus"`
}

// routine reports whether an event is the cluster's own upkeep rather than something a person or a
// customer workload did. Members are never routine, whatever they touch.
func routine(e event) bool {
	user := e.User.Username
	if strings.HasPrefix(user, memberAccountPrefix) {
		return false
	}
	account, isAccount := strings.CutPrefix(user, "system:serviceaccount:")
	if !isAccount {
		// Kubelets, the scheduler, controllers and this agent (system:admin). Anonymous requests come from outside.
		return strings.HasPrefix(user, "system:") && user != "system:anonymous"
	}
	namespace, _, _ := strings.Cut(account, ":")
	if nodeaccess.Protected(namespace) {
		return true
	}
	// Customer operators renew leases, emit events and update status continuously.
	switch e.Object.Resource {
	case "events":
		return e.Object.APIGroup == "" || e.Object.APIGroup == "events.k8s.io"
	case "leases":
		return e.Object.APIGroup == "coordination.k8s.io"
	}
	return e.Object.Subresource == "status"
}

// opensSession reports a shell, attach or port-forward. kubectl opens these with POST or GET depending on its version.
func opensSession(e event) bool {
	if e.Object.Resource != "pods" || e.Object.APIGroup != "" {
		return false
	}
	switch e.Object.Subresource {
	case "exec", "attach", "portforward":
		return true
	}
	return false
}

// checksOnly reports a question to the API server, such as "kubectl auth can-i". It is sent as a create, but nothing is
// stored.
func checksOnly(e event) bool {
	return e.Object.APIGroup == "authorization.k8s.io" || e.Object.APIGroup == "authentication.k8s.io"
}

// bounded shortens a value instead of dropping its event: callers choose some of these values.
func bounded(value string) string {
	if len(value) > 253 {
		value = value[:253]
	}
	return strings.ToValidUTF8(value, "")
}

func parse(raw []byte) *nodepb.CustomerAuditEvent {
	var e event
	// The audit ID is not checked: the API server takes it from the caller's Audit-ID header.
	if json.Unmarshal(raw, &e) != nil || (e.Stage != "ResponseComplete" && e.Stage != "Panic") || e.Timestamp.IsZero() || e.Object.Resource == "" {
		return nil
	}
	if e.Verb == "get" && opensSession(e) {
		e.Verb = "create"
	}
	switch e.Verb {
	case "create", "patch", "update", "delete", "deletecollection":
	default:
		return nil
	}
	namespace := e.Object.Namespace
	if namespace == "" && e.Object.Resource == "namespaces" && e.Object.APIGroup == "" {
		namespace = e.Object.Name
	}
	// No namespace means a change to the whole cluster, such as a cluster role or an admission webhook.
	if nodeaccess.Protected(namespace) || checksOnly(e) || routine(e) {
		return nil
	}
	return &nodepb.CustomerAuditEvent{AuditId: bounded(e.AuditID), OccurredAtUnixNano: e.Timestamp.UnixNano(), Username: bounded(e.User.Username), Verb: e.Verb,
		Namespace: bounded(e.Object.Namespace), Resource: bounded(e.Object.Resource), Name: bounded(e.Object.Name), ApiGroup: bounded(e.Object.APIGroup),
		Subresource: bounded(e.Object.Subresource), StatusCode: e.Status.Code, Impersonated: e.ImpersonatedUser != nil,
		UserAgent: bounded(e.UserAgent)}
}

// Read complete records only. Oversized records are skipped without allocating their entire body.
// The prefix still provides a file fingerprint across renames.
func readLine(reader *bufio.Reader) (prefix []byte, used int64, oversized bool, err error) {
	for {
		fragment, readErr := reader.ReadSlice('\n')
		used += int64(len(fragment))
		if !oversized {
			if len(prefix)+len(fragment) <= maxRecord {
				prefix = append(prefix, fragment...)
			} else {
				oversized = true
			}
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		return prefix, used, oversized, readErr
	}
}

func loadCheckpoint() (map[string]int64, error) {
	raw, err := os.ReadFile(filepath.Join(logDirectory, checkpointFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]int64{}, nil
	}
	if err != nil {
		return nil, err
	}
	saved := map[string]int64{}
	if len(raw) > 1<<20 || json.Unmarshal(raw, &saved) != nil || saved == nil {
		return nil, fmt.Errorf("invalid audit checkpoint")
	}
	return saved, nil
}

func saveCheckpoint(saved map[string]int64) error {
	raw, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(logDirectory, ".audit-checkpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(logDirectory, checkpointFile))
}

func (r Reader) Run(ctx context.Context) {
	var lastReport time.Time
	for {
		more, observed, err := r.tick(ctx)
		if err != nil && ctx.Err() == nil && r.Logf != nil {
			r.Logf("customer audit delivery delayed: %v", err)
		}
		if err == nil && observed && time.Since(lastReport) >= 30*time.Second {
			reportCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, reportErr := r.Agent.ReportCustomerAudit(reportCtx, &nodepb.ReportCustomerAuditRequest{})
			cancel()
			if reportErr == nil {
				lastReport = time.Now()
			}
			if reportErr != nil && r.Logf != nil {
				r.Logf("customer audit heartbeat delayed: %v", reportErr)
			}
		}
		wait := 5 * time.Second
		if err == nil && more {
			wait = 100 * time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r Reader) tick(ctx context.Context) (bool, bool, error) {
	saved, err := loadCheckpoint()
	if err != nil {
		return false, false, err
	}
	files, err := filepath.Glob(filepath.Join(logDirectory, "audit*.log"))
	if err != nil {
		return false, false, err
	}
	// Kube-apiserver rotates to timestamp-named files. Read oldest rotations first and current last.
	sort.Slice(files, func(i, j int) bool {
		if filepath.Base(files[i]) == "audit.log" {
			return false
		}
		if filepath.Base(files[j]) == "audit.log" {
			return true
		}
		return files[i] < files[j]
	})
	seen := map[string]bool{}
	for _, path := range files {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		fingerprint, more, err := r.readFile(ctx, path, saved)
		if err != nil {
			return false, false, err
		}
		if fingerprint != "" {
			seen[fingerprint] = true
		}
		if more {
			return true, true, nil // drain backlog before newer rotations; checkpoint already saved
		}
	}
	// Rotation may have happened during this scan. Keep unknown checkpoints until the file count
	// grows beyond the rotation bound, then discard and rely on server-side deduplication.
	if len(saved) > 128 {
		for id := range saved {
			if !seen[id] {
				delete(saved, id)
			}
		}
		return false, len(files) > 0, saveCheckpoint(saved)
	}
	return false, len(files) > 0, nil
}

func (r Reader) readFile(ctx context.Context, path string, saved map[string]int64) (string, bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	first, _, _, err := readLine(bufio.NewReader(file))
	if errors.Is(err, io.EOF) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	digest := sha256.Sum256(first)
	fingerprint := hex.EncodeToString(digest[:])
	info, err := file.Stat()
	if err != nil {
		return "", false, err
	}
	offset := saved[fingerprint]
	if offset < 0 || offset > info.Size() {
		offset = 0
	}
	if _, err = file.Seek(offset, io.SeekStart); err != nil {
		return "", false, err
	}
	reader := bufio.NewReaderSize(file, 64<<10)
	batch := []*nodepb.CustomerAuditEvent{}
	next := offset
	more := false
	for lines := 0; lines < 1000; lines++ {
		raw, size, oversized, readErr := readLine(reader)
		if errors.Is(readErr, io.EOF) {
			break
		} // leave incomplete last record for next poll
		if readErr != nil {
			return "", false, readErr
		}
		next += size
		if oversized {
			if r.Logf != nil {
				r.Logf("customer audit skipped oversized record")
			}
		} else if item := parse(raw); item != nil {
			batch = append(batch, item)
		}
		if len(batch) == 100 || lines == 999 {
			more = true
			break
		}
	}
	if len(batch) > 0 {
		sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err = r.Agent.ReportCustomerAudit(sendCtx, &nodepb.ReportCustomerAuditRequest{Events: batch})
		cancel()
		if err != nil {
			return "", false, err
		}
	}
	if next != offset {
		saved[fingerprint] = next
		if err = saveCheckpoint(saved); err != nil {
			return "", false, err
		}
	}
	return fingerprint, more, nil
}

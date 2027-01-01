package nodesnapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

const fakeSnapshot = "etcd snapshot bytes\x00\x01\x02 that hold every Secret"

type fakeCommands struct {
	dir     string
	saves   int
	saveErr error
}

func (f *fakeCommands) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) == 1 && args[0] == "--version" {
		return []byte("k3s version v1.36.6+k3s1 (abc)\ngo version go1.25\n"), nil
	}
	if len(args) >= 4 && args[0] == "etcd-snapshot" && args[1] == "save" {
		f.saves++
		if f.saveErr != nil {
			return nil, f.saveErr
		}
		return nil, os.WriteFile(filepath.Join(f.dir, args[3]+"-cp-1-1764590000"), []byte(fakeSnapshot), 0o600)
	}
	return nil, errors.New("unexpected command")
}

type storage struct {
	mu     sync.Mutex
	server *httptest.Server
	body   []byte
	status int
}

func newStorage(t *testing.T) *storage {
	s := &storage{status: http.StatusOK}
	s.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(s.status)
	}))
	t.Cleanup(s.server.Close)
	return s
}

type setup struct {
	taker    Taker
	commands *fakeCommands
	storage  *storage
	identity *age.X25519Identity
	task     *nodepb.SnapshotTask
}

func newSetup(t *testing.T) setup {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"snapshots", "work"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "token"), []byte("K10cluster-token::server:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	commands := &fakeCommands{dir: filepath.Join(root, "snapshots")}
	store := newStorage(t)
	taker := Taker{
		Commands:    commands,
		HTTP:        store.server.Client(),
		K3s:         "k3s",
		SnapshotDir: commands.dir,
		TokenPath:   filepath.Join(root, "token"),
		WorkDir:     filepath.Join(root, "work"),
	}
	task := &nodepb.SnapshotTask{PlatformStorage: true,
		SnapshotId: "snap-1",
		UploadUrl:  store.server.URL + "/cluster-a/snap-1.age?X-Amz-Signature=secret-signature",
		Recipient:  identity.Recipient().String(),
		MaxBytes:   1 << 20,
	}
	return setup{taker: taker, commands: commands, storage: store, identity: identity, task: task}
}

func TestTakeEncryptsUploadsAndCleansUp(t *testing.T) {
	s := newSetup(t)
	result := s.taker.Take(context.Background(), s.task)
	if result.GetStatus() != "succeeded" {
		t.Fatalf("status = %q (%s)", result.GetStatus(), result.GetDetail())
	}
	if bytes.Contains(s.storage.body, []byte("every Secret")) {
		t.Fatal("the upload contains plaintext")
	}
	plain, err := age.Decrypt(bytes.NewReader(s.storage.body), s.identity)
	if err != nil {
		t.Fatal(err)
	}
	decrypted, _ := io.ReadAll(plain)
	if string(decrypted) != fakeSnapshot {
		t.Fatalf("decrypted %q", decrypted)
	}
	sum := sha256.Sum256(s.storage.body)
	if result.GetSha256() != hex.EncodeToString(sum[:]) || result.GetSizeBytes() != int64(len(s.storage.body)) {
		t.Fatalf("reported %d bytes %s for %d bytes %x", result.GetSizeBytes(), result.GetSha256(), len(s.storage.body), sum)
	}
	token := sha256.Sum256([]byte("K10cluster-token::server:secret"))
	if result.GetTokenFingerprint() != hex.EncodeToString(token[:]) || result.GetK3SVersion() != "k3s version v1.36.6+k3s1 (abc)" {
		t.Fatalf("identity = %q %q", result.GetTokenFingerprint(), result.GetK3SVersion())
	}
	for _, dir := range []string{s.taker.SnapshotDir, s.taker.WorkDir} {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Fatalf("%s still holds %d file(s)", dir, len(left))
		}
	}
}

func TestTakeRefusesUnsafeTasksBeforeSnapshotting(t *testing.T) {
	cases := map[string]func(*nodepb.SnapshotTask){
		"bad id":         func(task *nodepb.SnapshotTask) { task.SnapshotId = "../etc" },
		"bad recipient":  func(task *nodepb.SnapshotTask) { task.Recipient = "ssh-ed25519 AAAA" },
		"plain http url": func(task *nodepb.SnapshotTask) { task.UploadUrl = "http://storage.example/x" },
		"no size limit":  func(task *nodepb.SnapshotTask) { task.MaxBytes = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := newSetup(t)
			mutate(s.task)
			result := s.taker.Take(context.Background(), s.task)
			if result.GetStatus() != "failed" || s.commands.saves != 0 || s.storage.body != nil {
				t.Fatalf("status %q saves %d uploaded %v", result.GetStatus(), s.commands.saves, s.storage.body != nil)
			}
		})
	}
}

func TestTakeFailsOverLimitAndNeverLeaksTheURL(t *testing.T) {
	s := newSetup(t)
	s.task.MaxBytes = 10
	result := s.taker.Take(context.Background(), s.task)
	if result.GetStatus() != "failed" || !strings.Contains(result.GetDetail(), "limit") || s.storage.body != nil {
		t.Fatalf("status %q detail %q", result.GetStatus(), result.GetDetail())
	}

	s = newSetup(t)
	s.storage.status = http.StatusForbidden
	result = s.taker.Take(context.Background(), s.task)
	if result.GetStatus() != "failed" || !strings.Contains(result.GetDetail(), "403") || result.GetSha256() != "" {
		t.Fatalf("status %q detail %q sha %q", result.GetStatus(), result.GetDetail(), result.GetSha256())
	}

	s = newSetup(t)
	s.taker.HTTP = &http.Client{Timeout: time.Second} // does not trust the test certificate
	result = s.taker.Take(context.Background(), s.task)
	if result.GetStatus() != "failed" || strings.Contains(result.GetDetail(), "secret-signature") ||
		strings.Contains(result.GetDetail(), s.storage.server.URL) {
		t.Fatalf("detail leaks the upload URL: %q", result.GetDetail())
	}
	if left, _ := os.ReadDir(s.taker.WorkDir); len(left) != 0 {
		t.Fatal("encrypted file left behind after a failed upload")
	}
}

func TestTakeReportsSnapshotFailure(t *testing.T) {
	s := newSetup(t)
	s.commands.saveErr = errors.New("etcd is not running")
	result := s.taker.Take(context.Background(), s.task)
	if result.GetStatus() != "failed" || !strings.Contains(result.GetDetail(), "etcd is not running") {
		t.Fatalf("status %q detail %q", result.GetStatus(), result.GetDetail())
	}
}

type fakeAgent struct {
	mu      sync.Mutex
	tasks   []*nodepb.SnapshotTask
	reports []*nodepb.ReportSnapshotRequest
	done    chan struct{}
}

func (a *fakeAgent) GetSnapshotTask(context.Context, *nodepb.GetSnapshotTaskRequest, ...grpc.CallOption) (*nodepb.SnapshotTask, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.tasks) == 0 {
		return &nodepb.SnapshotTask{}, nil
	}
	task := a.tasks[0]
	a.tasks = a.tasks[1:]
	return task, nil
}

func (a *fakeAgent) ReportSnapshot(_ context.Context, request *nodepb.ReportSnapshotRequest, _ ...grpc.CallOption) (*nodepb.ReportSnapshotResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reports = append(a.reports, request)
	close(a.done)
	return &nodepb.ReportSnapshotResponse{Accepted: true}, nil
}

func TestRunTakesOfferedTaskAndReportsIt(t *testing.T) {
	s := newSetup(t)
	agent := &fakeAgent{tasks: []*nodepb.SnapshotTask{s.task}, done: make(chan struct{})}
	s.taker.Agent = agent
	s.taker.Poll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.taker.Run(ctx) }()
	select {
	case <-agent.done:
	case <-time.After(5 * time.Second):
		t.Fatal("no report")
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.reports) != 1 || agent.reports[0].GetSnapshotId() != "snap-1" || agent.reports[0].GetStatus() != "succeeded" {
		t.Fatalf("reports = %v", agent.reports)
	}
}

func TestCustomerUploadPolicy(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "10.0.0.2:443", "169.254.169.254:443", "[::1]:443", "[::ffff:192.168.1.1]:443", "[fc00::1]:443", "100.64.0.1:443"} {
		if refuseNonPublic("tcp", address, nil) == nil {
			t.Fatalf("allowed %s", address)
		}
	}
	if err := refuseNonPublic("tcp", "1.1.1.1:443", nil); err != nil {
		t.Fatal(err)
	}
	if publicUploadClient.Transport.(*http.Transport).Proxy != nil || publicUploadClient.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("proxy or redirects enabled")
	}
	file := filepath.Join(t.TempDir(), "snapshot")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	err := (Taker{}).upload(context.Background(), "https://127.0.0.1:443/key?signature=private-value", file, 4, false)
	if !errors.Is(err, errNonPublicAddress) || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("unexpected failure: %v", err)
	}
}

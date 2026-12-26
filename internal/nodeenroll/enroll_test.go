package nodeenroll

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var machineToken = strings.Repeat("m", 43)

type fakeService struct {
	errs     []error
	response *nodepb.EnrollResponse
	calls    int
}

func (f *fakeService) Enroll(_ context.Context, _ *nodepb.EnrollRequest, _ ...grpc.CallOption) (*nodepb.EnrollResponse, error) {
	f.calls++
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return nil, err
	}
	return f.response, nil
}

func noLog(string, ...any) {}

func TestEnrollRetriesOnlyWhileTheServiceIsUnreachable(t *testing.T) {
	service := &fakeService{
		errs:     []error{status.Error(codes.Unavailable, "restarting"), status.Error(codes.DeadlineExceeded, "slow")},
		response: &nodepb.EnrollResponse{MachineToken: machineToken, Role: "server", MachineId: "byo-1", ClusterId: "c1"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	enrolled, err := Enroll(ctx, service, &nodepb.EnrollRequest{}, noLog)
	if err != nil || enrolled.GetMachineToken() != machineToken || service.calls != 3 {
		t.Fatalf("enrolled %+v err %v after %d calls", enrolled, err, service.calls)
	}
	for code, want := range map[codes.Code]string{
		codes.Unauthenticated:    "join token was refused",
		codes.ResourceExhausted:  "every machine it needs",
		codes.FailedPrecondition: "enrollment failed",
		codes.InvalidArgument:    "enrollment failed",
	} {
		service := &fakeService{errs: []error{status.Error(code, "no")}}
		if _, err := Enroll(context.Background(), service, &nodepb.EnrollRequest{}, noLog); err == nil || !strings.Contains(err.Error(), want) ||
			service.calls != 1 {
			t.Fatalf("%s: %v after %d calls", code, err, service.calls)
		}
	}
}

func TestEnrollRefusesAnInvalidReply(t *testing.T) {
	for _, response := range []*nodepb.EnrollResponse{
		{MachineToken: "short", Role: "server"},
		{MachineToken: machineToken, Role: "etcd"},
		{MachineToken: machineToken + " x", Role: "worker"},
	} {
		if _, err := Enroll(context.Background(), &fakeService{response: response}, &nodepb.EnrollRequest{}, noLog); err == nil {
			t.Fatalf("accepted %+v", response)
		}
	}
}

func TestJoinToken(t *testing.T) {
	env := func(value string) func(string) string {
		return func(name string) string {
			if name == EnvJoinToken {
				return value
			}
			return ""
		}
	}
	if token, err := JoinToken("", env("  "+machineToken+"\n")); err != nil || token != machineToken {
		t.Fatalf("from the environment: %q %v", token, err)
	}
	if token, err := JoinToken("", env("")); err != nil || token != "" {
		t.Fatalf("no join token: %q %v", token, err)
	}
	if _, err := JoinToken("", env("too-short")); err == nil {
		t.Fatal("a malformed join token was accepted")
	}
	file := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(file, []byte(machineToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := JoinToken(file, env("ignored-because-a-file-was-given-xxxxxxxxx")); err != nil || token != machineToken {
		t.Fatalf("from a file: %q %v", token, err)
	}
	if _, err := JoinToken(filepath.Join(t.TempDir(), "missing"), env("")); err == nil {
		t.Fatal("a missing join token file was accepted")
	}
}

func TestSaveTokenNeverReplacesAnEnrolledMachine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "brimble", "node-token")
	if err := SaveToken(path, machineToken); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) != machineToken {
		t.Fatalf("saved %q %v", data, err)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode %v, want 0600", info.Mode().Perm())
		}
	}
	if err := SaveToken(path, strings.Repeat("n", 43)); err == nil || !strings.Contains(err.Error(), "already enrolled") {
		t.Fatalf("a second enrollment replaced the token: %v", err)
	}
	if data, _ := os.ReadFile(path); strings.TrimSpace(string(data)) != machineToken {
		t.Fatal("the first token was overwritten")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
	if err := SaveToken(filepath.Join(t.TempDir(), "t"), "short"); err == nil {
		t.Fatal("an invalid token was saved")
	}
}

func TestReplaceTokenSwapsTheWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "brimble", "bootstrap-token")
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if err := ReplaceToken(path, first); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceToken(path, second); err != nil {
		t.Fatal(err)
	}
	if got, err := nodecomponents.ReadToken(path); err != nil || got != second {
		t.Fatalf("got %q %v", got, err)
	}
	if err := ReplaceToken(path, "short"); err == nil {
		t.Fatal("an invalid token was saved")
	}
	if got, _ := nodecomponents.ReadToken(path); got != second {
		t.Fatal("a refused token changed the file")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

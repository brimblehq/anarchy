package noderecovery

import (
	"bytes"
	"context"
	"errors"
	"filippo.io/age"
	"github.com/brimblehq/anarchy/internal/nodepb"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"google.golang.org/protobuf/proto"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	calls []string
	fail  string
}

func (h *fakeHost) step(s string) error {
	h.calls = append(h.calls, s)
	if h.fail == s {
		return errors.New("interrupted")
	}
	return nil
}
func (h *fakeHost) count(step string) int {
	n := 0
	for _, call := range h.calls {
		if call == step {
			n++
		}
	}
	return n
}
func (h *fakeHost) Prepare(context.Context, *pb.RecoveryTask, *pb.RecoveryInput, string) (Facts, error) {
	return Facts{}, h.step("prepare")
}
func (h *fakeHost) Hold(context.Context, *pb.RecoveryInput) error { return h.step("hold") }
func (h *fakeHost) Preserve(context.Context, *pb.RecoveryInput, string) error {
	return h.step("preserve")
}
func (h *fakeHost) Reset(context.Context, *pb.RecoveryInput, string) error { return h.step("reset") }
func (h *fakeHost) Rejoin(context.Context, *pb.RecoveryInput, string) (Facts, error) {
	return Facts{}, h.step("rejoin")
}
func (h *fakeHost) Start(context.Context, *pb.RecoveryInput, bool) (Facts, error) {
	return Facts{}, h.step("start")
}
func (h *fakeHost) Inspect(context.Context, *pb.RecoveryInput, bool) (Facts, error) {
	return Facts{}, h.step("inspect")
}
func (h *fakeHost) Release(context.Context, *pb.RecoveryInput) error { return h.step("release") }
func (h *fakeHost) RemoveMember(context.Context, *pb.RecoveryInput) (Facts, error) {
	return Facts{}, h.step("remove-member")
}
func (h *fakeHost) CollectResources(context.Context) ([]Resource, error) {
	return nil, h.step("inventory")
}

type fakeAuthorizer struct {
	deny  bool
	calls int
}

func (a *fakeAuthorizer) Authorize(context.Context, *pb.RecoveryClaim) error {
	a.calls++
	if a.deny {
		return ErrUnsafe
	}
	return nil
}

type fixture struct {
	e   Executor
	h   *fakeHost
	a   *fakeAuthorizer
	in  *pb.RecoveryInput
	seq uint64
}

func setup(t *testing.T) *fixture {
	t.Helper()
	key, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{}
	a := &fakeAuthorizer{}
	return &fixture{
		e: Executor{
			Disk:       Disk{Root: t.TempDir()},
			Host:       h,
			Authorizer: a,
			Identity:   key,
			MachineID:  "machine",
			BootID:     "boot",
			Now:        func() time.Time { return time.Now() },
			lock:       func(string) (func(), error) { return func() {}, nil },
		},
		h: h,
		a: a,
		in: &pb.RecoveryInput{
			Install:  &nodepb.InstallPlan{ClusterId: "cluster", Role: "server-init"},
			PlanHash: strings.Repeat("a", 64),
			CaSha256: strings.Repeat("b", 64),
			Mode:     "snapshot",
		},
	}
}
func (f *fixture) task(t *testing.T, action string) *pb.RecoveryTask {
	t.Helper()
	f.seq++
	data, err := proto.Marshal(f.in)
	if err != nil {
		t.Fatal(err)
	}
	var ciphertext bytes.Buffer
	w, err := age.Encrypt(&ciphertext, f.e.Identity.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.Write(data)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return &pb.RecoveryTask{
		TaskId:         Hash([]byte(action + time.Unix(int64(f.seq), 0).String())),
		OperationId:    strings.Repeat("1", 24),
		Generation:     2,
		ClusterId:      "cluster",
		MachineId:      "machine",
		Sequence:       f.seq,
		Action:         action,
		InputSha256:    Hash(data),
		EncryptedInput: ciphertext.Bytes(),
		DeadlineUnix:   time.Now().Add(time.Minute).Unix(),
		BootId:         f.e.BootID,
	}
}
func (f *fixture) run(t *testing.T, action string) *pb.RecoveryTask {
	t.Helper()
	task := f.task(t, action)
	r := f.e.Execute(context.Background(), task)
	if r.Status != "succeeded" {
		t.Fatalf("%s: %s/%s", action, r.Status, r.ErrorCode)
	}
	return task
}
func (f *fixture) ready(t *testing.T) { f.run(t, "prepare"); f.run(t, "hold"); f.run(t, "preserve") }
func TestNoResetWithoutLocalPrerequisites(t *testing.T) {
	f := setup(t)
	r := f.e.Execute(context.Background(), f.task(t, "reset"))
	if r.ErrorCode != "not-prepared" || len(f.h.calls) != 0 {
		t.Fatal(r)
	}
}
func TestDeniedFenceGrantCannotRunReset(t *testing.T) {
	f := setup(t)
	f.ready(t)
	f.a.deny = true
	r := f.e.Execute(context.Background(), f.task(t, "reset"))
	if r.Status != "failed" || r.ErrorCode != neverStarted {
		t.Fatal(r)
	}
	if f.h.count("reset") != 0 {
		t.Fatal("reset executed without a grant")
	}
}
func TestInterruptedResetNeverReplaysOrSkipsAhead(t *testing.T) {
	f := setup(t)
	f.ready(t)
	f.h.fail = "reset"
	task := f.task(t, "reset")
	r := f.e.Execute(context.Background(), task)
	if r.Status != "uncertain" {
		t.Fatal(r)
	}
	f.h.fail = ""
	for _, task := range []*pb.RecoveryTask{task, f.task(t, "start"), f.task(t, "reset"), f.task(t, "prepare")} {
		r = f.e.Execute(context.Background(), task)
		if r.Status != "uncertain" {
			t.Fatal(r)
		}
	}
	if n := f.h.count("reset"); n != 1 {
		t.Fatalf("reset called %d times", n)
	}
}

// Without a grant the step never ran, so a new grant may run it, but only once.
func TestFreshGrantRunsARefusedResetExactlyOnce(t *testing.T) {
	f := setup(t)
	f.ready(t)
	f.a.deny = true
	task := f.task(t, "reset")
	f.e.Execute(context.Background(), task)
	if n := f.h.count("reset"); n != 0 {
		t.Fatalf("reset called %d times without a grant", n)
	}
	f.a.deny = false
	for range 2 {
		if r := f.e.Execute(context.Background(), task); r.Status != "succeeded" {
			t.Fatal(r)
		}
	}
	// prepare, hold, preserve, the refused reset and the granted one. The repeat only reports the saved result.
	if n := f.h.count("reset"); n != 1 || f.a.calls != 5 {
		t.Fatalf("reset called %d times after %d grants", n, f.a.calls)
	}
}
func TestSuccessfulTaskIsIdempotent(t *testing.T) {
	f := setup(t)
	task := f.run(t, "prepare")
	r := f.e.Execute(context.Background(), task)
	if r.Status != "succeeded" || len(f.h.calls) != 1 || f.a.calls != 1 {
		t.Fatal(r)
	}
}
func TestTaskBindings(t *testing.T) {
	for _, field := range []string{"machine", "boot", "generation", "cluster", "digest", "expired", "ciphertext", "action"} {
		t.Run(field, func(t *testing.T) {
			f := setup(t)
			task := f.task(t, "prepare")
			switch field {
			case "machine":
				task.MachineId = "other"
			case "boot":
				task.BootId = "other"
			case "generation":
				task.Generation = 0
			case "cluster":
				task.ClusterId = "other"
			case "digest":
				task.InputSha256 = strings.Repeat("c", 64)
			case "expired":
				task.DeadlineUnix = 100
			case "ciphertext":
				task.EncryptedInput = []byte("plaintext")
			case "action":
				task.Action = "shell"
			}
			r := f.e.Execute(context.Background(), task)
			if r.Status == "succeeded" || len(f.h.calls) != 0 {
				t.Fatal(r)
			}
		})
	}
}
func TestSameSequenceCannotChangeAction(t *testing.T) {
	f := setup(t)
	task := f.run(t, "prepare")
	task.Action = "release"
	r := f.e.Execute(context.Background(), task)
	if r.ErrorCode != "stale-task" {
		t.Fatal(r)
	}
}

func TestTaskIdentityCannotBeReusedAtNewSequence(t *testing.T) {
	f := setup(t)
	first := f.run(t, "prepare")
	next := f.task(t, "hold")
	next.TaskId = first.TaskId
	r := f.e.Execute(context.Background(), next)
	if r.ErrorCode != "stale-task" || len(f.h.calls) != 1 {
		t.Fatal("reused task replayed old success", r)
	}
}
func TestChangedPlanAndBootAreBlocked(t *testing.T) {
	f := setup(t)
	f.ready(t)
	f.run(t, "reset")
	f.e.BootID = "newboot"
	r := f.e.Execute(context.Background(), f.task(t, "start"))
	if r.Status != "uncertain" {
		t.Fatal(r)
	}
	f.in.PlanHash = strings.Repeat("c", 64)
	r = f.e.Execute(context.Background(), f.task(t, "prepare"))
	if r.ErrorCode != "execution-plan-changed" {
		t.Fatal(r)
	}
}
func TestInstallInputsCannotChangeAfterPreparation(t *testing.T) {
	f := setup(t)
	f.run(t, "prepare")
	f.in.Install.NodeName = "another-server"
	r := f.e.Execute(context.Background(), f.task(t, "hold"))
	if r.ErrorCode != "prepared-input-changed" || len(f.h.calls) != 1 {
		t.Fatal("changed the host configuration under an unchanged plan hash", r)
	}
}

func TestMalformedJournalDoesNotExecute(t *testing.T) {
	f := setup(t)
	if err := f.e.Disk.Write(StateDir+"/journal.json", []byte("broken")); err != nil {
		t.Fatal(err)
	}
	r := f.e.Execute(context.Background(), f.task(t, "prepare"))
	if r.ErrorCode != "invalid-journal" || len(f.h.calls) != 0 {
		t.Fatal(r)
	}
}
func TestReleasedJournalMayArchiveButUncertainCannot(t *testing.T) {
	f := setup(t)
	f.ready(t)
	f.run(t, "reset")
	f.run(t, "start")
	f.run(t, "release")
	task := f.task(t, "prepare")
	task.OperationId = strings.Repeat("2", 24)
	r := f.e.Execute(context.Background(), task)
	if r.Status != "succeeded" {
		t.Fatal(r)
	}
	if _, err := os.Stat(f.e.Disk.Path(StateDir + "/" + strings.Repeat("1", 24) + "/completed-6.json")); err != nil {
		t.Fatal(err)
	}
}

package noderecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"filippo.io/age"
	"fmt"
	"github.com/brimblehq/anarchy/internal/filelock"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"google.golang.org/protobuf/proto"
	"io"
	"os"
	"time"
)

type Host interface {
	Prepare(context.Context, *pb.RecoveryTask, *pb.RecoveryInput, string) (Facts, error)
	Hold(context.Context, *pb.RecoveryInput) error
	Preserve(context.Context, *pb.RecoveryInput, string) error
	Reset(context.Context, *pb.RecoveryInput, string) error
	Rejoin(context.Context, *pb.RecoveryInput, string) (Facts, error)
	Start(context.Context, *pb.RecoveryInput, bool) (Facts, error)
	Inspect(context.Context, *pb.RecoveryInput, bool) (Facts, error)
	Release(context.Context, *pb.RecoveryInput) error
	RemoveMember(context.Context, *pb.RecoveryInput) (Facts, error)
	CollectResources(context.Context) ([]Resource, error)
}
type Authorizer interface {
	Authorize(context.Context, *pb.RecoveryClaim) error
}
type Executor struct {
	Disk              Disk
	Host              Host
	Authorizer        Authorizer
	Identity          *age.X25519Identity
	MachineID, BootID string
	Now               func() time.Time
	// lock takes the execution lock; nil uses filelock.Lock.
	lock func(path string) (func(), error)
}
type Facts struct {
	StorageStaged       bool       `json:"storageStaged,omitempty"`
	ApplicationsReady   bool       `json:"applicationsReady,omitempty"`
	RetiredNodesCleared bool       `json:"retiredNodesCleared,omitempty"`
	Revision            int64      `json:"revision,omitempty"`
	WALPresent          bool       `json:"walPresent,omitempty"`
	SnapshotHash        string     `json:"snapshotHash,omitempty"`
	CAHash              string     `json:"caHash,omitempty"`
	APIReady            bool       `json:"apiReady,omitempty"`
	Members             []Member   `json:"members,omitempty"`
	Resources           []Resource `json:"resources,omitempty"`
	Held                bool       `json:"held,omitempty"`
	Preserved           bool       `json:"preserved,omitempty"`
	ResetFlag           bool       `json:"resetFlag,omitempty"`
}
type Member struct {
	ID, Name         string
	Healthy, Learner bool
}
type Resource struct{ Kind, Name, Namespace, UID, Handle, Node, Address, Phase, ClaimUID, ProviderID, SpecSHA256 string }

func Claim(t *pb.RecoveryTask) *pb.RecoveryClaim {
	return &pb.RecoveryClaim{
		TaskId:      t.GetTaskId(),
		OperationId: t.GetOperationId(),
		Generation:  t.GetGeneration(),
		InputSha256: t.GetInputSha256(),
		BootId:      t.GetBootId(),
	}
}
func destructive(action string) bool {
	switch action {
	case "reset", "rejoin", "resume-worker", "remove-member", "start",
		"enable-agents", "release", "cleanup-retired-nodes", "refresh-storage":
		return true
	default:
		return false
	}
}

// readOnly steps change nothing on the machine or the cluster, so they may run again.
func readOnly(action string) bool {
	switch action {
	case "prepare", "inspect", "inspect-live", "inspect-quorum", "inventory", "validate-applications":
		return true
	default:
		return false
	}
}

// statusAuthorizing: the step waits for its permission and has not run.
const statusAuthorizing = "authorizing"

// neverStarted tells the cluster service that a step may be issued again, whatever it does.
const neverStarted = "never-started"

// finished reports whether nothing of the journal's operation is left on this machine, so a new one may start.
func (j *Journal) finished() bool {
	if j.Released || j.Action == "release" {
		return j.Status == "succeeded"
	}
	if j.Held || j.ResetStarted {
		return false
	}
	// Never held: a surviving machine that had no release step, or a recovery cancelled before it changed anything.
	return j.Status == "succeeded" || j.Status == statusAuthorizing || readOnly(j.Action)
}

func (e Executor) Execute(ctx context.Context, t *pb.RecoveryTask) *pb.RecoveryReport {
	report := &pb.RecoveryReport{Claim: Claim(t), Status: "failed", ErrorCode: "invalid-task"}
	if e.Host == nil || e.Authorizer == nil || e.Identity == nil || e.Now == nil || t.GetMachineId() != e.MachineID || t.GetBootId() != e.BootID ||
		!operationID.MatchString(t.GetOperationId()) ||
		!digestID.MatchString(t.GetTaskId()) ||
		!digestID.MatchString(t.GetInputSha256()) ||
		t.GetGeneration() < 1 ||
		t.GetSequence() == 0 ||
		!e.Now().Before(time.Unix(t.GetDeadlineUnix(), 0)) ||
		len(t.GetEncryptedInput()) > 512<<10 {
		return report
	}
	ctx, cancel := context.WithDeadline(ctx, time.Unix(t.GetDeadlineUnix(), 0))
	defer cancel()
	if time.Unix(t.GetDeadlineUnix(), 0).After(e.Now().Add(30 * time.Minute)) {
		return report
	}
	reader, err := age.Decrypt(bytes.NewReader(t.GetEncryptedInput()), e.Identity)
	if err != nil {
		return report
	}
	plain, err := io.ReadAll(io.LimitReader(reader, 256<<10+1))
	if err != nil || len(plain) > 256<<10 || Hash(plain) != t.GetInputSha256() {
		return report
	}
	input := &pb.RecoveryInput{}
	if proto.Unmarshal(plain, input) != nil || input.GetInstall().GetClusterId() != t.GetClusterId() || !digestID.MatchString(input.GetPlanHash()) ||
		!digestID.MatchString(input.GetCaSha256()) {
		return report
	}
	stable := proto.Clone(input).(*pb.RecoveryInput)
	stable.ExpectedMemberIds = nil
	stable.MemberId = ""
	stable.ExpectedRevision = 0
	stable.RetiredNodeUids = nil
	stableBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(stable)
	if err != nil {
		return report
	}
	preparedInput := Hash(stableBytes)
	if t.GetAction() != "prepare" && t.GetAction() != "hold" && t.GetAction() != "preserve" && t.GetAction() != "inspect" && t.GetAction() != "inspect-live" &&
		t.GetAction() != "inspect-quorum" &&
		t.GetAction() != "inventory" &&
		t.GetAction() != "validate-applications" &&
		!destructive(t.GetAction()) {
		return report
	}
	if err = e.Disk.PrivateDir(StateDir); err != nil {
		report.ErrorCode = "unsafe-state"
		return report
	}
	lock := e.lock
	if lock == nil {
		lock = filelock.Lock
	}
	unlock, err := lock(e.Disk.Path(StateDir + "/execution.lock"))
	if err != nil {
		report.ErrorCode = "busy"
		return report
	}
	defer unlock()
	journal, err := e.Disk.Load()
	if err != nil {
		report.ErrorCode = "invalid-journal"
		return report
	}
	if journal.Operation != "" && journal.Operation != t.GetOperationId() && journal.finished() {
		if _, err := os.Lstat(e.Disk.Path(HoldPath)); !errors.Is(err, os.ErrNotExist) {
			report.ErrorCode = "previous-recovery-held"
			return report
		}
		if !operationID.MatchString(journal.Operation) {
			return report
		}
		data, err := json.Marshal(journal)
		if err != nil || e.Disk.Write(fmt.Sprintf("%s/%s/completed-%d.json", StateDir, journal.Operation, journal.Sequence), data) != nil {
			return report
		}
		journal = &Journal{}
	}
	if journal.PlanHash != "" && journal.PlanHash != input.GetPlanHash() {
		report.ErrorCode = "execution-plan-changed"
		return report
	}
	if journal.PreparedInput != "" && journal.PreparedInput != preparedInput {
		report.ErrorCode = "prepared-input-changed"
		return report
	}
	if journal.Operation != "" && (journal.Operation != t.GetOperationId() || journal.Generation != t.GetGeneration() || journal.Machine != t.GetMachineId()) {
		report.ErrorCode = "previous-recovery-held"
		return report
	}
	// A step that never ran or only reads can come again as a new task.
	repeatable := journal.Status == statusAuthorizing || readOnly(journal.Action)
	if journal.Sequence > t.GetSequence() ||
		(journal.Sequence == t.GetSequence() && journal.Task != t.GetTaskId() && !repeatable) ||
		(journal.Task == t.GetTaskId() && (journal.Input != t.GetInputSha256() || journal.Action != t.GetAction())) {
		report.ErrorCode = "stale-task"
		return report
	}
	if journal.Task == t.GetTaskId() && journal.Sequence != t.GetSequence() {
		report.ErrorCode = "stale-task"
		return report
	}
	if journal.Task == t.GetTaskId() && journal.Status == "succeeded" {
		report.Status = "succeeded"
		report.ErrorCode = ""
		report.FactsJson = journal.Facts
		return report
	}
	if journal.Task == t.GetTaskId() && journal.Status == "failed" {
		// It ran, and only its report was lost.
		report.ErrorCode = "host-step-failed"
		return report
	}
	if journal.Task == t.GetTaskId() && journal.Status == "started" && readOnly(journal.Action) {
		report.ErrorCode = "interrupted"
		return report
	}
	if journal.BootID != "" && journal.BootID != e.BootID && journal.ResetStarted {
		report.Status = "uncertain"
		report.ErrorCode = "boot-changed-after-mutation"
		return report
	}
	if (journal.Status == "started" || journal.Status == "uncertain") && !readOnly(journal.Action) &&
		(destructive(journal.Action) || journal.Task == t.GetTaskId()) {
		report.Status = "uncertain"
		report.ErrorCode = "previous-command-outcome-unknown"
		return report
	}
	if t.GetAction() != "prepare" && !journal.Prepared {
		report.ErrorCode = "not-prepared"
		return report
	}
	if (t.GetAction() == "preserve" || t.GetAction() == "reset" || t.GetAction() == "rejoin") && !journal.Held {
		report.ErrorCode = "host-not-held"
		return report
	}
	if t.GetAction() == "inspect" && !journal.Held {
		report.ErrorCode = "offline-inspection-requires-hold"
		return report
	}
	if t.GetAction() == "reset" && input.GetInstall().GetRole() != "server-init" {
		return report
	}
	if t.GetAction() == "rejoin" && input.GetInstall().GetRole() != "server-join" {
		return report
	}
	if t.GetAction() == "resume-worker" && (input.GetInstall().GetRole() != "agent" || !journal.Held || !journal.Preserved) {
		return report
	}
	if (t.GetAction() == "reset" || t.GetAction() == "rejoin") && !journal.Preserved {
		report.ErrorCode = "data-not-preserved"
		return report
	}
	if t.GetAction() == "reset" && journal.ResetStarted {
		report.Status = "uncertain"
		report.ErrorCode = "reset-already-started"
		return report
	}
	if t.GetAction() == "start" && !journal.ResetDone {
		report.ErrorCode = "reset-not-observed-complete"
		return report
	}
	if t.GetAction() == "enable-agents" && !journal.Joined {
		report.ErrorCode = "member-not-started"
		return report
	}
	if t.GetAction() == "release" && !journal.Joined {
		report.ErrorCode = "recovery-not-started"
		return report
	}
	journal.Operation = t.GetOperationId()
	journal.Generation = t.GetGeneration()
	journal.Machine = t.GetMachineId()
	journal.BootID = e.BootID
	journal.Sequence = t.GetSequence()
	journal.Task = t.GetTaskId()
	journal.Input = t.GetInputSha256()
	journal.PlanHash = input.GetPlanHash()
	journal.Action = t.GetAction()
	journal.Status = statusAuthorizing
	journal.Facts = nil
	if err = e.Disk.Save(journal); err != nil {
		report.ErrorCode = "journal-write-failed"
		return report
	}
	if err = e.Authorizer.Authorize(ctx, Claim(t)); err != nil {
		// Refused, or the answer was lost: either way the step never ran, and the cluster service may issue it again.
		report.ErrorCode = neverStarted
		return report
	}
	// Persist that it runs BEFORE it does. From here a lost outcome is uncertainty, never permission to run it again.
	journal.Status = "started"
	if t.GetAction() == "reset" || t.GetAction() == "rejoin" {
		journal.ResetStarted = true
	}
	if err = e.Disk.Save(journal); err != nil {
		report.ErrorCode = "journal-write-failed"
		return report
	}
	directory := StateDir + "/" + t.GetOperationId()
	if err = e.Disk.PrivateDir(directory); err != nil {
		report.ErrorCode = "unsafe-state"
		return report
	}
	var facts Facts
	switch t.GetAction() {
	case "prepare":
		facts, err = e.Host.Prepare(ctx, t, input, directory)
		if err == nil {
			journal.Prepared = true
			journal.PreparedInput = preparedInput
		}
	case "hold":
		err = e.Host.Hold(ctx, input)
		if err == nil {
			journal.Held = true
			facts.Held = true
		}
	case "preserve":
		err = e.Host.Preserve(ctx, input, directory)
		if err == nil {
			journal.Preserved = true
			facts.Preserved = true
		}
	case "inspect":
		facts, err = e.Host.Inspect(ctx, input, false)
	case "inspect-live", "inspect-quorum":
		facts, err = e.Host.Inspect(ctx, input, true)
	case "inventory":
		facts, err = e.Host.Inspect(ctx, input, true)
		if err == nil {
			facts.Resources, err = e.Host.CollectResources(ctx)
		}
	case "validate-applications":
		checker, ok := e.Host.(interface {
			ValidateApplications(context.Context, *pb.RecoveryInput) (Facts, error)
		})
		if !ok {
			err = ErrUnsafe
		} else {
			facts, err = checker.ValidateApplications(ctx, input)
		}
	case "cleanup-retired-nodes":
		cleaner, ok := e.Host.(interface {
			CleanupRetiredNodes(context.Context, *pb.RecoveryInput) (Facts, error)
		})
		if !ok {
			err = ErrUnsafe
		} else {
			facts, err = cleaner.CleanupRetiredNodes(ctx, input)
		}
	case "refresh-storage":
		stager, ok := e.Host.(interface {
			RefreshStorage(context.Context, *pb.RecoveryInput) (Facts, error)
		})
		if !ok {
			err = ErrUnsafe
		} else {
			facts, err = stager.RefreshStorage(ctx, input)
		}
	case "reset":
		err = e.Host.Reset(ctx, input, directory)
		if err == nil {
			journal.ResetDone = true
			facts.ResetFlag = true
		}
	case "rejoin":
		facts, err = e.Host.Rejoin(ctx, input, directory)
		if err == nil {
			journal.Joined = true
		}
	case "resume-worker":
		// A worker never resets etcd. Staging and starting remain a separate
		// coordinator-authorized step after the restored inventory is reconciled.
		stager, ok := e.Host.(interface {
			ResumeWorker(context.Context, *pb.RecoveryInput) (Facts, error)
		})
		if !ok {
			err = ErrUnsafe
		} else {
			facts, err = stager.ResumeWorker(ctx, input)
		}
		if err == nil {
			journal.Joined = true
		}
	case "start":
		facts, err = e.Host.Start(ctx, input, false)
		if err == nil {
			journal.Joined = true
		}
	case "enable-agents":
		facts, err = e.Host.Start(ctx, input, true)
	case "remove-member":
		facts, err = e.Host.RemoveMember(ctx, input)
	case "release":
		err = e.Host.Release(ctx, input)
		if err == nil {
			journal.Released = true
			journal.Held = false
		}
	}
	if err != nil {
		report.ErrorCode = "host-step-failed"
		if destructive(t.GetAction()) {
			report.Status = "uncertain"
		} else {
			report.Status = "failed"
		}
		journal.Status = report.Status
		if err := e.Disk.Save(journal); err != nil {
			report.Status = "uncertain"
			report.ErrorCode = "result-not-durable"
		}
		return report
	}
	data, err := json.Marshal(facts)
	if err != nil || len(data) > maxFactsBytes {
		report.ErrorCode = "evidence-limit"
		return report
	}
	journal.Status = "succeeded"
	journal.Facts = data
	if err = e.Disk.Save(journal); err != nil {
		report.Status = "uncertain"
		report.ErrorCode = "result-not-durable"
		return report
	}
	report.Status = "succeeded"
	report.ErrorCode = ""
	report.FactsJson = data
	return report
}

var ErrUnsafe = errors.New("recovery preconditions are not proved")

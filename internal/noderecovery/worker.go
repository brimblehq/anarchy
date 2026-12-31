package noderecovery

import (
	"context"
	"errors"
	"filippo.io/age"
	"github.com/brimblehq/anarchy/internal/nodebackoff"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

type AgentAuthorization struct {
	Agent pb.RecoveryAgentClient
	Now   func() time.Time
}

func (a AgentAuthorization) Authorize(ctx context.Context, claim *pb.RecoveryClaim) error {
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	grant, err := a.Agent.Claim(call, claim)
	if err != nil || !grant.GetGranted() || !a.Now().Before(time.Unix(grant.GetExpiresAtUnix(), 0)) {
		return ErrUnsafe
	}
	return nil
}

type AgentSnapshots struct {
	Agent    pb.RecoveryAgentClient
	Identity *age.X25519Identity
}

func (a AgentSnapshots) Download(ctx context.Context, task *pb.RecoveryTask, destination string, max int64) error {
	if a.Agent == nil || a.Identity == nil || max <= 32 || max > 32<<30 {
		return ErrUnsafe
	}
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := a.Agent.FetchSnapshot(call, Claim(task))
	if err != nil {
		return errors.New("snapshot stream unavailable")
	}
	encrypted, err := os.CreateTemp(filepath.Dir(destination), ".recovery-encrypted-*")
	if err != nil {
		return err
	}
	defer os.Remove(encrypted.Name())
	defer encrypted.Close()
	var size int64
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("snapshot stream incomplete")
		}
		if len(chunk.GetData()) == 0 || len(chunk.GetData()) > 64<<10 {
			return ErrUnsafe
		}
		size += int64(len(chunk.GetData()))
		if size > max+max/64+(1<<20) {
			return errors.New("encrypted snapshot exceeds bound")
		}
		if _, err = encrypted.Write(chunk.GetData()); err != nil {
			return err
		}
	}
	if _, err = encrypted.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader, err := age.Decrypt(encrypted, a.Identity)
	if err != nil {
		return errors.New("snapshot decryption key does not match")
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	complete := false
	defer func() {
		_ = out.Close()
		if !complete {
			_ = os.Remove(destination)
		}
	}()
	n, err := io.Copy(out, io.LimitReader(reader, max+1))
	if err != nil || n > max {
		return errors.New("snapshot decryption incomplete or exceeds bound")
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	complete = true
	return nil
}

// Worker must run in its own service, outside brimble-node.service's cgroup.
// A network loss after Claim is deliberately not a reason to execute again.
type Worker struct {
	Agent    pb.RecoveryAgentClient
	Executor Executor
	Poll     time.Duration
	Once     bool
}

func (w Worker) Run(ctx context.Context) error {
	if w.Agent == nil || w.Executor.Identity == nil || w.Executor.BootID == "" || w.Executor.MachineID == "" {
		return ErrUnsafe
	}
	poll := w.Poll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	var backoff nodebackoff.Policy
	for {
		call, cancel := context.WithTimeout(ctx, 15*time.Second)
		task, err := w.Agent.Poll(call, &pb.RecoveryPoll{BootId: w.Executor.BootID, Recipient: w.Executor.Identity.Recipient().String(), Protocol: 1})
		cancel()
		if err == nil && task.GetTaskId() != "" {
			deadline := time.Unix(task.GetDeadlineUnix(), 0)
			if time.Until(deadline) > 30*time.Minute {
				return ErrUnsafe
			}
			execute, cancel := context.WithDeadline(ctx, deadline)
			report := w.Executor.Execute(execute, task)
			cancel()
			// Retry only the receipt. Polling again is safe because the durable local
			// journal replays the receipt instead of repeating its host command.
			call, cancel = context.WithTimeout(ctx, 15*time.Second)
			receipt, reportErr := w.Agent.Report(call, report)
			err = reportErr
			if err == nil && !receipt.GetAccepted() {
				err = ErrUnsafe
			}
			cancel()
			if w.Once && err == nil && report.GetStatus() != "succeeded" {
				err = ErrUnsafe
			}
		}
		if w.Once {
			return err
		}
		delay := poll/2 + time.Duration(rand.Int64N(int64(poll/2)+1))
		if err != nil {
			delay = backoff.Next()
		} else {
			backoff.Reset()
		}
		if err = nodebackoff.Wait(ctx, delay); err != nil {
			return err
		}
	}
}

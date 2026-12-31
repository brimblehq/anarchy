package nodeinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeagent"
	"github.com/brimblehq/anarchy/internal/nodeuninstall"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RemovedPath marks a bring-your-own server that left its cluster but still holds the old cluster's files. The install
// script refuses to run while it exists, and only `brimble node uninstall` removes it, with the rest of /etc/brimble.
const RemovedPath = "/etc/brimble/removed"

// detachedStatus is the first line of the marker while the cluster service may still be waiting for the detach result.
const detachedStatus = "Status: detached\n"

const (
	removedAdvice = "To use this server again, first run: sudo brimble node uninstall --yes\n" +
		"That erases the old cluster's data on this server, including local volumes. Then run the install command again.\n"
	detachedNote = detachedStatus + "This server was detached from its Brimble cluster and Kubernetes was stopped on it.\n" + removedAdvice
	removedNote  = "Status: removed\nThis server was removed from its Brimble cluster and can no longer connect to it.\n" + removedAdvice
	stoppedNote  = stoppedStatus + "This server was removed from its Brimble cluster, so Kubernetes is stopped on it.\n" + removedAdvice
)

// stoppedStatus is the first line of the marker on a server whose cluster goes on without it.
const stoppedStatus = "Status: removed, Kubernetes stopped\n"

// RemovedMessage tells the owner of a removed bring-your-own server what to do next.
const RemovedMessage = "this server was removed from its Brimble cluster (see " + RemovedPath + "). To use it again, run " +
	"`sudo brimble node uninstall --yes`, which erases the old cluster's data on this server, including local volumes, " +
	"and then run the install command again"

// StopFailedMessage tells the owner of a removed server that Kubernetes may still run on it.
const StopFailedMessage = "this server was removed from its Brimble cluster (see " + RemovedPath + "), but Kubernetes could not be " +
	"fully stopped on it. The agent tries again when it restarts. If this keeps happening, run " +
	"`sudo brimble node uninstall --yes`, which erases the old cluster's data on this server, including local volumes"

const (
	// exitRemoved ends the agent for good: its systemd unit doesn't restart it after this status.
	exitRemoved = 78
	// exitStopFailed is a status the unit does restart after. It can't be 75, which asks the supervisor for an update.
	exitStopFailed = 69
)

// MarkDetached records a finished detach. The agent keeps running and may start again after it: the cluster service
// repeats the detach until it receives the result, which would never come from an agent that refuses to start.
func (f Files) MarkDetached() error {
	_, err := f.Write(RemovedPath, []byte(detachedNote), 0o600)
	return err
}

// MarkRemoved records that the cluster service let go of this server for good. From then on the agent refuses to start.
func (f Files) MarkRemoved() error {
	_, err := f.Write(RemovedPath, []byte(removedNote), 0o600)
	return err
}

func (f Files) markStopped() error {
	_, err := f.Write(RemovedPath, []byte(stoppedNote), 0o600)
	return err
}

// CheckRemoved refuses to start on a removed server. A marker that can't be read counts as removed.
func CheckRemoved(files Files) error {
	data, err := os.ReadFile(files.Path(RemovedPath))
	if errors.Is(err, os.ErrNotExist) || err == nil && strings.HasPrefix(string(data), detachedStatus) {
		return nil
	}
	return &nodeagent.ExitError{Code: exitRemoved, Message: RemovedMessage}
}

// RefuseRemoved is CheckRemoved for the start of the agent. It first finishes the stop on a server that must stay
// stopped, so a stop that failed or was interrupted is tried again at every start. An error means: don't go on.
func RefuseRemoved(files Files, stop func() error, logf func(string, ...any)) error {
	err := CheckRemoved(files)
	if err == nil || !MustStayStopped(files) {
		return err
	}
	return stoppedExit(nil, stop(), logf)
}

// stoppedExit ends the agent for good only once Kubernetes is really stopped.
func stoppedExit(cause, stopErr error, logf func(string, ...any)) error {
	if stopErr != nil {
		logf("could not stop Kubernetes: %v", stopErr)
		return &nodeagent.ExitError{Code: exitStopFailed, Message: StopFailedMessage, Err: errors.Join(cause, stopErr)}
	}
	return &nodeagent.ExitError{Code: exitRemoved, Message: RemovedMessage, Err: cause}
}

// CredentialRevoked reports whether the cluster service said this machine's credential was revoked. The code alone is
// not enough: gRPC also turns a proxy's or firewall's HTTP 403 into PermissionDenied.
func CredentialRevoked(err error) bool {
	return strings.Contains(refusal(err), "credential revoked")
}

// refusal is what the cluster service itself said when it denied a request, or "". status.Convert would return the text
// of the outermost error instead, which hides the reason once an error has its own message for the user.
func refusal(err error) string {
	var answer interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &answer) || answer.GRPCStatus().Code() != codes.PermissionDenied {
		return ""
	}
	return answer.GRPCStatus().Message()
}

// RemovedFromCluster reports whether the cluster goes on without this machine. After a cluster was deleted the cluster
// service says only that the credential was revoked.
func RemovedFromCluster(err error) bool {
	return CredentialRevoked(err) && strings.Contains(refusal(err), "removed from its cluster")
}

// MustStayStopped reports a server on which Kubernetes was, or still has to be, stopped after its removal.
func MustStayStopped(files Files) bool {
	data, err := os.ReadFile(files.Path(RemovedPath))
	return err == nil && strings.HasPrefix(string(data), stoppedStatus)
}

// StopKubernetes ends k3s and its containers on a removed server: its apps may run elsewhere by now, and two copies must
// not serve or write at once. It deletes no data and is safe to repeat. A k3s that Brimble didn't install is left alone.
// It tries every step and returns all failures together.
func StopKubernetes(ctx context.Context, files Files, commands CommandRunner) error {
	// The removal is final, also when the agent is being stopped.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	ours := false
	var failures []error
	for _, role := range []Role{Server, Worker} {
		unit, err := os.ReadFile(files.Path(unitPath(role)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, fmt.Errorf("read the %s service: %w", unitName(role), err))
		}
		if err != nil || !strings.Contains(string(unit), "installed by Brimble") {
			continue
		}
		ours = true
		if _, err := commands.Run(ctx, nil, "systemctl", "disable", "--now", unitName(role)); err != nil {
			failures = append(failures, fmt.Errorf("stop %s: %w", unitName(role), err))
		}
	}
	if ours {
		if err := nodeuninstall.KillContainers(ctx, commands); err != nil {
			failures = append(failures, fmt.Errorf("end the remaining containers: %w", err))
		}
	}
	return errors.Join(failures...)
}

// StopIfRevoked marks a bring-your-own server whose credential was revoked and explains it. stop runs after the marker is
// written when the server was removed from a cluster that goes on, so a crash in between is finished at the next start.
// If stop fails, the agent exits with a status that systemd restarts. Other errors pass unchanged.
func StopIfRevoked(files Files, err error, stop func() error, logf func(string, ...any)) error {
	if !CredentialRevoked(err) {
		return err
	}
	removed := RemovedFromCluster(err)
	mark := files.MarkRemoved
	if removed {
		mark = files.markStopped
	}
	if markErr := mark(); markErr != nil {
		logf("could not write %s: %v", RemovedPath, markErr)
	}
	var stopErr error
	if removed {
		stopErr = stop()
	}
	return stoppedExit(err, stopErr, logf)
}

package nodeetcd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultPoll     = time.Minute
	unsupportedPoll = 30 * time.Minute
	callTimeout     = 10 * time.Second
	minTimeout      = time.Minute
	maxTimeout      = time.Hour
	recoverWithin   = 2 * time.Minute
	reportTries     = 5
	maxDetailLen    = 2000
)

var taskID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type Agent interface {
	GetEtcdMaintenanceTask(context.Context, *nodepb.GetEtcdMaintenanceTaskRequest, ...grpc.CallOption) (*nodepb.EtcdMaintenanceTask, error)
	ReportEtcdMaintenance(context.Context, *nodepb.ReportEtcdMaintenanceRequest, ...grpc.CallOption) (*nodepb.ReportEtcdMaintenanceResponse, error)
}

type Commands interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type LocalCommands struct{}

func (LocalCommands) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, name, args...)
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return output, fmt.Errorf("%s %s failed: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type Maintainer struct {
	Agent    Agent
	Commands Commands
	HTTP     *http.Client
	Etcdctl  string
	Path     func(string) string
	Poll     time.Duration
	Logf     func(format string, args ...any)
}

func (m Maintainer) Run(ctx context.Context) error {
	poll := m.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	for {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		task, err := m.Agent.GetEtcdMaintenanceTask(callCtx, &nodepb.GetEtcdMaintenanceTaskRequest{})
		cancel()
		wait := poll
		if err == nil && task.GetTaskId() != "" {
			m.report(ctx, m.Do(ctx, task))
		} else if status.Code(err) == codes.Unimplemented {
			wait = unsupportedPoll
		} else if err != nil && ctx.Err() == nil {
			m.logf("etcd maintenance poll failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (m Maintainer) Do(ctx context.Context, task *nodepb.EtcdMaintenanceTask) *nodepb.ReportEtcdMaintenanceRequest {
	result := &nodepb.ReportEtcdMaintenanceRequest{TaskId: task.GetTaskId()}
	if !taskID.MatchString(task.GetTaskId()) {
		result.Status, result.Detail = "failed", "invalid task id"
		return result
	}
	timeout := min(max(time.Duration(task.GetTimeoutSeconds())*time.Second, minTimeout), maxTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	before, err := m.status(ctx)
	if err != nil {
		return failed(result, "could not read this member before defragmenting: "+err.Error())
	}
	result.DbSizeBeforeBytes = before.GetDbSizeBytes()
	if before.GetLeader() && !task.GetAllowLeader() {
		result.Status, result.Detail = "deferred", "this member is the leader; followers go first"
		return result
	}
	healthy, err := m.healthy(ctx, true)
	if err != nil {
		return failed(result, "could not check the other members: "+err.Error())
	}
	if !healthy {
		return failed(result, "another etcd member is unhealthy; not defragmenting")
	}
	deadline, _ := ctx.Deadline()
	args := append(m.args(), "--command-timeout="+time.Until(deadline).Round(time.Second).String(), "defrag")
	_, defragErr := m.Commands.Run(ctx, m.etcdctl(), args...)
	if err := m.waitHealthy(ctx); err != nil {
		if defragErr != nil {
			return failed(result, fmt.Sprintf("defrag failed (%v) and the member did not report healthy afterwards: %v", defragErr, err))
		}
		return failed(result, "the member did not report healthy after defrag: "+err.Error())
	}
	after, err := m.status(ctx)
	if err == nil {
		result.DbSizeAfterBytes = after.GetDbSizeBytes()
	}
	if defragErr != nil {
		return failed(result, "defrag failed: "+defragErr.Error())
	}
	if err != nil {
		return failed(result, "could not read this member after defragmenting: "+err.Error())
	}
	result.Status = "succeeded"
	result.Detail = fmt.Sprintf("defragmented: %d MiB to %d MiB", before.GetDbSizeBytes()>>20, after.GetDbSizeBytes()>>20)
	return result
}

func (m Maintainer) status(ctx context.Context) (*nodepb.EtcdStorage, error) {
	data, err := m.Commands.Run(ctx, m.etcdctl(), append(m.args(), "endpoint", "status", "-w", "json")...)
	if err != nil {
		return nil, err
	}
	return ParseStatus(data)
}

func (m Maintainer) healthy(ctx context.Context, cluster bool) (bool, error) {
	args := append(m.args(), "endpoint", "health", "-w", "json")
	if cluster {
		args = append(args, "--cluster")
	}
	data, err := m.Commands.Run(ctx, m.etcdctl(), args...)
	if len(data) == 0 && err != nil {
		return false, err
	}
	return AllHealthy(data)
}

func (m Maintainer) waitHealthy(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoverWithin)
	defer cancel()
	for {
		healthy, err := m.healthy(ctx, false)
		if healthy {
			return nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return err
			}
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (m Maintainer) report(ctx context.Context, result *nodepb.ReportEtcdMaintenanceRequest) {
	for attempt := 1; attempt <= reportTries; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		_, err := m.Agent.ReportEtcdMaintenance(callCtx, result)
		cancel()
		if err == nil || ctx.Err() != nil {
			return
		}
		m.logf("etcd maintenance %s report failed (attempt %d): %v", result.GetTaskId(), attempt, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

func (m Maintainer) args() []string {
	path := m.Path
	if path == nil {
		path = func(p string) string { return p }
	}
	return append([]string{"--endpoints=" + LocalEndpoint}, TLSArgs(path)...)
}

func (m Maintainer) etcdctl() string {
	if m.Etcdctl == "" {
		return Etcdctl
	}
	return m.Etcdctl
}

func (m Maintainer) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
	}
}

func failed(result *nodepb.ReportEtcdMaintenanceRequest, detail string) *nodepb.ReportEtcdMaintenanceRequest {
	result.Status = "failed"
	if len(detail) > maxDetailLen {
		detail = detail[:maxDetailLen]
	}
	result.Detail = detail
	return result
}

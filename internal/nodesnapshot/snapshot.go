// Package nodesnapshot takes encrypted etcd snapshots on a control plane when the cluster service asks.
//
// The node never holds storage credentials or the decryption key: each task brings a pre-signed URL for one object
// and the cluster's age recipient, so the node can encrypt and upload but cannot read any snapshot back.
package nodesnapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

const (
	SnapshotDir  = "/var/lib/rancher/k3s/server/db/snapshots"
	TokenPath    = "/var/lib/rancher/k3s/server/token"
	WorkDir      = "/var/lib/rancher/brimble/snapshots"
	defaultPoll  = time.Minute
	callTimeout  = 10 * time.Second
	saveTimeout  = 10 * time.Minute
	uploadLimit  = 30 * time.Minute
	reportTries  = 5
	maxDetailLen = 2000
)

var snapshotID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type Agent interface {
	GetSnapshotTask(context.Context, *nodepb.GetSnapshotTaskRequest, ...grpc.CallOption) (*nodepb.SnapshotTask, error)
	ReportSnapshot(context.Context, *nodepb.ReportSnapshotRequest, ...grpc.CallOption) (*nodepb.ReportSnapshotResponse, error)
}

type Commands interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// LocalCommands runs programs on this machine. A snapshot of a large etcd can outlast the installer's 30s limit.
type LocalCommands struct{}

func (LocalCommands) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, name, args...)
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return output, fmt.Errorf("%s %s failed: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type Taker struct {
	Agent    Agent
	Commands Commands
	HTTP     *http.Client
	// K3s is the k3s binary; the directories default to the standard k3s and Brimble paths.
	K3s         string
	SnapshotDir string
	TokenPath   string
	WorkDir     string
	Poll        time.Duration
	Logf        func(format string, args ...any)
}

// Run asks for snapshot tasks until ctx ends. Errors only delay the next poll: a missed snapshot is the cluster
// service's alarm to raise, not a reason to stop the node agent.
func (t Taker) Run(ctx context.Context) error {
	poll := t.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	for {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		task, err := t.Agent.GetSnapshotTask(callCtx, &nodepb.GetSnapshotTaskRequest{PublicUploadSupported: true})
		cancel()
		if err == nil && task.GetSnapshotId() != "" {
			t.report(ctx, t.Take(ctx, task))
		} else if err != nil && ctx.Err() == nil {
			t.logf("snapshot task poll failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Take runs one task and describes the outcome. It never puts the upload URL in the result.
func (t Taker) Take(ctx context.Context, task *nodepb.SnapshotTask) *nodepb.ReportSnapshotRequest {
	result := &nodepb.ReportSnapshotRequest{SnapshotId: task.GetSnapshotId()}
	if err := t.take(ctx, task, result); err != nil {
		result.Status, result.Detail = "failed", truncate(err.Error())
		result.SizeBytes, result.Sha256 = 0, ""
		return result
	}
	result.Status, result.Detail = "succeeded", "snapshot encrypted and uploaded"
	return result
}

func (t Taker) take(ctx context.Context, task *nodepb.SnapshotTask, result *nodepb.ReportSnapshotRequest) error {
	if !snapshotID.MatchString(task.GetSnapshotId()) {
		return errors.New("invalid snapshot id")
	}
	recipient, err := age.ParseX25519Recipient(task.GetRecipient())
	if err != nil {
		return errors.New("invalid age recipient")
	}
	target, err := url.Parse(task.GetUploadUrl())
	if err != nil || target.Scheme != "https" || target.Host == "" || target.User != nil {
		return errors.New("the upload URL must be https")
	}
	if task.GetMaxBytes() <= 0 {
		return errors.New("the task has no size limit")
	}

	fingerprint, err := t.tokenFingerprint()
	if err != nil {
		return err
	}
	version, err := t.k3sVersion(ctx)
	if err != nil {
		return err
	}
	name := "brimble-" + task.GetSnapshotId()
	if _, err := t.Commands.Run(ctx, t.k3s(), "etcd-snapshot", "save", "--name", name); err != nil {
		return fmt.Errorf("etcd snapshot: %w", err)
	}
	snapshot, err := t.find(name)
	if err != nil {
		return err
	}
	// Only Brimble's on-demand copy is removed; k3s's own scheduled local snapshots stay.
	defer func() { _ = os.Remove(snapshot) }()

	encrypted, size, digest, err := t.encrypt(snapshot, recipient, task.GetMaxBytes())
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(encrypted) }()
	if err := t.upload(ctx, task.GetUploadUrl(), encrypted, size, task.GetPlatformStorage()); err != nil {
		return err
	}
	result.SizeBytes, result.Sha256, result.K3SVersion, result.TokenFingerprint = size, digest, version, fingerprint
	return nil
}

func (t Taker) tokenFingerprint() (string, error) {
	token, err := os.ReadFile(t.path(t.TokenPath, TokenPath))
	if err != nil {
		return "", errors.New("read the k3s server token: this task needs a control plane")
	}
	trimmed := strings.TrimSpace(string(token))
	if trimmed == "" {
		return "", errors.New("the k3s server token is empty")
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:]), nil
}

func (t Taker) k3sVersion(ctx context.Context) (string, error) {
	output, err := t.Commands.Run(ctx, t.k3s(), "--version")
	if err != nil {
		return "", fmt.Errorf("k3s version: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(output)), "\n")
	if line == "" {
		return "", errors.New("k3s reported no version")
	}
	return strings.TrimSpace(line), nil
}

// find returns the newest file k3s wrote for name (it appends the node name and a timestamp, and may compress it).
func (t Taker) find(name string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(t.path(t.SnapshotDir, SnapshotDir), name+"*"))
	if err != nil || len(matches) == 0 {
		return "", errors.New("k3s reported a snapshot but the file was not found")
	}
	sort.Slice(matches, func(a, b int) bool {
		first, _ := os.Stat(matches[a])
		second, _ := os.Stat(matches[b])
		return first != nil && second != nil && first.ModTime().After(second.ModTime())
	})
	return matches[0], nil
}

// encrypt streams the snapshot through age into a private temporary file and hashes the ciphertext on the way.
func (t Taker) encrypt(snapshot string, recipient age.Recipient, maxBytes int64) (string, int64, string, error) {
	directory := t.path(t.WorkDir, WorkDir)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", 0, "", fmt.Errorf("snapshot work directory: %w", err)
	}
	source, err := os.Open(snapshot)
	if err != nil {
		return "", 0, "", fmt.Errorf("open snapshot: %w", err)
	}
	defer func() { _ = source.Close() }()
	output, err := os.CreateTemp(directory, "snapshot-*.age")
	if err != nil {
		return "", 0, "", fmt.Errorf("create encrypted file: %w", err)
	}
	keep := false
	defer func() {
		_ = output.Close()
		if !keep {
			_ = os.Remove(output.Name())
		}
	}()
	hash := sha256.New()
	counter := &limitedCounter{limit: maxBytes}
	writer, err := age.Encrypt(io.MultiWriter(output, hash, counter), recipient)
	if err != nil {
		return "", 0, "", fmt.Errorf("start encryption: %w", err)
	}
	if _, err := io.Copy(writer, source); err != nil {
		return "", 0, "", fmt.Errorf("encrypt snapshot: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", 0, "", fmt.Errorf("finish encryption: %w", err)
	}
	if err := output.Sync(); err != nil {
		return "", 0, "", fmt.Errorf("flush encrypted file: %w", err)
	}
	keep = true
	return output.Name(), counter.written, hex.EncodeToString(hash.Sum(nil)), nil
}

func (t Taker) upload(ctx context.Context, target, file string, size int64, platform bool) error {
	body, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("open encrypted file: %w", err)
	}
	defer func() { _ = body.Close() }()
	ctx, cancel := context.WithTimeout(ctx, uploadLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, target, body)
	if err != nil {
		return errors.New("build the upload request")
	}
	request.ContentLength = size
	request.Header.Set("Content-Type", "application/octet-stream")
	client := t.HTTP
	if !platform {
		client = publicUploadClient
	} else if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		// url.Error repeats the pre-signed URL; keep only the cause.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("upload snapshot: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		_ = response.Body.Close()
	}()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("upload snapshot: storage answered HTTP %d", response.StatusCode)
	}
	return nil
}

func (t Taker) report(ctx context.Context, result *nodepb.ReportSnapshotRequest) {
	for attempt := 1; attempt <= reportTries; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		_, err := t.Agent.ReportSnapshot(callCtx, result)
		cancel()
		if err == nil || ctx.Err() != nil {
			return
		}
		t.logf("snapshot %s report failed (attempt %d): %v", result.GetSnapshotId(), attempt, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

func (t Taker) k3s() string {
	if t.K3s == "" {
		return "/usr/local/bin/k3s"
	}
	return t.K3s
}

func (t Taker) path(configured, fallback string) string {
	if configured == "" {
		return fallback
	}
	return configured
}

func (t Taker) logf(format string, args ...any) {
	if t.Logf != nil {
		t.Logf(format, args...)
	}
}

func truncate(text string) string {
	if len(text) <= maxDetailLen {
		return text
	}
	return text[:maxDetailLen]
}

// limitedCounter counts written bytes and fails the write once the task's limit is passed.
type limitedCounter struct {
	limit, written int64
}

func (c *limitedCounter) Write(data []byte) (int, error) {
	c.written += int64(len(data))
	if c.written > c.limit {
		return 0, fmt.Errorf("the encrypted snapshot is larger than the %d-byte limit", c.limit)
	}
	return len(data), nil
}

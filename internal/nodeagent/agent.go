// Package nodeagent supervises pinned node-agent updates independently of the candidate executable.
package nodeagent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var stateDir = "/var/lib/brimble/agent"

const Child = "BRIMBLE_NODE_AGENT_CHILD"
const Trial = "BRIMBLE_NODE_AGENT_TRIAL"

type ExitError struct {
	Code    int
	Message string
	// Err is the cause, when a caller needs to know it.
	Err error
}

func (e *ExitError) Error() string { return e.Message }
func (e *ExitError) Unwrap() error { return e.Err }
func (e *ExitError) ExitCode() int { return e.Code }

type Request struct {
	Version       string
	SHA256        string
	ArchiveSHA256 string `json:",omitempty"`
}

func directory() error {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	s, err := os.Lstat(stateDir)
	if err != nil {
		return err
	}
	if !s.IsDir() || s.Mode().Perm()&0077 != 0 || !owned(s) {
		return errors.New("agent state directory must be private and owned by the service user")
	}
	return nil
}
func atomicFile(path string, data []byte, mode os.FileMode) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".agent-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = f.Chmod(mode); e == nil {
		_, e = f.Write(data)
	}
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	d, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func digest(data []byte) string { s := sha256.Sum256(data); return hex.EncodeToString(s[:]) }
func read(path string) ([]byte, error) {
	s, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !s.Mode().IsRegular() || !owned(s) || s.Mode().Perm()&0022 != 0 {
		return nil, errors.New("unsafe agent file")
	}
	return os.ReadFile(path)
}
func request() (Request, error) {
	var r Request
	b, e := read(filepath.Join(stateDir, "request.json"))
	if e == nil {
		e = json.Unmarshal(b, &r)
	}
	return r, e
}
func version(ctx context.Context, path string) (string, error) {
	c, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	cmd := exec.CommandContext(c, path, "node", "agent-version")
	var output boundedOutput
	cmd.Stdout = &output
	e := cmd.Run()
	b := output.Bytes()
	if e != nil {
		return "", errors.New("candidate cannot report its agent version")
	}
	var v struct{ Version, OS, Arch string }
	if json.Unmarshal(b, &v) != nil || v.OS != runtime.GOOS || v.Arch != runtime.GOARCH {
		return "", errors.New("candidate platform/version response invalid")
	}
	return strings.TrimPrefix(v.Version, "v"), nil
}

// Stage accepts only an explicit HTTPS archive and an independently trusted archive hash.
func Stage(ctx context.Context, address, sum, want string, rollback bool) error {
	if e := directory(); e != nil {
		return e
	}
	unlock, e := lock(filepath.Join(stateDir, "update.lock"))
	if e != nil {
		return e
	}
	defer unlock()

	if pending, err := request(); err == nil {
		// A lost assignment report must not turn a successfully staged update into a failure.
		if !rollback && pending.Version == strings.TrimPrefix(want, "v") &&
			pending.ArchiveSHA256 != "" && pending.ArchiveSHA256 == strings.ToLower(sum) {
			return nil
		}
		executable, e := os.Executable()
		if e != nil {
			return e
		}
		current, e := read(executable)
		if e != nil || digest(current) != pending.SHA256 {
			return errors.New("an update is already pending; inspect its status first")
		}
		if e = os.Remove(filepath.Join(stateDir, "request.json")); e != nil {
			return e
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var binary []byte
	if rollback {
		binary, e = read(filepath.Join(stateDir, "previous"))
		if e != nil {
			return e
		}
	} else {
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return errors.New("archive must be an HTTPS URL without credentials or fragment")
		}
		expected, err := hex.DecodeString(sum)
		if err != nil || len(expected) != 32 {
			return errors.New("a trusted SHA-256 pin is required")
		}
		client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r.URL.Scheme != "https" || r.URL.User != nil || len(via) > 5 {
				return errors.New("unsafe archive redirect")
			}
			return nil
		}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return errors.New("archive download failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("archive download status %d", resp.StatusCode)
		}
		archive, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20+1))
		if err != nil || len(archive) > 128<<20 {
			return errors.New("archive exceeds download limit or is incomplete")
		}
		if digest(archive) != strings.ToLower(sum) {
			return errors.New("archive checksum mismatch")
		}
		gz, err := gzip.NewReader(bytes.NewReader(archive))
		if err != nil {
			return err
		}
		defer gz.Close()
		tr := tar.NewReader(io.LimitReader(gz, 256<<20))
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if h.Name != "brimble" {
				continue
			}
			if h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > 128<<20 || binary != nil {
				return errors.New("invalid or duplicate agent binary")
			}
			binary, err = io.ReadAll(io.LimitReader(tr, 128<<20+1))
			if err != nil {
				return err
			}
		}
	}
	if len(binary) == 0 {
		return errors.New("archive has no root-level brimble executable")
	}
	executable, e := os.Executable()
	if e != nil {
		return e
	}
	current, e := read(executable)
	if e != nil {
		return e
	}
	if digest(current) == digest(binary) {
		return errors.New("requested agent is already installed")
	}
	candidate := filepath.Join(stateDir, "candidate")
	if e = atomicFile(candidate, binary, 0700); e != nil {
		return e
	}
	got, e := version(ctx, candidate)
	if e != nil {
		return e
	}
	if !rollback && (want == "" || got != strings.TrimPrefix(want, "v")) {
		return errors.New("candidate version differs from release pin")
	}
	r := Request{Version: got, SHA256: digest(binary), ArchiveSHA256: strings.ToLower(sum)}
	b, _ := json.Marshal(r)
	return atomicFile(filepath.Join(stateDir, "request.json"), b, 0600)
}

// ConfirmedVersion withholds the candidate version until the supervisor commits the trial.
func ConfirmedVersion(running string) string {
	if trial := os.Getenv(Trial); trial != "" {
		var installed Request
		b, err := read(filepath.Join(stateDir, "installed.json"))
		if err != nil || json.Unmarshal(b, &installed) != nil || installed.SHA256 != trial {
			return ""
		}
	}
	return running
}

// Idle is called only after network preparation and successful assignment retrieval. A trial must also have an accepted heartbeat.
func Idle(heartbeat bool) error {
	if trial := os.Getenv(Trial); trial != "" {
		var installed Request
		b, _ := read(filepath.Join(stateDir, "installed.json"))
		_ = json.Unmarshal(b, &installed)
		if installed.SHA256 != trial {
			if heartbeat {
				return atomicFile(filepath.Join(stateDir, "healthy"), []byte(trial), 0600)
			}
			return nil
		}
	}
	r, e := request()
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	if os.Getenv("BRIMBLE_NODE_AGENT_SHA256") == r.SHA256 {
		return nil
	}
	return &ExitError{Code: 75, Message: "verified node-agent update staged"}
}
func command(ctx context.Context, path string, args []string, trial string) *exec.Cmd {
	c := exec.CommandContext(ctx, path, args...)
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, Child+"=") && !strings.HasPrefix(v, Trial+"=") && !strings.HasPrefix(v, "BRIMBLE_NODE_AGENT_SHA256=") {
			c.Env = append(c.Env, v)
		}
	}
	data, _ := read(path)
	c.Env = append(c.Env, Child+"=1", Trial+"="+trial, "BRIMBLE_NODE_AGENT_SHA256="+digest(data))
	c.Cancel = func() error { return c.Process.Signal(os.Interrupt) }
	c.WaitDelay = 5 * time.Second
	return c
}
func exitCode(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return 1
}

// Run keeps the currently installed executable untouched until its candidate reports healthy.
// Reboot before promotion starts the old installed executable; a bad candidate never becomes the boot executable.
func Run(ctx context.Context, args []string) error {
	if e := directory(); e != nil {
		return e
	}
	unlock, e := lock(filepath.Join(stateDir, "supervisor.lock"))
	if e != nil {
		return e
	}
	defer unlock()
	primary, e := os.Executable()
	if e != nil {
		return e
	}
	primary, e = filepath.EvalSymlinks(primary)
	if e != nil {
		return e
	}
	for {
		err := command(ctx, primary, args, "").Run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		if exitCode(err) != 75 {
			return &ExitError{Code: exitCode(err), Message: "node agent stopped"}
		}
		r, e := request()
		if e != nil {
			return e
		}
		candidate := filepath.Join(stateDir, "candidate")
		data, e := read(candidate)
		if e != nil || digest(data) != r.SHA256 {
			return errors.New("staged candidate checksum changed")
		}
		if got, e := version(ctx, candidate); e != nil || got != r.Version {
			return errors.New("staged candidate version changed")
		}
		_ = os.Remove(filepath.Join(stateDir, "healthy"))
		trialCtx, cancel := context.WithCancel(ctx)
		child := command(trialCtx, candidate, args, r.SHA256)
		if e = child.Start(); e != nil {
			cancel()
			return e
		}
		done := make(chan error, 1)
		go func() { done <- child.Wait() }()
		timer := time.NewTimer(3 * time.Minute)
		ticker := time.NewTicker(time.Second)
		confirmed := false
		ended := false
	trialLoop:
		for {
			select {
			case <-ctx.Done():
				break trialLoop
			case <-timer.C:
				break trialLoop
			case <-done:
				ended = true
				break trialLoop
			case <-ticker.C:
				b, e := read(filepath.Join(stateDir, "healthy"))
				if e == nil && string(b) == r.SHA256 {
					old, e := read(primary)
					if e != nil {
						break trialLoop
					}
					if e = atomicFile(filepath.Join(stateDir, "previous"), old, 0700); e != nil {
						break trialLoop
					}
					if e = atomicFile(primary, data, 0755); e != nil {
						_ = atomicFile(primary, old, 0755)
						break trialLoop
					}
					record, _ := json.Marshal(r)
					if e = atomicFile(filepath.Join(stateDir, "installed.json"), record, 0600); e != nil {
						_ = atomicFile(primary, old, 0755)
						break trialLoop
					}
					confirmed = true
					break trialLoop
				}
			}
		}
		timer.Stop()
		ticker.Stop()
		if confirmed {
			removeMatchingRequest(r.SHA256)
			err = <-done
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				return nil
			}
			if exitCode(err) != 75 {
				return &ExitError{Code: exitCode(err), Message: "updated agent stopped"}
			}
			// The next staged request was noticed by the confirmed child. Restart the installed executable to service it.
		} else {
			cancel()
			if !ended {
				<-done
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_ = atomicFile(filepath.Join(stateDir, "failed.json"), []byte(fmt.Sprintf("{\"version\":%q,\"reason\":\"candidate failed health trial; installed executable retained\"}", r.Version)), 0600)
			if e = os.Remove(filepath.Join(stateDir, "request.json")); e != nil {
				return e
			}
		}
	}
}

type boundedOutput struct{ bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 4096 {
		return 0, fmt.Errorf("agent version response too large")
	}
	return b.Buffer.Write(p)
}

// Only delete the request we promoted; a concurrently staged successor must survive.
func removeMatchingRequest(sum string) {
	unlock, err := lock(filepath.Join(stateDir, "update.lock"))
	if err != nil {
		return
	}
	defer unlock()
	r, err := request()
	if err == nil && r.SHA256 == sum {
		_ = os.Remove(filepath.Join(stateDir, "request.json"))
	}
}

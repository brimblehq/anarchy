package egressnet

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const DefaultDir = "/var/lib/brimble/egress-gateway"

// ReadPrivateFile and WritePrivateFile share the root-owned atomic file
// contract with the worker runtime; they never expose gateway key material.
func ReadPrivateFile(path string) ([]byte, error)     { return readPrivate(path) }
func WritePrivateFile(path string, data []byte) error { return writePrivate(path, data) }
func CheckPrivatePath(path string) error              { return checkPath(path) }

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, errors.New("command output exceeds gateway safety bound")
	}
	return b.Buffer.Write(data)
}

type LocalCommands struct{}

func (LocalCommands) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = bytes.NewReader(input)
	stdout, stderr := &limitedBuffer{limit: 16 << 20}, &limitedBuffer{limit: 16 << 10}
	command.Stdout, command.Stderr = stdout, stderr
	if err := command.Run(); err != nil {
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		// wg must never echo a private config line into logs, even on failure.
		detail := strings.TrimSpace(stderr.String())
		if name == "wg" {
			detail = "WireGuard configuration failed (private diagnostic suppressed)"
		}
		return stdout.Bytes(), &CommandError{Program: name, Code: code, Detail: detail}
	}
	return stdout.Bytes(), nil
}

type FileStore struct{ Dir string }

func (s FileStore) dir() string {
	if s.Dir != "" {
		return s.Dir
	}
	return DefaultDir
}

func (s FileStore) Load() (*State, error) {
	data, err := readPrivate(filepath.Join(s.dir(), "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state State
	if err := decode(data, &state); err != nil {
		return nil, err
	}
	quotaBound := MaxQuotas
	if state.Pending && state.Desired != nil && state.Desired.Version == 2 {
		quotaBound = 2 * MaxQuotas
	}
	if len(state.Topology) != 64 || len(state.Digest) != 64 || state.Epoch == 0 || state.Revision == 0 || len(state.Quotas) > quotaBound ||
		len(state.Sources) > MaxSources ||
		len(state.Attempted) > MaxSources {
		return nil, errors.New("invalid gateway durable high-water mark")
	}
	// Never permit a corrupt local file to turn into conntrack command input.
	for _, sources := range [][]Source{state.Sources, state.Attempted} {
		for _, source := range sources {
			if _, valid := ipv4(source.Alias); !valid {
				return nil, errors.New("invalid durable source alias")
			}
		}
	}
	return &state, nil
}

func (s FileStore) Save(state *State) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(s.dir(), "state.json"), data)
}

func (s FileStore) Key() (string, string, error) {
	path := filepath.Join(s.dir(), "private.key")
	data, err := readPrivate(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, stateErr := os.Lstat(filepath.Join(s.dir(), "state.json")); stateErr == nil {
			return "", "", errors.New("gateway key is missing beside existing policy state; explicit identity recovery required")
		} else if !errors.Is(stateErr, os.ErrNotExist) {
			return "", "", stateErr
		}
		key, keyErr := ecdh.X25519().GenerateKey(rand.Reader)
		if keyErr != nil {
			return "", "", keyErr
		}
		data = []byte(base64.StdEncoding.EncodeToString(key.Bytes()))
		if err := writePrivate(path, data); err != nil {
			return "", "", err
		}
	} else if err != nil {
		return "", "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(raw) != 32 || allZero(raw) {
		return "", "", errors.New("invalid private outgoing gateway key")
	}
	key, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(key.Bytes()), base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()), nil
}

func ReadProfile(path string) (Profile, error) {
	var p Profile
	data, err := readPrivate(path)
	if err != nil {
		return p, err
	}
	err = decode(data, &p)
	return p, err
}

func decode(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("gateway JSON contains trailing data")
	}
	return nil
}

// Run consumes short, controller-issued leases; rereading the same file cannot
// renew its absolute deadline. A supervisor failure closes permission on exit.
func (m *Manager) Run(ctx context.Context, path string, onApplied func(Profile)) (resultErr error) {
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		resultErr = errors.Join(resultErr, m.Close(closeCtx))
	}()
	for {
		p, err := ReadProfile(path)
		if err != nil {
			return err
		}
		if err := m.Apply(ctx, p); err != nil {
			return err
		}
		if onApplied != nil {
			onApplied(p)
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

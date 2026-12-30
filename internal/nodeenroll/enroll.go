// Package nodeenroll lets a bring-your-own machine join its cluster with the join token from the install command.
// The machine trades the join token for its own machine token once, keeps it in the token file, and from
// then on authenticates like any other node.
package nodeenroll

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// EnvJoinToken carries the join token, so it never appears in the process list or shell history as a flag value.
const EnvJoinToken = "BRIMBLE_JOIN_TOKEN"

type Enroller interface {
	Enroll(ctx context.Context, request *nodepb.EnrollRequest, opts ...grpc.CallOption) (*nodepb.EnrollResponse, error)
}

// JoinToken reads the join token from the environment, or from a private file when file is set; "" when neither.
func JoinToken(file string, getenv func(string) string) (string, error) {
	if file != "" {
		token, err := nodecomponents.ReadToken(file)
		if err != nil {
			return "", fmt.Errorf("join token: %w", err)
		}
		return token, nil
	}
	token := strings.TrimSpace(getenv(EnvJoinToken))
	if token != "" && !validToken(token) {
		return "", fmt.Errorf("%s does not hold a valid join token", EnvJoinToken)
	}
	return token, nil
}

func validToken(token string) bool {
	return len(token) >= 32 && len(token) <= 4096 && !strings.ContainsAny(token, "\r\n\t ")
}

// Enroll asks the cluster service for this machine's identity, retrying while the service is unreachable. A retry is
// safe: the same WireGuard key finds the same machine and gets a fresh token.
func Enroll(ctx context.Context, client Enroller, request *nodepb.EnrollRequest, logf func(string, ...any)) (*nodepb.EnrollResponse, error) {
	delay := time.Second
	for {
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		response, err := client.Enroll(callCtx, request)
		cancel()
		if err == nil {
			if !validToken(response.GetMachineToken()) || (response.GetRole() != "server" && response.GetRole() != "worker") {
				return nil, errors.New("the cluster service sent an invalid enrollment")
			}
			return response, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded:
			logf("enrollment: %s; retrying in %s", status.Convert(err).Message(), delay)
		case codes.Unauthenticated:
			return nil, errors.New("the join token was refused: copy the install command again from the dashboard")
		case codes.PermissionDenied:
			return nil, fmt.Errorf("enrollment was refused: %w", err) // The caller checks whether this machine was removed.
		case codes.ResourceExhausted:
			return nil, fmt.Errorf("the cluster has every machine it needs for this join token: %s", status.Convert(err).Message())
		default:
			return nil, fmt.Errorf("enrollment failed: %s", status.Convert(err).Message())
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		delay = min(30*time.Second, delay*2)
	}
}

// SaveToken writes the machine token to path, private to root, replacing nothing: it is written to a temporary file
// in the same directory and linked into place, so a crash never leaves a half-written token.
func SaveToken(path, token string) error {
	return writeToken(path, token, func(temp string) error {
		// A hard link never replaces an existing file, unlike a rename.
		if err := os.Link(temp, path); err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s already exists: this machine is already enrolled", path)
			}
			return err
		}
		return nil
	})
}

// ReplaceToken puts the token Heracle gave in exchange for the first-boot one over path. The rename swaps the whole
// file at once, so every reader sees either the old token or the new one, never part of either.
func ReplaceToken(path, token string) error {
	return writeToken(path, token, func(temp string) error { return os.Rename(temp, path) })
}

// rolePath is where the role given at enrollment is kept: next to the machine token.
func rolePath(tokenPath string) string { return tokenPath + ".role" }

// SaveRole keeps the role the cluster service gave this machine, so a later run without --role still knows it.
func SaveRole(tokenPath, role string) error {
	if !validRole(role) {
		return fmt.Errorf("refusing to save an invalid machine role %q", role)
	}
	path := rolePath(tokenPath)
	if err := writePrivate(path, role, func(temp string) error { return os.Rename(temp, path) }); err != nil {
		return fmt.Errorf("save the machine role: %w", err)
	}
	return nil
}

// SavedRole reads the role SaveRole kept; "" for a machine enrolled before the role was kept.
func SavedRole(tokenPath string) (string, error) {
	data, err := os.ReadFile(rolePath(tokenPath))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the machine role: %w", err)
	}
	role := strings.TrimSpace(string(data))
	if !validRole(role) {
		return "", fmt.Errorf("%s does not hold a valid machine role", rolePath(tokenPath))
	}
	return role, nil
}

func validRole(role string) bool { return role == "server" || role == "worker" }

func writeToken(path, token string, place func(temp string) error) error {
	if !validToken(token) {
		return errors.New("refusing to save an invalid machine token")
	}
	if err := writePrivate(path, token, place); err != nil {
		return fmt.Errorf("save the machine token: %w", err)
	}
	return nil
}

// writePrivate writes value to a private temporary file in path's folder and has place move it to path. The folder is
// synced afterwards, so a power cut can't undo it: by then the join token may be deleted, or the old machine token
// no longer accepted, and the machine would be locked out.
func writePrivate(path, value string, place func(temp string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, ".machine-token-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			return err
		}
	}
	if _, err := file.WriteString(value + "\n"); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := place(file.Name()); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	folder, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	return folder.Sync()
}

package nodeinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

var validHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// mirrorLimit keeps a stuck mirror from using up the time the whole install has.
const mirrorLimit = 8 * time.Minute

type mirrorTimeoutKey struct{}

// WithAssignmentDownloads shares a mirror timeout across all downloaders working on one assignment.
func WithAssignmentDownloads(ctx context.Context) context.Context {
	return context.WithValue(ctx, mirrorTimeoutKey{}, new(atomic.Bool))
}

type Fetcher struct {
	Client     *http.Client
	RetryDelay time.Duration
	Mirror     string
	Logf       func(format string, args ...any)
}

func (f Fetcher) WithMirror(mirror string) Fetcher {
	f.Mirror = mirror
	return f
}

// MirrorFileURL is where a mirror keeps a pinned file: files are named by their checksum.
func MirrorFileURL(mirror, sha256 string) string { return mirror + "/files/" + sha256 }

type temporaryDownload struct {
	detail  string
	timeout bool
}

func (e temporaryDownload) Error() string { return e.detail }

func (e temporaryDownload) Timeout() bool { return e.timeout }

func validArtifact(artifact *nodepb.Artifact) bool {
	if artifact == nil || !validHash.MatchString(artifact.GetSha256()) {
		return false
	}
	u, err := url.Parse(artifact.GetUrl())
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}

// Fetch only replaces its destination after a bounded HTTPS download passes its release checksum.
func (f Fetcher) Fetch(ctx context.Context, artifact *nodepb.Artifact, dest string, limit int64) error {
	timedOut, _ := ctx.Value(mirrorTimeoutKey{}).(*atomic.Bool)
	if f.Mirror != "" && (timedOut == nil || !timedOut.Load()) && validArtifact(artifact) {
		mirrored := &nodepb.Artifact{Url: MirrorFileURL(f.Mirror, artifact.GetSha256()), Sha256: artifact.GetSha256()}
		mirrorCtx, cancel := context.WithTimeout(ctx, mirrorLimit)
		started := time.Now()
		size, err := f.fetch(mirrorCtx, mirrored, dest, limit)
		if timedOut != nil && err != nil && (errors.Is(mirrorCtx.Err(), context.DeadlineExceeded) || os.IsTimeout(err)) {
			timedOut.Store(true)
		}
		cancel()
		if err == nil {
			f.logDownload(artifact, "the regional copy", size, time.Since(started))
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		f.logf("%s did not come from the regional copy after %s, trying its original address: %v", fileName(artifact), rounded(time.Since(started)), err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		started := time.Now()
		size, err := f.fetch(ctx, artifact, dest, limit)
		if err == nil {
			f.logDownload(artifact, "its original address", size, time.Since(started))
		}
		var temporary temporaryDownload
		if err == nil || !errors.As(err, &temporary) || attempt == 2 {
			return err
		}
		delay := f.RetryDelay
		if delay <= 0 {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay * time.Duration(attempt+1)):
		}
	}
	return fmt.Errorf("artifact retry limit reached")
}

func (f Fetcher) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

// logDownload says nothing about a file that was already on the machine.
func (f Fetcher) logDownload(artifact *nodepb.Artifact, source string, size int64, took time.Duration) {
	if size > 0 {
		f.logf("downloaded %s from %s: %.1f MiB in %s", fileName(artifact), source, float64(size)/(1<<20), rounded(took))
	}
}

// fileName leaves out the rest of the address, which may contain a signed download query.
func fileName(artifact *nodepb.Artifact) string {
	address, err := url.Parse(artifact.GetUrl())
	if err != nil {
		return artifact.GetSha256()
	}
	return path.Base(address.Path)
}

func rounded(took time.Duration) time.Duration { return took.Round(10 * time.Millisecond) }

// fetch returns how many bytes it downloaded, which is 0 when the right file was already there.
func (f Fetcher) fetch(ctx context.Context, artifact *nodepb.Artifact, dest string, limit int64) (int64, error) {
	if !validArtifact(artifact) || limit <= 0 {
		return 0, fmt.Errorf("artifact needs an HTTPS URL and lowercase SHA-256 pin")
	}
	if file, err := os.Open(dest); err == nil {
		hash := sha256.New()
		info, statErr := file.Stat()
		_, copyErr := io.Copy(hash, io.LimitReader(file, limit+1))
		_ = file.Close()
		if statErr == nil && info.Mode().IsRegular() && info.Size() <= limit && copyErr == nil && hex.EncodeToString(hash.Sum(nil)) == artifact.GetSha256() {
			return 0, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return 0, err
	}
	file, err := os.CreateTemp(filepath.Dir(dest), ".download-*")
	if err != nil {
		return 0, err
	}
	temp := file.Name()
	defer func() { _ = os.Remove(temp) }()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.GetUrl(), nil)
	if err != nil {
		_ = file.Close()
		return 0, err
	}
	client := f.Client
	if client == nil {
		client = http.DefaultClient
	}
	// Copy the client so caller-owned transport/TLS settings remain usable in tests without permitting redirects to HTTP.
	secureClient := *client
	previousRedirect := client.CheckRedirect
	secureClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.User != nil {
			return fmt.Errorf("artifact redirect must remain HTTPS")
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("too many artifact redirects")
		}
		return nil
	}
	response, err := secureClient.Do(request)
	if err != nil {
		_ = file.Close()
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// url.Error includes the full URL, which may contain a signed download query.
		return 0, temporaryDownload{detail: "artifact HTTPS request failed", timeout: os.IsTimeout(err)}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		_ = file.Close()
		if response.StatusCode == 429 || response.StatusCode >= 500 {
			return 0, temporaryDownload{detail: fmt.Sprintf("artifact host returned HTTP %d", response.StatusCode)}
		}
		return 0, fmt.Errorf("artifact host returned HTTP %d", response.StatusCode)
	}
	hash := sha256.New()
	count, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, limit+1))
	if copyErr != nil {
		_ = file.Close()
		return 0, temporaryDownload{detail: "artifact response was interrupted", timeout: os.IsTimeout(copyErr)}
	}
	if count > limit || hex.EncodeToString(hash.Sum(nil)) != artifact.GetSha256() {
		_ = file.Close()
		return 0, fmt.Errorf("artifact exceeded its size limit or failed SHA-256 verification")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return 0, err
	}
	if err := file.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(temp, dest); err != nil {
		return 0, err
	}
	return count, nil
}

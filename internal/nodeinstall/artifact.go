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
	"path/filepath"
	"regexp"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

var validHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

type Fetcher struct {
	Client     *http.Client
	RetryDelay time.Duration
}

type temporaryDownload struct{ detail string }

func (e temporaryDownload) Error() string { return e.detail }

func validArtifact(artifact *nodepb.Artifact) bool {
	if artifact == nil || !validHash.MatchString(artifact.GetSha256()) {
		return false
	}
	u, err := url.Parse(artifact.GetUrl())
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}

// Fetch only replaces its destination after a bounded HTTPS download passes its release checksum.
func (f Fetcher) Fetch(ctx context.Context, artifact *nodepb.Artifact, dest string, limit int64) error {
	for attempt := 0; attempt < 3; attempt++ {
		err := f.fetch(ctx, artifact, dest, limit)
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

func (f Fetcher) fetch(ctx context.Context, artifact *nodepb.Artifact, dest string, limit int64) error {
	if !validArtifact(artifact) || limit <= 0 {
		return fmt.Errorf("artifact needs an HTTPS URL and lowercase SHA-256 pin")
	}
	if file, err := os.Open(dest); err == nil {
		hash := sha256.New()
		info, statErr := file.Stat()
		_, copyErr := io.Copy(hash, io.LimitReader(file, limit+1))
		_ = file.Close()
		if statErr == nil && info.Mode().IsRegular() && info.Size() <= limit && copyErr == nil && hex.EncodeToString(hash.Sum(nil)) == artifact.GetSha256() {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(dest), ".download-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer func() { _ = os.Remove(temp) }()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.GetUrl(), nil)
	if err != nil {
		_ = file.Close()
		return err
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
			return ctx.Err()
		}
		// url.Error includes the full URL, which may contain a signed download query.
		return temporaryDownload{"artifact HTTPS request failed"}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		_ = file.Close()
		if response.StatusCode == 429 || response.StatusCode >= 500 {
			return temporaryDownload{fmt.Sprintf("artifact host returned HTTP %d", response.StatusCode)}
		}
		return fmt.Errorf("artifact host returned HTTP %d", response.StatusCode)
	}
	hash := sha256.New()
	count, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, limit+1))
	if copyErr != nil {
		_ = file.Close()
		return temporaryDownload{"artifact response was interrupted"}
	}
	if count > limit || hex.EncodeToString(hash.Sum(nil)) != artifact.GetSha256() {
		_ = file.Close()
		return fmt.Errorf("artifact exceeded its size limit or failed SHA-256 verification")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temp, dest)
}

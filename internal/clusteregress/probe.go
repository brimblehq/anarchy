package clusteregress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
)

// ProbeSource executes inside a pinned pod network namespace. HTTP capabilities
// remain on stdin, never process argv. An observer mismatch is reported only
// after the independently observed socket source has been recorded by Heracle.
func ProbeSource(ctx context.Context, data []byte) error {
	var job struct {
		URL         string `json:"url"`
		Token       string `json:"token"`
		ObserverURL string `json:"observerUrl"`
		ExpectedIP  string `json:"expectedIp"`
	}
	if len(data) > 4096 || json.Unmarshal(data, &job) != nil || len(job.Token) == 0 || len(job.Token) > 2048 {
		return errors.New("invalid source probe")
	}
	u, err := url.Parse(job.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/egress/observe" {
		return errors.New("invalid signed observer endpoint")
	}
	raw, err := url.Parse(job.ObserverURL)
	if err != nil || raw.Scheme != "https" || raw.Host != u.Host || raw.Path != "/egress/source" || raw.User != nil || raw.RawQuery != "" ||
		raw.Fragment != "" {
		return errors.New("invalid raw observer endpoint")
	}
	if ip, err := netip.ParseAddr(job.ExpectedIP); err != nil || !ip.Is4() {
		return errors.New("invalid expected public IPv4")
	}
	post, _ := json.Marshal(map[string]string{"token": job.Token})
	_, signedErr := observe(ctx, job.URL, "", post)
	actual, rawErr := observe(ctx, job.ObserverURL, "", nil)
	if rawErr != nil {
		return errors.Join(signedErr, rawErr)
	}
	if actual != job.ExpectedIP {
		return fmt.Errorf("EGRESS_SOURCE_MISMATCH expected=%s observed=%s", job.ExpectedIP, actual)
	}
	return signedErr
}

package nodeinstall

import (
	"bufio"
	"bytes"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	// deprecatedAPIMetric is set by the API server for every deprecated API version a client called since it
	// started, with the release that removes it.
	deprecatedAPIMetric = "apiserver_requested_deprecated_apis"
	// The API server's metrics are several megabytes, so they're read at most this often.
	deprecatedAPIRefresh = 10 * time.Minute
	maxDeprecatedAPIs    = 100
	maxMetricsBytes      = 64 << 20
)

var deprecatedAPICache struct {
	sync.Mutex
	at   time.Time
	uses []*nodepb.DeprecatedAPIUse
}

// deprecatedAPIs reads which deprecated Kubernetes APIs this control plane's API server has been asked for. The
// cluster service keeps the findings and blocks or warns about an upgrade that would remove one still in use. Best
// effort: a failed read keeps the last answer.
func deprecatedAPIs(fetch func() ([]byte, error), now time.Time) []*nodepb.DeprecatedAPIUse {
	deprecatedAPICache.Lock()
	defer deprecatedAPICache.Unlock()
	if !deprecatedAPICache.at.IsZero() && now.Sub(deprecatedAPICache.at) < deprecatedAPIRefresh {
		return deprecatedAPICache.uses
	}
	data, err := fetch()
	if err != nil || len(data) > maxMetricsBytes {
		return deprecatedAPICache.uses
	}
	deprecatedAPICache.at, deprecatedAPICache.uses = now, parseDeprecatedAPIs(data)
	return deprecatedAPICache.uses
}

// parseDeprecatedAPIs reads the metric's samples from Prometheus text: one entry per API, value 1 meaning it was
// requested.
func parseDeprecatedAPIs(data []byte) []*nodepb.DeprecatedAPIUse {
	seen := map[string]bool{}
	var uses []*nodepb.DeprecatedAPIUse
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		rest, ok := strings.CutPrefix(line, deprecatedAPIMetric+"{")
		if !ok {
			continue
		}
		labelText, value, ok := strings.Cut(rest, "} ")
		if !ok || strings.TrimSpace(strings.Fields(value + " ")[0]) != "1" {
			continue
		}
		labels := parseLabels(labelText)
		use := &nodepb.DeprecatedAPIUse{
			Group:          labels["group"],
			Version:        labels["version"],
			Resource:       labels["resource"],
			Subresource:    labels["subresource"],
			RemovedRelease: labels["removed_release"],
		}
		key := use.Group + "/" + use.Version + "/" + use.Resource + "/" + use.Subresource
		if use.Version == "" || use.Resource == "" || seen[key] {
			continue
		}
		seen[key] = true
		uses = append(uses, use)
		if len(uses) == maxDeprecatedAPIs {
			break
		}
	}
	slices.SortFunc(uses, func(a, b *nodepb.DeprecatedAPIUse) int {
		return strings.Compare(a.Group+"/"+a.Version+"/"+a.Resource+"/"+a.Subresource, b.Group+"/"+b.Version+"/"+b.Resource+"/"+b.Subresource)
	})
	return uses
}

// parseLabels reads name="value" pairs; values from the API server hold no quotes or commas.
func parseLabels(text string) map[string]string {
	labels := map[string]string{}
	for _, pair := range strings.Split(text, ",") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"`)
		if len(value) <= 253 {
			labels[strings.TrimSpace(name)] = value
		}
	}
	return labels
}

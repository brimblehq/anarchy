package clusteregress

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"time"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
)

const appStateName = "brimble-egress-state"

// Admission reads the shared Kubernetes state as part of each selected request.
// A stale CP cannot resurrect old routes merely by retaining an older cache.
func (a *appRuntime) authoritativeSnapshot() (ciliumegress.Snapshot, error) {
	a.mu.RLock()
	client := a.client
	a.mu.RUnlock()
	if client == nil {
		return ciliumegress.Snapshot{}, errors.New("local assignment state client is initializing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	data, err := client.Run(ctx, nil, "-n", ciliumegress.Namespace, "get", "secret", appStateName, "-o", "json")
	if err != nil {
		return ciliumegress.Snapshot{}, err
	}
	var secret struct {
		Data map[string][]byte `json:"data"`
	}
	var state appState
	if len(data) > 2<<20 || json.Unmarshal(data, &secret) != nil || json.Unmarshal(secret.Data["state.json"], &state) != nil ||
		state.Snapshot.Validate() != nil {
		return ciliumegress.Snapshot{}, errors.New("invalid authoritative cluster assignment state")
	}
	cached, err := a.cache.Get()
	if err != nil || cached.ClusterID != state.Snapshot.ClusterID || cached.Revision > state.Snapshot.Revision {
		return ciliumegress.Snapshot{}, errors.New("authoritative assignment state regressed or changed cluster")
	}
	return state.Snapshot, nil
}

// TLS private material belongs in a Secret rather than a ConfigMap. This is
// cluster-local assignment state, with no provider credentials or worker keys.
type appState struct {
	Snapshot ciliumegress.Snapshot `json:"snapshot"`
	Cert     string                `json:"cert"`
	Key      string                `json:"key"`
	CA       string                `json:"ca"`
	Publish  bool                  `json:"publish"`
}

func selectAppState(old, next appState) (appState, error) {
	if err := next.Snapshot.Validate(); err != nil {
		return appState{}, err
	}
	if _, err := tls.X509KeyPair([]byte(next.Cert), []byte(next.Key)); err != nil {
		return appState{}, err
	}
	if old.Snapshot.ClusterID == "" {
		return next, nil
	}
	if old.Snapshot.Validate() != nil || old.Snapshot.ClusterID != next.Snapshot.ClusterID {
		return appState{}, errors.New("foreign or corrupt in-cluster egress state")
	}
	if _, err := tls.X509KeyPair([]byte(old.Cert), []byte(old.Key)); err != nil {
		return appState{}, err
	}
	if old.Snapshot.Revision > next.Snapshot.Revision {
		return old, nil
	}
	if old.Snapshot.Revision == next.Snapshot.Revision {
		left, right := old, next
		left.Publish, right.Publish = false, false
		a, _ := json.Marshal(left)
		b, _ := json.Marshal(right)
		if string(a) != string(b) {
			return appState{}, errors.New("in-cluster egress state changed without a new revision")
		}
		next.Publish = old.Publish || next.Publish
	}
	return next, nil
}

func (a *appRuntime) syncState(ctx context.Context, c Config) (Config, error) {
	next := appState{Snapshot: *c.Apps, Cert: c.WebhookCert, Key: c.WebhookKey, CA: c.WebhookCA, Publish: c.PublishAdmission}
	for attempt := 0; attempt < 3; attempt++ {
		data, err := a.client.Run(ctx, nil, "-n", ciliumegress.Namespace, "get", "secret", appStateName, "-o", "json")
		if err != nil {
			return c, err
		}
		var object struct {
			APIVersion string            `json:"apiVersion"`
			Kind       string            `json:"kind"`
			Metadata   map[string]any    `json:"metadata"`
			Type       string            `json:"type"`
			Data       map[string][]byte `json:"data"`
		}
		if len(data) > 2<<20 || json.Unmarshal(data, &object) != nil || object.Metadata["resourceVersion"] == nil {
			return c, errors.New("invalid in-cluster egress state object")
		}
		var old appState
		if payload := object.Data["state.json"]; len(payload) > 0 {
			if json.Unmarshal(payload, &old) != nil {
				return c, errors.New("invalid persisted egress assignment state")
			}
		}
		selected, err := selectAppState(old, next)
		if err != nil {
			return c, err
		}
		payload, _ := json.Marshal(selected)
		// Kubernetes Secret data has a 1 MiB bound. Refuse before publishing a
		// partial regional state; this bound concerns one cluster only.
		if len(payload) > 900<<10 {
			return c, errors.New("cluster egress state exceeds Kubernetes Secret capacity")
		}
		if string(payload) != string(object.Data["state.json"]) {
			object.Data = map[string][]byte{"state.json": payload}
			encoded, _ := json.Marshal(object)
			if _, err = a.client.Run(ctx, encoded, "replace", "-f", "-"); err != nil {
				if ctx.Err() != nil {
					return c, ctx.Err()
				}
				continue
			}
		}
		c.Apps = &selected.Snapshot
		c.WebhookCert, c.WebhookKey, c.WebhookCA, c.PublishAdmission = selected.Cert, selected.Key, selected.CA, selected.Publish
		return c, nil
	}
	return c, errors.New("concurrent in-cluster egress state update; retrying next reconcile")
}

package recoveryedge

import (
	"encoding/json"
	"testing"
	"time"
)

func TestOnlyActiveCurrentEnvoyResourcesCanProveRecovery(t *testing.T) {
	now := time.Now()
	c := Challenge{ID: "id", Cluster: "cluster", Operation: "operation", Generation: 2, Plan: "plan", Edge: "edge", Nonce: "nonce", Expires: now.Add(time.Minute), LDS: "current-lds", CDS: "current-cds", Listeners: []Listener{{Name: "web", Address: "8.8.4.4", Port: 443}}, Clusters: []string{"upstream"}}
	for _, kind := range []string{"valid", "warming", "draining", "rejected", "old-version", "missing-listener", "old-upstream", "missing-upstream", "duplicate-manager", "wrong-port"} {
		t.Run(kind, func(t *testing.T) {
			active := map[string]any{"version_info": "current-lds", "listener": map[string]any{"name": "web", "address": map[string]any{"socket_address": map[string]any{"address": "8.8.4.4", "port_value": 443}}}}
			l := map[string]any{"name": "web", "active_state": active}
			upstream := map[string]any{"version_info": "current-cds", "cluster": map[string]any{"name": "upstream"}}
			listeners := map[string]any{"@type": "type.googleapis.com/envoy.admin.v3.ListenersConfigDump", "version_info": "current-lds", "dynamic_listeners": []any{l}}
			clusters := map[string]any{"@type": "type.googleapis.com/envoy.admin.v3.ClustersConfigDump", "version_info": "current-cds", "dynamic_active_clusters": []any{upstream}}
			configs := []any{listeners, clusters}
			switch kind {
			case "warming":
				l["warming_state"] = active
			case "draining":
				l["draining_state"] = active
			case "rejected":
				l["error_state"] = map[string]any{"details": "refused"}
			case "old-version":
				active["version_info"] = "old"
			case "missing-listener":
				delete(l, "active_state")
			case "old-upstream":
				upstream["version_info"] = "old"
			case "missing-upstream":
				clusters["dynamic_active_clusters"] = []any{}
			case "duplicate-manager":
				configs = append(configs, listeners)
			case "wrong-port":
				active["listener"].(map[string]any)["address"].(map[string]any)["socket_address"].(map[string]any)["port_value"] = 80
			}
			data, _ := json.Marshal(map[string]any{"configs": configs})
			_, err := ParseObservation(c, []string{"8.8.4.4"}, data, now)
			if (err == nil) != (kind == "valid") {
				t.Fatal("invalid active state accepted", err)
			}
		})
	}
}

func TestEdgeProofCannotCrossOperationOrFreshnessBoundary(t *testing.T) {
	now := time.Now()
	c := Challenge{ID: "id", Cluster: "cluster", Operation: "operation", Generation: 2, Plan: "plan", Edge: "edge", Nonce: "nonce", Expires: now.Add(time.Minute), LDS: "lds", CDS: "cds", Listeners: []Listener{{Name: "web", Address: "8.8.4.4", Port: 443}}, Clusters: []string{"upstream"}}
	for _, kind := range []string{"valid", "nonce", "operation", "plan", "generation", "edge", "stale", "future", "expired", "missing-cluster"} {
		t.Run(kind, func(t *testing.T) {
			o := Observation{Challenge: c, ObservedAt: now, LDS: c.LDS, CDS: c.CDS, Listeners: c.Listeners, Clusters: c.Clusters}
			switch kind {
			case "nonce":
				o.Challenge.Nonce = "other"
			case "operation":
				o.Challenge.Operation = "other"
			case "plan":
				o.Challenge.Plan = "other"
			case "generation":
				o.Challenge.Generation++
			case "edge":
				o.Challenge.Edge = "other"
			case "stale":
				o.ObservedAt = now.Add(-time.Minute)
			case "future":
				o.ObservedAt = now.Add(time.Minute)
			case "expired":
				c.Expires = now
			case "missing-cluster":
				o.Clusters = nil
			}
			err := Validate(c, o, now)
			if (err == nil) != (kind == "valid") {
				t.Fatal(err)
			}
		})
	}
}

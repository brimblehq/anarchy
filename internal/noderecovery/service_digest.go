package noderecovery

import (
	"encoding/json"
	"sort"
)

// The same canonical public fields are hashed by Heracle. List order is not identity.
func recoveryServiceDigest(policy string, ports []struct {
	Name, Protocol string
	Port, NodePort int32
}) string {
	rows := make([][4]any, 0, len(ports))
	for _, p := range ports {
		rows = append(rows, [4]any{p.Name, p.Protocol, p.Port, p.NodePort})
	}
	sort.Slice(rows, func(i, j int) bool {
		a, _ := json.Marshal(rows[i])
		b, _ := json.Marshal(rows[j])
		return string(a) < string(b)
	})
	encoded, _ := json.Marshal(struct {
		Policy string
		Ports  [][4]any
	}{policy, rows})
	return Hash(encoded)
}

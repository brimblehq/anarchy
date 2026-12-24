package nodeaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// controlPlanes answers the protection checks for each address: "enforced", "no gate", "no rules" or "down".
type controlPlanes struct {
	fakeKubectl
	states map[string]string
	role   string
	probed []string
}

func (k *controlPlanes) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	command := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(command, "get nodes"):
		items := []manifest{}
		for address := range k.states {
			items = append(items, manifest{"metadata": manifest{"name": address}, "status": manifest{"addresses": []manifest{
				{"type": "Hostname", "address": "x"}, {"type": "InternalIP", "address": address},
			}}})
		}
		return json.Marshal(manifest{"items": items})
	case strings.HasPrefix(command, "get clusterrole "):
		return []byte(k.role), nil
	case strings.HasPrefix(command, "create -f -"):
		for address, state := range k.states {
			if !slices.Contains(args, "--server=https://"+address+":6443") {
				continue
			}
			k.probed = append(k.probed, address)
			if state == "down" {
				return nil, fmt.Errorf("connection refused")
			}
			if strings.Contains(string(input), "SubjectAccessReview") {
				return json.Marshal(manifest{"status": manifest{"allowed": false, "denied": state != "no gate"}})
			}
			if !strings.Contains(command, "--dry-run=server") || !strings.Contains(command, "--as="+probeUser) {
				return nil, fmt.Errorf("the check must be a dry run as a customer")
			}
			if state == "no rules" {
				return []byte("created (server dry run)"), nil
			}
			return nil, fmt.Errorf("ValidatingAdmissionPolicy 'brimble-api-groups.static.k8s.io' denied request")
		}
		return nil, fmt.Errorf("asked an unknown server: %s", command)
	}
	return k.fakeKubectl.Run(ctx, input, args...)
}

func TestWideRoleNeedsEveryControlPlaneProtected(t *testing.T) {
	const wide, narrow = `{"rules":[{"apiGroups":["*"]}]}`, `{"rules":[{"apiGroups":[""]}]}`
	for name, c := range map[string]struct {
		off    bool
		states []string
		role   string
		want   bool
	}{
		"all protected":               {states: []string{"enforced", "enforced", "enforced"}, want: true},
		"switched off":                {off: true, states: []string{"enforced"}, role: wide},
		"one has no gate":             {states: []string{"enforced", "no gate", "enforced"}, role: wide},
		"one has no file rules":       {states: []string{"enforced", "no rules"}, role: wide},
		"one down, never wide":        {states: []string{"enforced", "down"}, role: narrow},
		"one down, new cluster":       {states: []string{"enforced", "down"}},
		"one down, already wide":      {states: []string{"enforced", "down"}, role: wide, want: true},
		"one down and one unguarded":  {states: []string{"down", "no gate"}, role: wide},
		"no control planes were seen": {role: narrow},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1700000000, 0)
			k := &controlPlanes{states: map[string]string{}, role: c.role}
			for i, state := range c.states {
				k.states[fmt.Sprintf("10.0.0.%d", i+1)] = state
			}
			k.tokenExpiry = now.Add(10 * time.Minute)
			account := "member-" + strings.Repeat("a", 32)
			agent := &fakeAgent{task: &nodepb.ClusterAccessTask{
				Enabled: true, CustomerOperators: !c.off, TaskId: strings.Repeat("a", 64), Claim: strings.Repeat("b", 64),
				ServiceAccount: account, ExpiresAtUnix: now.Add(15 * time.Minute).Unix(), PolicyClaim: strings.Repeat("c", 64),
				Leases: []*nodepb.ClusterAccessLease{{ServiceAccount: account, ExpiresAtUnix: now.Add(15 * time.Minute).Unix(), AccessLevel: "admin"}},
			}}
			if err := (Worker{Agent: agent, Kubectl: k, Now: func() time.Time { return now }}).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			// Missing protection narrows the role; it must never lock the customer out.
			if len(agent.reports) != 1 || agent.reports[0].GetToken() == "" || agent.reports[0].GetCustomerOperators() != c.want {
				t.Fatalf("report %v, want operators=%v", agent.reports, c.want)
			}
			found := false
			for _, item := range k.applied {
				if item["kind"] == "ClusterRole" {
					found = true
					rules, _ := json.Marshal(item["rules"])
					if strings.Contains(string(rules), `"*"`) != c.want {
						t.Errorf("role %s, want wide=%v", rules, c.want)
					}
				}
			}
			if !found {
				t.Fatal("no customer role was applied")
			}
			if c.off && len(k.probed) != 0 {
				t.Error("a switched-off cluster needs no checks")
			}
		})
	}
}

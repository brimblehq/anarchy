package ciliumegress

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type restartClient struct {
	inventory string
	deleted   int
	body      []byte
}

func (k *restartClient) Run(_ context.Context, body []byte, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	if strings.Contains(call, "get pods ") {
		return []byte(k.inventory), nil
	}
	if strings.HasPrefix(call, "delete --raw ") {
		k.deleted++
		k.body = append([]byte(nil), body...)
		return nil, nil
	}
	return nil, nil
}
func TestAppActivationRestartsOnlyUnboundControllerOwnedPodsByUID(t *testing.T) {
	k := &restartClient{
		inventory: `{"items":[{"metadata":{"name":"payments-1","uid":"old-uid","labels":{"app":"payments"},"ownerReferences":[{"controller":true}]},"status":{"phase":"Running"}},{"metadata":{"name":"payments-2","uid":"new-uid","labels":{"egress.brimble.io/assignment":"payments"}},"status":{"phase":"Pending"}}]}`,
	}
	s := Snapshot{Assignments: []Assignment{{ID: "payments", Namespace: "apps", MatchLabels: map[string]string{"app": "payments"}}}}
	if err := RestartUnboundPods(context.Background(), k, s); err != nil {
		t.Fatal(err)
	}
	var options struct {
		Preconditions struct{ UID string } `json:"preconditions"`
	}
	if json.Unmarshal(k.body, &options) != nil || options.Preconditions.UID != "old-uid" || k.deleted != 1 {
		t.Fatal("restart was not fenced to the old pod", string(k.body))
	}
}
func TestStandalonePodsAreNotSilentlyDestroyedOnActivation(t *testing.T) {
	k := &restartClient{inventory: `{"items":[{"metadata":{"name":"payments","uid":"only-pod"},"status":{"phase":"Running"}}]}`}
	s := Snapshot{Assignments: []Assignment{{ID: "payments", Namespace: "apps", MatchLabels: map[string]string{"app": "payments"}}}}
	if err := RestartUnboundPods(context.Background(), k, s); err == nil || k.deleted != 0 {
		t.Fatal("unmanaged pod was destroyed", err)
	}
}

func TestStandalonePodsAreNotSilentlyDestroyedOnWithdrawal(t *testing.T) {
	k := &restartClient{inventory: `{"items":[{"metadata":{"name":"payments","uid":"only-pod"},"status":{"phase":"Running"}}]}`}
	previous := Snapshot{Revision: 1, Assignments: []Assignment{{ID: "payments", Namespace: "apps"}}}
	if err := WithdrawPolicies(context.Background(), k, previous, Snapshot{Revision: 2}); !errors.Is(err, ErrStandalonePods) || k.deleted != 0 {
		t.Fatal("withdrawal destroyed an unmanaged pod", err)
	}
}

func TestIPv6DenyDoesNotEnableDefaultDenyForIPv4(t *testing.T) {
	data := (Assignment{ID: "payments", Namespace: "apps"}).IPv6DenyPolicy()
	var policy struct {
		Spec struct {
			EnableDefaultDeny struct{ Egress *bool } `json:"enableDefaultDeny"`
		} `json:"spec"`
	}
	if json.Unmarshal(data, &policy) != nil || policy.Spec.EnableDefaultDeny.Egress == nil || *policy.Spec.EnableDefaultDeny.Egress {
		t.Fatal("IPv6-only restriction changed the IPv4 default", string(data))
	}
}

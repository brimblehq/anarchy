package nodeetcd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	leaderStatus   = `[{"Endpoint":"https://127.0.0.1:2379","Status":{"header":{"member_id":43981},"leader":43981,"dbSize":1073741824,"dbSizeInUse":268435456}}]`
	followerStatus = `[{"Endpoint":"https://127.0.0.1:2379","Status":{"header":{"member_id":43981},"leader":4660,"dbSize":1073741824,"dbSizeInUse":268435456}}]`
	smallStatus    = `[{"Endpoint":"https://127.0.0.1:2379","Status":{"header":{"member_id":43981},"leader":4660,"dbSize":285212672,"dbSizeInUse":268435456}}]`
	allHealthy     = `[{"endpoint":"https://10.0.0.1:2379","health":true},{"endpoint":"https://10.0.0.2:2379","health":true}]`
	oneUnhealthy   = `[{"endpoint":"https://10.0.0.1:2379","health":true},{"endpoint":"https://10.0.0.2:2379","health":false}]`
)

func TestParseStatus(t *testing.T) {
	storage, err := ParseStatus([]byte(leaderStatus))
	if err != nil {
		t.Fatal(err)
	}
	if storage.GetMemberId() != "abcd" || !storage.GetLeader() || storage.GetDbSizeBytes() != 1<<30 || storage.GetDbSizeInUseBytes() != 256<<20 {
		t.Fatalf("parsed wrongly: %+v", storage)
	}
	storage, err = ParseStatus([]byte(followerStatus))
	if err != nil || storage.GetLeader() {
		t.Fatalf("a follower was read as leader: %+v %v", storage, err)
	}
}

func TestParseStatusRejectsBadData(t *testing.T) {
	for name, data := range map[string]string{
		"not json":             `nope`,
		"no endpoints":         `[]`,
		"two endpoints":        `[` + strings.Trim(leaderStatus, "[]") + `,` + strings.Trim(followerStatus, "[]") + `]`,
		"no member id":         `[{"Status":{"header":{"member_id":0},"leader":1,"dbSize":10,"dbSizeInUse":5}}]`,
		"zero size":            `[{"Status":{"header":{"member_id":1},"leader":1,"dbSize":0,"dbSizeInUse":0}}]`,
		"in use above size":    `[{"Status":{"header":{"member_id":1},"leader":1,"dbSize":10,"dbSizeInUse":11}}]`,
		"negative in-use size": `[{"Status":{"header":{"member_id":1},"leader":1,"dbSize":10,"dbSizeInUse":-1}}]`,
	} {
		if _, err := ParseStatus([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAllHealthy(t *testing.T) {
	cases := map[string]bool{allHealthy: true, oneUnhealthy: false, `[]`: false}
	for data, want := range cases {
		if got, err := AllHealthy([]byte(data)); err != nil || got != want {
			t.Errorf("%s: got %v %v, want %v", data, got, err, want)
		}
	}
	if _, err := AllHealthy([]byte(`nope`)); err == nil {
		t.Error("bad json accepted")
	}
}

func TestParseQuota(t *testing.T) {
	metrics := "# HELP etcd_server_quota_backend_bytes Current backend storage quota size in bytes.\n" +
		"# TYPE etcd_server_quota_backend_bytes gauge\n" +
		"etcd_server_quota_backend_bytes_other 1\n" +
		"etcd_server_quota_backend_bytes 2.147483648e+09\n"
	if got := parseQuota(strings.NewReader(metrics)); got != 2<<30 {
		t.Fatalf("quota %d, want 2 GiB", got)
	}
	for _, bad := range []string{"", "etcd_server_quota_backend_bytes nope\n", "etcd_server_quota_backend_bytes -1\n", "etcd_server_quota_backend_bytes 1e20\n"} {
		if got := parseQuota(strings.NewReader(bad)); got != 0 {
			t.Errorf("%q: quota %d, want 0", bad, got)
		}
	}
}

type script struct {
	status        []string
	clusterHealth string
	localHealth   string
	defragErr     error
	calls         []string
}

func (s *script) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	s.calls = append(s.calls, joined)
	switch {
	case strings.Contains(joined, "endpoint status"):
		next := s.status[0]
		if len(s.status) > 1 {
			s.status = s.status[1:]
		}
		return []byte(next), nil
	case strings.Contains(joined, "endpoint health") && strings.Contains(joined, "--cluster"):
		return []byte(s.clusterHealth), nil
	case strings.Contains(joined, "endpoint health"):
		return []byte(s.localHealth), nil
	case strings.HasSuffix(joined, " defrag"):
		return nil, s.defragErr
	}
	return nil, errors.New("unexpected command " + name + " " + joined)
}

func (s *script) defragged() bool {
	for _, call := range s.calls {
		if strings.HasSuffix(call, " defrag") {
			return true
		}
	}
	return false
}

func task(allowLeader bool) *nodepb.EtcdMaintenanceTask {
	return &nodepb.EtcdMaintenanceTask{TaskId: "0123456789abcdef0123456789abcdef", AllowLeader: allowLeader, TimeoutSeconds: 300}
}

func TestDoDefragmentsAFollowerAndReportsSizes(t *testing.T) {
	commands := &script{status: []string{followerStatus, smallStatus}, clusterHealth: allHealthy, localHealth: allHealthy}
	result := Maintainer{Commands: commands}.Do(context.Background(), task(false))
	if result.GetStatus() != "succeeded" || result.GetDbSizeBeforeBytes() != 1<<30 || result.GetDbSizeAfterBytes() != 272<<20 {
		t.Fatalf("unexpected result: %+v", result)
	}
	for _, call := range commands.calls {
		if strings.HasSuffix(call, " defrag") && (!strings.Contains(call, "--endpoints="+LocalEndpoint) || strings.Contains(call, "--cluster")) {
			t.Fatalf("defrag must target only this member: %s", call)
		}
	}
}

func TestDoDefersTheLeaderWithoutPermission(t *testing.T) {
	commands := &script{status: []string{leaderStatus}, clusterHealth: allHealthy, localHealth: allHealthy}
	result := Maintainer{Commands: commands}.Do(context.Background(), task(false))
	if result.GetStatus() != "deferred" || commands.defragged() {
		t.Fatalf("the leader was defragmented without permission: %+v", result)
	}
}

func TestDoDefragmentsTheLeaderWhenAllowed(t *testing.T) {
	commands := &script{status: []string{leaderStatus, smallStatus}, clusterHealth: allHealthy, localHealth: allHealthy}
	if result := (Maintainer{Commands: commands}).Do(context.Background(), task(true)); result.GetStatus() != "succeeded" {
		t.Fatalf("want succeeded, got %+v", result)
	}
}

func TestDoRefusesWhenAnotherMemberIsUnhealthy(t *testing.T) {
	commands := &script{status: []string{followerStatus}, clusterHealth: oneUnhealthy, localHealth: allHealthy}
	result := Maintainer{Commands: commands}.Do(context.Background(), task(false))
	if result.GetStatus() != "failed" || commands.defragged() {
		t.Fatalf("defragmented next to an unhealthy member: %+v", result)
	}
}

func TestDoRejectsAnInvalidTaskID(t *testing.T) {
	commands := &script{status: []string{followerStatus}, clusterHealth: allHealthy, localHealth: allHealthy}
	result := Maintainer{Commands: commands}.Do(context.Background(), &nodepb.EtcdMaintenanceTask{TaskId: "../../etc"})
	if result.GetStatus() != "failed" || len(commands.calls) != 0 {
		t.Fatalf("ran commands for a bad task id: %+v %v", result, commands.calls)
	}
}

func TestDoReportsADefragFailure(t *testing.T) {
	commands := &script{
		status:        []string{followerStatus, followerStatus},
		clusterHealth: allHealthy,
		localHealth:   allHealthy,
		defragErr:     errors.New("context deadline exceeded"),
	}
	result := Maintainer{Commands: commands}.Do(context.Background(), task(false))
	if result.GetStatus() != "failed" || !strings.Contains(result.GetDetail(), "context deadline exceeded") || result.GetDbSizeAfterBytes() != 1<<30 {
		t.Fatalf("unexpected result: %+v", result)
	}
}

package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/auth"
	"github.com/brimblehq/anarchy/internal/client"
)

func TestBackupRegionRequiresEndpointBeforeClusterSelection(t *testing.T) {
	cmd := newClusterBackupsSetCmd()
	cmd.SetArgs([]string{"--region", "us-west-1", "--retention-days", "14"})
	if err := cmd.Execute(); err == nil || err.Error() != "--region requires --endpoint" {
		t.Fatalf("got %v", err)
	}
	req, err := (clusterBackupFlags{endpoint: "https://storage.example", bucketName: "bucket", accessKeyID: "id"}).request(false)
	if err != nil || req.Destination.Region != "" {
		t.Fatalf("optional region: %+v %v", req, err)
	}
}

func TestBackupRetentionUsesEffectiveDays(t *testing.T) {
	days := 7
	if backupRetention(&days) != "7 days" || backupRetention(nil) != "as long as your bucket keeps them" {
		t.Fatal("incorrect retention display")
	}
}

func TestBackupSchedulePatch(t *testing.T) {
	for _, test := range []struct {
		flags clusterBackupFlags
		want  string
	}{
		{clusterBackupFlags{schedule: "0 2 * * *", timezone: "Africa/Lagos"}, `{"schedule":"0 2 * * *","timezone":"Africa/Lagos"}`},
		{clusterBackupFlags{timezone: "UTC"}, `{"timezone":"UTC"}`},
		{clusterBackupFlags{schedule: "default"}, `{"schedule":null}`},
	} {
		req, err := test.flags.request(false)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(req)
		if err != nil || string(body) != test.want {
			t.Fatalf("got %s, %v", body, err)
		}
	}
}

func TestClusterBackupWorkspaceBucket(t *testing.T) {
	previous, team := coreClient, cfg.TeamID
	cfg.TeamID = "workspace"
	saved := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-brimble-team") != "workspace" {
			t.Error("lost the team")
		}
		switch r.URL.Path {
		case "/v1/storage/buckets":
			if r.URL.Query().Get("teamId") != "workspace" {
				t.Error("bucket list did not use the selected team")
			}
			if r.URL.Query().Get("page") == "2" {
				_, _ = fmt.Fprint(w, `{"data":{"data":[{"_id":"b2","name":"archive","status":"active"}],"totalPages":2}}`)
			} else {
				_, _ = fmt.Fprint(w, `{"data":{"data":[{"_id":"b1","name":"archive","status":"deleted"}],"totalPages":2}}`)
			}
		case "/v1/clusters/" + shopID + "/backup-settings":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != http.MethodPatch || string(body) != `{"destination":{"type":"brimble","bucket_id":"b2"}}` {
				t.Errorf("unexpected patch %s: %v", body, err)
			}
			saved = true
			_, _ = fmt.Fprint(w, `{"data":{"destination":{"type":"brimble","bucket_id":"b2","name":"archive"}}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	t.Cleanup(func() { coreClient, cfg.TeamID = previous, team; server.Close() })
	coreClient = client.NewCore(server.URL, 5*time.Second, auth.Credentials{APIKey: "key"}, "test")
	cmd := newClusterBackupsSetCmd()
	cmd.SetArgs([]string{shopID, "--bucket", "archive", "--yes"})
	if err := cmd.Execute(); err != nil || !saved {
		t.Fatalf("bucket update: %v", err)
	}
}

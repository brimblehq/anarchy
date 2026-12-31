package cmd

import (
	"encoding/json"
	"testing"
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

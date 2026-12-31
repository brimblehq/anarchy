package cmd

import "testing"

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

package cmd

import (
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
)

func TestSnapshotExpiryFromFlags(t *testing.T) {
	now := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)

	expiresAt, err := snapshotExpiryFromFlags(7, false, now)
	if err != nil || expiresAt == nil || *expiresAt != "2027-01-03T09:00:00Z" {
		t.Fatalf("7 days from %s = %v, %v", now, expiresAt, err)
	}

	never, err := snapshotExpiryFromFlags(0, true, now)
	if err != nil || never != nil {
		t.Fatalf("--never should send no date, got %v, %v", never, err)
	}

	if _, err := snapshotExpiryFromFlags(7, true, now); err == nil {
		t.Fatal("--in-days with --never should fail")
	}
	if _, err := snapshotExpiryFromFlags(0, false, now); err == nil {
		t.Fatal("neither flag should fail")
	}
}

func TestScheduleFlagsOnlySendWhatChanged(t *testing.T) {
	cmd := newVolumeScheduleSetCmd()
	if err := cmd.ParseFlags([]string{"--keep-days", "14"}); err != nil {
		t.Fatal(err)
	}
	input, err := scheduleInputFromFlags(cmd, 0, 14)
	if err != nil {
		t.Fatal(err)
	}
	if !input.Enabled || input.HourUTC != nil || input.RetentionDays == nil || *input.RetentionDays != 14 {
		t.Fatalf("unexpected input: %+v", input)
	}
}

func TestScheduleFlagsRejectOutOfRangeValues(t *testing.T) {
	for _, args := range [][]string{{"--hour", "24"}, {"--hour", "-1"}, {"--keep-days", "0"}, {"--keep-days", "31"}} {
		cmd := newVolumeScheduleSetCmd()
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		hour, _ := cmd.Flags().GetInt("hour")
		keep, _ := cmd.Flags().GetInt("keep-days")
		if _, err := scheduleInputFromFlags(cmd, hour, keep); err == nil {
			t.Fatalf("%v should fail", args)
		}
	}
}

func TestSnapshotBillableSize(t *testing.T) {
	measured := int64(1536 * 1024 * 1024)
	cases := []struct {
		snapshot client.VolumeSnapshot
		want     string
	}{
		{client.VolumeSnapshot{Status: "creating", Billable: true}, "not measured"},
		{client.VolumeSnapshot{Status: "failed", Billable: true}, "not measured"},
		{client.VolumeSnapshot{Status: "ready", Billable: false}, "not billed yet"},
		{client.VolumeSnapshot{Status: "ready", Billable: true}, "measuring"},
		{client.VolumeSnapshot{Status: "ready", Billable: true, BillableSizeBytes: &measured}, formatBytes(float64(measured))},
	}
	for _, c := range cases {
		if got := snapshotBillableSize(c.snapshot); got != c.want {
			t.Fatalf("snapshotBillableSize(%+v) = %q; want %q", c.snapshot, got, c.want)
		}
	}
}

func TestDefaultSnapshotName(t *testing.T) {
	got := defaultSnapshotName(time.Date(2026, 12, 27, 9, 5, 0, 0, time.UTC))
	if got != "snap-2026-12-27-0905" {
		t.Fatalf("defaultSnapshotName = %q", got)
	}
}

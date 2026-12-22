package cmd

import (
	"testing"
	"time"
)

func TestParseCronSeconds(t *testing.T) {
	cases := []struct {
		value string
		want  int
	}{
		{"30s", 30},
		{"10m", 600},
		{"2h", 7200},
		{"45", 45},
	}
	for _, c := range cases {
		got, err := parseCronSeconds(c.value, "--timeout", cronMaxTimeout)
		if err != nil || got != c.want {
			t.Fatalf("parseCronSeconds(%q) = %d, %v; want %d", c.value, got, err, c.want)
		}
	}

	for _, value := range []string{"0", "25h", "1500ms", "soon", ""} {
		if _, err := parseCronSeconds(value, "--timeout", cronMaxTimeout); err == nil {
			t.Fatalf("parseCronSeconds(%q) should fail", value)
		}
	}
	if _, err := parseCronSeconds("2h", "--retry-delay", cronMaxRetryDelay); err == nil {
		t.Fatalf("a retry delay above %s should fail", time.Hour)
	}
}

func TestCronFlagsOnlySendWhatChanged(t *testing.T) {
	cmd := newProjectCronCmd()
	if err := cmd.ParseFlags([]string{"--retries", "3", "--retry-backoff", "Exponential", "--skip-if-running=false", "--timeout", "10m"}); err != nil {
		t.Fatal(err)
	}
	f := cronFlags{retries: 3, retryBackoff: "Exponential", skipIfRunning: false, timeout: "10m"}
	update, changed, err := f.toUpdate(cmd)
	if err != nil || !changed {
		t.Fatalf("toUpdate: changed=%t err=%v", changed, err)
	}
	if update.CronRetries == nil || *update.CronRetries != 3 {
		t.Fatalf("retries not set")
	}
	if update.CronRetryBackoff == nil || *update.CronRetryBackoff != "exponential" {
		t.Fatalf("backoff not normalised")
	}
	if update.CronSkipIfRunning == nil || *update.CronSkipIfRunning {
		t.Fatalf("skip-if-running should be false")
	}
	if update.CronTimeoutSeconds == nil || *update.CronTimeoutSeconds != 600 {
		t.Fatalf("timeout not converted to seconds")
	}
	if update.CronExpression != nil || update.CronEnabled != nil || update.CronRetryDelaySeconds != nil {
		t.Fatalf("unset flags must not be sent")
	}
	if !update.Deploy {
		t.Fatalf("deploy should default to true")
	}
}

func TestCronFlagsWithoutChangesShowSettings(t *testing.T) {
	cmd := newProjectCronCmd()
	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatal(err)
	}
	_, changed, err := cronFlags{skipIfRunning: true}.toUpdate(cmd)
	if err != nil || changed {
		t.Fatalf("no flags should mean no update: changed=%t err=%v", changed, err)
	}
}

func TestCronFlagsClearTimeoutAndRejectBadValues(t *testing.T) {
	cmd := newProjectCronCmd()
	if err := cmd.ParseFlags([]string{"--timeout", "default"}); err != nil {
		t.Fatal(err)
	}
	update, changed, err := cronFlags{timeout: "default", skipIfRunning: true}.toUpdate(cmd)
	if err != nil || !changed || !update.ClearCronTimeout || update.CronTimeoutSeconds != nil {
		t.Fatalf("--timeout default should clear the timeout")
	}

	bad := newProjectCronCmd()
	if err := bad.ParseFlags([]string{"--retries", "11"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (cronFlags{retries: 11, skipIfRunning: true}).toUpdate(bad); err == nil {
		t.Fatalf("--retries 11 should fail")
	}
}

package nodebaseline

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

type baselineCommands struct {
	calls []string
	fail  string
	state string
}

func (r *baselineCommands) Run(_ context.Context, name string, args ...string) (string, error) {
	command := strings.TrimSpace(name + " " + strings.Join(args, " "))
	r.calls = append(r.calls, command)
	if command == r.fail {
		return "", errors.New("injected command failure")
	}
	if command == "getent passwd "+Admin {
		return Admin + ":x:1000:1000::/home/" + Admin + ":/bin/bash\n", nil
	}
	if strings.HasPrefix(command, "systemctl show ") {
		if r.state != "" {
			return r.state, nil
		}
		return "inactive\n", nil
	}
	if strings.HasPrefix(command, "systemctl is-active ") {
		return "inactive\n", errors.New("inactive")
	}
	if strings.HasPrefix(command, "/usr/sbin/sshd -T ") {
		return "passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\npubkeyauthentication yes\nauthenticationmethods publickey\nauthorizedkeyscommand none\nauthorizedkeysfile .ssh/authorized_keys\ntrustedusercakeys none\nallowusers " + Admin + "\nport 22\n", nil
	}
	return "", nil
}

func applyFixture(t *testing.T) (Engine, *baselineCommands) {
	t.Helper()
	e := hostFixture(t)
	r := &baselineCommands{}
	e.Commands = r
	writeFixture(t, e, ConfigPath, mustJSON(t, config()), 0600)
	writeFixture(t, e, "/home/"+Admin+"/.ssh/authorized_keys", config().AdminPublicKey+"\n", 0600)
	return e, r
}

func mustJSON(t *testing.T, value Config) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestApplyCompletesLastAndDoesNotRepeatPackages(t *testing.T) {
	e, commands := applyFixture(t)
	if err := e.Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	if observation := e.Observe(false); observation.Status != "Recorded" {
		t.Fatalf("completed baseline: %+v", observation)
	}
	commands.calls = nil
	if err := e.Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	for _, command := range commands.calls {
		if !strings.HasPrefix(command, "/usr/sbin/sshd ") {
			t.Fatalf("completed apply changed the host: %s", command)
		}
	}
	if err := e.Startup(context.Background(), false, "worker"); err == nil {
		t.Fatal("managed role mismatch accepted")
	}
	writeFixture(t, e, "/proc/sys/kernel/osrelease", "5.15.0\n", 0644)
	if observation := e.Observe(false); observation.Status != "Drift" {
		t.Fatal("unsupported running kernel reported as recorded")
	}
}

func TestInterruptedApplyLeavesNoCompletionAndCanResume(t *testing.T) {
	for _, failure := range []string{"apt-get update", "modprobe overlay", "systemctl reload ssh.service", "systemctl enable brimble-node-baseline.service"} {
		t.Run(failure, func(t *testing.T) {
			e, commands := applyFixture(t)
			commands.fail = failure
			if err := e.Apply(context.Background(), config()); err == nil {
				t.Fatal("failed command reported success")
			}
			if _, err := os.Stat(e.path(RecordPath)); !os.IsNotExist(err) {
				t.Fatalf("partial apply wrote completion: %v", err)
			}
			if observation := e.Observe(false); observation.Status != "Incomplete" {
				t.Fatalf("partial baseline: %+v", observation)
			}
			commands.fail = ""
			if err := e.Apply(context.Background(), config()); err != nil {
				t.Fatalf("retry could not finish: %v", err)
			}
		})
	}
}

func TestApplyRefusesRunningOrUnknownNodeServices(t *testing.T) {
	for _, state := range []string{"active", "activating", "deactivating", "reloading", "unknown"} {
		t.Run(state, func(t *testing.T) {
			e, commands := applyFixture(t)
			commands.state = state
			if err := e.Apply(context.Background(), config()); err == nil {
				t.Fatal("baseline changed a node whose services were not stopped")
			}
			for _, command := range commands.calls {
				if !strings.HasPrefix(command, "systemctl show ") {
					t.Fatalf("host mutation attempted: %s", command)
				}
			}
		})
	}
	e, commands := applyFixture(t)
	commands.fail = "systemctl show k3s.service --property=ActiveState --value"
	if err := e.Apply(context.Background(), config()); err == nil {
		t.Fatal("failed service-state query was treated as a stopped service")
	}
}

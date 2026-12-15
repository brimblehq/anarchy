package nodebaseline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
)

// Observe reads diagnostic evidence only. It does not repair BYO or legacy hosts.
func (e Engine) Observe(byo bool) Observation {
	o := Observation{Status: "LegacyUnmanaged", Arch: runtime.GOARCH, PatchPolicy: "unknown"}
	if byo {
		o.Status = "BYOUnmanaged"
	}
	if b, err := os.ReadFile(e.path("/etc/os-release")); err == nil {
		var id, v string
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "ID=") {
				id = strings.Trim(strings.TrimPrefix(line, "ID="), "\"")
			}
			if strings.HasPrefix(line, "VERSION_ID=") {
				v = strings.Trim(strings.TrimPrefix(line, "VERSION_ID="), "\"")
			}
		}
		o.OS = id + "-" + v
	}
	if b, err := os.ReadFile(e.path("/proc/sys/kernel/osrelease")); err == nil {
		o.Kernel = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(e.path("/run/cloud-init/instance-data.json")); err == nil {
		var data struct {
			V1 struct {
				ID string `json:"instance_id"`
			} `json:"v1"`
		}
		if json.Unmarshal(b, &data) == nil && len(data.V1.ID) <= 512 {
			o.InstanceID = data.V1.ID
		}
	}
	_, err := os.Stat(e.path("/run/reboot-required"))
	if err == nil || os.IsNotExist(err) {
		required := err == nil
		o.RebootRequired = &required
	}
	if byo {
		return o
	}
	r, err := e.readRecord()
	if err != nil {
		if !os.IsNotExist(err) {
			o.Status = "Incomplete"
		} else if _, configErr := os.Lstat(e.path(ConfigPath)); !os.IsNotExist(configErr) {
			// A supplied managed profile without completion is a failed/pending application, not a legacy host.
			o.Status = "Incomplete"
		}
		return o
	}
	o.Version = r.Version
	o.PatchPolicy = "BrimbleMaintenanceRequired"
	o.Status = "Recorded"
	_, _, instance, err := e.identity()
	if err != nil || r.InstanceID != instance {
		o.Status = "Drift"
		return o
	}
	c, err := e.Load()
	if err != nil {
		o.Status = "Drift"
		return o
	}
	b, _ := json.Marshal(c)
	if r.ConfigHash != hash(b) || r.Version != Version {
		o.Status = "Drift"
		return o
	}
	for path, want := range r.Files {
		b, err := os.ReadFile(e.path(path))
		if err != nil || hash(b) != want {
			o.Status = "Drift"
			return o
		}
	}
	return o
}

// Startup enforces a supplied managed baseline; an installed legacy node is observed without silently hardening it.
func (e Engine) Startup(ctx context.Context, byo bool, role string) error {
	if byo {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := e.Load()
	if os.IsNotExist(err) {
		if _, intentErr := os.Stat(e.path("/var/lib/rancher/brimble/installation.json")); intentErr == nil {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if c.Role != role {
		return fmt.Errorf("OS baseline role does not match this node")
	}
	return e.Verify(ctx, c, false)
}

// Diagnose adds bounded read-only command observations for BYO/support, never raw command output.
func (e Engine) Diagnose(ctx context.Context, byo bool) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ssh := map[string]string{}
	if text, err := e.run(ctx, "/usr/sbin/sshd", "-T"); err == nil {
		for _, line := range strings.Split(text, "\n") {
			f := strings.Fields(line)
			if len(f) == 2 {
				switch f[0] {
				case "passwordauthentication", "pubkeyauthentication", "permitrootlogin", "kbdinteractiveauthentication":
					ssh[f[0]] = f[1]
				}
			}
		}
	}
	policy := "unknown"
	if text, err := e.run(ctx, "apt-config", "dump"); err == nil {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "APT::Periodic::Unattended-Upgrade ") {
				if strings.Contains(line, "\"0\"") {
					policy = "disabled"
				} else if strings.Contains(line, "\"1\"") {
					policy = "enabled"
				}
			}
		}
	}
	clock := "unknown"
	if text, err := e.run(ctx, "timedatectl", "show", "--property=NTPSynchronized", "--value"); err == nil {
		v := strings.TrimSpace(text)
		if v == "yes" || v == "no" {
			clock = v
		}
	}
	return map[string]any{"os": e.Observe(byo), "ssh": ssh, "automaticUpgrades": policy, "clockSynchronized": clock}
}

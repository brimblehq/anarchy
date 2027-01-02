package nodeinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

// wantsGate reports whether a control plane should run the deny gate. It needs the file-loaded admission rules too:
// the gate judges who does what to which object, and those rules judge what is inside the object. On a
// bring-your-own cluster the customer has root on the machine, so there is nothing for a gate to protect.
func (i Installer) wantsGate(plan *nodepb.InstallPlan) bool {
	supported, _ := staticAdmission(strings.TrimPrefix(plan.GetK3SVersion(), "v"))
	return i.Options.Role == Server && supported && !plan.GetBringYourOwn()
}

// gateFile is one file of the gate. A change to it needs a restart of the gate and k3s, unless reloaded says that the
// API server or systemd picks it up without one.
type gateFile struct {
	path     string
	data     []byte
	mode     os.FileMode
	reloaded bool
}

// gateFiles are the files of the gate, the API server flag last. An installed certificate is kept while it is valid.
func (i Installer) gateFiles() ([]gateFile, error) {
	certificate, certErr := os.ReadFile(i.Files.Path(nodegate.CertificatePath))
	key, keyErr := os.ReadFile(i.Files.Path(nodegate.KeyPath))
	if certErr != nil || keyErr != nil || !nodegate.CertificateValid(certificate, key, time.Now()) {
		var err error
		if certificate, key, err = nodegate.NewCertificate(time.Now()); err != nil {
			return nil, err
		}
	}
	return []gateFile{
		{path: nodegate.KeyPath, data: key, mode: 0o600},
		{path: nodegate.CertificatePath, data: certificate, mode: 0o600},
		{path: nodegate.WebhookPath, data: nodegate.Webhook(), mode: 0o600},
		{path: nodegate.AuthorizationPath, data: nodegate.Authorization(), mode: 0o600, reloaded: true},
		{path: nodegate.UnitPath, data: nodegate.Unit(), mode: 0o644},
		{path: nodegate.ServerUnitPath, data: nodegate.ServerUnit(), mode: 0o644, reloaded: true},
		{path: nodegate.ServerConfigPath, data: nodegate.ServerConfig(), mode: 0o600},
	}, nil
}

func (i Installer) writeGateFiles(files []gateFile) error {
	for _, file := range files {
		if _, err := i.Files.Write(file.path, file.data, file.mode); err != nil {
			return err
		}
	}
	return nil
}

// updateGate writes the gate's files and has the gate run with them before k3s asks for it. It records the restart
// before it changes a file: if it fails or stops anywhere after that, the files already match on the next run and
// only the record still says that a restart is due. The caller restarts k3s and then calls gateDone.
func (i Installer) updateGate(ctx context.Context, record *installation) error {
	files, err := i.gateFiles()
	if err != nil {
		return err
	}
	var certificate []byte
	due := record.GatePending
	for _, file := range files {
		if file.path == nodegate.CertificatePath {
			certificate = file.data
		}
		current, err := os.ReadFile(i.Files.Path(file.path))
		due = due || !file.reloaded && (err != nil || !bytes.Equal(current, file.data))
	}
	if due && !record.GatePending {
		record.GatePending = true
		if err := i.saveRecord(*record); err != nil {
			return err
		}
	}
	if err := i.writeGateFiles(files); err != nil || !due {
		return err
	}
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "restart", "brimble-gate"); err != nil {
		return err
	}
	serving := i.GateServing
	if serving == nil {
		serving = nodegate.WaitServing
	}
	return serving(ctx, certificate)
}

// gateDone records that the gate and k3s were both restarted with the gate's current files.
func (i Installer) gateDone(record *installation) error {
	if !record.GatePending {
		return nil
	}
	record.GatePending = false
	return i.saveRecord(*record)
}

// CapabilityCharts tells the control plane that this agent installs chart add-ons from their assignment. Those add-ons
// may hold logins, so a control plane reports it only while its gate is in force.
const CapabilityCharts = "chart-addons"

// Gated reports whether this control plane runs the deny gate with this agent's rules. Bring-your-own control planes
// never do, and those installed before the gate existed get it at their next upgrade.
func (i Installer) Gated() bool {
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	var installed installation
	if err != nil || json.Unmarshal(data, &installed) != nil || installed.Role != Server || !installed.Gate || installed.GatePending {
		return false
	}
	rules, err := os.ReadFile(i.Files.Path(nodegate.AuthorizationPath))
	return err == nil && bytes.Equal(rules, nodegate.Authorization())
}

// RefreshRules brings an installed control plane's rule files up to this agent's version. The API server reloads them
// without a restart, and keeps the old ones if it can't read the new. Nodes installed without file-loaded rules or
// the gate do not gain them here; a file their API server was not started with is simply not read.
func (i Installer) RefreshRules() error {
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var installed installation
	if err := json.Unmarshal(data, &installed); err != nil {
		return fmt.Errorf("installation record is unreadable: %w", err)
	}
	if installed.Role != Server {
		return nil
	}
	if current, err := os.ReadFile(i.Files.Path(StaticPolicyPath)); err == nil {
		// Only dedicated control planes have this rule, and that never changes after installation.
		if err := i.writeStaticRules(strings.Contains(string(current), "brimble-control-plane-workloads")); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !installed.Gate {
		return nil
	}
	_, err = i.Files.Write(nodegate.AuthorizationPath, nodegate.Authorization(), 0o600)
	return err
}

package nodeinstall

import (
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

// installGate writes the gate's files, the API server flag last. It reports whether the gate service and whether k3s
// need a restart to pick them up; the authorization rules themselves are reloaded by the API server.
func (i Installer) installGate() (service, server bool, err error) {
	certificate, certErr := os.ReadFile(i.Files.Path(nodegate.CertificatePath))
	key, keyErr := os.ReadFile(i.Files.Path(nodegate.KeyPath))
	if certErr != nil || keyErr != nil || !nodegate.CertificateValid(certificate, key, time.Now()) {
		if certificate, key, err = nodegate.NewCertificate(time.Now()); err != nil {
			return false, false, err
		}
	}
	for _, file := range []struct {
		path            string
		data            []byte
		mode            os.FileMode
		service, server bool
	}{
		{nodegate.KeyPath, key, 0o600, true, true},
		{nodegate.CertificatePath, certificate, 0o600, true, true},
		{nodegate.WebhookPath, nodegate.Webhook(), 0o600, false, true},
		{nodegate.AuthorizationPath, nodegate.Authorization(), 0o600, false, false},
		{nodegate.UnitPath, nodegate.Unit(), 0o644, true, false},
		{nodegate.ServerUnitPath, nodegate.ServerUnit(), 0o644, false, false},
		{nodegate.ServerConfigPath, nodegate.ServerConfig(), 0o600, false, true},
	} {
		changed, err := i.Files.Write(file.path, file.data, file.mode)
		if err != nil {
			return false, false, err
		}
		service = service || changed && file.service
		server = server || changed && file.server
	}
	return service, server, nil
}

// restartGate loads the unit and starts it before k3s asks for it.
func (i Installer) restartGate(ctx context.Context) error {
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	_, err := i.Commands.Run(ctx, nil, "systemctl", "restart", "brimble-gate")
	return err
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

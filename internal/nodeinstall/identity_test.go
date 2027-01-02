package nodeinstall

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func checkIdentity(t *testing.T, i Installer) {
	t.Helper()
	path := i.Files.Path(MachineIdentityPath)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"v1":{"instance_id":"machine-1"}}` {
		t.Fatalf("identity file: %s", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows has no such modes.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", info.Mode())
	}
}

// The storage driver runs on control planes too, so both roles need the file.
func TestInstallWritesTheMachineIdentityOnEveryRole(t *testing.T) {
	for _, role := range []Role{Server, Worker} {
		t.Run(string(role), func(t *testing.T) {
			i, p, _, _ := installerFixture(t)
			p.Storage = &nodepb.StorageConfig{ProviderIdentity: true}
			if role == Worker {
				p.Role, p.JoinUrl, p.EtcdArchive, p.CiliumChart = "agent", "https://10.0.0.2:6443", nil, nil
				p.Labels["brimble.app/role"] = "worker"
				i.Options.Role = Worker
			}
			if _, err := i.Install(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			checkIdentity(t, i)
		})
	}
}

func TestRecoveryWritesTheMachineIdentity(t *testing.T) {
	i, p, _, _ := installerFixture(t)
	p.Storage = &nodepb.StorageConfig{ProviderIdentity: true}
	p.Role, p.JoinUrl = "server-join", "https://10.0.0.2:6443"
	if err := i.CacheRecovery(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := i.StageRecovery(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	checkIdentity(t, i)
}

func TestNoMachineIdentityUnlessRequested(t *testing.T) {
	for _, id := range []string{"", "machine-1", "brimble://", "brimble://valid"} {
		i := Installer{Files: Files{Root: t.TempDir()}}
		if err := i.installMachineIdentity(&nodepb.InstallPlan{ProviderId: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(i.Files.Path(MachineIdentityPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("provider ID %q wrote an identity: %v", id, err)
		}
	}
}

func TestRequestedMachineIdentityRequiresAnID(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}}
	if err := i.installMachineIdentity(&nodepb.InstallPlan{Storage: &nodepb.StorageConfig{ProviderIdentity: true}}); err == nil {
		t.Fatal("accepted a missing machine ID")
	}
}

package nodeinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// blockDevice writes the files the kernel shows for one block device.
func blockDevice(t *testing.T, i Installer, name string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(i.Files.Path(blockDevices+"/"+name), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, data := range files {
		if _, err := i.Files.Write(blockDevices+"/"+name+"/"+file, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func disksOf(t *testing.T, i Installer) []*nodepb.BlockDisk {
	t.Helper()
	disks, unknown := i.diskStatus(context.Background())
	if unknown {
		t.Fatal("readable disks were reported as unknown")
	}
	return disks
}

func TestDisksListsWholeDisksWithASerial(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}}
	blockDevice(t, i, "vdb", map[string]string{"serial": "5795dfdafeef477e96c7", "size": "20971520\n"})
	blockDevice(t, i, "vda", map[string]string{"serial": "\n", "size": "41943040\n"})
	blockDevice(t, i, "vdb1", map[string]string{"partition": "1\n", "serial": "a-partition", "size": "2048\n"})
	blockDevice(t, i, "nvme0n1", map[string]string{"device/serial": "0-nvme-serial   \x00\n", "size": "8\n"})
	for _, name := range []string{"loop0", "dm-0", "ram0", "zram0", "sr0", "md0", "nbd0"} {
		blockDevice(t, i, name, map[string]string{"serial": "not-a-disk", "size": "2048\n"})
	}
	disks := disksOf(t, i)
	if len(disks) != 2 || disks[0].GetSerial() != "0-nvme-serial" || disks[0].GetSizeBytes() != 4096 ||
		disks[1].GetSerial() != "5795dfdafeef477e96c7" || disks[1].GetSizeBytes() != 10<<30 {
		t.Fatalf("disks: %v", disks)
	}
}

// On a real machine every entry is a symlink, and a detached disk can leave one that leads nowhere.
func TestDisksFollowsSymlinksAndSkipsAVanishedDisk(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}}
	for file, data := range map[string]string{"serial": "serial-b", "size": "2048\n"} {
		if _, err := i.Files.Write("/sys/devices/virtio3/block/vdb/"+file, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(i.Files.Path(blockDevices), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"virtio3/block/vdb", "virtio4/block/vdc"} {
		target := filepath.FromSlash("../../devices/" + name)
		if err := os.Symlink(target, i.Files.Path(blockDevices+"/"+filepath.Base(name))); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
	}
	if disks := disksOf(t, i); len(disks) != 1 || disks[0].GetSerial() != "serial-b" || disks[0].GetSizeBytes() != 1<<20 {
		t.Fatalf("disks: %v", disks)
	}
}

func TestDiskThatVanishesWhileItIsReadIsGone(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}}
	blockDevice(t, i, "vda", map[string]string{"serial": "serial-a", "size": "2048\n"})
	blockDevice(t, i, "vdb", map[string]string{"serial": "serial-b"}) // gone before its size was read
	if disks := disksOf(t, i); len(disks) != 1 || disks[0].GetSerial() != "serial-a" {
		t.Fatalf("disks: %v", disks)
	}
	disk, err := readDisk(i.Files.Path(blockDevices + "/vdc"))
	if disk != nil || err != nil {
		t.Fatalf("a missing disk: %v %v", disk, err)
	}
}

func TestDisksAreUnknownWhenOneCannotBeRead(t *testing.T) {
	for name, broken := range map[string]map[string]string{
		"unreadable serial": {"serial/a-directory": "", "size": "2048\n"},
		"long serial":       {"serial": strings.Repeat("s", maxDiskSerial+1), "size": "2048\n"},
		"invalid text":      {"serial": "bad\xff", "size": "2048\n"},
		"invalid size":      {"serial": "serial-b", "size": "many\n"},
		"impossible size":   {"serial": "serial-b", "size": "9223372036854775807\n"},
	} {
		t.Run(name, func(t *testing.T) {
			i := Installer{Files: Files{Root: t.TempDir()}}
			blockDevice(t, i, "vda", map[string]string{"serial": "serial-a", "size": "2048\n"})
			blockDevice(t, i, "vdb", broken)
			if disks, unknown := i.diskStatus(context.Background()); !unknown || len(disks) != 0 {
				t.Fatalf("unknown %v, disks %v", unknown, disks)
			}
		})
	}
	i := Installer{Files: Files{Root: t.TempDir()}}
	if disks, unknown := i.diskStatus(context.Background()); !unknown || len(disks) != 0 {
		t.Fatalf("a missing /sys: unknown %v, disks %v", unknown, disks)
	}
}

func TestTooManyDisksAreUnknown(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}}
	for n := range maxDisks {
		blockDevice(t, i, "vd"+strconv.Itoa(n), map[string]string{"serial": "serial-" + strconv.Itoa(n), "size": "2048\n"})
	}
	if disks := disksOf(t, i); len(disks) != maxDisks {
		t.Fatalf("%d disks", len(disks))
	}
	blockDevice(t, i, "vdlast", map[string]string{"serial": "one-more", "size": "2048\n"})
	if disks, unknown := i.diskStatus(context.Background()); !unknown || len(disks) != 0 {
		t.Fatalf("unknown %v, %d disks", unknown, len(disks))
	}
}

// A read that hangs in the kernel must cost only the disks, not the health report.
func TestDisksAreUnknownWhileAnEarlierReadHangs(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}}
	blockDevice(t, i, "vda", map[string]string{"serial": "serial-a", "size": "2048\n"})
	diskReads <- struct{}{}
	disks, unknown := i.diskStatus(context.Background())
	<-diskReads
	if !unknown || len(disks) != 0 {
		t.Fatalf("unknown %v, disks %v", unknown, disks)
	}
	if len(disksOf(t, i)) != 1 {
		t.Fatal("disks stayed unknown after the read finished")
	}
}

type failingCommands struct{}

func (failingCommands) Run(context.Context, []byte, string, ...string) ([]byte, error) {
	return nil, errors.New("k3s does not answer")
}

func TestHealthReportsDisksOnlyOnWorkersAndWithoutKubectl(t *testing.T) {
	for role, want := range map[Role]int{Worker: 1, Server: 0} {
		t.Run(string(role), func(t *testing.T) {
			i := Installer{Files: Files{Root: t.TempDir()}, Probe: healthyProbe(), Commands: failingCommands{}, Options: Options{Role: role}}
			blockDevice(t, i, "vda", map[string]string{"serial": "serial-a", "size": "2048\n"})
			if err := i.saveRecord(installation{InstallRecord: InstallRecord{Role: role, NodeName: "node-1"}}); err != nil {
				t.Fatal(err)
			}
			health, err := i.Health(context.Background())
			if err != nil || len(health.GetDisks()) != want || health.GetDisksUnknown() {
				t.Fatalf("disks %v, unknown %v, %v", health.GetDisks(), health.GetDisksUnknown(), err)
			}
		})
	}
}

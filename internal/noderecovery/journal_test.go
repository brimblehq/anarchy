package noderecovery

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestJournalStartsEmptyAndRoundTrips(t *testing.T) {
	disk := Disk{Root: t.TempDir()}
	j, err := disk.Load()
	if err != nil || j.Operation != "" || j.Sequence != 0 || j.Facts != nil {
		t.Fatalf("want an empty journal, got %+v %v", j, err)
	}
	saved := &Journal{Operation: strings.Repeat("a", 24), Generation: 3, Machine: "m1", Sequence: 7, Action: "reset", ResetStarted: true}
	if err := disk.Save(saved); err != nil {
		t.Fatal(err)
	}
	loaded, err := disk.Load()
	if err != nil || loaded.Operation != saved.Operation || loaded.Sequence != 7 || !loaded.ResetStarted || loaded.ResetDone {
		t.Fatalf("journal did not survive a reload: %+v %v", loaded, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(disk.Path(StateDir + "/journal.json"))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("journal is not private: %v %v", info.Mode(), err)
		}
	}
}

func TestJournalRefusesDamagedOrOversizedFiles(t *testing.T) {
	for name, content := range map[string][]byte{
		"not json":  []byte("{"),
		"oversized": []byte(`{"machine":"` + strings.Repeat("x", maxJournalBytes) + `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			disk := Disk{Root: t.TempDir()}
			path := disk.Path(StateDir + "/journal.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, content, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := disk.Load(); err == nil {
				t.Fatal("a damaged journal was accepted")
			}
		})
	}
}

func TestJournalRefusesASymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on Windows")
	}
	disk := Disk{Root: t.TempDir()}
	path := disk.Path(StateDir + "/journal.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Load(); err == nil {
		t.Fatal("a symlinked journal was accepted")
	}
	if err := disk.Save(&Journal{}); err == nil {
		t.Fatal("wrote through a symlinked journal")
	}
}

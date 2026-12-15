package noderecovery

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func snapshotBytes() []byte {
	data := bytes.Repeat([]byte{7}, 1024)
	sum := sha256.Sum256(data)
	return append(data, sum[:]...)
}
func TestSnapshotIntegrityAndFormat(t *testing.T) {
	dir := t.TempDir()
	for _, kind := range []string{"valid", "corrupt", "raw-db", "oversize", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			data := snapshotBytes()
			max := int64(4096)
			switch kind {
			case "corrupt":
				data[4] ^= 1
			case "raw-db":
				data = data[:1024]
			case "oversize":
				max = 512
			case "truncated":
				data = data[:len(data)-1]
			}
			path := filepath.Join(dir, kind)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			err := VerifySnapshotHash(path, max)
			if (err == nil) != (kind == "valid") {
				t.Fatalf("unexpected integrity result %v", err)
			}
		})
	}
}
func TestSnapshotZipRejectsTraversalAndMultipleDatabases(t *testing.T) {
	for _, names := range [][]string{{"snapshot.db"}, {"../snapshot.db"}, {"one.db", "two.db"}, {"sub/snapshot.db"}} {
		dir := t.TempDir()
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		for _, name := range names {
			w, _ := z.Create(name)
			_, _ = w.Write(snapshotBytes())
		}
		_ = z.Close()
		in := filepath.Join(dir, "in")
		_ = os.WriteFile(in, buf.Bytes(), 0600)
		err := NormalizeSnapshot(in, filepath.Join(dir, "out"), 4096)
		valid := len(names) == 1 && names[0] == "snapshot.db"
		if (err == nil) != valid {
			t.Fatalf("%v: %v", names, err)
		}
	}
}
func TestMatchingFullServerTokenRequired(t *testing.T) {
	token := "K10" + strings.Repeat("a", 64) + "::server:original"
	fingerprint := Hash([]byte(token))
	if err := ValidateToken(token, fingerprint); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"original", token + "changed", token + "\n", "K10other::server:original"} {
		if ValidateToken(bad, fingerprint) == nil {
			t.Fatal("accepted mismatching token")
		}
	}
}
func TestPreparedSnapshotCannotBeSubstituted(t *testing.T) {
	disk := Disk{Root: t.TempDir()}
	dir := StateDir + "/" + strings.Repeat("1", 24)
	if err := disk.PrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := disk.Path(dir + "/snapshot.db")
	_ = os.WriteFile(path, snapshotBytes(), 0600)
	f := setup(t)
	f.in.MaxSnapshotBytes = 4096
	f.in.SnapshotId = "original"
	h := LocalHost{Disk: disk}
	if h.verifyPreparedSnapshot(f.in, dir) == nil {
		t.Fatal("unbound cache trusted")
	}
	if err := h.recordPreparedSnapshot(f.in, dir); err != nil {
		t.Fatal(err)
	}
	if err := h.verifyPreparedSnapshot(f.in, dir); err != nil {
		t.Fatal(err)
	}
	f.in.SnapshotId = "other"
	if h.verifyPreparedSnapshot(f.in, dir) == nil {
		t.Fatal("wrong snapshot trusted")
	}
	f.in.SnapshotId = "original"
	data := snapshotBytes()
	data[0] = 8
	sum := sha256.Sum256(data[:1024])
	copy(data[1024:], sum[:])
	_ = os.WriteFile(path, data, 0600)
	if h.verifyPreparedSnapshot(f.in, dir) == nil {
		t.Fatal("substituted valid snapshot trusted")
	}
}
func TestSpaceAndSymlinkSafety(t *testing.T) {
	h := LocalHost{Disk: Disk{Root: t.TempDir()}, FreeSpace: func(string) (uint64, error) { return 10, nil }}
	if h.space("/", 11) == nil {
		t.Fatal("accepted insufficient space")
	}
	target := filepath.Join(t.TempDir(), "snapshot")
	_ = os.WriteFile(target, snapshotBytes(), 0600)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlink privileges unavailable")
	}
	if VerifySnapshotHash(link, 4096) == nil {
		t.Fatal("followed snapshot symlink")
	}
}

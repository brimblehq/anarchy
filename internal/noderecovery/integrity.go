package noderecovery

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func Hash(data []byte) string { s := sha256.Sum256(data); return hex.EncodeToString(s[:]) }
func fileHash(path string, max int64) (string, error) {
	s, err := os.Lstat(path)
	if err != nil || !s.Mode().IsRegular() || s.Size() > max {
		return "", ErrUnsafe
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, max+1))
	if err != nil || n != s.Size() {
		return "", ErrUnsafe
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func CertificateHash(data []byte) (string, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		return "", errors.New("invalid cluster CA")
	}
	if _, err := x509.ParseCertificate(b.Bytes); err != nil {
		return "", errors.New("invalid cluster CA")
	}
	return Hash(b.Bytes), nil
}

// ValidateToken compares the exact snapshot-time representation, not a hash of
// an unrelated short/worker token. No secret is included in an error.
func ValidateToken(token, fingerprint string) error {
	if !digestID.MatchString(fingerprint) || !strings.HasPrefix(token, "K10") || strings.ContainsAny(token, "\n\r\t ") || len(token) > 4096 {
		return errors.New("matching full server token is required")
	}
	sum := Hash([]byte(strings.TrimSpace(token)))
	if subtle.ConstantTimeCompare([]byte(sum), []byte(fingerprint)) != 1 {
		return errors.New("server token does not match the selected snapshot")
	}
	return nil
}

// VerifySnapshotHash verifies the appended SHA-256 of a real etcd snapshot.
// A copied member DB has no appended hash; inspect it as a survivor, never pretend
// it is an integrity-verified snapshot or use --skip-hash-check for a backup.
func VerifySnapshotHash(path string, max int64) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ErrUnsafe
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s, err := f.Stat()
	if err != nil {
		return err
	}
	if !s.Mode().IsRegular() || s.Size() <= 32 || s.Size() > max || s.Size()%512 != 32 {
		return errors.New("unsupported or truncated etcd snapshot")
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, io.NewSectionReader(f, 0, s.Size()-32)); err != nil {
		return err
	}
	want := make([]byte, 32)
	if _, err = f.ReadAt(want, s.Size()-32); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(hash.Sum(nil), want) != 1 {
		return errors.New("etcd snapshot integrity check failed")
	}
	return nil
}

// NormalizeSnapshot supports k3s raw snapshots and bounded ZIP snapshots. Entries
// are streamed to one private output; archive names are never filesystem paths.
func NormalizeSnapshot(input, output string, max int64) error {
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	var header [4]byte
	_, _ = f.Read(header[:])
	_ = f.Close()
	if !bytes.Equal(header[:], []byte{'P', 'K', 3, 4}) {
		if err = VerifySnapshotHash(input, max); err != nil {
			return err
		}
		return copyRegular(input, output, max)
	}
	z, err := zip.OpenReader(input)
	if err != nil {
		return errors.New("invalid compressed snapshot")
	}
	defer z.Close()
	if len(z.File) == 0 || len(z.File) > 8 {
		return errors.New("unsupported snapshot archive")
	}
	var selected *zip.File
	for _, entry := range z.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		if strings.Contains(entry.Name, "\\") || strings.Contains(entry.Name, "/") || entry.Name == ".." || entry.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe snapshot archive")
		}
		if strings.HasSuffix(entry.Name, ".metadata") || strings.HasSuffix(entry.Name, ".json") {
			if entry.UncompressedSize64 > 1<<20 {
				return errors.New("oversized snapshot metadata")
			}
			continue
		}
		if selected != nil || entry.UncompressedSize64 > uint64(max) {
			return errors.New("unsupported snapshot archive")
		}
		selected = entry
	}
	if selected == nil {
		return errors.New("snapshot archive has no database")
	}
	r, err := selected.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	out, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	n, err := io.Copy(out, io.LimitReader(r, max+1))
	if err != nil || n > max {
		return errors.New("snapshot expansion exceeds limit")
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	return VerifySnapshotHash(output, max)
}
func copyRegular(source, target string, max int64) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > max {
		return errors.New("unsafe recovery file")
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	n, err := io.Copy(out, io.LimitReader(in, max+1))
	if err != nil {
		return err
	}
	if n != info.Size() {
		return errors.New("recovery file changed or exceeded its limit")
	}
	return out.Sync()
}
func copyTree(source, target string, max int64) error {
	var total int64
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, relative)
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("symlink in datastore preservation input")
		}
		if entry.IsDir() {
			return os.Mkdir(destination, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("special file in datastore")
		}
		total += info.Size()
		if total > max {
			return errors.New("datastore preservation exceeds limit")
		}
		return copyRegular(path, destination, max-total+info.Size())
	})
}

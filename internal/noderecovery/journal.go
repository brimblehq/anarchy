// Package noderecovery executes operation-bound recovery tasks. No command is
// accepted from task input: commands and filesystem paths are fixed by the executor.
package noderecovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
)

const StateDir = "/var/lib/rancher/brimble/recovery"
const HoldPath = StateDir + "/hold.json"
const K3sBlock = StateDir + "/k3s.block"

// The journal holds a task's facts and the task's own fields, so it needs more room than the facts alone.
const (
	maxFactsBytes   = 256 << 10
	maxJournalBytes = maxFactsBytes + 64<<10
)

var operationID = regexp.MustCompile(`^[a-f0-9]{24}$`)
var digestID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Journal struct {
	Released      bool            `json:"released"`
	Operation     string          `json:"operation"`
	Generation    int64           `json:"generation"`
	Machine       string          `json:"machine"`
	Sequence      uint64          `json:"sequence"`
	Task          string          `json:"task"`
	Input         string          `json:"input"`
	PlanHash      string          `json:"planHash"`
	PreparedInput string          `json:"preparedInput"`
	Action        string          `json:"action"`
	Status        string          `json:"status"`
	BootID        string          `json:"bootId"`
	Prepared      bool            `json:"prepared"`
	Held          bool            `json:"held"`
	Preserved     bool            `json:"preserved"`
	ResetStarted  bool            `json:"resetStarted"`
	ResetDone     bool            `json:"resetDone"`
	Joined        bool            `json:"joined"`
	Facts         json.RawMessage `json:"facts,omitempty"`
}

type Disk struct{ Root string }

func (d Disk) Path(name string) string { return filepath.Join(d.Root, filepath.FromSlash(name)) }
func (d Disk) PrivateDir(name string) error {
	p := d.Path(name)
	if err := os.MkdirAll(p, 0700); err != nil {
		return err
	}
	// Reject symlinks in every existing parent, including the configured state root.
	for current := p; ; current = filepath.Dir(current) {
		s, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe recovery directory")
		}
		if d.Root == "" && !secureOwner(s) {
			return errors.New("recovery directories require root ownership and private writes")
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	return os.Chmod(p, 0700)
}
func (d Disk) Write(name string, value []byte) error {
	if err := d.PrivateDir(filepath.Dir(name)); err != nil {
		return err
	}
	path := d.Path(name)
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return errors.New("unsafe recovery state file")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".recovery-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(value)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		return dir.Sync()
	}
	return nil
}
func (d Disk) Load() (*Journal, error) {
	p := d.Path(StateDir + "/journal.json")
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return &Journal{}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > maxJournalBytes {
		return nil, errors.New("unsafe recovery journal")
	}
	if d.Root == "" && (!secureOwner(info) || info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("unsafe recovery journal ownership")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var j Journal
	if err = json.Unmarshal(b, &j); err != nil {
		return nil, fmt.Errorf("invalid recovery journal")
	}
	return &j, nil
}
func (d Disk) Save(j *Journal) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	// Load refuses a larger file, so keep the last good copy instead of replacing it with one nobody can read.
	if len(b) > maxJournalBytes {
		return fmt.Errorf("recovery journal exceeds %d bytes", maxJournalBytes)
	}
	return d.Write(StateDir+"/journal.json", b)
}

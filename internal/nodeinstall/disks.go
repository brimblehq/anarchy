package nodeinstall

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	blockDevices  = "/sys/class/block"
	maxDisks      = 64
	maxDiskSerial = 64
	diskReadLimit = 2 * time.Second
)

// virtualDisks are the kernel's own block devices, which are never a provider's disk.
var virtualDisks = []string{"loop", "dm-", "ram", "zram", "sr", "md", "nbd"}

// diskReads lets one read run at a time. The kernel asks a virtio disk for its serial, so the read waits behind a
// disk that hangs and can't be cancelled; later samples must not pile up behind it.
var diskReads = make(chan struct{}, 1)

// diskStatus returns the disks and whether they are unknown. When a disk can't be read none are sent: a list with one
// missing would look as if that disk had been detached.
func (i Installer) diskStatus(ctx context.Context) ([]*nodepb.BlockDisk, bool) {
	ctx, cancel := context.WithTimeout(ctx, diskReadLimit)
	defer cancel()
	select {
	case diskReads <- struct{}{}:
	case <-ctx.Done():
		return nil, true
	}
	type result struct {
		disks []*nodepb.BlockDisk
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-diskReads }()
		disks, err := i.blockDisks()
		done <- result{disks, err}
	}()
	select {
	case read := <-done:
		return read.disks, read.err != nil
	case <-ctx.Done():
		return nil, true
	}
}

// blockDisks lists every whole disk that has a serial.
func (i Installer) blockDisks() ([]*nodepb.BlockDisk, error) {
	root := i.Files.Path(blockDevices)
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var disks []*nodepb.BlockDisk
	for _, entry := range entries {
		if slices.ContainsFunc(virtualDisks, func(prefix string) bool { return strings.HasPrefix(entry.Name(), prefix) }) {
			continue
		}
		// The entries are symlinks to the devices; reading a file below one follows it.
		dir := filepath.Join(root, entry.Name())
		disk, err := readDisk(dir)
		if err != nil {
			// A disk detached during the read can fail in other ways than "not found".
			if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if disk == nil {
			continue
		}
		if len(disks) == maxDisks {
			return nil, fmt.Errorf("more than %d disks", maxDisks)
		}
		disks = append(disks, disk)
	}
	slices.SortFunc(disks, func(a, b *nodepb.BlockDisk) int { return strings.Compare(a.GetSerial(), b.GetSerial()) })
	return disks, nil
}

// readDisk returns nil for a partition, a disk without a serial and a disk that is gone.
func readDisk(dir string) (*nodepb.BlockDisk, error) {
	if _, err := os.Stat(filepath.Join(dir, "partition")); err == nil {
		return nil, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	serial := ""
	// virtio disks have the serial themselves, others have it on their device.
	for _, name := range []string{"serial", "device/serial"} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if serial = strings.Trim(string(data), "\x00 \t\r\n"); serial != "" {
			break
		}
	}
	if serial == "" {
		return nil, nil
	}
	// A report with invalid text can't be sent at all, which would cost the whole heartbeat.
	if len(serial) > maxDiskSerial || !utf8.ValidString(serial) {
		return nil, fmt.Errorf("unusable disk serial")
	}
	data, err := os.ReadFile(filepath.Join(dir, "size"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The kernel counts in 512-byte sectors, whatever the disk's own sector size is.
	sectors, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || sectors < 0 || sectors > math.MaxInt64/512 {
		return nil, fmt.Errorf("invalid disk size")
	}
	return &nodepb.BlockDisk{Serial: serial, SizeBytes: sectors * 512}, nil
}

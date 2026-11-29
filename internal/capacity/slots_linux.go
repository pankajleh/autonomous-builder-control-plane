//go:build linux

package capacity

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	// maxLockTableBytes bounds one read of the kernel's lock table.
	maxLockTableBytes = 8 << 20
	// maxHolderDescriptors bounds the descriptors of one holder looked at when a lock's device must be confirmed.
	maxHolderDescriptors = 4096
)

// HeldSlots answers how many of the run slot files at paths are held now, each by an exclusive flock as a run holds
// its slot, and by which processes (GET /v1/capacity, docs/plans/capacity-read.md). It reads the kernel's lock table,
// /proc/locks, and stats the slot files: it takes no lock, opens no slot file and creates nothing. A slot file not made
// yet is free.
func HeldSlots(paths []string) (int, map[int]bool, error) {
	return heldSlots(paths, "/proc/locks", "/proc")
}

// flockHeld is one granted flock in the lock table: its holder and its file's device and inode.
type flockHeld struct {
	pid          int
	major, minor uint64
	inode        uint64
}

func heldSlots(paths []string, lockTable, procRoot string) (int, map[int]bool, error) {
	locks, err := readFlocks(lockTable)
	if err != nil {
		return 0, nil, err
	}
	held, holders := 0, map[int]bool{}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, nil, fmt.Errorf("read a run slot: %w", err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || !ok {
			return 0, nil, errors.New("a run slot is not a regular file")
		}
		device := uint64(stat.Dev)
		for _, lock := range locks {
			if lock.inode != stat.Ino {
				continue
			}
			// The table names a file by its filesystem's device; most filesystems give stat the same device. One that
			// does not (btrfs, some overlays) is confirmed by the holder's own descriptor of the slot file.
			if (lock.major == deviceMajor(device) && lock.minor == deviceMinor(device)) || holdsFlockOn(procRoot, lock.pid, stat) {
				held++
				holders[lock.pid] = true
				break
			}
		}
	}
	return held, holders, nil
}

// readFlocks reads the granted exclusive flocks of the lock table. A request still waiting ("->") is not a lock held.
func readFlocks(path string) ([]flockHeld, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read the lock table: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxLockTableBytes+1))
	if err != nil || len(data) > maxLockTableBytes {
		return nil, errors.New("read the lock table: unreadable or too large")
	}
	var locks []flockHeld
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		// "1: FLOCK  ADVISORY  WRITE 1234 fe:00:5678 0 EOF": the holder, then major:minor (hex) and inode (decimal).
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 || fields[1] != "FLOCK" || fields[3] != "WRITE" {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[4])
		parts := strings.Split(fields[5], ":")
		if pidErr != nil || len(parts) != 3 {
			return nil, errors.New("read the lock table: a flock line does not parse")
		}
		major, majorErr := strconv.ParseUint(parts[0], 16, 32)
		minor, minorErr := strconv.ParseUint(parts[1], 16, 32)
		inode, inodeErr := strconv.ParseUint(parts[2], 10, 64)
		if majorErr != nil || minorErr != nil || inodeErr != nil {
			return nil, errors.New("read the lock table: a flock line does not parse")
		}
		locks = append(locks, flockHeld{pid: pid, major: major, minor: minor, inode: inode})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read the lock table: %w", err)
	}
	return locks, nil
}

// holdsFlockOn reports whether process pid has a descriptor of the file stat names that holds an exclusive flock, by
// its /proc fdinfo; it only reads.
func holdsFlockOn(procRoot string, pid int, stat *syscall.Stat_t) bool {
	if pid <= 0 {
		return false
	}
	process := filepath.Join(procRoot, strconv.Itoa(pid))
	directory, err := os.Open(filepath.Join(process, "fd"))
	if err != nil {
		return false
	}
	descriptors, err := directory.Readdirnames(maxHolderDescriptors)
	directory.Close()
	if err != nil {
		return false
	}
	for _, descriptor := range descriptors {
		info, err := os.Stat(filepath.Join(process, "fd", descriptor))
		if err != nil {
			continue
		}
		target, ok := info.Sys().(*syscall.Stat_t)
		if !ok || target.Dev != stat.Dev || target.Ino != stat.Ino {
			continue
		}
		fdinfo, err := os.ReadFile(filepath.Join(process, "fdinfo", descriptor))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(fdinfo), "\n") {
			if fields := strings.Fields(line); len(fields) >= 5 && fields[0] == "lock:" && fields[2] == "FLOCK" && fields[4] == "WRITE" {
				return true
			}
		}
	}
	return false
}

// deviceMajor and deviceMinor split a stat device number as the C library's major() and minor() do.
func deviceMajor(device uint64) uint64 { return (device>>8)&0xfff | (device>>32)&0xfffff000 }
func deviceMinor(device uint64) uint64 { return device&0xff | (device>>12)&0xffffff00 }

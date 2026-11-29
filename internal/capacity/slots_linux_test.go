//go:build linux

package capacity

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

func slotFiles(t *testing.T, count int) []string {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "abcp-ralphex-slots")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, count)
	for index := 0; index < count; index++ {
		paths = append(paths, filepath.Join(directory, fmt.Sprintf("slot-%d.lock", index)))
	}
	return paths
}

// openSlot makes a slot file as a run does and answers its descriptor, flocked when lock is true.
func openSlot(t *testing.T, path string, lock bool) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	if lock {
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
	}
	return file
}

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// HeldSlots (GET /v1/capacity, docs/plans/capacity-read.md) counts the slot files flocked now, from the kernel's lock
// table, and who holds them: a slot made but not held is free, a slot not made yet is free and is not made.
func TestHeldSlotsReadsTheKernelsLockTable(t *testing.T) {
	paths := slotFiles(t, 4)
	openSlot(t, paths[0], true)
	openSlot(t, paths[1], false)
	openSlot(t, paths[2], true)
	slots, err := HeldSlots(paths)
	pid := os.Getpid()
	if want := []Slot{{true, pid}, {}, {true, pid}, {}}; err != nil || !slices.Equal(slots, want) {
		t.Fatalf("slots = %+v, %v", slots, err)
	}
	if _, err := os.Stat(paths[3]); !os.IsNotExist(err) {
		t.Fatalf("a slot not made yet was made: %v", err)
	}
	// Reading took no lock: the free slot can still be taken at once.
	free := openSlot(t, paths[1], false)
	if err := syscall.Flock(int(free.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("the free slot after the read: %v", err)
	}
	if slots, err := HeldSlots(paths); err != nil || !slots[1].Held {
		t.Fatalf("slots once the free one is taken = %+v, %v", slots, err)
	}
}

// The lock table's lines: a request still waiting ("->"), a shared flock and a POSIX lock are not a slot held. A line
// whose device is not the slot file's stat device (a filesystem such as btrfs) holds the slot only when its holder has
// a descriptor of that file with the flock, by its /proc fdinfo. A flock line that does not parse, a missing table, and
// a slot that is not a regular file give no answer.
func TestHeldSlotsLinesAndADeviceTheTableNamesOtherwise(t *testing.T) {
	paths := slotFiles(t, 4)
	openSlot(t, paths[0], false)
	openSlot(t, paths[1], false)
	openSlot(t, paths[2], true)
	openSlot(t, paths[3], false)
	pid := os.Getpid()
	table := filepath.Join(t.TempDir(), "locks")
	lines := fmt.Sprintf("1: -> FLOCK  ADVISORY  WRITE %d 00:00:%d 0 EOF\n", pid, inodeOf(t, paths[0])) +
		fmt.Sprintf("2: FLOCK  ADVISORY  READ  %d 00:00:%d 0 EOF\n", pid, inodeOf(t, paths[0])) +
		fmt.Sprintf("3: POSIX  ADVISORY  WRITE %d 00:00:%d 0 EOF\n", pid, inodeOf(t, paths[0])) +
		fmt.Sprintf("4: FLOCK  ADVISORY  WRITE %d 7f:01:%d 0 EOF\n", pid, inodeOf(t, paths[1])) +
		fmt.Sprintf("5: FLOCK  ADVISORY  WRITE %d 7f:01:%d 0 EOF\n", pid, inodeOf(t, paths[2])) +
		fmt.Sprintf("6: FLOCK  ADVISORY  WRITE %d 7f:01:%d 0 EOF\n", 0, inodeOf(t, paths[3]))
	if err := os.WriteFile(table, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	slots, err := heldSlots(paths, table, "/proc")
	if want := []Slot{{}, {}, {true, pid}, {}}; err != nil || !slices.Equal(slots, want) {
		t.Fatalf("slots = %+v, %v", slots, err)
	}
	if err := os.WriteFile(table, []byte("1: FLOCK  ADVISORY  WRITE 12 fe-00-34 0 EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := heldSlots(paths, table, "/proc"); err == nil {
		t.Fatal("a flock line that does not parse was answered")
	}
	if _, err := heldSlots(paths, filepath.Join(t.TempDir(), "none"), "/proc"); err == nil {
		t.Fatal("a missing lock table was answered")
	}
	link := slotFiles(t, 1)
	if err := os.Symlink(paths[2], link[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := HeldSlots(link); err == nil {
		t.Fatal("a slot that is a symbolic link was answered")
	}
}

// A stat device number splits into major and minor as the C library splits it, high bits included.
func TestDeviceNumbersSplitAsTheCLibrarySplitsThem(t *testing.T) {
	for _, device := range []struct{ major, minor uint64 }{{0xfe, 0}, {8, 1}, {0x103, 0x12345}, {0, 0x2c}} {
		encoded := (device.major&0xfff)<<8 | (device.major&^uint64(0xfff))<<32 | device.minor&0xff | (device.minor&^uint64(0xff))<<12
		if deviceMajor(encoded) != device.major || deviceMinor(encoded) != device.minor {
			t.Fatalf("%x:%x split as %x:%x", device.major, device.minor, deviceMajor(encoded), deviceMinor(encoded))
		}
	}
}

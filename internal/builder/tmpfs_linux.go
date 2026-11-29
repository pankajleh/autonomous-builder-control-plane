//go:build linux

package builder

import (
	"fmt"
	"syscall"
)

// tmpfsMagic is TMPFS_MAGIC (linux/magic.h).
const tmpfsMagic = 0x01021994

// requireTmpfs refuses a runtime folder that is not tmpfs: the lane's sign-in is made there, and must go with a reboot.
func requireTmpfs(path string) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return fmt.Errorf("statfs %s: %w", path, err)
	}
	if int64(stat.Type) != tmpfsMagic {
		return fmt.Errorf("the runtime folder %s is not tmpfs: the lane's sign-in is made there", path)
	}
	return nil
}

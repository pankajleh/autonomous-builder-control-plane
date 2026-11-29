//go:build !linux

package capacity

import "errors"

// HeldSlots reads the kernel's lock table, which only Linux has.
func HeldSlots([]string) (int, map[int]bool, error) {
	return 0, nil, errors.New("run slots are read only on Linux")
}

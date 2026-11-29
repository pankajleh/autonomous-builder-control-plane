//go:build !linux

package capacity

import "errors"

// HeldSlots reads the kernel's lock table, which only Linux has.
func HeldSlots([]string) ([]Slot, error) {
	return nil, errors.New("run slots are read only on Linux")
}

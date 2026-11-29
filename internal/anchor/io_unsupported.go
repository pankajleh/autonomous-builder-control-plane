//go:build !linux

package anchor

import "errors"

var errUnsupported = errors.New("service root relocation is supported on Linux only")

// InProgress cannot see a relocation here; nothing that keeps anchors opens on this platform either.
func InProgress(int) error { return nil }

func ReadFile(string, int64) ([]byte, error)     { return nil, errUnsupported }
func Xattr(string, string) ([]byte, bool, error) { return nil, false, errUnsupported }

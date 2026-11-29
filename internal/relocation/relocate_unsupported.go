//go:build !linux

package relocation

import "errors"

var errUnsupported = errors.New("service root relocation is supported on Linux only")

// WriteManifest needs Linux: the anchors it records are Linux devices, inodes and extended attributes.
func WriteManifest(Options) (Summary, error) { return Summary{}, errUnsupported }

// Relocate needs Linux, as WriteManifest does.
func Relocate(Options) (Summary, error) { return Summary{}, errUnsupported }

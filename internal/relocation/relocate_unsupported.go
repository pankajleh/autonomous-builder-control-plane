//go:build !linux

package relocation

import "errors"

var errUnsupported = errors.New("service root relocation is supported on Linux only")

// WriteManifest needs Linux: the anchors it records are Linux devices, inodes and extended attributes.
func WriteManifest(Options) (Summary, error) { return Summary{}, errUnsupported }

// Relocate needs Linux, as WriteManifest does.
func Relocate(Options) (Summary, error) { return Summary{}, errUnsupported }

// WriteProofSheet needs Linux, as WriteManifest does.
func WriteProofSheet(Options) (Summary, error) { return Summary{}, errUnsupported }

// RelocateProviderProofs needs Linux, as Relocate does.
func RelocateProviderProofs(Options) (Summary, error) { return Summary{}, errUnsupported }

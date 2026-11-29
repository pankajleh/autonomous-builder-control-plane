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

// ProofTranslation is one relocate-provider-proofs record of a service root's relocation ledger, checked.
type ProofTranslation struct {
	Sequence int
	TranslationV1
}

// ProviderProofTranslations needs Linux: there is no relocation ledger elsewhere, and a reader accepts nothing by it.
func ProviderProofTranslations(string) ([]ProofTranslation, error) { return nil, errUnsupported }

// TranslatedRuns counts every run as translated where the ledger cannot be read, as on Linux.
func TranslatedRuns(string) (func(run string) bool, error) {
	return func(string) bool { return true }, errUnsupported
}

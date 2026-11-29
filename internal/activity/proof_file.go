package activity

import (
	"os"
	"path/filepath"
)

// ProviderProofFile is one run's provider proof and the Ralphex progress file it names, as relocate-manifest found them
// where the manifest was made (docs/plans/relocate-provider-proofs.md). The progress file is in the run's worktree
// repository, outside the service root, so no anchor covers it; its identity (generationFileID: device, inode, birth time
// and inode generation) changes with any copy, and relocate translates the proof with this record.
type ProviderProofFile struct {
	RunID string `json:"run_id"`
	// Path is the progress file the collector compares the proof with: <worktree repository>/.ralphex/progress/<the one
	// file of the proof's session>.
	Path string `json:"path"`
	// ProofFileIdentity is the file identity the run's last provider proof records.
	ProofFileIdentity string `json:"proof_file_identity"`
	// FileIdentity is the identity the file at Path had.
	FileIdentity string `json:"file_identity"`
	// Size is the file's size there, and SHA256 the digest of those Size bytes: a copy must begin with exactly them, the
	// bytes after the last proof included, which no proof covers.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// PrefixMatches is whether the file began with what each of the run's proofs of that file recorded: its first Size
	// bytes hashed to the proof's PrefixDigest.
	PrefixMatches bool `json:"prefix_matches"`
}

// Holds reports whether the proof held where it was recorded: it named the file at Path, and that file began with what it
// recorded. A proof that did not hold failed there; relocate leaves it as it is, so it fails the same way here.
func (p ProviderProofFile) Holds() bool {
	return p.FileIdentity == p.ProofFileIdentity && p.PrefixMatches
}

// LogPath is run's activity log in the store of the service root serviceRoot.
func LogPath(serviceRoot, run string) string {
	return filepath.Join(serviceRoot, "activity", digest([]byte(run))+".jsonl")
}

// ProgressSession is the session digest a provider proof records for the Ralphex progress file at path. It only reads.
func ProgressSession(path string) string { return sourceID(sessionID(path)) }

// ProgressFileIdentity is the identity a provider proof records for an open progress file (generationFileID), "" where
// the filesystem gives none. It only reads.
func ProgressFileIdentity(file *os.File) string { return generationFileID(file) }

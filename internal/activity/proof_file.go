package activity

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
	// Size is the file's size there.
	Size int64 `json:"size"`
	// PrefixMatches is whether the file began with what each of the run's proofs of that file recorded: its first Size
	// bytes hashed to the proof's PrefixDigest.
	PrefixMatches bool `json:"prefix_matches"`
}

// Holds reports whether the proof held where it was recorded: it named the file at Path, and that file began with what it
// recorded. A proof that did not hold failed there; relocate leaves it as it is, so it fails the same way here.
func (p ProviderProofFile) Holds() bool {
	return p.FileIdentity == p.ProofFileIdentity && p.PrefixMatches
}

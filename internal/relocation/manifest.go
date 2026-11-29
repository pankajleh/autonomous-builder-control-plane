// Package relocation moves a service root to another disk (docs/plans/relocate-service-root.md). relocate-manifest,
// run where the root's anchors were written with its ABCP stopped, records every object the anchors and the catalog
// cover; relocate, run where the root was copied to, checks the copy against that record and rewrites every anchor
// for the objects' new devices and inodes, all or nothing, then records the move in the root's relocation ledger.
package relocation

import (
	"errors"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
)

const (
	ManifestKind = "ServiceRootRelocationManifestV1"
	RecordKind   = "ServiceRootRelocationV1"
	PendingKind  = "ServiceRootRelocationPendingV1"
	// ManifestSchemaVersion 2 lists the provider proofs' progress files (docs/plans/relocate-provider-proofs.md). A
	// version 1 manifest did not, and is refused: relocating with it would leave every proof naming the old disk's file.
	ManifestSchemaVersion = 2
	// SheetKind is provider-proof-sheet's output: what a version 2 manifest lists of the provider proofs, made where the
	// root's proofs were written, for a root relocated with a version 1 manifest (relocate-provider-proofs).
	SheetKind = "ServiceRootProviderProofSheetV1"
	// TranslationKind is the manifest relocate-provider-proofs writes of the root as it stands, in relocation/, to check
	// its own record against, as relocate checks its record against the manifest it was given.
	TranslationKind = "ServiceRootProviderProofTranslationV1"

	// MaxManifestBytes bounds a manifest read back from disk.
	MaxManifestBytes = 512 << 20
	// MaxObjects bounds the objects one manifest may list.
	MaxObjects = 4_000_000

	NamespaceServiceRoot = "service-root"
	NamespaceRunLedger   = "run-ledger"

	TypeDirectory = "directory"
	TypeFile      = "file"
)

var (
	// ErrRefused is a relocation or manifest that was refused before anything was written.
	ErrRefused = errors.New("refused")
	// ErrNothingToRelocate is a root still on the disk its anchors were written on.
	ErrNothingToRelocate = errors.New("the service root is still where its anchors were written: nothing to relocate")
	// ErrUndone is a relocation whose check failed after the swap; every anchor was put back as it was copied.
	ErrUndone = errors.New("the relocated root did not open as ABCP opens it, so every anchor was put back as copied")
	// ErrNothingToTranslate is a relocated root whose provider proofs already name their progress files here.
	ErrNothingToTranslate = errors.New("every provider proof the sheet lists already names its progress file here: nothing to translate")
)

// Manifest is everything relocate checks a moved root against.
type Manifest struct {
	Kind          string             `json:"kind"`
	SchemaVersion int                `json:"schema_version"`
	CreatedAt     string             `json:"created_at"`
	ServiceRoot   string             `json:"service_root"`
	Root          anchor.Identity    `json:"root"`
	UID           int                `json:"uid"`
	BootID        string             `json:"boot_id"`
	Command       []string           `json:"command"`
	Namespaces    []Namespace        `json:"namespaces"`
	TopLevel      []Entry            `json:"top_level"`
	Objects       []Object           `json:"objects"`
	Anchors       []Anchor           `json:"anchors"`
	Identities    []RecordedIdentity `json:"identities"`
	Heads         []Head             `json:"heads"`
	// ProviderProofs are the activity collector's provider proofs and the progress files they name, outside every
	// namespace (activity.ProviderProofFiles); relocate translates each that held for the copied file.
	ProviderProofs []activity.ProviderProofFile `json:"provider_proofs"`
	// Translation is, in relocate-provider-proofs' manifest only, what it translates; its record in the relocation
	// ledger carries the same.
	Translation *TranslationV1 `json:"translation,omitempty"`
}

// TranslationV1 is what relocate-provider-proofs translated, in its manifest and in its record of the relocation ledger
// (docs/plans/relocate-provider-proofs.md).
type TranslationV1 struct {
	// MoveSequence is the record of the move it puts right, the last move before it.
	MoveSequence int `json:"move_sequence"`
	// SheetSHA256 is the sheet it translated with.
	SheetSHA256 string `json:"sheet_sha256"`
	// ActivityAfter is the activity store's sequence when the move was recorded, ActivityThrough when this translation
	// was planned, with ABCP stopped: an activity event whose ordinal is above the first and at most the second was
	// recorded between the move and the translation. Both are the activity-sequence heads of the two records.
	ActivityAfter   uint64 `json:"activity_after"`
	ActivityThrough uint64 `json:"activity_through"`
	// Runs are the runs whose provider proofs it rewrote, sorted: not a run whose proof's file is no longer here
	// (not_here), nor one whose proof had failed where it was recorded and came across as it was.
	Runs []string `json:"runs"`
}

// Sheet is provider-proof-sheet's record of a root's provider proofs where they were written, with its ABCP stopped:
// exactly the provider proofs relocate-manifest lists, and the root they are of.
type Sheet struct {
	Kind           string                       `json:"kind"`
	SchemaVersion  int                          `json:"schema_version"`
	CreatedAt      string                       `json:"created_at"`
	ServiceRoot    string                       `json:"service_root"`
	Root           anchor.Identity              `json:"root"`
	UID            int                          `json:"uid"`
	BootID         string                       `json:"boot_id"`
	Command        []string                     `json:"command"`
	ProviderProofs []activity.ProviderProofFile `json:"provider_proofs"`
}

// Namespace is one anchored tree: the service root (only its anchored parts) or one registered run's ledger directory.
type Namespace struct {
	Kind  string `json:"kind"`
	Path  string `json:"path"`
	RunID string `json:"run_id,omitempty"`
}

// Object is one directory or file in a namespace. Path is relative to the namespace, "." for the namespace itself.
type Object struct {
	Namespace int               `json:"ns"`
	Path      string            `json:"path"`
	Type      string            `json:"type"`
	Mode      string            `json:"mode"`
	UID       int               `json:"uid"`
	Size      int64             `json:"size"`
	SHA256    string            `json:"sha256,omitempty"`
	Device    uint64            `json:"device"`
	Inode     uint64            `json:"inode"`
	Xattrs    map[string]string `json:"xattrs,omitempty"`
}

// Entry is one name at the top of the service root.
type Entry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Anchor is one anchor as it was written: a file's bytes, or one extended attribute.
type Anchor struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Xattr  string `json:"xattr,omitempty"`
	SHA256 string `json:"sha256"`
}

// RecordedIdentity is the identity the anchors record for one object.
type RecordedIdentity struct {
	Path   string `json:"path"`
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// Head is one chain's or journal's head.
type Head struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Options name a relocation's root and manifest and the command that asked for it.
type Options struct {
	ServiceRoot string
	Manifest    string
	// ExpectManifestSHA256 is the manifest's SHA-256 as relocate-manifest printed it, carried apart from the manifest:
	// an edited manifest is refused, even with a matching edit to the copy.
	ExpectManifestSHA256 string
	// Sheet and ExpectSheetSHA256 are relocate-provider-proofs': the sheet provider-proof-sheet wrote and its SHA-256 as
	// it printed it.
	Sheet             string
	ExpectSheetSHA256 string
	Out               string
	Command           []string
}

// Summary is what a manifest or a relocation reports.
type Summary struct {
	ServiceRoot    string
	ManifestSHA256 string
	OldRoot        anchor.Identity
	NewRoot        anchor.Identity
	Namespaces     int
	Objects        int
	Bytes          int64
	Anchors        int
	Files          int
	Attributes     int
	Sequence       int
	Recovered      string
	// ProviderProofs is how many provider proofs the manifest or sheet lists. relocate-provider-proofs also answers how
	// many of them held where they were recorded (Held), how many runs' proofs it rewrote (Translated) and how many runs
	// have no proof's file here any more (NotHere), whose proofs it leaves as they are.
	ProviderProofs int
	Held           int
	Translated     int
	NotHere        int
	SheetSHA256    string
}

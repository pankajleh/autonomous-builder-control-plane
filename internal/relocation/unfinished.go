package relocation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
)

// ErrUnfinished refuses to start ABCP on a service root with a relocation or a translation of provider proofs in
// progress (Unfinished).
var ErrUnfinished = errors.New("a relocation of this service root is unfinished (relocation/pending.json): run the same abcp relocate or abcp relocate-provider-proofs again to finish it, then start ABCP")

// Unfinished refuses a service root whose relocation folder records a relocation or a translation of provider proofs in
// progress, relocation/pending.json, at any state, for abcp serve to refuse to start on it
// (docs/plans/relocate-provider-proofs.md). Until its gate is raised (staging, prepared) nothing else keeps ABCP out, and
// a write ABCP makes then, an activity event for one, changes what the record was planned against, so the next run of
// the same command can only refuse it. A root with no relocation folder, or one whose moves all finished (no
// pending.json), is never refused. Any other error reading it refuses as itself, not as ErrUnfinished: the command did
// not stop, its record could not be read.
func Unfinished(root string) error {
	_, err := os.Lstat(filepath.Join(root, anchor.StateDirectory, "pending.json"))
	switch {
	case err == nil:
		return ErrUnfinished
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("whether a relocation of this service root is unfinished cannot be read: %w", err)
	}
}

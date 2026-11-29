//go:build linux

package preview

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/relocation"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runadmission"
)

// writeRelocationLedger writes the service root's relocation ledger as relocate and relocate-provider-proofs write it:
// each record chained to the one before, and the head naming the last.
func writeRelocationLedger(t *testing.T, root string, records []relocation.RecordV1) {
	t.Helper()
	folder := filepath.Join(root, anchor.StateDirectory)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	var history []byte
	prior := ""
	for index := range records {
		records[index].Sequence, records[index].PriorRecordSHA256 = index+1, prior
		line, _ := json.Marshal(records[index])
		history = append(append(history, line...), '\n')
		prior = digest(line)
	}
	for name, data := range map[string][]byte{"history.jsonl": history, "head": []byte(prior)} {
		if err := os.WriteFile(filepath.Join(folder, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// moveAndTranslation are a move of root, when the activity sequence was after, and the translation of its provider
// proofs, when it was through, naming runs.
func moveAndTranslation(root string, after, through uint64, runs ...string) []relocation.RecordV1 {
	old, moved := anchor.Identity{Device: 2049, Inode: 11}, anchor.Identity{Device: 66305, Inode: 12}
	sequence := func(value uint64, registry string) string {
		return fmt.Sprintf("%d:%s", value, digest([]byte(registry)))
	}
	move := relocation.RecordV1{Kind: relocation.RecordKind, SchemaVersion: 1, ServiceRoot: root, OldRoot: old, NewRoot: moved,
		Command: []string{"abcp", "relocate"}, Files: 40, Xattrs: 9,
		Heads: []anchor.Head{{Name: activity.AnchorSequence, Old: sequence(after, "old"), New: sequence(after, "moved")}}}
	translation := relocation.RecordV1{Kind: relocation.RecordKind, SchemaVersion: 1, ServiceRoot: root, OldRoot: moved, NewRoot: moved,
		Command: []string{"abcp", "relocate-provider-proofs"}, Files: 2 * len(runs),
		Heads: []anchor.Head{{Name: activity.AnchorSequence, Old: sequence(through, "moved"), New: sequence(through, "moved")}},
		Translation: &relocation.TranslationV1{MoveSequence: 1, SheetSHA256: digest([]byte("sheet")), ActivityAfter: after,
			ActivityThrough: through, Runs: runs}}
	return []relocation.RecordV1{move, translation}
}

// The provider-integrity marker the move left on a run is accepted only for a run whose proofs relocate-provider-proofs
// rewrote, only between that move and that translation, both read from the relocation ledger with its chain checked,
// and only as the collector's failed check records it. Anything else keeps the run ineligible, as before; a marker an
// operator reviewed (MarkerReviewV1) is accepted as before.
func TestARelocatedProviderIntegrityMarkerIsEligibleOnlyBetweenTheMoveAndTheTranslation(t *testing.T) {
	other := runadmission.DeriveRunID("gateway", "admit-2")
	cases := []struct {
		name  string
		setup func(t *testing.T, f *bindingFixture, marker *activity.Event)
		valid bool
	}{
		{"recorded between the move and the translation", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
		}, true},
		{"recorded at the translation's last ordinal", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 2, f.run))
		}, true},
		{"recorded after the translation", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			marker.Ordinal = 6
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
		}, false},
		{"recorded before the move", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 2, 5, f.run))
		}, false},
		// relocate-provider-proofs names neither a run whose proof's file was gone (not_here) nor one whose proof had
		// failed where it was recorded and came across as it was (internal/relocation's tests).
		{"a run the translation does not name", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, other))
		}, false},
		{"a later failure's marker of its own", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			marker.ActivityID = activity.ProviderIntegrityAfterTranslationID(f.run)
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
		}, false},
		{"another key's source", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			marker.SourceDigest = strings.Repeat("d", 64)
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
		}, false},
		{"another title", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			marker.Title = activity.BindingUnavailableTitle
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
		}, false},
		{"another step, reviewed", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			review := map[string]any{"kind": "ActivityMarkerReviewV1", "schema_version": 1, "run_id": f.run, "marker": "provider-integrity",
				"ordinal": marker.Ordinal, "step": "revalidate-binding/registration", "reason": "catalog lock busy during a Repo C deploy"}
			if err := os.Mkdir(filepath.Join(f.root, "marker-reviews"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeJSON(t, filepath.Join(f.root, "marker-reviews", f.run+".json"), review)
		}, true},
		{"another step, unreviewed and never relocated", func(t *testing.T, f *bindingFixture, marker *activity.Event) {}, false},
		{"a relocation ledger whose head is not its last record", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
			if err := os.WriteFile(filepath.Join(f.root, anchor.StateDirectory, "head"), []byte(strings.Repeat("0", 64)), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a relocation ledger whose chain is broken", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			records := moveAndTranslation(f.root, 1, 5, f.run)
			writeRelocationLedger(t, f.root, records)
			path := filepath.Join(f.root, anchor.StateDirectory, "history.jsonl")
			data, _ := os.ReadFile(path)
			lines := strings.SplitN(string(data), "\n", 2)
			edited := strings.Replace(lines[0], `"files":40`, `"files":41`, 1)
			if err := os.WriteFile(path, []byte(edited+"\n"+lines[1]), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a relocation ledger with no history", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, nil)
			if err := os.Remove(filepath.Join(f.root, anchor.StateDirectory, "history.jsonl")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.root, anchor.StateDirectory, "head"), []byte(strings.Repeat("0", 64)), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a relocation folder others can read", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
			if err := os.Chmod(filepath.Join(f.root, anchor.StateDirectory), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a translation whose ordinals are not its records' heads", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			records := moveAndTranslation(f.root, 1, 5, f.run)
			records[1].Translation.ActivityThrough = 9
			writeRelocationLedger(t, f.root, records)
		}, false},
		{"a translation naming no move", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			records := moveAndTranslation(f.root, 1, 5, f.run)
			records[0].NewRoot = records[0].OldRoot
			records[1].OldRoot, records[1].NewRoot = records[0].OldRoot, records[0].OldRoot
			writeRelocationLedger(t, f.root, records)
		}, false},
		{"a translation of another root", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			writeRelocationLedger(t, f.root, moveAndTranslation(f.root+"-elsewhere", 1, 5, f.run))
		}, false},
		{"a translation whose files are not its runs'", func(t *testing.T, f *bindingFixture, marker *activity.Event) {
			records := moveAndTranslation(f.root, 1, 5, f.run)
			records[1].Files = 4
			writeRelocationLedger(t, f.root, records)
		}, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newBindingFixture(t)
			checkpoint := f.events.page.Events[0]
			// The marker exactly as the collector records it for a batch's failed check (activity's unknown).
			marker := activity.Event{SchemaVersion: "ActivityEventV1", RunID: f.run, Ordinal: 2, ActivityID: activity.ProviderIntegrityID(f.run),
				OccurredAt: checkpoint.OccurredAt, ObservedAt: checkpoint.ObservedAt, AuthorityLevel: "PROVIDER_DETAIL", Category: "WARNING",
				Status: "UNKNOWN", Title: activity.ProviderIntegrityTitle, SourceKind: "RALPHEX_PROGRESS", SourceDigest: activity.ProviderIntegritySource(f.run)}
			test.setup(t, f, &marker)
			f.events.page.Events = []activity.Event{checkpoint, marker}
			_, err := f.resolver().Resolve(context.Background(), f.run, checkpoint.ActivityID)
			if (err == nil) != test.valid {
				t.Fatalf("eligibility: %v, want eligible %t", err, test.valid)
			}
		})
	}
}

// Stream B, review 2: a translated run's later failure is a marker of its own, so a review must be able to name it,
// under the same step rule as the run's first marker; otherwise a run that later hit the failure reviews exist for, or
// every run once the relocation ledger did not check, could never be reviewed.
func TestAReviewNamesATranslatedRunsLaterMarkerUnderTheSameStepRule(t *testing.T) {
	cases := []struct {
		name   string
		marker string // the marker recorded: "first" or "later"
		review map[string]any
		ledger string // "translated", "broken" or ""
		valid  bool
	}{
		{"the later marker, reviewed with the allowed step", "later", map[string]any{"marker": activity.ProviderIntegrityAfterTranslation}, "translated", true},
		{"the later marker, reviewed with another step", "later", map[string]any{"marker": activity.ProviderIntegrityAfterTranslation, "step": "progress-before"}, "translated", false},
		{"the later marker, reviewed as the first", "later", map[string]any{"marker": "provider-integrity"}, "translated", false},
		{"the first marker, reviewed as the later", "first", map[string]any{"marker": activity.ProviderIntegrityAfterTranslation}, "", false},
		{"the later marker, unreviewed", "later", nil, "translated", false},
		{"the later marker with a ledger that does not check, reviewed", "later", map[string]any{"marker": activity.ProviderIntegrityAfterTranslation}, "broken", true},
		{"the later marker with a ledger that does not check, unreviewed", "later", nil, "broken", false},
		{"the later marker reviewed for another ordinal", "later", map[string]any{"marker": activity.ProviderIntegrityAfterTranslation, "ordinal": 3}, "translated", false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newBindingFixture(t)
			checkpoint := f.events.page.Events[0]
			marker := activity.Event{SchemaVersion: "ActivityEventV1", RunID: f.run, Ordinal: 7, ActivityID: activity.ProviderIntegrityAfterTranslationID(f.run),
				AuthorityLevel: "PROVIDER_DETAIL", Category: "WARNING", Status: "UNKNOWN", Title: activity.ProviderIntegrityTitle, SourceKind: "RALPHEX_PROGRESS",
				SourceDigest: strings.Repeat("d", 64)}
			if test.marker == "first" {
				marker.ActivityID = activity.ProviderIntegrityID(f.run)
			}
			switch test.ledger {
			case "translated":
				// The translation's window ends before the later marker: it is never the move's.
				writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
			case "broken":
				writeRelocationLedger(t, f.root, moveAndTranslation(f.root, 1, 5, f.run))
				if err := os.WriteFile(filepath.Join(f.root, anchor.StateDirectory, "head"), []byte(strings.Repeat("0", 64)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.review != nil {
				review := map[string]any{"kind": "ActivityMarkerReviewV1", "schema_version": 1, "run_id": f.run, "ordinal": marker.Ordinal,
					"step": "revalidate-binding/registration", "reason": "catalog lock busy during a Repo C deploy"}
				for key, value := range test.review {
					review[key] = value
				}
				if err := os.Mkdir(filepath.Join(f.root, "marker-reviews"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeJSON(t, filepath.Join(f.root, "marker-reviews", f.run+".json"), review)
			}
			f.events.page.Events = []activity.Event{checkpoint, marker}
			_, err := f.resolver().Resolve(context.Background(), f.run, checkpoint.ActivityID)
			if (err == nil) != test.valid {
				t.Fatalf("eligibility: %v, want eligible %t", err, test.valid)
			}
		})
	}
}

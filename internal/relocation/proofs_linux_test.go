//go:build linux

package relocation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity/activitytest"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// proofsOf answers the provider proofs' progress files the collector finds in the root as it stands.
func proofsOf(t *testing.T, root string) []activity.ProviderProofFile {
	t.Helper()
	_, runs, err := planAll(root, &liveTranslator{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	proofs, err := activity.ProviderProofFiles(root, byRunID(runs))
	if err != nil {
		t.Fatal(err)
	}
	return proofs
}

func (f *fixture) readManifest(t *testing.T) Manifest {
	t.Helper()
	manifest, _, err := readManifest(f.manifest)
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

// rewriteManifest replaces the manifest with edit applied, as a manifest the test prints the digest of.
func (f *fixture) rewriteManifest(t *testing.T, edit func(*Manifest)) {
	t.Helper()
	var manifest Manifest
	data, _ := os.ReadFile(f.manifest)
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	edit(&manifest)
	data, _ = json.Marshal(manifest)
	if err := os.Remove(f.manifest); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.manifest, string(data)+"\n")
}

func (f *fixture) activityLog(run string) string {
	return filepath.Join(f.root, "activity", digestText(run)+".jsonl")
}

func TestTheManifestListsEachProviderProofsProgressFile(t *testing.T) {
	f := buildFixture(t)
	summary := f.writeManifest(t)
	manifest := f.readManifest(t)
	if manifest.SchemaVersion != ManifestSchemaVersion || summary.ProviderProofs != 1 || len(manifest.ProviderProofs) != 1 {
		t.Fatalf("manifest version %d lists %+v (summary %d)", manifest.SchemaVersion, manifest.ProviderProofs, summary.ProviderProofs)
	}
	entry := manifest.ProviderProofs[0]
	info, _ := os.Stat(f.progress)
	if entry.RunID != f.runs[0] || entry.Path != f.progress || entry.Size != info.Size() || !entry.Holds() || len(entry.FileIdentity) != 64 {
		t.Fatalf("the listed proof %+v", entry)
	}
	log, _ := os.ReadFile(f.activityLog(f.runs[0]))
	if strings.Count(string(log), `"file_identity":"`+entry.ProofFileIdentity+`"`) != 2 {
		t.Fatal("the entry is not the identity both of the run's proofs record")
	}
	// The progress file is outside every namespace: the manifest lists no object or identity of it.
	for _, object := range manifest.Objects {
		if strings.Contains(objectPath(manifest.Namespaces, object), "/.ralphex/") {
			t.Fatal("the manifest holds the progress file as an object:", object.Path)
		}
	}
}

func TestRelocateTranslatesAProviderProofForTheCopiedProgressFile(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	manifest := f.readManifest(t)
	recorded := manifest.ProviderProofs[0]
	f.move(t)
	if err := verify(f.root, manifest.ProviderProofs); err == nil {
		t.Fatal("a copied root checked before it was relocated")
	}
	summary, err := Relocate(f.options())
	if err != nil {
		t.Fatal(err)
	}
	if summary.ProviderProofs != 1 {
		t.Fatalf("summary %+v", summary)
	}
	// The store opens the log through its own checks, and the proof holds for the copied file as the collector checks it.
	if err := verify(f.root, manifest.ProviderProofs); err != nil {
		t.Fatal("the relocated proof:", err)
	}
	log, _ := os.ReadFile(f.activityLog(f.runs[0]))
	if strings.Contains(string(log), recorded.ProofFileIdentity) {
		t.Fatal("a proof still names the old disk's progress file")
	}
	here := proofsOf(t, f.root)
	if len(here) != 1 || !here[0].Holds() || here[0].FileIdentity == recorded.FileIdentity || here[0].Path != recorded.Path ||
		strings.Count(string(log), `"file_identity":"`+here[0].FileIdentity+`"`) != 2 {
		t.Fatalf("after the move the collector finds %+v", here)
	}
	// The second run has no proof: its log changed only as every log does (its registration).
	if strings.Contains(func() string { data, _ := os.ReadFile(f.activityLog(f.runs[1])); return string(data) }(), `"provider"`) {
		t.Fatal("a run with no proof holds one after the move")
	}
	if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(f.base, "second.json")}); err != nil {
		t.Fatal("the relocated root's own manifest:", err)
	}
}

func TestRelocateRefusesAProofThatDoesNotMatchTheCopy(t *testing.T) {
	cases := []struct {
		name   string
		damage func(t *testing.T, f *fixture)
		want   string
	}{
		{"a mismatching identity", func(t *testing.T, f *fixture) {
			f.rewriteManifest(t, func(m *Manifest) {
				m.ProviderProofs[0].ProofFileIdentity, m.ProviderProofs[0].FileIdentity = digestText("another file"), digestText("another file")
			})
		}, "names neither"},
		{"a changed prefix", func(t *testing.T, f *fixture) {
			data, _ := os.ReadFile(f.progress)
			data[2] ^= 1
			writeFile(t, f.progress, string(data))
		}, "does not begin here"},
		{"a shorter copy", func(t *testing.T, f *fixture) {
			info, _ := os.Stat(f.progress)
			if err := os.Truncate(f.progress, info.Size()-1); err != nil {
				t.Fatal(err)
			}
		}, "fewer than"},
		{"a progress file not copied", func(t *testing.T, f *fixture) {
			if err := os.Remove(f.progress); err != nil {
				t.Fatal(err)
			}
		}, "copy the run's folder"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			f.move(t)
			test.damage(t, f)
			before := snapshot(t, f.runtime)
			_, err := Relocate(f.options())
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), f.runs[0]) {
				t.Fatalf("relocate = %v, want a refusal naming run %s and %q", err, f.runs[0], test.want)
			}
			sameSnapshot(t, before, snapshot(t, f.runtime))
			if present, _, _ := exists(pendingPath(f.root)); present {
				t.Fatal("a refused relocation left a pending record")
			}
		})
	}
	// Stream B's probe of #214: bytes after the last proof, changed in the copy at the same length.
	t.Run("bytes after the last proof changed", func(t *testing.T) {
		f := buildFixture(t)
		appendFile(t, f.progress, "twelve bytes")
		f.writeManifest(t)
		f.move(t)
		data, _ := os.ReadFile(f.progress)
		data[len(data)-1] ^= 1
		writeFile(t, f.progress, string(data))
		before := snapshot(t, f.runtime)
		if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "does not begin here with the") ||
			!strings.Contains(err.Error(), f.runs[0]) {
			t.Fatal("relocate with a changed tail after the last proof:", err)
		}
		sameSnapshot(t, before, snapshot(t, f.runtime))
	})
	t.Run("a manifest from before proofs were listed", func(t *testing.T) {
		f := buildFixture(t)
		f.writeManifest(t)
		f.rewriteManifest(t, func(m *Manifest) { m.SchemaVersion, m.ProviderProofs = 1, nil })
		f.move(t)
		if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "version 1") {
			t.Fatal("relocate with a version 1 manifest:", err)
		}
	})
}

// A run whose progress file is gone where the manifest is made gets no entry, and relocate writes its proofs as they are.
func TestAProofWhoseFileIsGoneIsNotListedAndComesAcrossAsItIs(t *testing.T) {
	f := buildFixture(t)
	if err := os.RemoveAll(filepath.Dir(f.progress)); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(f.activityLog(f.runs[0]))
	var proof struct {
		Provider struct {
			FileIdentity string `json:"file_identity"`
		} `json:"provider"`
	}
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &proof); err != nil || proof.Provider.FileIdentity == "" {
		t.Fatal("the fixture's last record is not a provider proof:", err)
	}
	f.writeManifest(t)
	if proofs := f.readManifest(t).ProviderProofs; len(proofs) != 0 {
		t.Fatal("a proof whose file is gone was listed:", proofs)
	}
	f.move(t)
	if _, err := Relocate(f.options()); err != nil {
		t.Fatal(err)
	}
	if err := opens(f.root); err != nil {
		t.Fatal(err)
	}
	moved, _ := os.ReadFile(f.activityLog(f.runs[0]))
	if strings.Count(string(moved), proof.Provider.FileIdentity) != 2 {
		t.Fatal("the proofs of a run with no entry did not come across as they were")
	}
}

// relocatedWithoutProofs is the live host's state: the root moved with a manifest that listed no provider proof, so its
// proofs still name the old disk's progress file. The sheet was made where it was moved from, before the move.
func relocatedWithoutProofs(t *testing.T) (*fixture, string, Summary) {
	t.Helper()
	return relocatedWithoutProofsAfter(t, nil)
}

// relocatedWithoutProofsAfter is relocatedWithoutProofs with prepare run on the old root before the sheet is made.
func relocatedWithoutProofsAfter(t *testing.T, prepare func(*fixture)) (*fixture, string, Summary) {
	t.Helper()
	f := buildFixture(t)
	if prepare != nil {
		prepare(f)
	}
	sheet := filepath.Join(f.base, "sheet.json")
	written, err := WriteProofSheet(Options{ServiceRoot: f.root, Out: sheet, Command: []string{"abcp", "provider-proof-sheet"}})
	if err != nil {
		t.Fatal(err)
	}
	f.writeManifest(t)
	f.rewriteManifest(t, func(m *Manifest) { m.ProviderProofs = []activity.ProviderProofFile{} })
	f.move(t)
	if _, err := Relocate(f.options()); err != nil {
		t.Fatal(err)
	}
	return f, sheet, written
}

func (f *fixture) proofOptions(sheet, digest string) Options {
	return Options{ServiceRoot: f.root, Sheet: sheet, ExpectSheetSHA256: digest, Command: []string{"abcp", "relocate-provider-proofs"}}
}

func TestTheSheetListsExactlyWhatTheManifestLists(t *testing.T) {
	f := buildFixture(t)
	sheetPath := filepath.Join(f.base, "sheet.json")
	summary, err := WriteProofSheet(Options{ServiceRoot: f.root, Out: sheetPath})
	if err != nil {
		t.Fatal(err)
	}
	sheet, data, err := readSheet(sheetPath)
	if err != nil || sha256Hex(data) != summary.SheetSHA256 || summary.ProviderProofs != 1 {
		t.Fatal(sheet, summary, err)
	}
	f.writeManifest(t)
	manifest := f.readManifest(t)
	if len(sheet.ProviderProofs) != len(manifest.ProviderProofs) || sheet.ProviderProofs[0] != manifest.ProviderProofs[0] || sheet.Root != manifest.Root {
		t.Fatalf("sheet %+v, manifest %+v", sheet.ProviderProofs, manifest.ProviderProofs)
	}
	if info, err := os.Stat(sheetPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("the sheet is not a protected file", info, err)
	}
	if _, err := WriteProofSheet(Options{ServiceRoot: f.root, Out: sheetPath}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "already exists") {
		t.Fatal("a second sheet over the first:", err)
	}
}

func TestTheOneOffTranslatesAnAlreadyRelocatedRootAndASecondRunChangesNothing(t *testing.T) {
	f, sheet, written := relocatedWithoutProofs(t)
	sheetData, _ := os.ReadFile(sheet)
	listed, _, _ := readSheet(sheet)
	// As on the live host: the copied proof fails the collector's check, so the run gets a provider-integrity marker.
	if err := verify(f.root, listed.ProviderProofs); err == nil {
		t.Fatal("the untranslated proof checked against the copied file")
	}
	before := snapshot(t, f.runtime)
	summary, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256))
	if err != nil {
		t.Fatal(err)
	}
	if summary.ProviderProofs != 1 || summary.Held != 1 || summary.Translated != 1 || summary.NotHere != 0 || summary.Sequence != 2 ||
		summary.Files != 2 || summary.SheetSHA256 != sha256Hex(sheetData) {
		t.Fatalf("summary %+v", summary)
	}
	if err := verify(f.root, listed.ProviderProofs); err != nil {
		t.Fatal("the translated proof:", err)
	}
	// Only the run's activity log and its anchor were rewritten; every other object is as it was, inode included.
	after := snapshot(t, f.runtime)
	log := f.activityLog(f.runs[0])
	for path, value := range before {
		if after[path] != value && path != log && path != log+".anchor.json" {
			t.Fatalf("%s changed:\n before %s\n after  %s", path, value, after[path])
		}
	}
	if after[log] == before[log] || after[log+".anchor.json"] == before[log+".anchor.json"] || len(after) != len(before) {
		t.Fatal("the log and its anchor were not rewritten, or objects appeared")
	}
	records, err := History(f.root)
	if err != nil || len(records) != 2 {
		t.Fatal(records, err)
	}
	record := records[1]
	if record.Command[1] != "relocate-provider-proofs" || record.OldRoot != record.NewRoot || record.Files != 2 || record.Xattrs != 0 ||
		record.ManifestSHA256 != summary.ManifestSHA256 {
		t.Fatalf("record %+v", record)
	}
	kept, err := readKeptTranslation(f.root, 2)
	if err != nil || kept.Kind != TranslationKind || kept.Translation == nil || kept.Translation.SheetSHA256 != written.SheetSHA256 || len(kept.Anchors) != 2 {
		t.Fatal("the translation's manifest is not kept with its record:", err)
	}
	for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root), translationPath(f.root)} {
		if present, _, _ := exists(leftover); present {
			t.Fatal("the translation left", leftover)
		}
	}
	if entries, _ := os.ReadDir(workDirectory(f.root)); len(entries) != 0 {
		t.Fatal("the translation left work files", entries)
	}
	if err := opens(f.root); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(f.base, "after.json")}); err != nil {
		t.Fatal("the translated root's own manifest:", err)
	}

	// A second run changes nothing and records nothing.
	again := snapshot(t, f.runtime)
	history, _ := os.ReadFile(filepath.Join(stateDirectory(f.root), "history.jsonl"))
	if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); !errors.Is(err, ErrNothingToTranslate) {
		t.Fatal("a second translation:", err)
	}
	sameSnapshot(t, again, snapshot(t, f.runtime))
	if now, _ := os.ReadFile(filepath.Join(stateDirectory(f.root), "history.jsonl")); string(now) != string(history) {
		t.Fatal("a second translation was recorded")
	}
}

func readKeptTranslation(root string, sequence int) (Manifest, error) {
	data, err := os.ReadFile(filepath.Join(stateDirectory(root), fmt.Sprintf("%04d.manifest.json", sequence)))
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	return manifest, json.Unmarshal(data, &manifest)
}

func TestTheOneOffRefusesWithNothingChanged(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, f *fixture, sheet string, options *Options)
		want    string
	}{
		{"another sheet's digest", func(t *testing.T, f *fixture, sheet string, options *Options) {
			options.ExpectSheetSHA256 = strings.Repeat("0", 64)
		}, "not the sheet provider-proof-sheet wrote"},
		{"no digest", func(t *testing.T, f *fixture, sheet string, options *Options) {
			options.ExpectSheetSHA256 = ""
		}, "--expect-sheet-sha256"},
		{"an edited sheet with its own digest", func(t *testing.T, f *fixture, sheet string, options *Options) {
			data, _ := os.ReadFile(sheet)
			var edited Sheet
			json.Unmarshal(data, &edited)
			edited.Root.Inode++
			data, _ = json.Marshal(edited)
			os.Remove(sheet)
			writeFile(t, sheet, string(data))
			options.ExpectSheetSHA256 = sha256Hex(data)
		}, "records no move from the sheet's root"},
		{"an unprotected sheet", func(t *testing.T, f *fixture, sheet string, options *Options) {
			if err := os.Chmod(sheet, 0o644); err != nil {
				t.Fatal(err)
			}
		}, "0600 regular file"},
		{"a running ABCP", func(t *testing.T, f *fixture, sheet string, options *Options) {
			lock, err := anchor.OpenNoFollow(filepath.Join(f.root, "activity", ".lock"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { lock.Close() })
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
		}, "an ABCP holds"},
		{"a progress file changed since", func(t *testing.T, f *fixture, sheet string, options *Options) {
			data, _ := os.ReadFile(f.progress)
			data[2] ^= 1
			writeFile(t, f.progress, string(data))
		}, "does not begin here"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f, sheet, written := relocatedWithoutProofs(t)
			options := f.proofOptions(sheet, written.SheetSHA256)
			test.prepare(t, f, sheet, &options)
			before := snapshot(t, f.runtime)
			history, _ := os.ReadFile(filepath.Join(stateDirectory(f.root), "history.jsonl"))
			_, err := RelocateProviderProofs(options)
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("relocate-provider-proofs = %v, want a refusal naming %q", err, test.want)
			}
			sameSnapshot(t, before, snapshot(t, f.runtime))
			for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root), translationPath(f.root)} {
				if present, _, _ := exists(leftover); present {
					t.Fatal("a refused translation left", leftover)
				}
			}
			if now, _ := os.ReadFile(filepath.Join(stateDirectory(f.root), "history.jsonl")); string(now) != string(history) {
				t.Fatal("a refused translation was recorded")
			}
		})
	}
	t.Run("a root never relocated", func(t *testing.T) {
		f := buildFixture(t)
		sheet := filepath.Join(f.base, "sheet.json")
		written, err := WriteProofSheet(Options{ServiceRoot: f.root, Out: sheet})
		if err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, f.runtime)
		if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not moved here") {
			t.Fatal("a root that was never relocated:", err)
		}
		sameSnapshot(t, before, snapshot(t, f.runtime))
		if _, err := os.Lstat(stateDirectory(f.root)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("a refused translation wrote relocation state")
		}
	})
}

// The sheet's size and digest of each progress file are checked, not trusted: a tail after the last proof that changed
// at the same length is refused, with nothing changed.
func TestTheOneOffRefusesAProgressFileWhoseBytesAfterTheLastProofChanged(t *testing.T) {
	f, sheet, written := relocatedWithoutProofsAfter(t, func(f *fixture) { appendFile(t, f.progress, "twelve bytes") })
	data, _ := os.ReadFile(f.progress)
	data[len(data)-1] ^= 1
	writeFile(t, f.progress, string(data))
	before := snapshot(t, f.runtime)
	if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); !errors.Is(err, ErrRefused) ||
		!strings.Contains(err.Error(), "does not begin here with the") {
		t.Fatal("the one-off with a changed tail after the last proof:", err)
	}
	sameSnapshot(t, before, snapshot(t, f.runtime))
}

// ABCP ran on the moved root before the one-off: a run forgotten since, or whose progress file is gone, has nothing to
// translate. It is counted, not refused, and the others are translated.
func TestTheOneOffCountsARunWhoseProgressFileIsGoneSinceTheMove(t *testing.T) {
	f, sheet, written := relocatedWithoutProofs(t)
	if err := os.RemoveAll(filepath.Dir(f.progress)); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, f.runtime)
	summary, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256))
	if !errors.Is(err, ErrNothingToTranslate) || summary.NotHere != 1 || summary.Translated != 0 {
		t.Fatal("a sheet whose only run's file is gone:", summary, err)
	}
	sameSnapshot(t, before, snapshot(t, f.runtime))
}

// A crash at each step of the one-off is finished by running it again, as relocate's are.
func TestACrashDuringTheOneOffIsFinishedByTheNextRun(t *testing.T) {
	for _, boundary := range []string{"translation-written", "staging-recorded", "prepared", "committed", "file-0-kept", "file-1-swapped",
		"applied", "checked", "history-written", "recorded", "ungated"} {
		t.Run(boundary, func(t *testing.T) {
			f, sheet, written := relocatedWithoutProofs(t)
			helper := exec.Command(os.Args[0], "-test.run=^TestRelocationCrashHelper$", "-test.count=1")
			helper.Env = append(os.Environ(), "ABCP_RELOCATION_CRASH_HELPER=1", "ABCP_RELOCATION_CRASH_BOUNDARY="+boundary,
				"ABCP_RELOCATION_CRASH_ROOT="+f.root, "ABCP_RELOCATION_CRASH_SHEET="+sheet)
			output, err := helper.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
				t.Fatalf("the helper did not stop at %s: %v\n%s", boundary, err, output)
			}
			if gated, _, _ := exists(applyingPath(f.root)); gated {
				if _, err := runtimecatalog.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
					t.Fatal("the catalog opened mid-translation:", err)
				}
			}
			if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); err != nil {
				t.Fatal("the next run after the crash:", err)
			}
			listed, _, _ := readSheet(sheet)
			if err := verify(f.root, listed.ProviderProofs); err != nil {
				t.Fatal(err)
			}
			records, err := History(f.root)
			if err != nil || len(records) != 2 {
				t.Fatal("the translation is recorded once:", len(records), err)
			}
			for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root), translationPath(f.root)} {
				if present, _, _ := exists(leftover); present {
					t.Fatal("left", leftover)
				}
			}
			if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); !errors.Is(err, ErrNothingToTranslate) {
				t.Fatal("a third run:", err)
			}
		})
	}
}

// crashAt runs relocate (or, with a sheet, relocate-provider-proofs) on f's root in a subprocess that ends at boundary.
func crashAt(t *testing.T, f *fixture, boundary, sheet string) {
	t.Helper()
	helper := exec.Command(os.Args[0], "-test.run=^TestRelocationCrashHelper$", "-test.count=1")
	helper.Env = append(os.Environ(), "ABCP_RELOCATION_CRASH_HELPER=1", "ABCP_RELOCATION_CRASH_BOUNDARY="+boundary,
		"ABCP_RELOCATION_CRASH_ROOT="+f.root, "ABCP_RELOCATION_CRASH_MANIFEST="+f.manifest)
	if sheet != "" {
		helper.Env = append(helper.Env, "ABCP_RELOCATION_CRASH_SHEET="+sheet)
	}
	output, err := helper.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
		t.Fatalf("the helper did not stop at %s: %v\n%s", boundary, err, output)
	}
}

// Stream B, review 2 of #214: a translation (or a relocation) that stopped before its gate leaves no gate to keep ABCP
// out, and an activity event ABCP then records changes what its record was planned against, so no run of the command
// could finish it. abcp serve refuses such a root (Unfinished) until the same command, run again, finishes it. A root
// never relocated, or whose moves and translations all finished, is never refused.
func TestARootWithAnUnfinishedRelocationIsRefusedUntilTheSameCommandFinishesIt(t *testing.T) {
	if err := Unfinished(buildFixture(t).root); err != nil {
		t.Fatal("a root never relocated:", err)
	}
	for _, boundary := range []string{"staging-recorded", "prepared"} {
		t.Run("relocate-provider-proofs at "+boundary, func(t *testing.T) {
			f, sheet, written := relocatedWithoutProofs(t)
			if err := Unfinished(f.root); err != nil {
				t.Fatal("a root relocated to the end:", err)
			}
			crashAt(t, f, boundary, sheet)
			if gated, _, _ := exists(applyingPath(f.root)); gated {
				t.Fatal("the gate is up before the commit")
			}
			if err := Unfinished(f.root); !errors.Is(err, ErrUnfinished) || !strings.Contains(err.Error(), "run the same") {
				t.Fatal("a translation stopped before its gate:", err)
			}
			if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); err != nil {
				t.Fatal("the same command run again:", err)
			}
			if err := Unfinished(f.root); err != nil {
				t.Fatal("a finished translation:", err)
			}
			if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); !errors.Is(err, ErrNothingToTranslate) {
				t.Fatal(err)
			}
			if err := Unfinished(f.root); err != nil {
				t.Fatal("a translation run again with nothing to translate:", err)
			}
		})
		t.Run("relocate at "+boundary, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			f.move(t)
			crashAt(t, f, boundary, "")
			if err := Unfinished(f.root); !errors.Is(err, ErrUnfinished) {
				t.Fatal("a relocation stopped before its gate:", err)
			}
			if _, err := Relocate(f.options()); err != nil {
				t.Fatal(err)
			}
			if err := Unfinished(f.root); err != nil {
				t.Fatal("a finished relocation:", err)
			}
		})
	}
}

// A relocation folder that cannot be read refuses as itself, not as an unfinished relocation.
func TestAnUnreadableRelocationFolderIsRefusedAsItself(t *testing.T) {
	f := buildFixture(t)
	writeFile(t, stateDirectory(f.root), "not a folder\n")
	err := Unfinished(f.root)
	if err == nil || errors.Is(err, ErrUnfinished) || !strings.Contains(err.Error(), "cannot be read") || !strings.Contains(err.Error(), "not a directory") {
		t.Fatal("an unreadable relocation folder:", err)
	}
}

// appendMarker records on run, in the moved root, a provider-integrity marker as the collector records it, with id.
func appendMarker(t *testing.T, f *fixture, run, id string) activity.Event {
	t.Helper()
	catalog, err := runtimecatalog.Open(f.root)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := catalog.ReadRun(run)
	catalog.Close()
	if err != nil {
		t.Fatal(err)
	}
	store, err := activity.OpenStore(f.root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := "2026-11-29T12:00:00Z"
	event, err := store.Append(run, registrationDigest(registration), activity.Event{SchemaVersion: "ActivityEventV1", ActivityID: id, RunID: run,
		OccurredAt: at, ObservedAt: at, AuthorityLevel: "PROVIDER_DETAIL", Category: "WARNING", Status: "UNKNOWN",
		Title: activity.ProviderIntegrityTitle, SourceKind: "RALPHEX_PROGRESS", SourceDigest: activity.ProviderIntegritySource(run)})
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// secondProof gives the second run a progress file and a proof of it, on the old root.
func secondProof(t *testing.T, f *fixture) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(f.progress), "progress-plan-b.txt")
	writeFile(t, path, "# Ralphex progress\n--- task 1 ---\nstarted b\n")
	if err := activitytest.SaveProviderProof(f.root, f.runs[1], path); err != nil {
		t.Fatal(err)
	}
	return path
}

// The one-off's record names the runs whose proofs it rewrote and the activity ordinals between the move and itself, read
// back with the ledger's chain checked: a marker the move left falls between them, a later one does not. A run whose
// file was gone (not_here), or whose proof had failed where it was recorded, is not named.
func TestTheOneOffsRecordNamesTheRunsItTranslatedAndTheOrdinalsSinceTheMove(t *testing.T) {
	t.Run("a marker between the move and the translation", func(t *testing.T) {
		f, sheet, written := relocatedWithoutProofs(t)
		left := appendMarker(t, f, f.runs[0], activity.ProviderIntegrityID(f.runs[0]))
		if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); err != nil {
			t.Fatal(err)
		}
		later := appendMarker(t, f, f.runs[0], activity.ProviderIntegrityAfterTranslationID(f.runs[0]))
		translations, err := ProviderProofTranslations(f.root)
		if err != nil || len(translations) != 1 {
			t.Fatal(translations, err)
		}
		translation := translations[0]
		if translation.Sequence != 2 || translation.MoveSequence != 1 || translation.SheetSHA256 != written.SheetSHA256 ||
			len(translation.Runs) != 1 || translation.Runs[0] != f.runs[0] {
			t.Fatalf("translation %+v", translation)
		}
		if !(translation.ActivityAfter < left.Ordinal && left.Ordinal <= translation.ActivityThrough && translation.ActivityThrough < later.Ordinal) {
			t.Fatalf("ordinals: after %d, the move's marker %d, through %d, the later marker %d", translation.ActivityAfter, left.Ordinal,
				translation.ActivityThrough, later.Ordinal)
		}
		records, _ := History(f.root)
		if records[0].Translation != nil || records[1].Translation == nil || records[1].Translation.ActivityThrough != translation.ActivityThrough {
			t.Fatal("the translation is not on its record only")
		}
		translated, err := TranslatedRuns(f.root)
		if err != nil || !translated(f.runs[0]) || translated(f.runs[1]) {
			t.Fatal("translated runs:", err)
		}
	})
	t.Run("a run whose progress file is gone since the move", func(t *testing.T) {
		var second string
		f, sheet, written := relocatedWithoutProofsAfter(t, func(f *fixture) { second = secondProof(t, f) })
		if err := os.Remove(second); err != nil {
			t.Fatal(err)
		}
		summary, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256))
		if err != nil || summary.ProviderProofs != 2 || summary.NotHere != 1 || summary.Translated != 1 {
			t.Fatal(summary, err)
		}
		translations, err := ProviderProofTranslations(f.root)
		if err != nil || len(translations) != 1 || len(translations[0].Runs) != 1 || translations[0].Runs[0] != f.runs[0] {
			t.Fatal("a not_here run is named:", translations, err)
		}
	})
	t.Run("a run whose proof came across as it was", func(t *testing.T) {
		f, sheet, written := relocatedWithoutProofsAfter(t, func(f *fixture) {
			writeFile(t, secondProof(t, f), "# Ralphex progress\n--- task 1 ---\nrewritten\n")
		})
		summary, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256))
		if err != nil || summary.ProviderProofs != 2 || summary.Held != 1 || summary.Translated != 1 || summary.NotHere != 0 {
			t.Fatal(summary, err)
		}
		translations, err := ProviderProofTranslations(f.root)
		if err != nil || len(translations) != 1 || len(translations[0].Runs) != 1 || translations[0].Runs[0] != f.runs[0] {
			t.Fatal("a run carried over as it was is named:", translations, err)
		}
	})
	t.Run("a ledger that does not check", func(t *testing.T) {
		f, sheet, written := relocatedWithoutProofs(t)
		if _, err := RelocateProviderProofs(f.proofOptions(sheet, written.SheetSHA256)); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(stateDirectory(f.root), "head"), strings.Repeat("0", 64))
		if translations, err := ProviderProofTranslations(f.root); err == nil {
			t.Fatal("a ledger whose head is not its last record:", translations)
		}
		translated, err := TranslatedRuns(f.root)
		if err == nil || !translated(f.runs[1]) || !translated("admission-never-seen") {
			t.Fatal("an unreadable ledger must count every run as translated:", err)
		}
	})
	t.Run("a root never relocated", func(t *testing.T) {
		f := buildFixture(t)
		translations, err := ProviderProofTranslations(f.root)
		translated, translatedErr := TranslatedRuns(f.root)
		if err != nil || len(translations) != 0 || translatedErr != nil || translated(f.runs[0]) {
			t.Fatal("a root never relocated:", translations, err, translatedErr)
		}
	})
}

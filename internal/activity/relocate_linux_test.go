//go:build linux

package activity

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

type movedTranslator struct{ root, old string }

func identityAt(path string) (anchor.Identity, error) {
	var stat syscall.Stat_t
	if err := syscall.Lstat(path, &stat); err != nil {
		return anchor.Identity{}, err
	}
	return anchor.Identity{Device: uint64(stat.Dev), Inode: stat.Ino}, nil
}

func (m movedTranslator) Old(path string) (anchor.Identity, error) {
	if m.old != "" && (path == m.root || strings.HasPrefix(path, m.root+"/")) {
		return identityAt(m.old + strings.TrimPrefix(path, m.root))
	}
	return identityAt(path)
}
func (m movedTranslator) New(path string) (anchor.Identity, error) { return identityAt(path) }
func (m movedTranslator) Open(path string) (*os.File, error)       { return anchor.OpenNoFollow(path) }

func copyRoot(t *testing.T, source, target string) {
	t.Helper()
	err := filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		destination := filepath.Join(target, strings.TrimPrefix(path, source))
		if info.IsDir() {
			return os.Mkdir(destination, 0o700)
		}
		in, _ := os.Open(path)
		defer in.Close()
		out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		out.Close()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func unchanged(t *testing.T, change anchor.Change) bool {
	t.Helper()
	content, err := change.Content()
	if err != nil {
		t.Fatal(err)
	}
	return anchor.SHA256(content) == change.OldSHA256
}

func applyChanges(t *testing.T, plan anchor.Plan) {
	t.Helper()
	for _, change := range plan.Changes {
		if change.Xattr != "" {
			t.Fatalf("activity keeps no extended attribute, got %s", change.Xattr)
		}
		content, err := change.Content()
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(change.Path, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(content); err != nil {
			t.Fatal(err)
		}
		file.Close()
	}
}

// A store with a provider proof in a log, a registration that changes with the move (the ledger's new inodes) and a
// sidecar runtime folder left by a stopped controller.
func TestTheActivityStoreAndSidecarsRelocate(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "service")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	old := runtimecatalog.RunRegistrationV1{Kind: "RunRegistrationV1", RunID: "run-1", AuthorityDigest: strings.Repeat("a", 64),
		LedgerGeneration: runtimecatalog.LedgerGenerationV1{Kind: "LedgerGenerationV1", ParentDevice: 1, ParentInode: 2, FileDevice: 1, FileInode: 3}}
	moved := old
	moved.LedgerGeneration.ParentInode, moved.LedgerGeneration.FileInode = 20, 30
	store, err := OpenStore(root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, title := range []string{"first <step>", "second & last"} {
		event := baseEvent("run-1", now)
		event.Category, event.Status, event.Title, event.SourceKind = "LIFECYCLE", "INFO", title, "ABCP_LEDGER"
		event.ActivityID, event.SourceDigest = identity("run-1", title), identity("source", title)
		if _, err := store.Append("run-1", jsonDigest(old), event); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.saveProof("run-1", jsonDigest(old), providerProof{Session: identity("session"), Generation: identity("generation"),
		FileIdentity: identity("progress-file"), Size: 42, PrefixDigest: identity("prefix")}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	sidecar, lease, err := newSidecarRuntime(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	lease.Close() // the controller stopped; its runtime folder stays until the next start removes it
	runs := map[string]runtimecatalog.RelocatedRun{"run-1": {Component: "run-1", Old: old, New: old}}
	plan, err := RelocationPlan(root, runs, movedTranslator{root: root}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, change := range plan.Changes {
		kinds[change.Kind] = true
		if !unchanged(t, change) {
			t.Fatalf("%s %s does not re-encode byte for byte where it was written", change.Kind, change.Path)
		}
	}
	for _, kind := range []string{AnchorWitness, AnchorRegistry, AnchorSequence, AnchorLog, AnchorLogHead, AnchorSidecar} {
		if !kinds[kind] {
			t.Fatal("no plan for", kind)
		}
	}

	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	copyRoot(t, root+".old", root)
	if s, err := OpenStore(root + "/activity"); err == nil {
		s.Close()
		t.Fatal("a copied activity store opened before it was relocated")
	}
	if err := VerifyRelocatedSidecars(root); err == nil {
		t.Fatal("a copied sidecar owner record checked before it was relocated")
	}
	runs["run-1"] = runtimecatalog.RelocatedRun{Component: "run-1", Old: old, New: moved}
	plan, err = RelocationPlan(root, runs, movedTranslator{root: root, old: root + ".old"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	applyChanges(t, plan)
	if err := VerifyRelocatedStore(root, []runtimecatalog.RunRegistrationV1{moved}, nil); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRelocatedSidecars(root); err != nil {
		t.Fatal("the relocated sidecar owner record:", err)
	}
	store, err = OpenStore(root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	proof, err := store.proof("run-1", jsonDigest(moved))
	if err != nil || proof == nil || proof.Size != 42 {
		t.Fatal("the provider proof did not come across:", proof, err)
	}
	if events, _, _, err := store.read("run-1", jsonDigest(moved), 0, 10); err != nil || len(events) != 2 || events[0].Title != "first <step>" {
		t.Fatal("the events did not come across:", events, err)
	}
	store.Close()
	if err := reconcileSidecarRuntime(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, SidecarDirectory, filepath.Base(sidecar))); !os.IsNotExist(err) {
		t.Fatal("the next start did not recognise and remove the relocated sidecar folder:", err)
	}
}

// proofFixture is a run bound as the collector binds it, with a progress file and two provider proofs of it (the second
// after the file grew), as a provider batch records them.
type proofFixture struct {
	*bindingFixture
	selected     session
	registration runtimecatalog.RunRegistrationV1
	progress     string
	runs         map[string]runtimecatalog.RelocatedRun
}

func newProofFixture(t *testing.T) *proofFixture {
	t.Helper()
	f := &proofFixture{bindingFixture: newBindingFixture(t)}
	f.selected = providerSession(t, f.bindingFixture)
	f.registration = f.catalog.runs[f.run]
	f.progress = filepath.Join(f.selected.DirPath, "progress-plan.txt")
	f.runs = map[string]runtimecatalog.RelocatedRun{f.run: {Component: f.run, Old: f.registration, New: f.registration}}
	store, err := OpenStore(f.root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first, err := progressProof(f.scope, f.selected, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.saveProof(f.run, jsonDigest(f.registration), first); err != nil {
		t.Fatal(err)
	}
	progress, err := os.OpenFile(f.progress, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	progress.WriteString("--- task 1 ---\nimplemented\n")
	progress.Close()
	second, err := progressProof(f.scope, f.selected, &first)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.saveProof(f.run, jsonDigest(f.registration), second); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *proofFixture) proof(t *testing.T) *providerProof {
	t.Helper()
	store, err := OpenStore(f.root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	proof, err := store.proof(f.run, jsonDigest(f.registration))
	if err != nil || proof == nil {
		t.Fatal("the run's provider proof:", proof, err)
	}
	return proof
}

// copyProgress gives the progress file a new identity with the same bytes, as rsync to another disk does. The old file
// is kept outside the folder, so its inode is not reused.
func (f *proofFixture) copyProgress(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(f.progress)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.progress, filepath.Join(f.repo, "progress-before-the-copy")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.progress, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func logBytes(t *testing.T, f *proofFixture) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "activity", digest([]byte(f.run))+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// relocate-manifest lists a proof's progress file; relocate rewrites every proof of it for the copied file, the log still
// opens through the store's checks, and the collector's own check against the copied file passes.
func TestAProviderProofIsListedAndTranslatedForItsCopiedProgressFile(t *testing.T) {
	f := newProofFixture(t)
	recorded := f.proof(t)
	entries, err := ProviderProofFiles(f.root, f.runs)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(f.progress)
	want := ProviderProofFile{RunID: f.run, Path: f.progress, ProofFileIdentity: recorded.FileIdentity, FileIdentity: recorded.FileIdentity,
		Size: recorded.Size, SHA256: digest(content), PrefixMatches: true}
	if len(entries) != 1 || entries[0] != want || !entries[0].Holds() {
		t.Fatalf("listed %+v, want %+v", entries, want)
	}
	plan, err := RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range plan.Changes {
		if !unchanged(t, change) {
			t.Fatalf("%s %s does not re-encode byte for byte where the proof was recorded", change.Kind, change.Path)
		}
	}

	f.copyProgress(t)
	if _, err := progressProof(f.scope, f.selected, recorded); !errors.Is(err, ErrIntegrity) {
		t.Fatal("the copied progress file passed the proof of the file it was copied from:", err)
	}
	if err := VerifyRelocatedStore(f.root, []runtimecatalog.RunRegistrationV1{f.registration}, entries); err == nil {
		t.Fatal("an untranslated proof checked against the copied file")
	}
	before := logBytes(t, f)
	plan, err = RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
	if err != nil {
		t.Fatal(err)
	}
	applyChanges(t, plan)
	after := logBytes(t, f)
	if len(after) != len(before) || string(after) == string(before) {
		t.Fatal("the log was not rewritten in place at its length")
	}
	if strings.Contains(string(after), recorded.FileIdentity) {
		t.Fatal("a proof still names the file the progress file was copied from")
	}
	translated := f.proof(t)
	if translated.FileIdentity == recorded.FileIdentity || translated.Size != recorded.Size || translated.PrefixDigest != recorded.PrefixDigest ||
		translated.Session != recorded.Session || translated.Generation != recorded.Generation {
		t.Fatalf("translated %+v from %+v", translated, recorded)
	}
	if _, err := progressProof(f.scope, f.selected, translated); err != nil {
		t.Fatal("the collector's check against the copied file:", err)
	}
	if err := VerifyRelocatedStore(f.root, []runtimecatalog.RunRegistrationV1{f.registration}, entries); err != nil {
		t.Fatal(err)
	}
	// relocate-provider-proofs run again finds the proofs translated and changes nothing.
	plan, err = RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range plan.Changes {
		if !unchanged(t, change) {
			t.Fatalf("a second translation changes %s %s", change.Kind, change.Path)
		}
	}
}

func TestATranslationRefusesAProofOrCopyThatIsNotTheRecordedOne(t *testing.T) {
	cases := []struct {
		name   string
		damage func(t *testing.T, f *proofFixture, entry *ProviderProofFile)
		want   string
	}{
		{"a mismatching identity", func(t *testing.T, f *proofFixture, entry *ProviderProofFile) {
			entry.ProofFileIdentity, entry.FileIdentity = identity("another file"), identity("another file")
		}, "names neither"},
		{"a proof that did not hold, recorded for another", func(t *testing.T, f *proofFixture, entry *ProviderProofFile) {
			entry.ProofFileIdentity, entry.PrefixMatches = identity("another file"), false
		}, "is not the one recorded"},
		{"a changed prefix", func(t *testing.T, f *proofFixture, entry *ProviderProofFile) {
			data, _ := os.ReadFile(f.progress)
			data[0] ^= 1
			if err := os.WriteFile(f.progress, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "does not begin here"},
		{"a shorter copy", func(t *testing.T, f *proofFixture, entry *ProviderProofFile) {
			if err := os.Truncate(f.progress, entry.Size-1); err != nil {
				t.Fatal(err)
			}
		}, "fewer than"},
		{"a missing progress file", func(t *testing.T, f *proofFixture, entry *ProviderProofFile) {
			if err := os.Remove(f.progress); err != nil {
				t.Fatal(err)
			}
		}, "is not here as the collector finds it"},
		{"an entry for a run with no log", func(t *testing.T, f *proofFixture, entry *ProviderProofFile) {
			entry.RunID = "admission-other"
		}, "holds no log of it"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := newProofFixture(t)
			entries, err := ProviderProofFiles(f.root, f.runs)
			if err != nil || len(entries) != 1 {
				t.Fatal(entries, err)
			}
			f.copyProgress(t)
			test.damage(t, f, &entries[0])
			before := logBytes(t, f)
			_, err = RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
			if !errors.Is(err, anchor.ErrUnexpected) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("plan = %v, want a refusal naming %q", err, test.want)
			}
			if test.name != "an entry for a run with no log" && !strings.Contains(err.Error(), f.run) {
				t.Fatal("the refusal does not name the run:", err)
			}
			if string(logBytes(t, f)) != string(before) {
				t.Fatal("a refused translation wrote the log")
			}
		})
	}
}

// The bytes after the last proof are no proof's, but the entry records them: a copy that changes them, at the same
// length, is not the file the manifest recorded (Stream B's probe of #214).
func TestATranslationRefusesACopyWhoseBytesAfterTheLastProofChanged(t *testing.T) {
	f := newProofFixture(t)
	progress, err := os.OpenFile(f.progress, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	progress.WriteString("twelve bytes")
	progress.Close()
	entries, err := ProviderProofFiles(f.root, f.runs)
	if err != nil || len(entries) != 1 || !entries[0].Holds() || entries[0].Size != f.proof(t).Size+12 {
		t.Fatal("the proof with bytes after it:", entries, err)
	}
	f.copyProgress(t)
	data, _ := os.ReadFile(f.progress)
	data[len(data)-1] ^= 1
	if err := os.WriteFile(f.progress, data, 0o600); err != nil {
		t.Fatal(err)
	}
	before := logBytes(t, f)
	_, err = RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
	if !errors.Is(err, anchor.ErrUnexpected) || !strings.Contains(err.Error(), "does not begin here with the") || !strings.Contains(err.Error(), f.run) {
		t.Fatal("a copy whose bytes after the last proof changed:", err)
	}
	if string(logBytes(t, f)) != string(before) {
		t.Fatal("a refused translation wrote the log")
	}
}

// A run whose progress file is gone gets no entry, and a proof that no longer held where it was recorded is listed as
// such: relocate writes both as they are.
func TestAProofWithNoEntryOrThatDidNotHoldIsWrittenAsItIs(t *testing.T) {
	t.Run("progress file gone", func(t *testing.T) {
		f := newProofFixture(t)
		if err := os.RemoveAll(filepath.Join(f.repo, ".ralphex", "progress")); err != nil {
			t.Fatal(err)
		}
		entries, err := ProviderProofFiles(f.root, f.runs)
		if err != nil || len(entries) != 0 {
			t.Fatal("a proof whose file is gone was listed:", entries, err)
		}
		plan, err := RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range plan.Changes {
			if !unchanged(t, change) {
				t.Fatalf("%s %s changed for a run with no entry", change.Kind, change.Path)
			}
		}
	})
	t.Run("did not hold", func(t *testing.T) {
		f := newProofFixture(t)
		if err := os.WriteFile(f.progress, []byte("rewritten progress prefix\n--- task 1 ---\nimplemented\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		entries, err := ProviderProofFiles(f.root, f.runs)
		if err != nil || len(entries) != 1 || entries[0].PrefixMatches || entries[0].Holds() {
			t.Fatal("a proof whose file was rewritten:", entries, err)
		}
		f.copyProgress(t)
		plan, err := RelocationPlan(f.root, f.runs, movedTranslator{root: f.root}, entries)
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range plan.Changes {
			if !unchanged(t, change) {
				t.Fatalf("%s %s changed for a proof that did not hold", change.Kind, change.Path)
			}
		}
		if err := VerifyRelocatedStore(f.root, []runtimecatalog.RunRegistrationV1{f.registration}, entries); err != nil {
			t.Fatal("a proof left as it was must not fail the check of the moved root:", err)
		}
	})
}

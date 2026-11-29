//go:build linux

package relocation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

func TestARootCopiedWithItsManifestRelocatesAndOpens(t *testing.T) {
	f := buildFixture(t)
	if err := opens(f.root); err != nil {
		t.Fatal("the fixture does not open where it was made:", err)
	}
	written := f.writeManifest(t)
	if info, err := os.Stat(f.manifest); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("manifest is not a protected file", info, err)
	}
	var manifest Manifest
	data, _ := os.ReadFile(f.manifest)
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Namespaces) != 3 || manifest.Namespaces[1].Kind != NamespaceRunLedger || written.Anchors != len(manifest.Anchors) {
		t.Fatalf("manifest namespaces %+v, anchors %d", manifest.Namespaces, len(manifest.Anchors))
	}
	kinds := map[string]bool{}
	for _, item := range manifest.Anchors {
		kinds[item.Kind] = true
	}
	for _, kind := range []string{runtimecatalog.AnchorRootGeneration, runtimecatalog.AnchorRunAuthority, runtimecatalog.AnchorRunNamespaces,
		runtimecatalog.AnchorRunIdentity, runtimecatalog.AnchorRunRegistration, actioncontrol.AnchorJournalRootGeneration,
		actioncontrol.AnchorJournalRunAuthority, actioncontrol.AnchorJournalIdentity, actioncontrol.AnchorJournalRunGenerations,
		actioncontrol.AnchorJournalShardRegistry, actioncontrol.AnchorJournalShardAuthority, actioncontrol.AnchorJournalShardIssuance,
		actioncontrol.AnchorResourceGeneration, actioncontrol.AnchorResourceIdentity, actioncontrol.AnchorResourceSlots,
		activity.AnchorWitness, activity.AnchorRegistry, activity.AnchorSequence, activity.AnchorLog, activity.AnchorLogHead,
		ledger.AnchorRunTransitionAuthority, ledger.AnchorRunTransitionRegistry, ledger.AnchorRunTransitionLock} {
		if !kinds[kind] {
			t.Errorf("manifest records no %s anchor", kind)
		}
	}
	heads := map[string]bool{}
	for _, head := range manifest.Heads {
		heads[head.Name] = true
	}
	for _, name := range []string{runtimecatalog.AnchorRunNamespaces, actioncontrol.AnchorJournalRunGenerations, activity.AnchorSequence,
		"preview-journal", "ledger-" + f.runs[0]} {
		if !heads[name] {
			t.Errorf("manifest records no %s head", name)
		}
	}

	f.move(t)
	if err := opens(f.root); err == nil {
		t.Fatal("a copied root opened before it was relocated")
	}
	summary, err := Relocate(f.options())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Sequence != 1 || summary.Files == 0 || summary.Attributes == 0 || summary.OldRoot == summary.NewRoot {
		t.Fatalf("summary %+v", summary)
	}
	if err := opens(f.root); err != nil {
		t.Fatal("relocated root does not open:", err)
	}
	for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root)} {
		if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("relocation left", leftover)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(stateDirectory(f.root), "work")); len(entries) != 0 {
		t.Fatal("relocation left work files", entries)
	}
	for _, run := range f.runs {
		if entries, _ := filepath.Glob(filepath.Join(f.ledgers, run, ".relocate-*")); len(entries) != 0 {
			t.Fatal("relocation left ledger work files", entries)
		}
	}

	// The record: one chained line naming the manifest, the old and new root, and every identity.
	records, err := History(f.root)
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	record := records[0]
	if record.ManifestSHA256 != summary.ManifestSHA256 || record.OldRoot != manifest.Root || record.NewRoot == record.OldRoot ||
		record.Command[1] != "relocate" || record.RelocatedAt == "" || len(record.Heads) == 0 {
		t.Fatalf("record %+v", record)
	}
	identities, err := os.ReadFile(filepath.Join(stateDirectory(f.root), "0001.identities.json"))
	if err != nil || sha256Hex(identities) != record.IdentitiesSHA256 {
		t.Fatal("identities file does not match its record", err)
	}
	if kept, err := os.ReadFile(filepath.Join(stateDirectory(f.root), "0001.manifest.json")); err != nil || sha256Hex(kept) != record.ManifestSHA256 {
		t.Fatal("the manifest is not kept with its record", err)
	}

	// A relocated root is ABCP's as before: every store takes new writes.
	catalog, err := runtimecatalog.Open(f.root)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := catalog.ReadRun(f.runs[0])
	if err != nil {
		t.Fatal(err)
	}
	attempt, _ := runtimecatalog.NewAttemptRegistrationV1(f.runs[0], "attempt-2", registration.AuthorityDigest, time.Now())
	if err := catalog.RegisterAttempt(attempt); err != nil {
		t.Fatal("register an attempt after the move:", err)
	}
	again, err := runtimecatalog.NewRunRegistrationV1(f.runs[0], "repository-"+f.runs[0], registration.AuthorityDigest,
		registration.CanonicalLedgerPath, registration.CanonicalEvidenceRoot, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	again.InitialRegistrationTimestamp = registration.InitialRegistrationTimestamp
	if err := catalog.RegisterRun(again); err != nil {
		t.Fatal("re-register a run after the move, as a resumed build does:", err)
	}
	catalog.Close()
	events, err := ledger.OpenRegisteredJSONLLedger(registration.CanonicalLedgerPath, ledger.PhysicalGeneration{
		ParentDevice: registration.LedgerGeneration.ParentDevice, ParentInode: registration.LedgerGeneration.ParentInode,
		FileDevice: registration.LedgerGeneration.FileDevice, FileInode: registration.LedgerGeneration.FileInode})
	if err != nil {
		t.Fatal(err)
	}
	transition, _ := ledger.NewEvent(f.runs[0], "STATE_TRANSITION", "controller", "test")
	transition.StateFrom, transition.StateTo = domain.StateAuthorityValidated, domain.StateExecutionStarting
	if err := events.Append(transition); err != nil {
		t.Fatal("append a transition after the move:", err)
	}
	events.Close()
	journal, err := actioncontrol.Open(f.root)
	if err != nil {
		t.Fatal(err)
	}
	input := actioncontrol.ReceiptInput{PrincipalID: "service-principal", PrincipalType: "service", RequestID: "request-after-move",
		RequestSHA256: digestText("after"), Action: "cancel", RunID: f.runs[1], AttemptID: "attempt-1", ExpectedState: "IMPLEMENTING",
		ExpectedRevision: digestText("revision"), Payload: json.RawMessage(`{}`), StateTransitionID: "transition-after"}
	if _, _, err := journal.CreateReceipt(context.Background(), input, func(uint64) (actioncontrol.AdmissionBinding, error) {
		return actioncontrol.AdmissionBinding{OwnerLeaseID: digestText("lease")}, nil
	}); err != nil {
		t.Fatal("record an action after the move:", err)
	}
	journal.Close()
	store, err := activity.OpenStore(f.root + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	moved, _ := runtimecatalog.Open(f.root)
	current, _ := moved.ReadRun(f.runs[1])
	moved.Close()
	event := activity.Event{SchemaVersion: "ActivityEventV1", ActivityID: digestText("after-move"), RunID: f.runs[1],
		OccurredAt: time.Now().UTC().Format(time.RFC3339Nano), ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
		AuthorityLevel: "ABCP_LEDGER", Category: "LIFECYCLE", Phase: "IMPLEMENTING", Status: "INFO", Title: "after", SourceKind: "ABCP_LEDGER",
		SourceDigest: digestText("after-source")}
	if _, err := store.Append(f.runs[1], registrationDigest(current), event); err != nil {
		t.Fatal("append activity after the move:", err)
	}
	store.Close()
	if err := opens(f.root); err != nil {
		t.Fatal(err)
	}

	// The relocated anchors are exactly what ABCP writes: the moved root makes a manifest of its own.
	if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(f.base, "second.json")}); err != nil {
		t.Fatal("the relocated root's own manifest:", err)
	}
}

func TestARootStillOnItsOwnDiskIsNothingToRelocate(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	before := snapshot(t, f.runtime)
	if _, err := Relocate(f.options()); !errors.Is(err, ErrNothingToRelocate) {
		t.Fatal("relocating a root where it was anchored:", err)
	}
	sameSnapshot(t, before, snapshot(t, f.runtime))
	if _, err := os.Lstat(stateDirectory(f.root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a no-op wrote its state")
	}
}

func TestEachDefectOfTheCopyIsRefusedWithNothingChanged(t *testing.T) {
	cases := []struct {
		name   string
		damage func(t *testing.T, f *fixture)
		want   string
	}{
		{"tampered file", func(t *testing.T, f *fixture) {
			path := filepath.Join(f.root, "catalog", "runs", f.runs[0], "run.json")
			data, _ := os.ReadFile(path)
			data[len(data)/2] ^= 1
			writeFile(t, path, string(data))
		}, "content is not the manifest's"},
		{"missing object", func(t *testing.T, f *fixture) {
			if err := os.Remove(filepath.Join(f.root, "catalog", "runs", f.runs[1], "attempts", "attempt-1.json")); err != nil {
				t.Fatal(err)
			}
		}, "is missing"},
		{"extra object", func(t *testing.T, f *fixture) {
			writeFile(t, filepath.Join(f.root, "actions", f.runs[0], "00000002.jsonl"), "{}\n")
		}, "extra object"},
		{"extra ledger object", func(t *testing.T, f *fixture) {
			writeFile(t, filepath.Join(f.ledgers, f.runs[0], "events.jsonl.extra"), "x")
		}, "extra object"},
		{"swapped directories", func(t *testing.T, f *fixture) {
			a, b := filepath.Join(f.root, "actions", f.runs[0]), filepath.Join(f.root, "actions", f.runs[1])
			if err := os.Rename(a, a+".swap"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(b, a); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(a+".swap", b); err != nil {
				t.Fatal(err)
			}
		}, "content is not the manifest's"},
		{"symlink", func(t *testing.T, f *fixture) {
			path := filepath.Join(f.root, "activity", "sequence")
			if err := os.Rename(path, path+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".real", path); err != nil {
				t.Fatal(err)
			}
		}, "symlink"},
		{"wrong mode", func(t *testing.T, f *fixture) {
			if err := os.Chmod(filepath.Join(f.root, "actions", ".lock.identity.json"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "not 0600"},
		{"wrong directory mode", func(t *testing.T, f *fixture) {
			if err := os.Chmod(filepath.Join(f.root, "config"), 0o750); err != nil {
				t.Fatal(err)
			}
		}, "not 0700"},
		{"lost extended attribute", func(t *testing.T, f *fixture) {
			removeXattr(t, filepath.Join(f.root, "catalog", "runs"), runtimecatalog.RunAuthorityXattr)
		}, "extended attributes"},
		{"lost root attributes", func(t *testing.T, f *fixture) {
			removeXattr(t, f.root, runtimecatalog.RootGenerationXattr)
		}, "rsync -aX"},
		{"manifest from another root", func(t *testing.T, f *fixture) {
			other := buildFixture(t)
			other.writeManifest(t)
			data, err := os.ReadFile(other.manifest)
			if err != nil {
				t.Fatal(err)
			}
			data = []byte(strings.ReplaceAll(string(data), other.root, f.root))
			data = []byte(strings.ReplaceAll(string(data), other.runtime, f.runtime))
			if err := os.Remove(f.manifest); err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.manifest, string(data))
		}, "another service root"},
		{"manifest not protected", func(t *testing.T, f *fixture) {
			if err := os.Chmod(f.manifest, 0o644); err != nil {
				t.Fatal(err)
			}
		}, "0600 regular file"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			f.move(t)
			test.damage(t, f)
			before := snapshot(t, f.runtime)
			_, err := Relocate(f.options())
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("relocate = %v, want a refusal naming %q", err, test.want)
			}
			sameSnapshot(t, before, snapshot(t, f.runtime))
			if _, err := os.Lstat(pendingPath(f.root)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a refused relocation left a pending record")
			}
		})
	}
}

func TestARunningABCPOrAHeldLockIsRefused(t *testing.T) {
	for _, held := range []string{"catalog/.lock", "actions/.lock", "activity.namespace.json", "."} {
		t.Run(held, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			f.move(t)
			lock, err := anchor.OpenNoFollow(filepath.Join(f.root, held))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, f.runtime)
			if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "an ABCP holds") {
				t.Fatal("relocate with a held lock:", err)
			}
			sameSnapshot(t, before, snapshot(t, f.runtime))
		})
	}
	t.Run("serve's activity store", func(t *testing.T) {
		f := buildFixture(t)
		store, err := activity.OpenStore(f.root + "/activity")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: f.manifest}); !errors.Is(err, ErrRefused) {
			t.Fatal("manifest while serve holds the activity store:", err)
		}
		if _, err := os.Lstat(f.manifest); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("a refused manifest was written")
		}
	})
	t.Run("a live run owner", func(t *testing.T) {
		f := buildFixture(t)
		f.writeManifest(t)
		catalog, err := runtimecatalog.Open(f.root)
		if err != nil {
			t.Fatal(err)
		}
		process, _ := recovery.CaptureProcessIdentity(os.Getpid())
		if _, err := catalog.InstallOwnerLease(f.runs[0], "attempt-1", process); err != nil {
			t.Fatal(err)
		}
		catalog.Close()
		if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(f.base, "live.json")}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "is alive") {
			t.Fatal("manifest with a live owner:", err)
		}
		f.move(t)
		before := snapshot(t, f.runtime)
		if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "is alive") {
			t.Fatal("relocate with a live owner:", err)
		}
		sameSnapshot(t, before, snapshot(t, f.runtime))
	})
}

func TestAFailedCheckPutsTheCopiedObjectsBack(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	f.move(t)
	before := snapshot(t, f.runtime)
	verifyHook = func() error { return errors.New("injected check failure") }
	_, err := Relocate(f.options())
	verifyHook = func() error { return nil }
	if !errors.Is(err, ErrUndone) {
		t.Fatal("relocate with a failing check:", err)
	}
	sameSnapshot(t, before, snapshot(t, f.runtime)) // the same objects, inodes included
	if _, err := os.Lstat(pendingPath(f.root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an undone relocation left its record")
	}
	if _, err := Relocate(f.options()); err != nil {
		t.Fatal("relocate again after an undone one:", err)
	}
	if err := opens(f.root); err != nil {
		t.Fatal(err)
	}
}

func TestTheGateKeepsABCPOutWhileAnchorsAreSwapped(t *testing.T) {
	f := buildFixture(t)
	mkdir(t, stateDirectory(f.root))
	writeFile(t, applyingPath(f.root), "")
	if _, err := runtimecatalog.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
		t.Fatal("catalog opened during a relocation:", err)
	}
	if _, err := actioncontrol.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
		t.Fatal("journal opened during a relocation:", err)
	}
	if err := actioncontrol.VerifyRelocatedResourceGuard(f.root); !errors.Is(err, anchor.ErrInProgress) {
		t.Fatal("resource guard opened during a relocation:", err)
	}
	if err := os.Remove(applyingPath(f.root)); err != nil {
		t.Fatal(err)
	}
	if err := opens(f.root); err != nil {
		t.Fatal(err)
	}
}

// Stream B, finding 1: something taking one of ABCP's locks while the moved root is checked must undo the move, never
// leave an applied, unrecorded, ungated root.
func TestALockTakenDuringTheCheckUndoesTheMove(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	f.move(t)
	before := snapshot(t, f.runtime)
	var holder *os.File
	verifyHook = func() error {
		var err error
		if holder, err = anchor.OpenNoFollow(filepath.Join(f.root, "activity", ".lock")); err != nil {
			return err
		}
		return syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	_, err := Relocate(f.options())
	verifyHook = func() error { return nil }
	if !errors.Is(err, ErrUndone) || !strings.Contains(err.Error(), "activity/.lock") {
		t.Fatal("relocate with a lock taken during its check:", err)
	}
	sameSnapshot(t, before, snapshot(t, f.runtime))
	for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root)} {
		if present, _, _ := exists(leftover); present {
			t.Fatal("an undone relocation left", leftover)
		}
	}
	holder.Close()
	if _, err := Relocate(f.options()); err != nil {
		t.Fatal(err)
	}
	if err := opens(f.root); err != nil {
		t.Fatal(err)
	}
}

// pendingFor builds a relocation record for the moved root as relocate would at its first step, for tampering with.
func pendingFor(t *testing.T, f *fixture, state string) pending {
	t.Helper()
	manifest, data, err := readManifest(f.manifest)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := lstat(f.root)
	if err != nil {
		t.Fatal(err)
	}
	record := pending{Kind: PendingKind, SchemaVersion: 1, State: state, ManifestSHA256: sha256Hex(data), StartedAt: now().Format(time.RFC3339Nano),
		OldRoot: manifest.Root, NewRoot: identityOf(stat)}
	index := 0
	for _, item := range manifest.Anchors {
		if item.Xattr != "" {
			continue
		}
		stage, backup, err := workNames(f.root, manifest.Namespaces, item.Path, index)
		if err != nil {
			t.Fatal(err)
		}
		target, _ := lstat(item.Path)
		file := pendingFile{Kind: item.Kind, Path: item.Path, Stage: stage, Backup: backup, Original: identityOf(target), OldSHA256: item.SHA256}
		if state != stateStaging {
			file.Staged, file.NewSHA256 = anchor.Identity{Device: 1, Inode: 1}, strings.Repeat("1", 64)
		}
		record.Files = append(record.Files, file)
		index++
	}
	return record
}

func plantPending(t *testing.T, f *fixture, record pending, gate bool) {
	t.Helper()
	mkdir(t, stateDirectory(f.root))
	mkdir(t, workDirectory(f.root))
	data, _ := json.Marshal(record)
	writeFile(t, pendingPath(f.root), string(data))
	if gate {
		writeFile(t, applyingPath(f.root), strings.Repeat("ab", 16))
	}
}

// Stream B, finding 3: a relocation record that came with the copy, or was planted, is checked before anything in it is
// acted on: a staging name outside the plan's (a run's ledger here) is refused and nothing is deleted.
func TestAPlantedRelocationRecordIsRefusedAndDeletesNothing(t *testing.T) {
	for _, test := range []struct {
		name  string
		state string
		gate  bool
		edit  func(*fixture, *pending)
		want  string
	}{
		{"staging names a ledger", stateStaging, false, func(f *fixture, record *pending) {
			record.Files[0].Stage = filepath.Join(f.ledgers, f.runs[0], "events.jsonl")
		}, "names a file the manifest's anchors do not"},
		{"applied names a ledger", stateApplied, true, func(f *fixture, record *pending) {
			record.Files[0].Backup = filepath.Join(f.ledgers, f.runs[0], "events.jsonl")
		}, "names a file the manifest's anchors do not"},
		{"begun on another disk", stateStaging, false, func(f *fixture, record *pending) {
			record.NewRoot.Inode++
		}, "another root or on another disk"},
		{"another manifest", stateStaging, false, func(f *fixture, record *pending) {
			record.ManifestSHA256 = strings.Repeat("0", 64)
		}, "another manifest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			f.move(t)
			record := pendingFor(t, f, test.state)
			test.edit(f, &record)
			plantPending(t, f, record, test.gate)
			before := snapshot(t, f.runtime)
			if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("relocate with a planted record = %v, want %q", err, test.want)
			}
			sameSnapshot(t, before, snapshot(t, f.runtime))
			if _, err := os.Stat(filepath.Join(f.ledgers, f.runs[0], "events.jsonl")); err != nil {
				t.Fatal("the ledger was touched:", err)
			}
			if present, _, _ := exists(pendingPath(f.root)); !present {
				t.Fatal("a refused record was removed")
			}
		})
	}
	t.Run("a gate with no record", func(t *testing.T) {
		f := buildFixture(t)
		f.writeManifest(t)
		f.move(t)
		mkdir(t, stateDirectory(f.root))
		writeFile(t, applyingPath(f.root), strings.Repeat("ab", 16))
		if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no relocation in progress") {
			t.Fatal(err)
		}
	})
}

func TestASymlinkedRelocationFolderIsRefused(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	f.move(t)
	elsewhere := filepath.Join(f.base, "elsewhere")
	mkdir(t, elsewhere)
	record := pendingFor(t, f, stateStaging)
	data, _ := json.Marshal(record)
	writeFile(t, filepath.Join(elsewhere, "pending.json"), string(data))
	if err := os.Symlink(elsewhere, stateDirectory(f.root)); err != nil {
		t.Fatal(err)
	}
	if _, err := Relocate(f.options()); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "symlink") {
		t.Fatal("relocate through a symlinked relocation folder:", err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "pending.json")); err != nil {
		t.Fatal(err)
	}
}

func TestTheManifestIsTheOneRelocateManifestPrinted(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	original := f.options()
	f.move(t)
	// An edited manifest with a matching edit to the copy: everything else would agree.
	path := filepath.Join(f.root, "catalog", "runs", f.runs[0], "attempts", "attempt-1.json")
	data, _ := os.ReadFile(path)
	edited := strings.Replace(string(data), "attempt-1", "attempt-X", 1)
	writeFile(t, path, edited)
	manifest, _ := os.ReadFile(f.manifest)
	manifest = []byte(strings.Replace(string(manifest), sha256Hex(data), sha256Hex([]byte(edited)), 1))
	if err := os.Remove(f.manifest); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.manifest, string(manifest))
	if _, err := Relocate(original); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not the manifest relocate-manifest wrote") {
		t.Fatal("an edited manifest with the printed digest:", err)
	}
	missing := f.options()
	missing.ExpectManifestSHA256 = ""
	if _, err := Relocate(missing); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "--expect-manifest-sha256") {
		t.Fatal("relocate without the digest:", err)
	}
}

func TestTheManifestCannotBeWrittenIntoTheRootThroughASymlink(t *testing.T) {
	f := buildFixture(t)
	link := filepath.Join(f.base, "link")
	if err := os.Symlink(filepath.Join(f.root, "admissions"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(link, "manifest.json")}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "inside the service root") {
		t.Fatal("manifest through a symlink into the root:", err)
	}
	ledgerLink := filepath.Join(f.base, "ledger-link")
	if err := os.Symlink(filepath.Join(f.ledgers, f.runs[0]), ledgerLink); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(ledgerLink, "manifest.json")}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "which the manifest covers") {
		t.Fatal("manifest through a symlink into a ledger:", err)
	}
	if _, err := os.Lstat(filepath.Join(f.root, "admissions", "manifest.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the manifest was written into the root")
	}
}

func TestAManifestRefusesARootWithAnUnfinishedRelocation(t *testing.T) {
	f := buildFixture(t)
	mkdir(t, workDirectory(f.root))
	writeFile(t, filepath.Join(workDirectory(f.root), "0.new"), "x")
	if _, err := WriteManifest(Options{ServiceRoot: f.root, Out: f.manifest}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "unfinished relocation") {
		t.Fatal("manifest with a stray staged file:", err)
	}
}

func TestOnlyTheCheckingProcessPassesTheGate(t *testing.T) {
	f := buildFixture(t)
	mkdir(t, stateDirectory(f.root))
	token := strings.Repeat("cd", 16)
	writeFile(t, applyingPath(f.root), token)
	if _, err := runtimecatalog.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
		t.Fatal("catalog opened behind the gate:", err)
	}
	other := anchor.AllowCheck(strings.Repeat("ef", 16))
	if _, err := actioncontrol.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
		t.Fatal("journal opened with another relocation's token:", err)
	}
	other()
	allowed := anchor.AllowCheck(token)
	err := opens(f.root)
	allowed()
	if err != nil {
		t.Fatal("the checking process was kept out:", err)
	}
	if _, err := runtimecatalog.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
		t.Fatal("the gate stayed open after the check:", err)
	}
}

// Stream B, re-check: a second relocate (or a manifest) started while the first checks the moved root, when ABCP's own
// locks are let go, is refused at once by relocation/.lock; the first then completes, or undoes its move, untouched.
func TestASecondRelocateDuringTheFirstsCheckIsRefused(t *testing.T) {
	for _, failCheck := range []bool{false, true} {
		name := "check passes"
		if failCheck {
			name = "check fails"
		}
		t.Run(name, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			f.move(t)
			before := snapshot(t, f.runtime)
			var second, manifest error
			verifyHook = func() error {
				_, second = Relocate(f.options())
				_, manifest = WriteManifest(Options{ServiceRoot: f.root, Out: filepath.Join(f.base, "during.json")})
				if failCheck {
					return errors.New("injected check failure")
				}
				return nil
			}
			_, first := Relocate(f.options())
			verifyHook = func() error { return nil }
			if !errors.Is(second, ErrRefused) || !strings.Contains(second.Error(), "another abcp relocate is running") {
				t.Fatal("a second relocate during the first's check:", second)
			}
			if !errors.Is(manifest, ErrRefused) || !strings.Contains(manifest.Error(), "another abcp relocate is running") {
				t.Fatal("a manifest during a relocate's check:", manifest)
			}
			if failCheck {
				if !errors.Is(first, ErrUndone) {
					t.Fatal("the first relocate:", first)
				}
				sameSnapshot(t, before, snapshot(t, f.runtime))
				if _, err := Relocate(f.options()); err != nil {
					t.Fatal(err)
				}
			} else if first != nil {
				t.Fatal("the first relocate:", first)
			}
			if err := opens(f.root); err != nil {
				t.Fatal(err)
			}
			for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root)} {
				if present, _, _ := exists(leftover); present {
					t.Fatal("left", leftover)
				}
			}
			records, err := History(f.root)
			if err != nil || len(records) != 1 {
				t.Fatal("the move is recorded once:", len(records), err)
			}
		})
	}
}

func TestTheActivityStoreStaysOutBehindTheGate(t *testing.T) {
	f := buildFixture(t)
	mkdir(t, stateDirectory(f.root))
	token := strings.Repeat("aa", 16)
	writeFile(t, applyingPath(f.root), token)
	if store, err := activity.OpenStore(f.root + "/activity"); !errors.Is(err, anchor.ErrInProgress) {
		if store != nil {
			store.Close()
		}
		t.Fatal("the activity store opened behind the gate:", err)
	}
	allowed := anchor.AllowCheck(token)
	store, err := activity.OpenStore(f.root + "/activity")
	allowed()
	if err != nil {
		t.Fatal("the checking process was kept out of the activity store:", err)
	}
	store.Close()
}

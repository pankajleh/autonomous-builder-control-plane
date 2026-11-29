//go:build linux

package activity

import (
	"context"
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
	plan, err := RelocationPlan(root, runs, movedTranslator{root: root})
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
	plan, err = RelocationPlan(root, runs, movedTranslator{root: root, old: root + ".old"})
	if err != nil {
		t.Fatal(err)
	}
	applyChanges(t, plan)
	if err := VerifyRelocatedStore(root, []runtimecatalog.RunRegistrationV1{moved}); err != nil {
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

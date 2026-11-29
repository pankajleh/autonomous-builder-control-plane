//go:build linux

package runtimecatalog

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
)

// pathTranslator answers, for a root moved to the same path, the identities the objects had at old (the moved-away
// original) and have now.
type pathTranslator struct{ root, old string }

func statIdentity(path string) (anchor.Identity, error) {
	var stat syscall.Stat_t
	if err := syscall.Lstat(path, &stat); err != nil {
		return anchor.Identity{}, err
	}
	return anchor.Identity{Device: uint64(stat.Dev), Inode: stat.Ino}, nil
}

func (p pathTranslator) Old(path string) (anchor.Identity, error) {
	if p.old != "" && (strings.HasPrefix(path, p.root+"/") || path == p.root) {
		return statIdentity(p.old + strings.TrimPrefix(path, p.root))
	}
	return statIdentity(path)
}
func (p pathTranslator) New(path string) (anchor.Identity, error) { return statIdentity(path) }
func (p pathTranslator) Open(path string) (*os.File, error)       { return anchor.OpenNoFollow(path) }

func copyServiceRoot(t *testing.T, source, target string) {
	t.Helper()
	err := filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		destination := filepath.Join(target, strings.TrimPrefix(path, source))
		if info.IsDir() {
			if err := os.Mkdir(destination, 0o700); err != nil {
				return err
			}
		} else {
			in, _ := os.Open(path)
			out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, _ = io.Copy(out, in)
			in.Close()
			out.Close()
		}
		src, _ := anchor.OpenNoFollow(path)
		defer src.Close()
		attributes, _ := anchor.UserXattrs(int(src.Fd()))
		dst, _ := anchor.OpenNoFollow(destination)
		defer dst.Close()
		for name, value := range attributes {
			if err := anchor.SetFileXattr(int(dst.Fd()), name, value); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// unchanged reports whether a change writes back exactly the bytes it read.
func unchanged(t *testing.T, change anchor.Change) bool {
	t.Helper()
	content, err := change.Content()
	if err != nil {
		t.Fatal(err)
	}
	if change.Xattr != "" {
		return bytes.Equal(change.Old, content)
	}
	return anchor.SHA256(content) == change.OldSHA256
}

func applyPlan(t *testing.T, plan anchor.Plan) {
	t.Helper()
	for _, change := range plan.Changes {
		if change.Xattr == "" {
			file, err := os.OpenFile(change.Path, os.O_WRONLY|os.O_TRUNC, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(change.New); err != nil {
				t.Fatal(err)
			}
			file.Close()
			continue
		}
		file, err := anchor.OpenNoFollow(change.Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := anchor.SetFileXattr(int(file.Fd()), change.Xattr, change.New); err != nil {
			t.Fatal(err)
		}
		file.Close()
	}
}

// The live catalog is older than its V2 history records: its first runs keep their legacy identity lines for ever.
func TestACatalogWithLegacyAndCurrentHistoryRecordsRelocates(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "service")
	legacy := testRunRegistration(t, "legacy-run", time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
	catalog, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.RegisterRun(legacy); err != nil {
		t.Fatal(err)
	}
	rootAuthority, _ := decodeCatalogRootGeneration(catalog.rootAuthorityData)
	catalog.Close()
	identityData, _ := os.ReadFile(filepath.Join(root, "catalog", "runs", "legacy-run", runNamespaceIdentityName))
	if err := os.WriteFile(filepath.Join(root, "catalog", runGenerationsName), identityData, 0o600); err != nil {
		t.Fatal(err)
	}
	rootFD, _ := syscall.Open(root, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	rootAuthority.state = catalogGenerationReady
	if err := setCatalogRootXattr(rootFD, encodeCatalogRootGeneration(rootAuthority), catalogXattrReplace); err != nil {
		t.Fatal(err)
	}
	runsFD, _ := syscall.Open(filepath.Join(root, "catalog", "runs"), syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err := removeCatalogRunAuthorityForTest(runsFD); err != nil {
		t.Fatal(err)
	}
	syscall.Close(runsFD)
	syscall.Close(rootFD)
	catalog, err = Open(root) // the current ABCP upgrades it, keeping the legacy line
	if err != nil {
		t.Fatal(err)
	}
	current := testRunRegistration(t, "current-run", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	if err := catalog.RegisterRun(current); err != nil {
		t.Fatal(err)
	}
	catalog.Close()
	history, _ := os.ReadFile(filepath.Join(root, "catalog", runGenerationsName))
	if !bytes.Contains(history, []byte("RuntimeCatalogRunNamespaceIdentityV1")) || !bytes.Contains(history, []byte("RuntimeCatalogRunNamespaceGenerationV2")) {
		t.Fatalf("history is not mixed: %s", history)
	}

	plan, runs, err := RelocationPlan(root, pathTranslator{root: root})
	if err != nil || len(runs) != 2 {
		t.Fatal(runs, err)
	}
	for _, change := range plan.Changes {
		if !unchanged(t, change) {
			t.Fatalf("%s %s does not re-encode byte for byte where it was written", change.Kind, change.Path)
		}
	}
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	copyServiceRoot(t, root+".old", root)
	if moved, err := Open(root); err == nil {
		moved.Close()
		t.Fatal("a copied catalog opened before it was relocated")
	}
	plan, _, err = RelocationPlan(root, pathTranslator{root: root, old: root + ".old"})
	if err != nil {
		t.Fatal(err)
	}
	applyPlan(t, plan)
	runsAfter, err := VerifyRelocated(root)
	if err != nil || len(runsAfter) != 2 {
		t.Fatal("relocated catalog:", runsAfter, err)
	}
	moved, _ := os.ReadFile(filepath.Join(root, "catalog", runGenerationsName))
	if !bytes.Contains(moved, []byte("RuntimeCatalogRunNamespaceIdentityV1")) {
		t.Fatal("the legacy line was not kept legacy")
	}
	again, _, err := RelocationPlan(root, pathTranslator{root: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range again.Changes {
		if !unchanged(t, change) {
			t.Fatalf("%s %s after relocation is not what the catalog writes", change.Kind, change.Path)
		}
	}
}

func TestACatalogPlanRefusesAnUnfinishedIssuance(t *testing.T) {
	root := filepath.Join(t.TempDir(), "service")
	catalog, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.RegisterRun(testRunRegistration(t, "run-1", time.Now())); err != nil {
		t.Fatal(err)
	}
	catalog.Close()
	if err := os.Mkdir(filepath.Join(root, "catalog", "runs", runNamespacePreparedName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RelocationPlan(root, pathTranslator{root: root}); err == nil || !strings.Contains(err.Error(), "never issued") && !strings.Contains(err.Error(), "unfinished") {
		t.Fatal("plan with a prepared run namespace:", err)
	}
}

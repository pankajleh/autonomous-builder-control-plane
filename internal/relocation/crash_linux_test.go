//go:build linux

package relocation

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

const crashExit = 37

// TestRelocationCrashHelper is the relocation a crash test ends at one step, as a killed process would.
func TestRelocationCrashHelper(t *testing.T) {
	if os.Getenv("ABCP_RELOCATION_CRASH_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	boundary := os.Getenv("ABCP_RELOCATION_CRASH_BOUNDARY")
	boundaryHook = func(step string) {
		if step == boundary {
			os.Exit(crashExit)
		}
	}
	if os.Getenv("ABCP_RELOCATION_CRASH_FAIL_CHECK") == "1" {
		verifyHook = func() error { return errors.New("injected check failure") }
	}
	if sheet := os.Getenv("ABCP_RELOCATION_CRASH_SHEET"); sheet != "" {
		data, _ := os.ReadFile(sheet)
		_, err := RelocateProviderProofs(Options{ServiceRoot: os.Getenv("ABCP_RELOCATION_CRASH_ROOT"), Sheet: sheet, ExpectSheetSHA256: sha256Hex(data),
			Command: []string{"abcp", "relocate-provider-proofs"}})
		fmt.Fprintln(os.Stderr, "relocate-provider-proofs returned without reaching", boundary, err)
		os.Exit(0)
	}
	manifest := os.Getenv("ABCP_RELOCATION_CRASH_MANIFEST")
	data, _ := os.ReadFile(manifest)
	_, err := Relocate(Options{ServiceRoot: os.Getenv("ABCP_RELOCATION_CRASH_ROOT"), Manifest: manifest, ExpectManifestSHA256: sha256Hex(data)})
	fmt.Fprintln(os.Stderr, "relocate returned without reaching", boundary, err)
	os.Exit(0)
}

// anchorState answers, for each anchor the manifest records, whether it now holds the bytes it was copied with.
func anchorState(t *testing.T, manifest Manifest) (copied, changed int) {
	t.Helper()
	for _, item := range manifest.Anchors {
		var data []byte
		var err error
		if item.Xattr == "" {
			data, err = anchor.ReadFile(item.Path, 1<<30)
		} else {
			var found bool
			data, found, err = anchor.Xattr(item.Path, item.Xattr)
			if !found {
				err = errors.New("attribute missing")
			}
		}
		if err != nil {
			t.Fatalf("anchor %s %s unreadable after the crash: %v", item.Path, item.Xattr, err)
		}
		if sha256Hex(data) == item.SHA256 {
			copied++
		} else {
			changed++
		}
	}
	return copied, changed
}

func TestACrashAtEveryStepOfTheSwapLeavesTheOldOrTheNewSetNeverAMix(t *testing.T) {
	f := buildFixture(t)
	f.writeManifest(t)
	manifest, _, err := readManifest(f.manifest)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, item := range manifest.Anchors {
		if item.Xattr == "" {
			files++
		}
	}
	boundaries := []string{"staging-recorded", "prepared", "committed", "file-0-kept", "file-0-swapped",
		fmt.Sprintf("file-%d-kept", files/2), fmt.Sprintf("file-%d-swapped", files-1), "xattr-0-set", "applied", "checked",
		"history-written", "recorded", "file-0-cleaned", "ungated"}
	for _, boundary := range boundaries {
		t.Run(boundary, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			manifest, _, err := readManifest(f.manifest)
			if err != nil {
				t.Fatal(err)
			}
			f.move(t)
			helper := exec.Command(os.Args[0], "-test.run=^TestRelocationCrashHelper$", "-test.count=1")
			helper.Env = append(os.Environ(), "ABCP_RELOCATION_CRASH_HELPER=1", "ABCP_RELOCATION_CRASH_BOUNDARY="+boundary,
				"ABCP_RELOCATION_CRASH_ROOT="+f.root, "ABCP_RELOCATION_CRASH_MANIFEST="+f.manifest)
			output, err := helper.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
				t.Fatalf("the helper did not stop at %s: %v\n%s", boundary, err, output)
			}
			// Mid-swap a file may be between its two renames; the gate keeps every open out until the next relocate.
			gated, _, _ := exists(applyingPath(f.root))
			copied, changed := 0, 0
			if !gated {
				copied, changed = anchorState(t, manifest)
			}
			switch {
			case gated:
				if _, err := runtimecatalog.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
					t.Fatal("the catalog opened mid-swap:", err)
				}
				if _, err := actioncontrol.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
					t.Fatal("the journal opened mid-swap:", err)
				}
			case changed == 0:
				if err := opens(f.root); err == nil || errors.Is(err, anchor.ErrInProgress) {
					t.Fatal("a root with every anchor as copied must refuse as a copy does:", err)
				}
			case copied == 0:
				if err := opens(f.root); err != nil {
					t.Fatal("a root with every anchor new must open:", err)
				}
			default:
				t.Fatalf("an ungated root holds a mix: %d anchors as copied, %d new", copied, changed)
			}
			summary, err := Relocate(f.options())
			if err != nil {
				t.Fatal("relocate after the crash:", err)
			}
			if copied, changed := anchorState(t, manifest); copied != 0 || changed != len(manifest.Anchors) {
				t.Fatalf("after the second relocate %d anchors are as copied", copied)
			}
			if err := opens(f.root); err != nil {
				t.Fatal(err)
			}
			records, err := History(f.root)
			if err != nil || len(records) != 1 || summary.Sequence != 1 { // History checks the head: a stale one was put right
				t.Fatal("the move is recorded once:", len(records), summary.Sequence, err)
			}
			for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root)} {
				if present, _, _ := exists(leftover); present {
					t.Fatal("left", leftover)
				}
			}
		})
	}
}

// A crash while a failed check puts the copied anchors back leaves a gated root (mid-undo) or the copied set (at its
// end); the next relocate finishes the undo and says so, and the one after relocates.
func TestACrashWhileUndoingLeavesTheGateOrTheCopiedSet(t *testing.T) {
	for _, boundary := range []string{"undo-file-0", "rolled-back"} {
		t.Run(boundary, func(t *testing.T) {
			f := buildFixture(t)
			f.writeManifest(t)
			manifest, _, err := readManifest(f.manifest)
			if err != nil {
				t.Fatal(err)
			}
			f.move(t)
			before := snapshot(t, f.runtime)
			helper := exec.Command(os.Args[0], "-test.run=^TestRelocationCrashHelper$", "-test.count=1")
			helper.Env = append(os.Environ(), "ABCP_RELOCATION_CRASH_HELPER=1", "ABCP_RELOCATION_CRASH_BOUNDARY="+boundary,
				"ABCP_RELOCATION_CRASH_ROOT="+f.root, "ABCP_RELOCATION_CRASH_MANIFEST="+f.manifest, "ABCP_RELOCATION_CRASH_FAIL_CHECK=1")
			output, err := helper.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
				t.Fatalf("the helper did not stop at %s: %v\n%s", boundary, err, output)
			}
			if gated, _, _ := exists(applyingPath(f.root)); gated {
				if _, err := runtimecatalog.Open(f.root); !errors.Is(err, anchor.ErrInProgress) {
					t.Fatal("the catalog opened mid-undo:", err)
				}
			} else if copied, changed := anchorState(t, manifest); changed != 0 || copied != len(manifest.Anchors) {
				t.Fatalf("an ungated root after the undo has %d new anchors", changed)
			}
			if _, err := Relocate(f.options()); !errors.Is(err, ErrUndone) {
				t.Fatal("the next relocate must finish the undo and say so:", err)
			}
			sameSnapshot(t, before, snapshot(t, f.runtime))
			for _, leftover := range []string{pendingPath(f.root), applyingPath(f.root)} {
				if present, _, _ := exists(leftover); present {
					t.Fatal("the finished undo left", leftover)
				}
			}
			if _, err := Relocate(f.options()); err != nil {
				t.Fatal(err)
			}
			if err := opens(f.root); err != nil {
				t.Fatal(err)
			}
		})
	}
}

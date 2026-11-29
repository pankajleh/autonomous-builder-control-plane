//go:build linux

package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

func TestRelocateCommandsAnswerTheirExitCodes(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "service")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	catalog, err := runtimecatalog.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	catalog.Close()
	manifest := filepath.Join(base, "manifest.json")
	var stdout, stderr strings.Builder
	if code := runCLI([]string{"relocate-manifest", "--service-root", root, "--out", manifest}, &stdout, &stderr); code != 0 {
		t.Fatalf("relocate-manifest exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "abcp relocate-manifest root="+root) || !strings.Contains(stdout.String(), "manifest_sha256=") {
		t.Fatal(stdout.String())
	}
	if code := runCLI([]string{"relocate-manifest", "--service-root", root, "--out", manifest}, &stdout, &stderr); code != 1 {
		t.Fatal("a second manifest over the first:", code)
	}
	digest := strings.TrimSpace(stdout.String()[strings.Index(stdout.String(), "manifest_sha256=")+len("manifest_sha256="):])
	stderr.Reset()
	if code := runCLI([]string{"relocate", "--service-root", root, "--manifest", manifest}, &stdout, &stderr); code != 2 {
		t.Fatal("relocate without the printed digest:", code)
	}
	if code := runCLI([]string{"relocate", "--service-root", root, "--manifest", manifest, "--expect-manifest-sha256", strings.Repeat("0", 64)}, &stdout, &stderr); code != 1 {
		t.Fatal("relocate with another digest:", code)
	}
	stderr.Reset()
	if code := runCLI([]string{"relocate", "--service-root", root, "--manifest", manifest, "--expect-manifest-sha256", digest}, &stdout, &stderr); code != 3 ||
		!strings.Contains(stderr.String(), "nothing to relocate") {
		t.Fatalf("relocate on its own disk exit %d: %s", code, stderr.String())
	}
	if code := runCLI([]string{"relocate", "--service-root", root}, &stdout, &stderr); code != 2 {
		t.Fatal("relocate without a manifest:", code)
	}
}

// printed answers the value of name=<value> in a command's output line.
func printed(t *testing.T, output, name string) string {
	t.Helper()
	index := strings.Index(output, name+"=")
	if index < 0 {
		t.Fatalf("%s is not in %q", name, output)
	}
	return strings.Fields(output[index+len(name)+1:])[0]
}

// copyRoot copies a service root to target with new inodes, the same modes and its user extended attributes, as
// rsync -aX to another host does.
func copyRoot(t *testing.T, source, target string) {
	t.Helper()
	err := filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		destination := filepath.Join(target, relative)
		if info.IsDir() {
			if err := os.Mkdir(destination, info.Mode().Perm()); err != nil {
				return err
			}
		} else {
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
			if err != nil {
				in.Close()
				return err
			}
			_, err = io.Copy(out, in)
			in.Close()
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		}
		from, err := anchor.OpenNoFollow(path)
		if err != nil {
			return err
		}
		defer from.Close()
		attributes, err := anchor.UserXattrs(int(from.Fd()))
		if err != nil {
			return err
		}
		to, err := anchor.OpenNoFollow(destination)
		if err != nil {
			return err
		}
		defer to.Close()
		for name, value := range attributes {
			if err := anchor.SetFileXattr(int(to.Fd()), name, value); err != nil {
				return err
			}
		}
		return os.Chmod(destination, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProviderProofCommandsAnswerTheirExitCodes(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "service")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	catalog, err := runtimecatalog.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	catalog.Close()
	sheet := filepath.Join(base, "sheet.json")
	var stdout, stderr strings.Builder
	if code := runCLI([]string{"provider-proof-sheet", "--service-root", root, "--out", sheet}, &stdout, &stderr); code != 0 {
		t.Fatalf("provider-proof-sheet exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "abcp provider-proof-sheet root="+root) || printed(t, stdout.String(), "provider_proofs") != "0" {
		t.Fatal(stdout.String())
	}
	digest := printed(t, stdout.String(), "sheet_sha256")
	if code := runCLI([]string{"provider-proof-sheet", "--service-root", root, "--out", sheet}, &stdout, &stderr); code != 1 {
		t.Fatal("a second sheet over the first:", code)
	}
	if code := runCLI([]string{"provider-proof-sheet", "--service-root", root}, &stdout, &stderr); code != 2 {
		t.Fatal("provider-proof-sheet without --out:", code)
	}
	if code := runCLI([]string{"relocate-provider-proofs", "--service-root", root, "--sheet", sheet}, &stdout, &stderr); code != 2 {
		t.Fatal("relocate-provider-proofs without the printed digest:", code)
	}
	if code := runCLI([]string{"relocate-provider-proofs", "--service-root", root, "--sheet", sheet, "--expect-sheet-sha256", strings.Repeat("0", 64)}, &stdout, &stderr); code != 1 {
		t.Fatal("relocate-provider-proofs with another digest:", code)
	}
	stderr.Reset()
	if code := runCLI([]string{"relocate-provider-proofs", "--service-root", root, "--sheet", sheet, "--expect-sheet-sha256", digest}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "not moved here") {
		t.Fatalf("relocate-provider-proofs on a root never moved exit %d: %s", code, stderr.String())
	}

	// Moved and relocated: a root with no provider proof has nothing to translate.
	manifest := filepath.Join(base, "manifest.json")
	stdout.Reset()
	if code := runCLI([]string{"relocate-manifest", "--service-root", root, "--out", manifest}, &stdout, &stderr); code != 0 {
		t.Fatalf("relocate-manifest exit %d: %s", code, stderr.String())
	}
	manifestDigest := printed(t, stdout.String(), "manifest_sha256")
	if printed(t, stdout.String(), "provider_proofs") != "0" {
		t.Fatal(stdout.String())
	}
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	copyRoot(t, root+".old", root)
	stderr.Reset()
	if code := runCLI([]string{"relocate", "--service-root", root, "--manifest", manifest, "--expect-manifest-sha256", manifestDigest}, &stdout, &stderr); code != 0 {
		t.Fatalf("relocate exit %d: %s", code, stderr.String())
	}
	stderr.Reset()
	if code := runCLI([]string{"relocate-provider-proofs", "--service-root", root, "--sheet", sheet, "--expect-sheet-sha256", digest}, &stdout, &stderr); code != 3 ||
		!strings.Contains(stderr.String(), "nothing to translate") {
		t.Fatalf("relocate-provider-proofs with nothing to translate exit %d: %s", code, stderr.String())
	}
}

// serveUntilAdmission runs serve on root with a valid token, cursor key and grants and an admission profile file that is
// missing: serve opens the root's catalog, then stops at the profile. Its stderr says how far it came.
func serveUntilAdmission(t *testing.T, root string) (int, string) {
	t.Helper()
	base := t.TempDir()
	token, cursor, grants := filepath.Join(base, "token"), filepath.Join(base, "cursor"), filepath.Join(base, "grants")
	key, _ := json.Marshal(map[string]string{"key_id": "key-1", "key_base64": base64.StdEncoding.EncodeToString(make([]byte, 32))})
	writeCLIFile(t, token, []byte(strings.Repeat("t", 32)), 0o600)
	writeCLIFile(t, cursor, key, 0o600)
	writeCLIFile(t, grants, []byte(`{"principals":[]}`), 0o600)
	var stderr strings.Builder
	code := runCLI([]string{"serve", "--service-root", root, "--listen", "127.0.0.1:0", "--token-file", token, "--principal-id", "service",
		"--cursor-key-file", cursor, "--authority-grants-file", grants, "--admission-profile-file", filepath.Join(base, "missing-profile")}, io.Discard, &stderr)
	return code, stderr.String()
}

// Stream B, review 2 of #214: abcp serve refuses a root whose relocation folder records a relocation or a translation of
// provider proofs in progress (relocation/pending.json), and tells the operator to run the same command again. A root
// never relocated, or relocated and translated to the end, is opened as before.
func TestServeRefusesARootWithAnUnfinishedRelocationOnly(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "service")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	catalog, err := runtimecatalog.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	catalog.Close()
	if code, stderr := serveUntilAdmission(t, root); code != 1 || !strings.Contains(stderr, "load run admission configuration") || strings.Contains(stderr, "unfinished") {
		t.Fatalf("serve on a root never relocated: %d %q", code, stderr)
	}
	// Moved, relocated and translated to the end.
	sheet, manifest := filepath.Join(base, "sheet.json"), filepath.Join(base, "manifest.json")
	var stdout, stderr strings.Builder
	if code := runCLI([]string{"provider-proof-sheet", "--service-root", root, "--out", sheet}, &stdout, &stderr); code != 0 {
		t.Fatal(stderr.String())
	}
	sheetDigest := printed(t, stdout.String(), "sheet_sha256")
	stdout.Reset()
	if code := runCLI([]string{"relocate-manifest", "--service-root", root, "--out", manifest}, &stdout, &stderr); code != 0 {
		t.Fatal(stderr.String())
	}
	manifestDigest := printed(t, stdout.String(), "manifest_sha256")
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	copyRoot(t, root+".old", root)
	if code := runCLI([]string{"relocate", "--service-root", root, "--manifest", manifest, "--expect-manifest-sha256", manifestDigest}, &stdout, &stderr); code != 0 {
		t.Fatal(stderr.String())
	}
	if code := runCLI([]string{"relocate-provider-proofs", "--service-root", root, "--sheet", sheet, "--expect-sheet-sha256", sheetDigest}, &stdout, &stderr); code != 3 {
		t.Fatal(stderr.String())
	}
	if code, stderr := serveUntilAdmission(t, root); code != 1 || !strings.Contains(stderr, "load run admission configuration") || strings.Contains(stderr, "unfinished") {
		t.Fatalf("serve on a root relocated to the end: %d %q", code, stderr)
	}
	// What a command stopped before its gate leaves: its record and no gate.
	pending := filepath.Join(root, "relocation", "pending.json")
	writeCLIFile(t, pending, []byte(`{"kind":"ServiceRootRelocationPendingV1","schema_version":1,"state":"prepared"}`+"\n"), 0o600)
	code, refused := serveUntilAdmission(t, root)
	if code != 1 || !strings.Contains(refused, "abcp serve: a relocation of this service root is unfinished") ||
		!strings.Contains(refused, "run the same abcp relocate or abcp relocate-provider-proofs again") || strings.Contains(refused, "load run admission configuration") {
		t.Fatalf("serve on a root with an unfinished relocation: %d %q", code, refused)
	}
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	if code, stderr := serveUntilAdmission(t, root); code != 1 || strings.Contains(stderr, "unfinished") {
		t.Fatalf("serve once the record is gone: %d %q", code, stderr)
	}
}

// Stream B, review 3 of #214: a relocation folder that cannot be read is refused as itself, not as an unfinished move,
// by serve and by run; and abcp run --service-root refuses a root holding an unfinished record before it writes
// anything, as serve does.
func TestServeAndRunRefuseAnUnfinishedOrUnreadableRelocationAsWhatItIs(t *testing.T) {
	newRoot := func(t *testing.T) string {
		root := filepath.Join(t.TempDir(), "service")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		catalog, err := runtimecatalog.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		catalog.Close()
		return root
	}
	unfinished := func(t *testing.T) string {
		root := newRoot(t)
		if err := os.Mkdir(filepath.Join(root, "relocation"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeCLIFile(t, filepath.Join(root, "relocation", "pending.json"), []byte(`{"state":"prepared"}`+"\n"), 0o600)
		return root
	}
	unreadable := func(t *testing.T) string {
		root := newRoot(t)
		writeCLIFile(t, filepath.Join(root, "relocation"), []byte("not a folder\n"), 0o600)
		return root
	}
	run := func(t *testing.T, root string) (int, string, string) {
		base := t.TempDir()
		ledger := filepath.Join(base, "events.jsonl")
		var stderr strings.Builder
		code := runCLI([]string{"run", "--manifest", filepath.Join(base, "missing-manifest.json"), "--ledger", ledger,
			"--evidence-root", filepath.Join(base, "evidence"), "--service-root", root}, io.Discard, &stderr)
		return code, stderr.String(), ledger
	}

	t.Run("serve, unreadable", func(t *testing.T) {
		code, stderr := serveUntilAdmission(t, unreadable(t))
		if code != 1 || !strings.Contains(stderr, "abcp serve: whether a relocation of this service root is unfinished cannot be read") ||
			!strings.Contains(stderr, "not a directory") || strings.Contains(stderr, "run the same") {
			t.Fatalf("serve on an unreadable relocation folder: %d %q", code, stderr)
		}
	})
	t.Run("run, unfinished", func(t *testing.T) {
		code, stderr, ledger := run(t, unfinished(t))
		if code != 1 || !strings.Contains(stderr, "abcp run: a relocation of this service root is unfinished") ||
			!strings.Contains(stderr, "run the same abcp relocate or abcp relocate-provider-proofs again") {
			t.Fatalf("run on a root with an unfinished relocation: %d %q", code, stderr)
		}
		if _, err := os.Lstat(ledger); !os.IsNotExist(err) {
			t.Fatal("a refused run wrote its ledger:", err)
		}
	})
	t.Run("run, unreadable", func(t *testing.T) {
		code, stderr, _ := run(t, unreadable(t))
		if code != 1 || !strings.Contains(stderr, "abcp run: whether a relocation of this service root is unfinished cannot be read") ||
			!strings.Contains(stderr, "not a directory") || strings.Contains(stderr, "run the same") {
			t.Fatalf("run on an unreadable relocation folder: %d %q", code, stderr)
		}
	})
	t.Run("run, never relocated", func(t *testing.T) {
		// Past the guard, the run stops at its missing manifest, as before.
		code, stderr, _ := run(t, newRoot(t))
		if code != 1 || strings.Contains(stderr, "relocation") || !strings.Contains(stderr, "open manifest:") {
			t.Fatalf("run on a root never relocated: %d %q", code, stderr)
		}
	})
}

//go:build linux

package main

import (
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

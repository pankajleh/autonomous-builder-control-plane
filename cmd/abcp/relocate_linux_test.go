//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	stderr.Reset()
	if code := runCLI([]string{"relocate", "--service-root", root, "--manifest", manifest}, &stdout, &stderr); code != 3 ||
		!strings.Contains(stderr.String(), "nothing to relocate") {
		t.Fatalf("relocate on its own disk exit %d: %s", code, stderr.String())
	}
	if code := runCLI([]string{"relocate", "--service-root", root}, &stdout, &stderr); code != 2 {
		t.Fatal("relocate without a manifest:", code)
	}
}

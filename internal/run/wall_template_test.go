package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// The repository's template wall file has the live layout (builder pool, Stream B's review of
// docs/plans/builder-pool-protocol.md): a builder loads the same bytes, and one without the template mirror must load
// it, so the mirror is a canary; templates, library and brands are shared read roots; the libraries are the kits.
func TestTheTemplateWallFileHasTheLiveLayout(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "build-wall", "build-wall.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file BuildWallFileV1
	if err := strictjson.Decode(data, &file); err != nil || file.SchemaVersion != 1 {
		t.Fatalf("the template does not decode strictly: %v", err)
	}
	vendor := "/home/devagent/autobuild-vendor/"
	var libraries []string
	for _, kit := range []string{"forms", "eol", "node", "expo", "pwa", "electron", "extension", "shopify", "woo", "woo-plugin", "wp-site"} {
		libraries = append(libraries, vendor+kit)
	}
	if strings.Join(file.Libraries, " ") != strings.Join(libraries, " ") {
		t.Fatalf("libraries = %v", file.Libraries)
	}
	shared := map[string]bool{}
	for _, root := range file.ReadRoots {
		if root.Shared {
			shared[root.Path] = true
		}
	}
	for _, name := range []string{"templates", "library", "brands"} {
		if !shared[vendor+name] {
			t.Errorf("%s is not a shared read root", name)
		}
	}
	if len(shared) != 3 {
		t.Errorf("shared read roots = %v", shared)
	}
	mirror := false
	for _, canary := range file.Canaries {
		mirror = mirror || canary == vendor+"templates-mirror.git"
	}
	if !mirror {
		t.Error("the template mirror is not a canary")
	}
	// checkWallFile's rules that need no disk: no canary inside a path a build may be shown, no read root overlapping
	// another or what every build is shown, nothing overlapping the builds root or the home.
	bound := append(append(append([]string{}, file.System...), file.Tools...), file.Libraries...)
	roots := readRootPaths(file.ReadRoots)
	for _, canary := range file.Canaries {
		for _, other := range append(append([]string{}, bound...), roots...) {
			if within(other, canary) {
				t.Errorf("canary %s is inside %s", canary, other)
			}
		}
	}
	for index, root := range roots {
		for _, other := range append(append([]string{}, bound...), roots[:index]...) {
			if within(other, root) || within(root, other) {
				t.Errorf("read root %s overlaps %s", root, other)
			}
		}
	}
	for _, path := range append(append([]string{}, bound...), roots...) {
		if within(path, file.BuildsRoot) || within(file.BuildsRoot, path) || path == file.Home {
			t.Errorf("%s overlaps the builds root or the home", path)
		}
	}
}

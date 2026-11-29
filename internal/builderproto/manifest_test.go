package builderproto

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const liveManifest = "testdata/live-sync-manifest-20261129.json"

// copyManifest copies a manifest to a private file of mode, as the packer leaves it (a checkout's mode may differ).
func copyManifest(t *testing.T, data []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, mode)
	return path
}

// Stream B's re-check: the live manifest lists the wall file among its files, which the reader refused.
func TestTheLiveManifestReads(t *testing.T) {
	data, err := os.ReadFile(liveManifest)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := ReadSyncManifest(copyManifest(t, data, 0o644))
	if err != nil {
		t.Fatalf("the live manifest: %v", err)
	}
	if len(facts.Folders) != 18 || facts.WallFileSHA256 != "851ae5b79a1202bcbdb501528b7a573fa172816a165cd9107a5826ab17aa37ea" {
		t.Fatalf("folders %d, wall %s", len(facts.Folders), facts.WallFileSHA256)
	}
	roles := map[string]SyncFile{}
	for _, file := range facts.Files {
		roles[file.Role] = file
	}
	if len(facts.Files) != 3 || roles["ralphex"].SHA256 == "" || roles["abcp"].Target != "/usr/local/bin/abcp" || roles["wall"].SHA256 != facts.WallFileSHA256 ||
		roles["wall"].Target != "/var/lib/abcp-builder/build-wall.json" {
		t.Fatalf("files = %+v", facts.Files)
	}
}

func TestAManifestWhoseWallFileIsNotItsOwnWallIsRefused(t *testing.T) {
	data, _ := os.ReadFile(liveManifest)
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, file := range manifest["files"].([]any) {
		if entry := file.(map[string]any); entry["role"] == "wall" {
			entry["sha256"] = strings.Repeat("0", 64)
		}
	}
	edited, _ := json.Marshal(manifest)
	if _, err := ReadSyncManifest(copyManifest(t, edited, 0o644)); err == nil || !strings.Contains(err.Error(), "wall file") {
		t.Fatalf("a wall file of other bytes than its wall_file_sha256: %v", err)
	}
	// Unknown fields are the packer's: they are ignored.
	manifest["packer_version"] = "1.2"
	extra, _ := json.Marshal(manifest)
	if _, err := ReadSyncManifest(copyManifest(t, extra, 0o644)); err == nil || !strings.Contains(err.Error(), "wall file") {
		t.Fatalf("an unknown field changed the reading: %v", err)
	}
}

func TestAManifestIsReadOnceThroughNoLinkAndWithinItsLimit(t *testing.T) {
	data, _ := os.ReadFile(liveManifest)
	path := copyManifest(t, data, 0o644)
	link := filepath.Join(filepath.Dir(path), "link.json")
	os.Symlink(path, link)
	if _, err := ReadSyncManifest(link); err == nil {
		t.Fatal("a manifest read through a link")
	}
	if _, err := ReadSyncManifest(copyManifest(t, data, 0o666)); err == nil {
		t.Fatal("a manifest others may write was read")
	}
	big := append(append([]byte{}, data[:len(data)-2]...), []byte(`,"padding":"`+strings.Repeat("x", MaxSyncManifestBytes)+`"}`)...)
	if _, err := ReadSyncManifest(copyManifest(t, big, 0o644)); err == nil {
		t.Fatal("a manifest past its limit was read")
	}
}

// Stream B's review of PR 2: a Ralphex packed to another target than its path is one no dispatch finds on a builder.
func TestAManifestThatPacksRalphexToAnotherTargetIsRefused(t *testing.T) {
	data, _ := os.ReadFile(liveManifest)
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, file := range manifest["files"].([]any) {
		if entry := file.(map[string]any); entry["role"] == "ralphex" {
			entry["target"] = "/opt/ralphex"
		}
	}
	edited, _ := json.Marshal(manifest)
	if _, err := ReadSyncManifest(copyManifest(t, edited, 0o644)); err == nil || !strings.Contains(err.Error(), "another target") {
		t.Fatalf("Ralphex packed to another target: %v", err)
	}
	// The same target as its path, written out, reads.
	for _, file := range manifest["files"].([]any) {
		if entry := file.(map[string]any); entry["role"] == "ralphex" {
			entry["target"] = entry["path"]
		}
	}
	same, _ := json.Marshal(manifest)
	if _, err := ReadSyncManifest(copyManifest(t, same, 0o644)); err != nil {
		t.Fatalf("Ralphex packed to its own path: %v", err)
	}
}

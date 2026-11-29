package builderproto

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// MaxSyncManifestBytes bounds a sync manifest.
const MaxSyncManifestBytes = 4 << 20

// DefaultSyncManifestFile is the packer's manifest on df-live-1 (Stream B's, root-written, 0644), and the one a
// builder's boot sync extracted by.
const DefaultSyncManifestFile = "/var/lib/df-builder-sync/manifest.json"

// SyncManifestV1 is the packer's manifest: one zstd tar per synced folder, each with its tree's fingerprint, and the
// files it packs (Ralphex, serve's running abcp, the wall file), each with its path on df-live-1 and its target on a
// builder. It is the packer's format: fields ABCP does not read (size, mode, object, entries, bytes) are ignored.
type SyncManifestV1 struct {
	SchemaVersion  int    `json:"schema_version"`
	PackedAt       string `json:"packed_at"`
	WallFileSHA256 string `json:"wall_file_sha256"`
	Folders        []struct {
		Path        string `json:"path"`
		Role        string `json:"role"`
		Fingerprint string `json:"fingerprint"`
	} `json:"folders"`
	Files []struct {
		Path   string `json:"path"`
		Role   string `json:"role"`
		Target string `json:"target"`
		SHA256 string `json:"sha256"`
	} `json:"files"`
}

// SyncFolder is one synced folder and its fingerprint; SyncFile one packed file and its digest.
type SyncFolder struct {
	Path        string `json:"path"`
	Role        string `json:"role"`
	Fingerprint string `json:"fingerprint"`
}

// SyncFile's Path is the file on df-live-1, Target where a builder has it (Path when the packer names none).
type SyncFile struct {
	Path   string `json:"path"`
	Role   string `json:"role"`
	Target string `json:"target,omitempty"`
	SHA256 string `json:"sha256"`
}

// SyncFacts are a sync manifest's facts registration compares: the wall file it was packed with, each folder's
// fingerprint and each file's digest, sorted by path.
type SyncFacts struct {
	WallFileSHA256 string       `json:"wall_file_sha256"`
	Folders        []SyncFolder `json:"folders"`
	Files          []SyncFile   `json:"files"`
}

var syncRoles = map[string]bool{"tools": true, "library": true, "shared_root": true}
var fileRoles = map[string]bool{"ralphex": true, "abcp": true, "wall": true}

// ReadSyncManifest reads a sync manifest: a regular file with no link in its path, written by its owner alone (root's
// packer, or the builder's boot sync), schema 1, every path absolute and clean and named once, every digest a SHA-256.
func ReadSyncManifest(path string) (SyncFacts, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return SyncFacts{}, errors.New("the sync manifest's path must be absolute and clean")
	}
	if resolved, err := filepath.EvalSymlinks(path); err != nil {
		return SyncFacts{}, fmt.Errorf("the sync manifest %s is not there: %w", path, err)
	} else if resolved != path {
		return SyncFacts{}, fmt.Errorf("the sync manifest %s has a link in its path", path)
	}
	// Opened once, never through a link, checked on the open file, and read within its limit.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return SyncFacts{}, fmt.Errorf("open the sync manifest %s: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return SyncFacts{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Size() > MaxSyncManifestBytes {
		return SyncFacts{}, fmt.Errorf("the sync manifest %s is not a regular file of at most 4 MiB written by its owner alone", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxSyncManifestBytes+1))
	if err != nil {
		return SyncFacts{}, err
	}
	if len(data) > MaxSyncManifestBytes {
		return SyncFacts{}, fmt.Errorf("the sync manifest %s is larger than 4 MiB", path)
	}
	var manifest SyncManifestV1
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.SchemaVersion != 1 || !ValidDigest(manifest.WallFileSHA256) {
		return SyncFacts{}, fmt.Errorf("the sync manifest %s does not decode as schema 1 with its wall file's digest", path)
	}
	facts := SyncFacts{WallFileSHA256: manifest.WallFileSHA256, Folders: []SyncFolder{}, Files: []SyncFile{}}
	seen := map[string]bool{}
	cleanPath := func(value string) bool {
		ok := filepath.IsAbs(value) && filepath.Clean(value) == value && !seen[value]
		seen[value] = true
		return ok
	}
	for _, folder := range manifest.Folders {
		if !cleanPath(folder.Path) || !syncRoles[folder.Role] || folder.Fingerprint == "" || len(folder.Fingerprint) > 128 || strings.ContainsAny(folder.Fingerprint, " \n\x00") {
			return SyncFacts{}, fmt.Errorf("the sync manifest %s names a folder badly or twice", path)
		}
		facts.Folders = append(facts.Folders, SyncFolder{Path: folder.Path, Role: folder.Role, Fingerprint: folder.Fingerprint})
	}
	for _, file := range manifest.Files {
		target := file.Target
		if target == "" {
			target = file.Path
		}
		if !cleanPath(file.Path) || !fileRoles[file.Role] || !ValidDigest(file.SHA256) || !filepath.IsAbs(target) || filepath.Clean(target) != target {
			return SyncFacts{}, fmt.Errorf("the sync manifest %s names a file badly or twice", path)
		}
		// A dispatch names Ralphex at its path on df-live-1, and a builder runs it at that same path: a Ralphex packed to
		// another target would be one the builder's dispatches never find (Stream B's review of PR 2).
		if file.Role == "ralphex" && target != file.Path {
			return SyncFacts{}, fmt.Errorf("the sync manifest %s packs Ralphex %s to another target, %s", path, file.Path, target)
		}
		// The wall file it packed must be the one its wall_file_sha256 names.
		if file.Role == "wall" && file.SHA256 != manifest.WallFileSHA256 {
			return SyncFacts{}, fmt.Errorf("the sync manifest %s packed a wall file (sha256 %s) other than its wall_file_sha256 %s", path, file.SHA256, manifest.WallFileSHA256)
		}
		facts.Files = append(facts.Files, SyncFile{Path: file.Path, Role: file.Role, Target: target, SHA256: file.SHA256})
	}
	sort.Slice(facts.Folders, func(i, j int) bool { return facts.Folders[i].Path < facts.Folders[j].Path })
	sort.Slice(facts.Files, func(i, j int) bool { return facts.Files[i].Path < facts.Files[j].Path })
	return facts, nil
}

package builderproto

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// MaxSyncManifestBytes bounds a sync manifest.
const MaxSyncManifestBytes = 1 << 20

// SyncManifestV1 is the packer's manifest (Stream B's, on df-live-1): each synced folder's tree digest, digests only.
// A builder's boot sync extracts the folders by it and leaves the same file for abcp builder to report.
type SyncManifestV1 struct {
	SchemaVersion int          `json:"schema_version"`
	Folders       []SyncFolder `json:"folders"`
}

// ReadSyncManifest reads a sync manifest: a regular file with no link in its path, written by its owner alone, strict
// JSON, every path absolute and clean and named once, every digest a SHA-256. Its folders come back sorted by path.
func ReadSyncManifest(path string) ([]SyncFolder, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("the sync manifest's path must be absolute and clean")
	}
	if resolved, err := filepath.EvalSymlinks(path); err != nil {
		return nil, fmt.Errorf("the sync manifest %s is not there: %w", path, err)
	} else if resolved != path {
		return nil, fmt.Errorf("the sync manifest %s has a link in its path", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Size() > MaxSyncManifestBytes {
		return nil, fmt.Errorf("the sync manifest %s is not a regular file of at most 1 MiB written by its owner alone", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var manifest SyncManifestV1
	if err := strictjson.Decode(data, &manifest); err != nil || manifest.SchemaVersion != 1 {
		return nil, fmt.Errorf("the sync manifest %s does not decode as schema 1", path)
	}
	seen := map[string]bool{}
	for _, folder := range manifest.Folders {
		if !filepath.IsAbs(folder.Path) || filepath.Clean(folder.Path) != folder.Path || seen[folder.Path] || !ValidDigest(folder.TreeSHA256) {
			return nil, fmt.Errorf("the sync manifest %s names a folder badly or twice", path)
		}
		seen[folder.Path] = true
	}
	folders := append([]SyncFolder{}, manifest.Folders...)
	sort.Slice(folders, func(i, j int) bool { return folders[i].Path < folders[j].Path })
	return folders, nil
}

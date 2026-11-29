//go:build linux

package relocation

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// boundaryHook is overridden only by the crash tests, which end the process at a named step.
var boundaryHook = func(string) {}

// verifyHook is overridden only by tests, to make the check after the swap fail.
var verifyHook = func() error { return nil }

var now = func() time.Time { return time.Now().UTC() }

func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// WriteManifest records a service root where its anchors were written, with its ABCP stopped. It writes only opts.Out.
func WriteManifest(opts Options) (Summary, error) {
	root := opts.ServiceRoot
	if err := canonicalRoot(root); err != nil {
		return Summary{}, err
	}
	out, err := filepath.Abs(opts.Out)
	if err != nil || opts.Out == "" {
		return Summary{}, refused("--out must name a file")
	}
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		return Summary{}, refused("%s already exists", out)
	}
	locks, err := acquireLocks(root)
	if err != nil {
		return Summary{}, err
	}
	defer locks.release()
	if _, err := lstat(filepath.Join(root, anchor.StateDirectory, "pending.json")); err == nil {
		return Summary{}, refused("a relocation of %s is unfinished: run abcp relocate there first", root)
	}
	translator := &liveTranslator{recorded: map[string]anchor.Identity{}}
	plan, runs, err := planAll(root, translator)
	if err != nil {
		return Summary{}, refused("%v", err)
	}
	for _, change := range plan.Changes {
		if !bytes.Equal(change.Old, change.New) {
			return Summary{}, refused("%s %s%s does not match its own root: it would not open here", change.Kind, change.Path, xattrSuffix(change.Xattr))
		}
	}
	ledgers, err := ledgerNamespaces(root, runs)
	if err != nil {
		return Summary{}, err
	}
	namespaces := append([]Namespace{{Kind: NamespaceServiceRoot, Path: root}}, ledgers...)
	for _, namespace := range namespaces {
		if relative, err := filepath.Rel(namespace.Path, out); err == nil && relative != ".." && !strings.HasPrefix(relative, "../") {
			return Summary{}, refused("--out %s is inside %s, which the manifest covers", out, namespace.Path)
		}
	}
	scanned, err := scan(namespaces)
	if err != nil {
		return Summary{}, err
	}
	entries, err := topLevel(root)
	if err != nil {
		return Summary{}, err
	}
	rootStat, err := lstat(root)
	if err != nil {
		return Summary{}, refused("%v", err)
	}
	manifest := Manifest{Kind: ManifestKind, SchemaVersion: 1, CreatedAt: now().Format(time.RFC3339Nano), ServiceRoot: root,
		Root: identityOf(rootStat), UID: os.Geteuid(), BootID: bootID(), Command: opts.Command,
		Namespaces: namespaces, TopLevel: entries, Objects: scanned.objects}
	paths := make([]string, 0, len(translator.recorded))
	for path := range translator.recorded {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		index, covered := scanned.byPath[path]
		identity := translator.recorded[path]
		if !covered || scanned.objects[index].Device != identity.Device || scanned.objects[index].Inode != identity.Inode {
			return Summary{}, refused("an anchor names %s, which no anchored namespace holds", path)
		}
		manifest.Identities = append(manifest.Identities, RecordedIdentity{Path: path, Device: identity.Device, Inode: identity.Inode})
	}
	for _, change := range plan.Changes {
		manifest.Anchors = append(manifest.Anchors, Anchor{Kind: change.Kind, Path: change.Path, Xattr: change.Xattr, SHA256: sha256Hex(change.Old)})
	}
	manifest.Heads = heads(root, plan, scanned, namespaces)
	data, err := json.Marshal(manifest)
	if err != nil {
		return Summary{}, err
	}
	data = append(data, '\n')
	if err := writeNewFile(out, data); err != nil {
		return Summary{}, err
	}
	return Summary{ServiceRoot: root, ManifestSHA256: sha256Hex(data), OldRoot: manifest.Root, Namespaces: len(namespaces),
		Objects: len(scanned.objects), Bytes: scanned.bytes, Anchors: len(plan.Changes)}, nil
}

// canonicalRoot refuses a root that is not a canonical absolute path to a directory with no symlink on the way, as
// ABCP's own opens walk it.
func canonicalRoot(root string) error {
	if !canonicalAbsolute(root) {
		return refused("--service-root must be a canonical absolute directory")
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return refused("--service-root %s is not an existing directory reached through no symlink", root)
	}
	return nil
}

func xattrSuffix(name string) string {
	if name == "" {
		return ""
	}
	return " (" + name + ")"
}

// heads answers every chain's head as it stands: the owners' (catalog, journal, activity), the preview journal's and
// each run ledger's size and digest.
func heads(root string, plan anchor.Plan, scanned *scanner, namespaces []Namespace) []Head {
	var result []Head
	for _, head := range plan.Heads {
		result = append(result, Head{Name: head.Name, Value: head.Old})
	}
	if data, err := anchor.ReadFile(filepath.Join(root, "previews", "head"), 128); err == nil {
		result = append(result, Head{Name: "preview-journal", Value: string(data)})
	}
	for index, namespace := range namespaces {
		if namespace.Kind != NamespaceRunLedger {
			continue
		}
		for _, object := range scanned.objects {
			if object.Namespace == index && object.Path == "events.jsonl" {
				result = append(result, Head{Name: "ledger-" + namespace.RunID, Value: fmt.Sprintf("%d:%s", object.Size, object.SHA256)})
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// writeNewFile creates path (which must not exist) 0600, writes data whole and syncs it and its directory.
func writeNewFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	directory, err := anchor.OpenNoFollow(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

// readManifest reads a manifest only from a protected file of the running user.
func readManifest(path string) (Manifest, []byte, error) {
	absolute, err := filepath.Abs(path)
	if err != nil || path == "" {
		return Manifest{}, nil, refused("--manifest must name a file")
	}
	stat, err := lstat(absolute)
	if err != nil {
		return Manifest{}, nil, refused("the manifest cannot be read: %v", err)
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Mode&0o7777 != 0o600 || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		return Manifest{}, nil, refused("the manifest must be a 0600 regular file of the running user with one link")
	}
	data, err := anchor.ReadFile(absolute, MaxManifestBytes)
	if err != nil {
		return Manifest{}, nil, refused("the manifest cannot be read: %v", err)
	}
	var manifest Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || manifest.Kind != ManifestKind || manifest.SchemaVersion != 1 {
		return Manifest{}, nil, refused("the manifest is not a %s", ManifestKind)
	}
	if !canonicalAbsolute(manifest.ServiceRoot) || len(manifest.Namespaces) == 0 || manifest.Namespaces[0].Kind != NamespaceServiceRoot ||
		manifest.Namespaces[0].Path != manifest.ServiceRoot || len(manifest.Objects) > MaxObjects {
		return Manifest{}, nil, refused("the manifest does not describe one service root")
	}
	for _, object := range manifest.Objects {
		if object.Namespace < 0 || object.Namespace >= len(manifest.Namespaces) || filepath.IsAbs(object.Path) ||
			path2Escapes(object.Path) || (object.Type != TypeDirectory && object.Type != TypeFile) {
			return Manifest{}, nil, refused("the manifest names %q, which escapes its namespace or is no directory or file", object.Path)
		}
	}
	return manifest, data, nil
}

func path2Escapes(path string) bool {
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
	return clean != path || clean == ".." || strings.HasPrefix(clean, "../")
}

// compare checks the moved root's objects against the manifest's, one by one.
func compare(manifest Manifest, scanned *scanner) error {
	expected := make(map[string]Object, len(manifest.Objects))
	for _, object := range manifest.Objects {
		expected[objectPath(manifest.Namespaces, object)] = object
	}
	for path, index := range scanned.byPath {
		if _, found := expected[path]; !found {
			return refused("%s is not in the manifest (an extra object)", path)
		}
		_ = index
	}
	for path, want := range expected {
		index, found := scanned.byPath[path]
		if !found {
			return refused("%s is missing", path)
		}
		got := scanned.objects[index]
		switch {
		case got.Type != want.Type:
			return refused("%s is a %s, not a %s", path, got.Type, want.Type)
		case got.Mode != want.Mode:
			return refused("%s has mode %s, not %s", path, got.Mode, want.Mode)
		case got.Size != want.Size || got.SHA256 != want.SHA256:
			return refused("%s's content is not the manifest's", path)
		case !sameXattrs(got.Xattrs, want.Xattrs):
			return refused("%s's extended attributes are not the manifest's (copy with rsync -aX)", path)
		}
	}
	return nil
}

func sameXattrs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for name, value := range a {
		if b[name] != value {
			return false
		}
	}
	return true
}

// pending is the relocation in progress, kept in relocation/pending.json.
type pending struct {
	Kind           string          `json:"kind"`
	SchemaVersion  int             `json:"schema_version"`
	State          string          `json:"state"`
	ManifestSHA256 string          `json:"manifest_sha256"`
	StartedAt      string          `json:"started_at"`
	Command        []string        `json:"command"`
	OldRoot        anchor.Identity `json:"old_root"`
	NewRoot        anchor.Identity `json:"new_root"`
	Files          []pendingFile   `json:"files"`
	Xattrs         []pendingXattr  `json:"xattrs"`
	Heads          []anchor.Head   `json:"heads"`
	Identities     []identityPair  `json:"identities"`
	Objects        int             `json:"objects"`
}

type pendingFile struct {
	Kind      string          `json:"kind"`
	Path      string          `json:"path"`
	Stage     string          `json:"stage"`
	Backup    string          `json:"backup"`
	Staged    anchor.Identity `json:"staged"`
	Original  anchor.Identity `json:"original"`
	OldSHA256 string          `json:"old_sha256"`
	NewSHA256 string          `json:"new_sha256"`
}

type pendingXattr struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
	Name string `json:"name"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

type identityPair struct {
	Path string          `json:"path"`
	Old  anchor.Identity `json:"old"`
	New  anchor.Identity `json:"new"`
}

const (
	stateStaging     = "staging"
	statePrepared    = "prepared"
	stateApplied     = "applied"
	stateRollingBack = "rolling-back"
)

func stateDirectory(root string) string { return filepath.Join(root, anchor.StateDirectory) }

func pendingPath(root string) string { return filepath.Join(stateDirectory(root), "pending.json") }

func applyingPath(root string) string {
	return filepath.Join(stateDirectory(root), anchor.ApplyingName)
}

func ensureStateDirectory(root string) error {
	if err := os.Mkdir(stateDirectory(root), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	stat, err := lstat(stateDirectory(root))
	if err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFDIR || stat.Mode&0o7777 != 0o700 || int(stat.Uid) != os.Geteuid() {
		return refused("%s is not a 0700 directory of the running user", stateDirectory(root))
	}
	return syncDirectory(root)
}

// replaceFile writes data to path whole: a new file beside it, synced, renamed over it, and the directory synced.
func replaceFile(path string, data []byte) error {
	temporary := path + ".next"
	_ = os.Remove(temporary)
	if err := writeNewFile(temporary, data); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func savePending(root string, record pending) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return replaceFile(pendingPath(root), append(data, '\n'))
}

func loadPending(root string) (pending, bool, error) {
	data, err := anchor.ReadFile(pendingPath(root), MaxManifestBytes)
	if errors.Is(err, syscall.ENOENT) {
		return pending{}, false, nil
	}
	if err != nil {
		return pending{}, false, refused("%s cannot be read: %v", pendingPath(root), err)
	}
	var record pending
	if json.Unmarshal(data, &record) != nil || record.Kind != PendingKind || record.SchemaVersion != 1 {
		return pending{}, false, refused("%s is not a relocation in progress", pendingPath(root))
	}
	return record, true, nil
}

func exists(path string) (bool, anchor.Identity, error) {
	stat, err := lstat(path)
	if errors.Is(err, syscall.ENOENT) {
		return false, anchor.Identity{}, nil
	}
	if err != nil {
		return false, anchor.Identity{}, err
	}
	return true, identityOf(stat), nil
}

func fileSHA256(path string) (string, error) {
	data, err := anchor.ReadFile(path, activity.MaxBytes+1)
	if err != nil {
		return "", err
	}
	return sha256Hex(data), nil
}

func setAttribute(path, name string, value []byte) error {
	file, err := anchor.OpenNoFollow(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := anchor.SetFileXattr(int(file.Fd()), name, value); err != nil {
		return fmt.Errorf("set %s on %s: %w", name, path, err)
	}
	return file.Sync()
}

func attribute(path, name string) ([]byte, bool, error) { return anchor.Xattr(path, name) }

// Relocate checks a moved root against its manifest and rewrites every anchor for the objects' new identities.
func Relocate(opts Options) (Summary, error) {
	root := opts.ServiceRoot
	if err := canonicalRoot(root); err != nil {
		return Summary{}, err
	}
	manifest, manifestData, err := readManifest(opts.Manifest)
	if err != nil {
		return Summary{}, err
	}
	manifestSHA := sha256Hex(manifestData)
	if manifest.ServiceRoot != root {
		return Summary{}, refused("the manifest is for %s, not %s: a root is relocated at the same path", manifest.ServiceRoot, root)
	}
	summary := Summary{ServiceRoot: root, ManifestSHA256: manifestSHA, OldRoot: manifest.Root, Namespaces: len(manifest.Namespaces)}
	locks, err := acquireLocks(root)
	if err != nil {
		return summary, err
	}
	defer func() { locks.release() }()
	record, found, err := loadPending(root)
	if err != nil {
		return summary, err
	}
	if found {
		if record.ManifestSHA256 != manifestSHA {
			return summary, refused("a relocation of %s with another manifest (%s) is unfinished: run abcp relocate with that manifest", root, record.ManifestSHA256)
		}
		switch record.State {
		case stateStaging, statePrepared:
			if marked, _, _ := exists(applyingPath(root)); marked && record.State == statePrepared {
				summary.Recovered = "finished the swap an earlier relocate began"
				if err := rollForward(root, record); err != nil {
					return summary, err
				}
				return finish(root, record, manifestData, opts, locks, summary)
			}
			if err := discardStage(root, record); err != nil {
				return summary, err
			}
			summary.Recovered = "discarded the stage of an earlier relocate that had not swapped anything"
		case stateApplied:
			summary.Recovered = "checked and recorded a swap an earlier relocate finished"
			if err := rollForward(root, record); err != nil {
				return summary, err
			}
			return finish(root, record, manifestData, opts, locks, summary)
		case stateRollingBack:
			if err := rollBack(root, record); err != nil {
				return summary, err
			}
			return summary, fmt.Errorf("%w: an earlier relocate's check failed; its anchors are back as copied", ErrUndone)
		default:
			return summary, refused("%s is in an unknown state %q", pendingPath(root), record.State)
		}
	}
	return relocate(root, manifest, manifestData, manifestSHA, opts, locks, summary)
}

func relocate(root string, manifest Manifest, manifestData []byte, manifestSHA string, opts Options, locks *lockSet, summary Summary) (Summary, error) {
	rootStat, err := lstat(root)
	if err != nil {
		return summary, refused("%v", err)
	}
	newRoot := identityOf(rootStat)
	summary.NewRoot = newRoot
	if newRoot == manifest.Root {
		for _, object := range manifest.Objects {
			path := objectPath(manifest.Namespaces, object)
			stat, err := lstat(path)
			if err != nil || identityOf(stat) != (anchor.Identity{Device: object.Device, Inode: object.Inode}) {
				return summary, refused("the service root was not moved (it is still device %d inode %d) but %s was replaced", newRoot.Device, newRoot.Inode, path)
			}
		}
		return summary, ErrNothingToRelocate
	}
	var rootObject *Object
	for index := range manifest.Objects {
		if manifest.Objects[index].Namespace == 0 && manifest.Objects[index].Path == "." {
			rootObject = &manifest.Objects[index]
		}
	}
	if rootObject == nil {
		return summary, refused("the manifest does not record the service root itself")
	}
	if want, ok := rootObject.Xattrs[runtimecatalog.RootGenerationXattr]; ok {
		got, found, err := attribute(root, runtimecatalog.RootGenerationXattr)
		if err != nil || !found {
			return summary, refused("the copy lost the service root's extended attributes: copy it with rsync -aX")
		}
		if base64.StdEncoding.EncodeToString(got) != want {
			return summary, refused("the manifest was made from another service root")
		}
	}
	for _, entry := range manifest.TopLevel {
		stat, err := lstat(filepath.Join(root, entry.Name))
		kind := "other"
		if err == nil {
			switch stat.Mode & syscall.S_IFMT {
			case syscall.S_IFDIR:
				kind = TypeDirectory
			case syscall.S_IFREG:
				kind = TypeFile
			case syscall.S_IFLNK:
				kind = "symlink"
			}
		}
		if err != nil || kind != entry.Type {
			return summary, refused("%s is missing or no longer a %s", filepath.Join(root, entry.Name), entry.Type)
		}
	}
	scanned, err := scan(manifest.Namespaces)
	if err != nil {
		return summary, err
	}
	if err := compare(manifest, scanned); err != nil {
		return summary, err
	}
	summary.Objects, summary.Bytes = len(scanned.objects), scanned.bytes
	translator := &moveTranslator{old: map[string]anchor.Identity{}, new: map[string]anchor.Identity{}, staged: map[string]stagedFile{}}
	for _, object := range manifest.Objects {
		translator.old[objectPath(manifest.Namespaces, object)] = anchor.Identity{Device: object.Device, Inode: object.Inode}
	}
	for path, index := range scanned.byPath {
		translator.new[path] = anchor.Identity{Device: scanned.objects[index].Device, Inode: scanned.objects[index].Inode}
	}
	discovery, _, err := planAll(root, translator)
	if err != nil {
		return summary, refused("%v", err)
	}
	if err := checkHeads(manifest, discovery); err != nil {
		return summary, err
	}
	for _, head := range manifest.Heads {
		if head.Name != "preview-journal" {
			continue
		}
		if data, err := anchor.ReadFile(filepath.Join(root, "previews", "head"), 128); err != nil || string(data) != head.Value {
			return summary, refused("the preview journal's head is not the manifest's: copy previews/ again")
		}
	}
	var targets []anchor.Change
	for _, change := range discovery.Changes {
		if change.Xattr == "" {
			targets = append(targets, change)
		}
	}
	record := pending{Kind: PendingKind, SchemaVersion: 1, State: stateStaging, ManifestSHA256: manifestSHA, StartedAt: now().Format(time.RFC3339Nano),
		Command: opts.Command, OldRoot: manifest.Root, NewRoot: newRoot, Objects: len(scanned.objects)}
	if err := ensureStateDirectory(root); err != nil {
		return summary, err
	}
	for index, change := range targets {
		stage, backup, err := workPaths(root, manifest.Namespaces, change.Path, index)
		if err != nil {
			return summary, err
		}
		record.Files = append(record.Files, pendingFile{Kind: change.Kind, Path: change.Path, Stage: stage, Backup: backup,
			Original: translator.new[change.Path], OldSHA256: sha256Hex(change.Old)})
	}
	if err := savePending(root, record); err != nil {
		return summary, err
	}
	boundaryHook("staging-recorded")
	for index := range record.Files {
		file, err := os.OpenFile(record.Files[index].Stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return summary, errors.Join(fmt.Errorf("stage %s: %w", record.Files[index].Path, err), discardStage(root, record))
		}
		var stat syscall.Stat_t
		statErr := syscall.Fstat(int(file.Fd()), &stat)
		closeErr := file.Close()
		if statErr != nil || closeErr != nil {
			return summary, errors.Join(fmt.Errorf("stage %s", record.Files[index].Path), statErr, closeErr, discardStage(root, record))
		}
		record.Files[index].Staged = identityOf(stat)
		translator.staged[record.Files[index].Path] = stagedFile{path: record.Files[index].Stage, identity: identityOf(stat)}
	}
	final, _, err := planAll(root, translator)
	if err != nil {
		return summary, errors.Join(refused("%v", err), discardStage(root, record))
	}
	files := map[string]anchor.Change{}
	for _, change := range final.Changes {
		if change.Xattr == "" {
			files[change.Path] = change
			continue
		}
		record.Xattrs = append(record.Xattrs, pendingXattr{Kind: change.Kind, Path: change.Path, Name: change.Xattr,
			Old: base64.StdEncoding.EncodeToString(change.Old), New: base64.StdEncoding.EncodeToString(change.New)})
	}
	if len(files) != len(record.Files) {
		return summary, errors.Join(refused("the anchors to rewrite changed once staged"), discardStage(root, record))
	}
	for index := range record.Files {
		change, found := files[record.Files[index].Path]
		if !found {
			return summary, errors.Join(refused("the anchors to rewrite changed once staged"), discardStage(root, record))
		}
		if err := writeStaged(record.Files[index].Stage, record.Files[index].Staged, change.New); err != nil {
			return summary, errors.Join(err, discardStage(root, record))
		}
		record.Files[index].NewSHA256 = sha256Hex(change.New)
	}
	for _, directory := range stageDirectories(record) {
		if err := syncDirectory(directory); err != nil {
			return summary, errors.Join(err, discardStage(root, record))
		}
	}
	record.Heads = final.Heads
	paths := make([]string, 0, len(translator.old))
	for path := range translator.old {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		next, _ := translator.New(path)
		record.Identities = append(record.Identities, identityPair{Path: path, Old: translator.old[path], New: next})
	}
	record.State = statePrepared
	if err := savePending(root, record); err != nil {
		return summary, errors.Join(err, discardStage(root, record))
	}
	boundaryHook("prepared")
	if err := writeNewFile(applyingPath(root), nil); err != nil {
		return summary, errors.Join(err, discardStage(root, record))
	}
	boundaryHook("committed")
	if err := rollForward(root, record); err != nil {
		return summary, err
	}
	return finish(root, record, manifestData, opts, locks, summary)
}

func checkHeads(manifest Manifest, plan anchor.Plan) error {
	recorded := map[string]string{}
	for _, head := range manifest.Heads {
		recorded[head.Name] = head.Value
	}
	for _, head := range plan.Heads {
		if value, found := recorded[head.Name]; !found || value != head.Old {
			return refused("%s's head is not the manifest's", head.Name)
		}
	}
	return nil
}

func writeStaged(path string, identity anchor.Identity, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	var stat syscall.Stat_t
	if syscall.Fstat(int(file.Fd()), &stat) != nil || identityOf(stat) != identity {
		file.Close()
		return refused("%s was replaced while staged", path)
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// workPaths answers where a rewritten file is staged and where the copied file is kept until the move is recorded:
// relocation/work in the service root, or, for a ledger's anchors, the run's ledger directory, which ABCP never lists.
// Neither is a directory the anchors' owners list, and each is on the target's filesystem, so every swap is a rename.
func workPaths(root string, namespaces []Namespace, target string, index int) (string, string, error) {
	directory := filepath.Join(stateDirectory(root), "work")
	stage, backup := filepath.Join(directory, fmt.Sprintf("%d.new", index)), filepath.Join(directory, fmt.Sprintf("%d.old", index))
	if !within(root, target) {
		directory = ""
		for _, namespace := range namespaces[1:] {
			if within(namespace.Path, target) {
				directory = namespace.Path
			}
		}
		if directory == "" {
			return "", "", refused("%s is in no namespace of the manifest", target)
		}
		stage, backup = filepath.Join(directory, fmt.Sprintf(".relocate-%d.new", index)), filepath.Join(directory, fmt.Sprintf(".relocate-%d.old", index))
	} else if err := os.Mkdir(directory, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", "", err
	}
	work, err := lstat(directory)
	if err != nil {
		return "", "", refused("%v", err)
	}
	file, err := lstat(target)
	if err != nil || file.Dev != work.Dev {
		return "", "", refused("%s is not on the same filesystem as %s, where it would be staged", target, directory)
	}
	return stage, backup, nil
}

func within(base, path string) bool {
	relative, err := filepath.Rel(base, path)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, "../")
}

func stageDirectories(record pending) []string {
	seen := map[string]bool{}
	var directories []string
	for _, file := range record.Files {
		for _, path := range []string{file.Path, file.Stage} {
			directory := filepath.Dir(path)
			if !seen[directory] {
				seen[directory] = true
				directories = append(directories, directory)
			}
		}
	}
	sort.Strings(directories)
	return directories
}

// discardStage removes the staged files of a relocation that swapped nothing, and its record.
func discardStage(root string, record pending) error {
	if marked, _, _ := exists(applyingPath(root)); marked {
		return refused("a relocation is committed; it can only be finished")
	}
	for _, file := range record.Files {
		present, identity, err := exists(file.Stage)
		if err != nil {
			return err
		}
		if present && record.State == statePrepared && identity != file.Staged {
			return refused("%s is not the file this relocation staged", file.Stage)
		}
		if present {
			if err := os.Remove(file.Stage); err != nil {
				return err
			}
		}
		if backup, _, _ := exists(file.Backup); backup {
			return refused("%s exists before anything was swapped", file.Backup)
		}
	}
	for _, directory := range stageDirectories(record) {
		if err := syncDirectory(directory); err != nil {
			return err
		}
	}
	if err := os.Remove(pendingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(stateDirectory(root))
}

// rollForward moves every file and attribute to the new set, from whatever step a crash stopped at.
func rollForward(root string, record pending) error {
	for index, file := range record.Files {
		if err := swapFile(index, file); err != nil {
			return err
		}
	}
	for index, change := range record.Xattrs {
		old, _ := base64.StdEncoding.DecodeString(change.Old)
		next, _ := base64.StdEncoding.DecodeString(change.New)
		current, found, err := attribute(change.Path, change.Name)
		if err != nil || !found || (!bytes.Equal(current, old) && !bytes.Equal(current, next)) {
			return refused("%s's %s is neither the copied value nor the relocated one", change.Path, change.Name)
		}
		if !bytes.Equal(current, next) {
			if err := setAttribute(change.Path, change.Name, next); err != nil {
				return err
			}
		}
		boundaryHook(fmt.Sprintf("xattr-%d-set", index))
	}
	record.State = stateApplied
	if err := savePending(root, record); err != nil {
		return err
	}
	boundaryHook("applied")
	if err := os.Remove(applyingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDirectory(stateDirectory(root)); err != nil {
		return err
	}
	boundaryHook("opened")
	return nil
}

// swapFile keeps the copied file as the backup and puts the staged one in its place: two renames, each finished or
// started again after a crash, whichever step it stopped at.
func swapFile(index int, file pendingFile) error {
	stage, stagedIdentity, err := exists(file.Stage)
	if err != nil {
		return err
	}
	target, targetIdentity, err := exists(file.Path)
	if err != nil {
		return err
	}
	backup, _, err := exists(file.Backup)
	if err != nil {
		return err
	}
	if stage && stagedIdentity != file.Staged {
		return refused("%s is not the file this relocation staged", file.Stage)
	}
	if stage && target && !backup {
		if sum, err := fileSHA256(file.Path); err != nil || sum != file.OldSHA256 {
			return refused("%s changed after it was checked", file.Path)
		}
		if err := os.Rename(file.Path, file.Backup); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(file.Backup)); err != nil {
			return err
		}
		boundaryHook(fmt.Sprintf("file-%d-kept", index))
		target, backup = false, true
	}
	if stage && !target && backup {
		if err := os.Rename(file.Stage, file.Path); err != nil {
			return err
		}
		if err := errors.Join(syncDirectory(filepath.Dir(file.Path)), syncDirectory(filepath.Dir(file.Stage))); err != nil {
			return err
		}
		boundaryHook(fmt.Sprintf("file-%d-swapped", index))
		return nil
	}
	if !stage && target && targetIdentity == file.Staged {
		return nil // swapped; its backup is gone only once the move is recorded
	}
	return refused("%s is in no state a relocation leaves (staged %t, present %t, kept %t)", file.Path, stage, target, backup)
}

// rollBack puts every copied file and attribute back, from whatever step it stopped at.
func rollBack(root string, record pending) error {
	if err := writeNewFile(applyingPath(root), nil); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	for _, file := range record.Files {
		stage, _, err := exists(file.Stage)
		if err != nil {
			return err
		}
		backup, _, err := exists(file.Backup)
		if err != nil {
			return err
		}
		if backup {
			if err := os.Rename(file.Backup, file.Path); err != nil {
				return err
			}
		}
		if stage {
			if err := os.Remove(file.Stage); err != nil {
				return err
			}
		}
		if err := syncDirectory(filepath.Dir(file.Path)); err != nil {
			return err
		}
	}
	for _, change := range record.Xattrs {
		old, _ := base64.StdEncoding.DecodeString(change.Old)
		if err := setAttribute(change.Path, change.Name, old); err != nil {
			return err
		}
	}
	if err := os.Remove(pendingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(applyingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(stateDirectory(root))
}

// finish opens the relocated root as ABCP does, then records the move, or, when it does not open, puts every anchor back.
func finish(root string, record pending, manifestData []byte, opts Options, locks *lockSet, summary Summary) (Summary, error) {
	summary.NewRoot, summary.Files, summary.Attributes = record.NewRoot, len(record.Files), len(record.Xattrs)
	summary.Anchors, summary.Objects = len(record.Files)+len(record.Xattrs), record.Objects
	if sequence, recorded, err := recordedSequence(root, record); err != nil {
		return summary, err
	} else if recorded {
		// A crash after the record: the move was checked and recorded, so only the clean-up is left.
		return cleanUp(root, record, sequence, summary)
	}
	locks.release()
	checkErr := verify(root)
	if relocked, err := acquireLocks(root); err != nil {
		return summary, errors.Join(checkErr, err)
	} else {
		*locks = *relocked
	}
	if checkErr != nil {
		record.State = stateRollingBack
		if err := savePending(root, record); err != nil {
			return summary, errors.Join(checkErr, err)
		}
		if err := rollBack(root, record); err != nil {
			return summary, errors.Join(checkErr, err)
		}
		return summary, fmt.Errorf("%w: %v", ErrUndone, checkErr)
	}
	sequence, err := appendRecord(root, record, manifestData, opts)
	if err != nil {
		return summary, err
	}
	boundaryHook("recorded")
	return cleanUp(root, record, sequence, summary)
}

// cleanUp removes the copied files a recorded move kept, then its pending record.
func cleanUp(root string, record pending, sequence int, summary Summary) (Summary, error) {
	for index, file := range record.Files {
		if err := os.Remove(file.Backup); err != nil && !errors.Is(err, os.ErrNotExist) {
			return summary, err
		}
		boundaryHook(fmt.Sprintf("file-%d-cleaned", index))
	}
	for _, directory := range stageDirectories(record) {
		if err := syncDirectory(directory); err != nil {
			return summary, err
		}
	}
	if err := os.Remove(pendingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return summary, err
	}
	summary.Sequence = sequence
	return summary, syncDirectory(stateDirectory(root))
}

// verify opens the root as ABCP opens it: the catalog and every run and attempt, the journal, the resource guard, the
// activity store and every run's log, and each run's ledger by its registered generation and its run-transition locks.
func verify(root string) error {
	if err := verifyHook(); err != nil {
		return err
	}
	runs, err := runtimecatalog.VerifyRelocated(root)
	if err != nil {
		return err
	}
	if present, _, _ := exists(filepath.Join(root, "actions")); present {
		if err := actioncontrol.VerifyRelocatedJournal(root); err != nil {
			return err
		}
	}
	if present, _, _ := exists(filepath.Join(root, actioncontrol.ResourceGuardDirectory)); present {
		if err := actioncontrol.VerifyRelocatedResourceGuard(root); err != nil {
			return err
		}
	}
	if present, _, _ := exists(filepath.Join(root, "activity")); present {
		if err := activity.VerifyRelocatedStore(root, runs); err != nil {
			return err
		}
	}
	for _, run := range runs {
		generation := ledger.PhysicalGeneration{ParentDevice: run.LedgerGeneration.ParentDevice, ParentInode: run.LedgerGeneration.ParentInode,
			FileDevice: run.LedgerGeneration.FileDevice, FileInode: run.LedgerGeneration.FileInode}
		if err := ledger.VerifyRelocatedLedger(run.CanonicalLedgerPath, generation); err != nil {
			return fmt.Errorf("run %s's ledger: %w", run.RunID, err)
		}
	}
	return nil
}

// RecordV1 is one line of the relocation ledger, relocation/history.jsonl.
type RecordV1 struct {
	Kind              string          `json:"kind"`
	SchemaVersion     int             `json:"schema_version"`
	Sequence          int             `json:"sequence"`
	PriorRecordSHA256 string          `json:"prior_record_sha256,omitempty"`
	RelocatedAt       string          `json:"relocated_at"`
	StartedAt         string          `json:"started_at"`
	Command           []string        `json:"command"`
	ServiceRoot       string          `json:"service_root"`
	ManifestSHA256    string          `json:"manifest_sha256"`
	ManifestCreatedAt string          `json:"manifest_created_at"`
	ManifestBootID    string          `json:"manifest_boot_id"`
	BootID            string          `json:"boot_id"`
	OldRoot           anchor.Identity `json:"old_root"`
	NewRoot           anchor.Identity `json:"new_root"`
	Objects           int             `json:"objects"`
	Files             int             `json:"files"`
	Xattrs            int             `json:"xattrs"`
	Heads             []anchor.Head   `json:"heads"`
	IdentitiesSHA256  string          `json:"identities_sha256"`
}

// identitiesV1 is relocation/<sequence>.identities.json: every object's old and new identity.
type identitiesV1 struct {
	Kind       string         `json:"kind"`
	Sequence   int            `json:"sequence"`
	Identities []identityPair `json:"identities"`
}

func appendRecord(root string, record pending, manifestData []byte, opts Options) (int, error) {
	historyPath := filepath.Join(stateDirectory(root), "history.jsonl")
	history, err := anchor.ReadFile(historyPath, 64<<20)
	if errors.Is(err, syscall.ENOENT) {
		history, err = nil, nil
	}
	if err != nil {
		return 0, refused("%s cannot be read: %v", historyPath, err)
	}
	lines, prior, err := checkHistory(root, history)
	if err != nil {
		return 0, err
	}
	if last, found := lastRecord(history); found && entry(last).ManifestSHA256 == record.ManifestSHA256 && entry(last).StartedAt == record.StartedAt {
		return entry(last).Sequence, nil // written once, by this relocation, before a crash
	}
	sequence := lines + 1
	var manifest Manifest
	_ = json.Unmarshal(manifestData, &manifest)
	identities, err := json.Marshal(identitiesV1{Kind: "ServiceRootRelocationIdentitiesV1", Sequence: sequence, Identities: record.Identities})
	if err != nil {
		return 0, err
	}
	identities = append(identities, '\n')
	for _, item := range []struct {
		name string
		data []byte
	}{{fmt.Sprintf("%04d.identities.json", sequence), identities}, {fmt.Sprintf("%04d.manifest.json", sequence), manifestData}} {
		path := filepath.Join(stateDirectory(root), item.name)
		_ = os.Remove(path) // a crash after writing it and before the record leaves one to write again
		if err := writeNewFile(path, item.data); err != nil {
			return 0, err
		}
	}
	line, err := json.Marshal(RecordV1{Kind: RecordKind, SchemaVersion: 1, Sequence: sequence, PriorRecordSHA256: prior,
		RelocatedAt: now().Format(time.RFC3339Nano), StartedAt: record.StartedAt, Command: opts.Command, ServiceRoot: root,
		ManifestSHA256: record.ManifestSHA256, ManifestCreatedAt: manifest.CreatedAt, ManifestBootID: manifest.BootID, BootID: bootID(),
		OldRoot: record.OldRoot, NewRoot: record.NewRoot, Objects: record.Objects, Files: len(record.Files), Xattrs: len(record.Xattrs),
		Heads: record.Heads, IdentitiesSHA256: sha256Hex(identities)})
	if err != nil {
		return 0, err
	}
	next := append(append(append([]byte(nil), history...), line...), '\n')
	if err := replaceFile(historyPath, next); err != nil {
		return 0, err
	}
	if err := replaceFile(filepath.Join(stateDirectory(root), "head"), []byte(sha256Hex(line))); err != nil {
		return 0, err
	}
	return sequence, nil
}

func lastRecord(history []byte) ([]byte, bool) {
	trimmed := bytes.TrimSuffix(history, []byte("\n"))
	if len(trimmed) == 0 {
		return nil, false
	}
	return trimmed[bytes.LastIndexByte(trimmed, '\n')+1:], true
}

func entry(line []byte) RecordV1 {
	var record RecordV1
	_ = json.Unmarshal(line, &record)
	return record
}

// recordedSequence answers whether the relocation ledger already records this relocation, and as which sequence.
func recordedSequence(root string, record pending) (int, bool, error) {
	history, err := anchor.ReadFile(filepath.Join(stateDirectory(root), "history.jsonl"), 64<<20)
	if errors.Is(err, syscall.ENOENT) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, refused("the relocation ledger cannot be read: %v", err)
	}
	if _, _, err := checkHistory(root, history); err != nil {
		return 0, false, err
	}
	last, found := lastRecord(history)
	if !found || entry(last).ManifestSHA256 != record.ManifestSHA256 || entry(last).StartedAt != record.StartedAt {
		return 0, false, nil
	}
	return entry(last).Sequence, true, nil
}

// checkHistory checks the relocation ledger's chain and its head, and answers how many records it holds and the last
// record's digest.
func checkHistory(root string, history []byte) (int, string, error) {
	prior := ""
	count := 0
	for _, line := range bytes.Split(bytes.TrimSuffix(history, []byte("\n")), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry RecordV1
		if json.Unmarshal(line, &entry) != nil || entry.Kind != RecordKind || entry.Sequence != count+1 || entry.PriorRecordSHA256 != prior {
			return 0, "", refused("the relocation ledger's record %d does not check", count+1)
		}
		count++
		prior = sha256Hex(line)
	}
	head, err := anchor.ReadFile(filepath.Join(stateDirectory(root), "head"), 128)
	if count == 0 && errors.Is(err, syscall.ENOENT) {
		return 0, "", nil
	}
	if err != nil || string(head) != prior {
		return 0, "", refused("the relocation ledger's head is not its last record")
	}
	return count, prior, nil
}

// History answers the relocation ledger's records, checked.
func History(root string) ([]RecordV1, error) {
	history, err := anchor.ReadFile(filepath.Join(stateDirectory(root), "history.jsonl"), 64<<20)
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, _, err := checkHistory(root, history); err != nil {
		return nil, err
	}
	var records []RecordV1
	for _, line := range bytes.Split(bytes.TrimSuffix(history, []byte("\n")), []byte("\n")) {
		var entry RecordV1
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, err
		}
		records = append(records, entry)
	}
	return records, nil
}

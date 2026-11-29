//go:build linux

package relocation

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

// verifyHook is overridden only by tests: it runs first in the check of the moved root.
var verifyHook = func() error { return nil }

var now = func() time.Time { return time.Now().UTC() }

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// recordName is a file the relocation ledger keeps for each move.
var recordName = regexp.MustCompile(`^[0-9]{4}\.(identities|manifest)\.json$`)

func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// WriteManifest records a service root where its anchors were written, with its ABCP stopped. It writes only opts.Out.
func WriteManifest(opts Options) (Summary, error) {
	var summary Summary
	err := survey(opts.ServiceRoot, opts.Out, func(manifest Manifest, out string, surveyed Summary) error {
		manifest.Command = opts.Command
		data, err := json.Marshal(manifest)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if err := writeNewFile(out, data); err != nil {
			return err
		}
		summary = surveyed
		summary.ManifestSHA256 = sha256Hex(data)
		return nil
	})
	return summary, err
}

// survey checks a service root where its anchors were written, with its ABCP stopped, and answers its manifest to write
// to out, which must name no existing file and no file in a namespace; write runs with the root's locks still held.
func survey(root, out string, write func(manifest Manifest, out string, summary Summary) error) error {
	if err := canonicalRoot(root); err != nil {
		return err
	}
	out, err := resolveOut(out)
	if err != nil {
		return err
	}
	if within(root, out) {
		return refused("--out %s is inside the service root, which the manifest covers", out)
	}
	// A relocate holds relocation/.lock for its whole run, its check included: a manifest is never made beside one.
	relocationLock, err := lockRelocation(root, false)
	if err != nil {
		return err
	}
	defer relocationLock.Close()
	locks, err := acquireLocks(root)
	if err != nil {
		return err
	}
	defer locks.release()
	if err := checkStateForManifest(root); err != nil {
		return err
	}
	translator := &liveTranslator{recorded: map[string]anchor.Identity{}}
	_, runs, err := planAll(root, translator, nil)
	if err != nil {
		return refused("%v", err)
	}
	// The provider proofs' progress files are outside every namespace: each is found as the collector finds it, and the
	// plan is made again with them, so relocate's own check of each (activity.RelocationPlan) passes here first.
	proofs, err := activity.ProviderProofFiles(root, byRunID(runs))
	if err != nil {
		return refused("activity: %v", err)
	}
	if proofs == nil {
		proofs = []activity.ProviderProofFile{}
	}
	plan, runs, err := planAll(root, translator, proofs)
	if err != nil {
		return refused("%v", err)
	}
	for _, change := range plan.Changes {
		content, err := change.Content()
		if err != nil {
			return refused("%s %s%s: %v", change.Kind, change.Path, xattrSuffix(change.Xattr), err)
		}
		if sha256Hex(content) != change.OldSHA256 {
			return refused("%s %s%s does not match its own root: it would not open here", change.Kind, change.Path, xattrSuffix(change.Xattr))
		}
	}
	ledgers, err := ledgerNamespaces(root, runs)
	if err != nil {
		return err
	}
	namespaces := append([]Namespace{{Kind: NamespaceServiceRoot, Path: root}}, ledgers...)
	for _, namespace := range namespaces {
		if within(namespace.Path, out) {
			return refused("--out %s is inside %s, which the manifest covers", out, namespace.Path)
		}
	}
	scanned, err := scan(namespaces)
	if err != nil {
		return err
	}
	entries, err := topLevel(root)
	if err != nil {
		return err
	}
	rootStat, err := lstat(root)
	if err != nil {
		return refused("%v", err)
	}
	manifest := Manifest{Kind: ManifestKind, SchemaVersion: ManifestSchemaVersion, CreatedAt: now().Format(time.RFC3339Nano), ServiceRoot: root,
		Root: identityOf(rootStat), UID: os.Geteuid(), BootID: bootID(),
		Namespaces: namespaces, TopLevel: entries, Objects: scanned.objects, ProviderProofs: proofs}
	if err := recordIdentities(&manifest, translator, scanned); err != nil {
		return err
	}
	for _, change := range plan.Changes {
		manifest.Anchors = append(manifest.Anchors, Anchor{Kind: change.Kind, Path: change.Path, Xattr: change.Xattr, SHA256: change.OldSHA256})
	}
	manifest.Heads = heads(root, plan, scanned, namespaces)
	return write(manifest, out, Summary{ServiceRoot: root, OldRoot: manifest.Root, Namespaces: len(namespaces), Objects: len(scanned.objects),
		Bytes: scanned.bytes, Anchors: len(plan.Changes), ProviderProofs: len(proofs)})
}

// recordIdentities lists in the manifest the identity the anchors record for each object they name, each of which must
// be an object of an anchored namespace.
func recordIdentities(manifest *Manifest, translator *liveTranslator, scanned *scanner) error {
	paths := make([]string, 0, len(translator.recorded))
	for path := range translator.recorded {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		index, covered := scanned.byPath[path]
		identity := translator.recorded[path]
		if !covered || scanned.objects[index].Device != identity.Device || scanned.objects[index].Inode != identity.Inode {
			return refused("an anchor names %s, which no anchored namespace holds", path)
		}
		manifest.Identities = append(manifest.Identities, RecordedIdentity{Path: path, Device: identity.Device, Inode: identity.Inode})
	}
	return nil
}

// resolveOut answers --out with its folder resolved through any symlink, so it cannot reach into a namespace that way.
func resolveOut(out string) (string, error) {
	if out == "" {
		return "", refused("--out must name a file")
	}
	absolute, err := filepath.Abs(out)
	if err != nil {
		return "", refused("--out must name a file")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return "", refused("the folder of --out %s must exist: %v", out, err)
	}
	resolved := filepath.Join(parent, filepath.Base(absolute))
	if _, err := os.Lstat(resolved); !errors.Is(err, os.ErrNotExist) {
		return "", refused("%s already exists", resolved)
	}
	return resolved, nil
}

// checkStateForManifest refuses a root whose relocation folder holds anything but the record of finished moves.
func checkStateForManifest(root string) error {
	present, err := checkStateDirectory(root, false)
	if err != nil || !present {
		return err
	}
	names, err := readNames(stateDirectory(root))
	if err != nil {
		return err
	}
	for _, name := range names {
		switch {
		case name == "history.jsonl" || name == "head" || name == ".lock" || recordName.MatchString(name):
		case name == translationName:
			return refused("%s holds %s, from an unfinished abcp relocate-provider-proofs: run it there again first", stateDirectory(root), name)
		case name == "work":
			if left, err := readNames(workDirectory(root)); err != nil || len(left) != 0 {
				return refused("%s holds files of an unfinished relocation: run abcp relocate there first", workDirectory(root))
			}
		default:
			return refused("%s holds %s, from an unfinished relocation: run abcp relocate there first", stateDirectory(root), name)
		}
	}
	history, err := anchor.ReadFile(filepath.Join(stateDirectory(root), "history.jsonl"), 64<<20)
	if errors.Is(err, syscall.ENOENT) {
		history = nil
	} else if err != nil {
		return refused("the relocation ledger cannot be read: %v", err)
	}
	_, _, err = checkHistory(root, history, nil)
	return err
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
	if err := decoder.Decode(&manifest); err != nil || manifest.Kind != ManifestKind {
		return Manifest{}, nil, refused("the manifest is not a %s", ManifestKind)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return Manifest{}, nil, refused("the manifest is version %d, from an abcp whose relocate-manifest did not list the provider proofs: make it again with this abcp", manifest.SchemaVersion)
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
	for _, item := range manifest.Anchors {
		if !digestPattern.MatchString(item.SHA256) || !canonicalAbsolute(item.Path) {
			return Manifest{}, nil, refused("the manifest names an anchor that is not a canonical path with a digest")
		}
	}
	if err := checkProofEntries(manifest.ProviderProofs); err != nil {
		return Manifest{}, nil, err
	}
	if manifest.Translation != nil {
		return Manifest{}, nil, refused("the manifest records a translation, which only relocate-provider-proofs' own manifest holds")
	}
	return manifest, data, nil
}

// checkProofEntries refuses a provider proof entry relocate-manifest would not write: one per run, a canonical path,
// identities that are digests.
func checkProofEntries(proofs []activity.ProviderProofFile) error {
	seen := map[string]bool{}
	for _, entry := range proofs {
		if runtimecatalog.ValidateIdentifier(entry.RunID) != nil || seen[entry.RunID] || !canonicalAbsolute(entry.Path) ||
			!digestPattern.MatchString(entry.ProofFileIdentity) || !digestPattern.MatchString(entry.FileIdentity) ||
			!digestPattern.MatchString(entry.SHA256) || entry.Size < 0 {
			return refused("the provider proof listed for run %q is not one relocate-manifest records", entry.RunID)
		}
		seen[entry.RunID] = true
	}
	return nil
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
	for path := range scanned.byPath {
		if _, found := expected[path]; !found {
			return refused("%s is not in the manifest (an extra object)", path)
		}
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

// pending is the relocation in progress, kept in relocation/pending.json. relocate trusts none of it until it has
// checked it against the manifest, the moved root and the plan's own staging names.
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

func workDirectory(root string) string { return filepath.Join(stateDirectory(root), "work") }

func pendingPath(root string) string { return filepath.Join(stateDirectory(root), "pending.json") }

func applyingPath(root string) string {
	return filepath.Join(stateDirectory(root), anchor.ApplyingName)
}

// checkStateDirectory answers whether relocation/ exists, refusing one that is a symlink, another kind of object or not
// a 0700 directory of the running user, and the same of its work folder. With create, it makes a missing one.
func checkStateDirectory(root string, create bool) (bool, error) {
	for _, path := range []string{stateDirectory(root), workDirectory(root)} {
		stat, err := lstat(path)
		if errors.Is(err, syscall.ENOENT) {
			if !create {
				if path == stateDirectory(root) {
					return false, nil
				}
				continue
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				return false, err
			}
			if err := syncDirectory(filepath.Dir(path)); err != nil {
				return false, err
			}
			if stat, err = lstat(path); err != nil {
				return false, err
			}
		} else if err != nil {
			return false, refused("%s cannot be read: %v", path, err)
		}
		if stat.Mode&syscall.S_IFMT != syscall.S_IFDIR || stat.Mode&0o7777 != 0o700 || int(stat.Uid) != os.Geteuid() {
			return false, refused("%s is not a 0700 directory of the running user (a symlink or another object is refused)", path)
		}
	}
	return true, nil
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
	present, err := checkStateDirectory(root, false)
	if err != nil || !present {
		return pending{}, false, err
	}
	data, err := anchor.ReadFile(pendingPath(root), MaxManifestBytes)
	if errors.Is(err, syscall.ENOENT) {
		return pending{}, false, nil
	}
	if err != nil {
		return pending{}, false, refused("%s cannot be read: %v", pendingPath(root), err)
	}
	var record pending
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&record) != nil || record.Kind != PendingKind || record.SchemaVersion != 1 {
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

// fileSHA256 hashes a regular file, never through a symlink, without holding it.
func fileSHA256(path string) (string, error) {
	file, err := anchor.OpenNoFollow(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var stat syscall.Stat_t
	if syscall.Fstat(int(file.Fd()), &stat) != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return "", refused("%s is not a regular file", path)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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

// lockRelocation takes relocation/.lock, without waiting, creating it (and relocation/) when create is set; without
// create, a root with no relocation/ answers no lock. A busy lock refuses: another relocate is running on the root.
func lockRelocation(root string, create bool) (*os.File, error) {
	present, err := checkStateDirectory(root, create)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	path := filepath.Join(stateDirectory(root), ".lock")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, refused("%s cannot be opened: %v", path, err)
	}
	var stat syscall.Stat_t
	if syscall.Fstat(int(file.Fd()), &stat) != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Mode&0o7777 != 0o600 ||
		int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		file.Close()
		return nil, refused("%s is not a 0600 file of the running user", path)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, refused("another abcp relocate is running on %s", root)
		}
		return nil, refused("%s cannot be locked: %v", path, err)
	}
	if err := syncDirectory(stateDirectory(root)); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func newToken() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(random[:]), nil
}

// readToken answers the token in the relocation gate.
func readToken(root string) (string, error) {
	data, err := anchor.ReadFile(applyingPath(root), 128)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{32}$`).Match(data) {
		return "", refused("%s is not a relocation gate this relocate wrote", applyingPath(root))
	}
	return string(data), nil
}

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
	if !digestPattern.MatchString(opts.ExpectManifestSHA256) {
		return Summary{}, refused("--expect-manifest-sha256 must be the manifest's SHA-256 as relocate-manifest printed it")
	}
	if opts.ExpectManifestSHA256 != manifestSHA {
		return Summary{}, refused("the manifest's SHA-256 is %s, not %s: it is not the manifest relocate-manifest wrote", manifestSHA, opts.ExpectManifestSHA256)
	}
	if manifest.ServiceRoot != root {
		return Summary{}, refused("the manifest is for %s, not %s: a root is relocated at the same path", manifest.ServiceRoot, root)
	}
	summary := Summary{ServiceRoot: root, ManifestSHA256: manifestSHA, OldRoot: manifest.Root, Namespaces: len(manifest.Namespaces)}
	rootStat, err := lstat(root)
	if err != nil {
		return summary, refused("%v", err)
	}
	current := identityOf(rootStat)
	summary.NewRoot = current
	if current == manifest.Root {
		// Still where the anchors were written: no relocation can be in progress here, and nothing is written.
		locks, err := acquireLocks(root)
		if err != nil {
			return summary, err
		}
		defer locks.release()
		return relocate(root, manifest, manifestData, manifestSHA, opts, locks, summary)
	}
	// One relocate at a time: relocation/.lock is held from here to the end, the check of the moved root included, when
	// ABCP's own locks are let go.
	relocationLock, err := lockRelocation(root, true)
	if err != nil {
		return summary, err
	}
	defer relocationLock.Close()
	locks, err := acquireLocks(root)
	if err != nil {
		return summary, err
	}
	defer func() { locks.release() }()
	record, found, err := loadPending(root)
	if err != nil {
		return summary, err
	}
	gated, _, err := exists(applyingPath(root))
	if err != nil {
		return summary, refused("%v", err)
	}
	if !found {
		if gated {
			return summary, refused("%s exists with no relocation in progress: it was not left by relocate", applyingPath(root))
		}
		return relocate(root, manifest, manifestData, manifestSHA, opts, locks, summary)
	}
	if present, _, err := exists(translationPath(root)); err != nil || present {
		return summary, refused("%s is a translation of provider proofs in progress: run abcp relocate-provider-proofs with its sheet to finish it", pendingPath(root))
	}
	summary, done, err := resume(root, manifest, manifestData, manifestSHA, record, gated, current, opts, locks, summary)
	if done {
		return summary, err
	}
	return relocate(root, manifest, manifestData, manifestSHA, opts, locks, summary)
}

// resume acts on a relocation in progress, once its record checks against its manifest (validatePending): it discards
// a stage that swapped nothing (answering done false, for the caller to start again), or finishes the swap and its
// record, the clean-up of a recorded move, or an undo.
func resume(root string, manifest Manifest, manifestData []byte, manifestSHA string, record pending, gated bool, current anchor.Identity,
	opts Options, locks *lockSet, summary Summary) (Summary, bool, error) {
	if err := validatePending(root, manifest, manifestSHA, record, current); err != nil {
		return summary, true, err
	}
	switch {
	case record.State == stateStaging && !gated:
		if err := discardStage(root, record); err != nil {
			return summary, true, err
		}
		summary.Recovered = "discarded the stage of an earlier relocate that had not swapped anything"
	case record.State == statePrepared && !gated:
		if err := checkRecovery(root, manifest, record, false); err != nil {
			return summary, true, err
		}
		if err := discardStage(root, record); err != nil {
			return summary, true, err
		}
		summary.Recovered = "discarded the stage of an earlier relocate that had not swapped anything"
	case (record.State == statePrepared || record.State == stateApplied) && gated:
		if err := checkRecovery(root, manifest, record, true); err != nil {
			return summary, true, err
		}
		token, err := readToken(root)
		if err != nil {
			return summary, true, err
		}
		summary.Recovered = "finished the swap an earlier relocate began"
		if err := rollForward(root, record); err != nil {
			return summary, true, err
		}
		summary, err = finish(root, record, manifestData, opts, locks, token, summary, manifest.ProviderProofs)
		return summary, true, err
	case record.State == stateApplied && !gated:
		// The gate goes only after the move is recorded: what is left is the clean-up.
		if err := checkRecovery(root, manifest, record, true); err != nil {
			return summary, true, err
		}
		sequence, recorded, err := recordedSequence(root, record)
		if err != nil {
			return summary, true, err
		}
		if !recorded {
			return summary, true, refused("%s is applied but neither gated nor recorded: it was not left by relocate", pendingPath(root))
		}
		summary.Recovered = "finished the clean-up of a recorded relocation"
		summary, err = cleanUp(root, record, sequence, summary)
		return summary, true, err
	case record.State == stateRollingBack:
		if err := checkRecovery(root, manifest, record, true); err != nil {
			return summary, true, err
		}
		if err := rollBack(root, record); err != nil {
			return summary, true, err
		}
		return summary, true, fmt.Errorf("%w: an earlier relocate's check failed; its anchors are back as copied", ErrUndone)
	default:
		return summary, true, refused("%s is in no state relocate leaves (%q, gated %t)", pendingPath(root), record.State, gated)
	}
	return summary, false, nil
}

func relocate(root string, manifest Manifest, manifestData []byte, manifestSHA string, opts Options, locks *lockSet, summary Summary) (Summary, error) {
	newRoot := summary.NewRoot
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
	summary.Objects, summary.Bytes, summary.ProviderProofs = len(scanned.objects), scanned.bytes, len(manifest.ProviderProofs)
	translator := &moveTranslator{old: map[string]anchor.Identity{}, new: map[string]anchor.Identity{}, staged: map[string]stagedFile{}}
	for _, object := range manifest.Objects {
		translator.old[objectPath(manifest.Namespaces, object)] = anchor.Identity{Device: object.Device, Inode: object.Inode}
	}
	for path, index := range scanned.byPath {
		translator.new[path] = anchor.Identity{Device: scanned.objects[index].Device, Inode: scanned.objects[index].Inode}
	}
	discovery, _, err := planAll(root, translator, manifest.ProviderProofs)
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
	if err := sameAnchors(manifest, discovery); err != nil {
		return summary, err
	}
	return apply(root, manifest, manifestData, manifestSHA, opts, locks, summary, translator, discovery, func(t anchor.Translator) (anchor.Plan, error) {
		plan, _, err := planAll(root, t, manifest.ProviderProofs)
		return plan, err
	})
}

// apply rewrites the anchors discovery plans, all or nothing (docs/plans/relocate-service-root.md, step 4): it records
// them, stages each file's new bytes (replan plans again once the staged files' identities are known), raises the gate,
// swaps every file and attribute, checks the root opens as ABCP opens it and records the move, or puts every anchor back.
// translator holds manifest's identities as the old ones and the root's as the new ones.
func apply(root string, manifest Manifest, manifestData []byte, manifestSHA string, opts Options, locks *lockSet, summary Summary,
	translator *moveTranslator, discovery anchor.Plan, replan func(anchor.Translator) (anchor.Plan, error)) (Summary, error) {
	newRoot := summary.NewRoot
	if _, err := checkStateDirectory(root, true); err != nil {
		return summary, err
	}
	if left, err := readNames(workDirectory(root)); err != nil || len(left) != 0 {
		return summary, refused("%s holds files no relocation in progress names", workDirectory(root))
	}
	record := pending{Kind: PendingKind, SchemaVersion: 1, State: stateStaging, ManifestSHA256: manifestSHA, StartedAt: now().Format(time.RFC3339Nano),
		Command: opts.Command, OldRoot: manifest.Root, NewRoot: newRoot, Objects: len(manifest.Objects)}
	index := 0
	for _, change := range discovery.Changes {
		if change.Xattr != "" {
			continue
		}
		stage, backup, err := workNames(root, manifest.Namespaces, change.Path, index)
		if err != nil {
			return summary, err
		}
		work, err := lstat(filepath.Dir(stage))
		if err != nil || uint64(work.Dev) != translator.new[change.Path].Device {
			return summary, refused("%s is not on the same filesystem as %s, where it would be staged", change.Path, filepath.Dir(stage))
		}
		record.Files = append(record.Files, pendingFile{Kind: change.Kind, Path: change.Path, Stage: stage, Backup: backup,
			Original: translator.new[change.Path], OldSHA256: change.OldSHA256})
		index++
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
	final, err := replan(translator)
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
		if !found || change.OldSHA256 != record.Files[index].OldSHA256 {
			return summary, errors.Join(refused("the anchors to rewrite changed once staged"), discardStage(root, record))
		}
		content, err := change.Content()
		if err != nil {
			return summary, errors.Join(refused("%v", err), discardStage(root, record))
		}
		if err := writeStaged(record.Files[index].Stage, record.Files[index].Staged, content); err != nil {
			return summary, errors.Join(err, discardStage(root, record))
		}
		record.Files[index].NewSHA256 = sha256Hex(content)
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
	token, err := newToken()
	if err != nil {
		return summary, errors.Join(err, discardStage(root, record))
	}
	if err := writeNewFile(applyingPath(root), []byte(token)); err != nil {
		return summary, errors.Join(err, discardStage(root, record))
	}
	boundaryHook("committed")
	if err := rollForward(root, record); err != nil {
		return summary, err
	}
	return finish(root, record, manifestData, opts, locks, token, summary, manifest.ProviderProofs)
}

// sameAnchors checks that the plan rewrites exactly the anchors the manifest recorded, in its order: pending records
// are checked against this order later.
func sameAnchors(manifest Manifest, plan anchor.Plan) error {
	if len(manifest.Anchors) != len(plan.Changes) {
		return refused("the moved root holds %d anchors, the manifest %d", len(plan.Changes), len(manifest.Anchors))
	}
	for index, change := range plan.Changes {
		recorded := manifest.Anchors[index]
		if recorded.Kind != change.Kind || recorded.Path != change.Path || recorded.Xattr != change.Xattr || recorded.SHA256 != change.OldSHA256 {
			return refused("anchor %s %s%s is not the manifest's", change.Kind, change.Path, xattrSuffix(change.Xattr))
		}
	}
	return nil
}

// workNames answers where the index-th rewritten file is staged and where the copied file is kept until the move is
// recorded: relocation/work in the service root, or, for a ledger's anchors, the run's ledger directory, which ABCP
// never lists. Neither is a directory an anchor's owner lists, and each is on the target's filesystem.
func workNames(root string, namespaces []Namespace, target string, index int) (string, string, error) {
	if within(root, target) {
		return filepath.Join(workDirectory(root), fmt.Sprintf("%d.new", index)), filepath.Join(workDirectory(root), fmt.Sprintf("%d.old", index)), nil
	}
	for _, namespace := range namespaces[1:] {
		if within(namespace.Path, target) {
			return filepath.Join(namespace.Path, fmt.Sprintf(".relocate-%d.new", index)), filepath.Join(namespace.Path, fmt.Sprintf(".relocate-%d.old", index)), nil
		}
	}
	return "", "", refused("%s is in no namespace of the manifest", target)
}

func within(base, path string) bool {
	relative, err := filepath.Rel(base, path)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, "../")
}

// validatePending checks a relocation in progress against the manifest, the root it was begun on and the staging names
// the manifest's anchors give, before anything in it is acted on.
func validatePending(root string, manifest Manifest, manifestSHA string, record pending, current anchor.Identity) error {
	if record.ManifestSHA256 != manifestSHA {
		return refused("a relocation of %s with another manifest (%s) is unfinished: run abcp relocate with that manifest", root, record.ManifestSHA256)
	}
	if record.OldRoot != manifest.Root || record.NewRoot != current {
		return refused("the relocation in %s was begun for another root or on another disk (%s, here %s): it was not left here by relocate", pendingPath(root), record.NewRoot, current)
	}
	var fileAnchors, xattrAnchors []Anchor
	for _, item := range manifest.Anchors {
		if item.Xattr == "" {
			fileAnchors = append(fileAnchors, item)
		} else {
			xattrAnchors = append(xattrAnchors, item)
		}
	}
	if len(record.Files) != len(fileAnchors) {
		return refused("%s names %d files, the manifest %d anchors", pendingPath(root), len(record.Files), len(fileAnchors))
	}
	staged := record.State != stateStaging
	for index, file := range record.Files {
		item := fileAnchors[index]
		stage, backup, err := workNames(root, manifest.Namespaces, item.Path, index)
		if err != nil {
			return err
		}
		if file.Path != item.Path || file.Kind != item.Kind || file.OldSHA256 != item.SHA256 || file.Stage != stage || file.Backup != backup ||
			file.Original.Inode == 0 || (staged && (file.Staged.Inode == 0 || !digestPattern.MatchString(file.NewSHA256))) {
			return refused("%s names a file the manifest's anchors do not (%s): it was not left by relocate", pendingPath(root), file.Path)
		}
	}
	if !staged {
		return nil
	}
	if len(record.Xattrs) != len(xattrAnchors) {
		return refused("%s names %d attributes, the manifest %d", pendingPath(root), len(record.Xattrs), len(xattrAnchors))
	}
	for index, change := range record.Xattrs {
		item := xattrAnchors[index]
		old, oldErr := base64.StdEncoding.DecodeString(change.Old)
		next, newErr := base64.StdEncoding.DecodeString(change.New)
		if change.Path != item.Path || change.Name != item.Xattr || change.Kind != item.Kind || oldErr != nil || newErr != nil ||
			sha256Hex(old) != item.SHA256 || len(next) == 0 {
			return refused("%s names an attribute the manifest's anchors do not (%s %s)", pendingPath(root), change.Path, change.Name)
		}
	}
	if len(record.Identities) != len(manifest.Objects) {
		return refused("%s names %d identities, the manifest %d objects", pendingPath(root), len(record.Identities), len(manifest.Objects))
	}
	recorded := make(map[string]anchor.Identity, len(manifest.Objects))
	for _, object := range manifest.Objects {
		recorded[objectPath(manifest.Namespaces, object)] = anchor.Identity{Device: object.Device, Inode: object.Inode}
	}
	for _, pair := range record.Identities {
		if old, found := recorded[pair.Path]; !found || old != pair.Old || pair.New.Inode == 0 {
			return refused("%s names an identity the manifest does not (%s)", pendingPath(root), pair.Path)
		}
		delete(recorded, pair.Path)
	}
	return nil
}

// checkRecovery checks a moved root a relocation was interrupted in against the manifest and the relocation's record:
// every object the relocation does not rewrite is the manifest's, with the identity the relocation planned with; every
// rewritten file is the copied one or, once swapped (swapped), the staged one; every rewritten attribute is the copied
// value or the relocated one; nothing else is there but the relocation's own staged and kept files.
func checkRecovery(root string, manifest Manifest, record pending, swapped bool) error {
	scanned, err := scan(manifest.Namespaces)
	if err != nil {
		return err
	}
	files := map[string]pendingFile{}
	work := map[string]bool{}
	for _, file := range record.Files {
		files[file.Path] = file
		work[file.Stage], work[file.Backup] = true, true
	}
	attributes := map[string]pendingXattr{}
	for _, change := range record.Xattrs {
		attributes[change.Path+"\x00"+change.Name] = change
	}
	planned := map[string]anchor.Identity{}
	for _, pair := range record.Identities {
		planned[pair.Path] = pair.New
	}
	expected := map[string]Object{}
	for _, object := range manifest.Objects {
		expected[objectPath(manifest.Namespaces, object)] = object
	}
	for path := range scanned.byPath {
		if _, found := expected[path]; !found && !work[path] {
			return refused("%s is not in the manifest (an extra object)", path)
		}
	}
	for path, want := range expected {
		index, present := scanned.byPath[path]
		if file, rewritten := files[path]; rewritten {
			if !present {
				backup, identity, err := exists(file.Backup)
				if err != nil || !swapped || !backup || identity != file.Original {
					return refused("%s is missing", path)
				}
				continue
			}
			got := scanned.objects[index]
			identity := anchor.Identity{Device: got.Device, Inode: got.Inode}
			copied := identity == file.Original && got.SHA256 == file.OldSHA256
			relocated := swapped && identity == file.Staged && got.SHA256 == file.NewSHA256
			if !copied && !relocated {
				return refused("%s is neither the copied anchor nor the staged one", path)
			}
			continue
		}
		if !present {
			return refused("%s is missing", path)
		}
		got := scanned.objects[index]
		switch {
		case got.Type != want.Type || got.Mode != want.Mode || got.Size != want.Size || got.SHA256 != want.SHA256:
			return refused("%s is not the manifest's", path)
		case planned[path] != (anchor.Identity{Device: got.Device, Inode: got.Inode}):
			return refused("%s was replaced after the relocation began", path)
		case len(got.Xattrs) != len(want.Xattrs):
			return refused("%s's extended attributes are not the manifest's", path)
		}
		for name, value := range want.Xattrs {
			if change, rewritten := attributes[path+"\x00"+name]; rewritten {
				if got.Xattrs[name] != change.Old && !(swapped && got.Xattrs[name] == change.New) {
					return refused("%s's %s is neither the copied value nor the relocated one", path, name)
				}
			} else if got.Xattrs[name] != value {
				return refused("%s's %s is not the manifest's", path, name)
			}
		}
	}
	for _, file := range record.Files {
		if present, identity, err := exists(file.Stage); err != nil || (present && (file.Staged.Inode == 0 || identity != file.Staged)) {
			return refused("%s is not the file this relocation staged", file.Stage)
		}
		if present, identity, err := exists(file.Backup); err != nil || (present && (!swapped || identity != file.Original)) {
			return refused("%s is not the copied file this relocation kept", file.Backup)
		}
	}
	return nil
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

// discardStage removes the staged files of a relocation that swapped nothing, and its record. Its names were checked
// against the manifest's (validatePending); each is removed only if it is a regular file of the running user and, once
// its identity is recorded, that file.
func discardStage(root string, record pending) error {
	if gated, _, _ := exists(applyingPath(root)); gated {
		return refused("a relocation is committed; it can only be finished")
	}
	for _, file := range record.Files {
		stat, err := lstat(file.Stage)
		if errors.Is(err, syscall.ENOENT) {
			if backup, _, _ := exists(file.Backup); backup {
				return refused("%s exists before anything was swapped", file.Backup)
			}
			continue
		}
		if err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFREG || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 ||
			(record.State != stateStaging && identityOf(stat) != file.Staged) {
			return refused("%s is not a file this relocation staged", file.Stage)
		}
		if backup, _, _ := exists(file.Backup); backup {
			return refused("%s exists before anything was swapped", file.Backup)
		}
		if err := os.Remove(file.Stage); err != nil {
			return err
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
	if record.State != stateApplied {
		record.State = stateApplied
		if err := savePending(root, record); err != nil {
			return err
		}
	}
	boundaryHook("applied")
	return nil
}

// swapFile keeps the copied file as the backup and puts the staged one in its place: two renames, each finished or
// started again after a crash, whichever step it stopped at, each only on the exact file the relocation recorded.
func swapFile(index int, file pendingFile) error {
	stage, stagedIdentity, err := exists(file.Stage)
	if err != nil {
		return err
	}
	target, targetIdentity, err := exists(file.Path)
	if err != nil {
		return err
	}
	backup, backupIdentity, err := exists(file.Backup)
	if err != nil {
		return err
	}
	if stage && stagedIdentity != file.Staged {
		return refused("%s is not the file this relocation staged", file.Stage)
	}
	if backup && backupIdentity != file.Original {
		return refused("%s is not the copied file this relocation kept", file.Backup)
	}
	if stage && target && !backup {
		if targetIdentity != file.Original {
			return refused("%s is not the copied file this relocation checked", file.Path)
		}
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
		if sum, err := fileSHA256(file.Stage); err != nil || sum != file.NewSHA256 {
			return refused("%s is not the content this relocation staged", file.Stage)
		}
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

// rollBack puts every copied file and attribute back, from whatever step it stopped at, each only from the exact file
// the relocation kept. The gate stays up until every anchor is back, then goes before the record.
func rollBack(root string, record pending) error {
	if gated, _, _ := exists(applyingPath(root)); !gated {
		token, err := newToken()
		if err != nil {
			return err
		}
		if err := writeNewFile(applyingPath(root), []byte(token)); err != nil {
			return err
		}
	}
	for index, file := range record.Files {
		stage, stagedIdentity, err := exists(file.Stage)
		if err != nil {
			return err
		}
		target, targetIdentity, err := exists(file.Path)
		if err != nil {
			return err
		}
		backup, backupIdentity, err := exists(file.Backup)
		if err != nil {
			return err
		}
		switch {
		case backup:
			if backupIdentity != file.Original || (target && targetIdentity != file.Staged) {
				return refused("%s cannot be put back: it is not the copied file this relocation kept", file.Path)
			}
			if err := os.Rename(file.Backup, file.Path); err != nil {
				return err
			}
		case target && targetIdentity != file.Original:
			return refused("%s cannot be put back: its copy is gone", file.Path)
		case !target:
			return refused("%s cannot be put back: it is missing and nothing kept it", file.Path)
		}
		if stage {
			if stagedIdentity != file.Staged {
				return refused("%s is not the file this relocation staged", file.Stage)
			}
			if err := os.Remove(file.Stage); err != nil {
				return err
			}
		}
		if err := errors.Join(syncDirectory(filepath.Dir(file.Path)), syncDirectory(filepath.Dir(file.Stage))); err != nil {
			return err
		}
		boundaryHook(fmt.Sprintf("undo-file-%d", index))
	}
	for _, change := range record.Xattrs {
		old, _ := base64.StdEncoding.DecodeString(change.Old)
		next, _ := base64.StdEncoding.DecodeString(change.New)
		current, found, err := attribute(change.Path, change.Name)
		if err != nil || !found || (!bytes.Equal(current, old) && !bytes.Equal(current, next)) {
			return refused("%s's %s is neither the copied value nor the relocated one", change.Path, change.Name)
		}
		if err := setAttribute(change.Path, change.Name, old); err != nil {
			return err
		}
	}
	if err := os.Remove(applyingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDirectory(stateDirectory(root)); err != nil {
		return err
	}
	boundaryHook("rolled-back")
	if err := os.Remove(pendingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(stateDirectory(root))
}

// finish checks that the relocated root opens as ABCP opens it, behind the gate, then records the move; when it does not
// open, or anything takes one of ABCP's locks meanwhile, it puts every anchor back. proofs are the manifest's provider
// proofs, each of which that held must hold for its progress file here.
func finish(root string, record pending, manifestData []byte, opts Options, locks *lockSet, token string, summary Summary, proofs []activity.ProviderProofFile) (Summary, error) {
	summary.NewRoot, summary.Files, summary.Attributes = record.NewRoot, len(record.Files), len(record.Xattrs)
	summary.Anchors, summary.Objects = len(record.Files)+len(record.Xattrs), record.Objects
	if sequence, recorded, err := recordedSequence(root, record); err != nil {
		return summary, err
	} else if recorded {
		// A crash after the record: the move was checked and recorded, so only the clean-up is left.
		return cleanUp(root, record, sequence, summary)
	}
	locks.releaseForCheck()
	allowed := anchor.AllowCheck(token)
	checkErr := verify(root, proofs)
	allowed()
	if relockErr := locks.reacquire(); relockErr != nil {
		checkErr = errors.Join(checkErr, fmt.Errorf("while the moved root was checked, %w", relockErr))
	}
	if checkErr != nil {
		record.State = stateRollingBack
		if err := savePending(root, record); err != nil {
			return summary, errors.Join(checkErr, err)
		}
		if err := rollBack(root, record); err != nil {
			return summary, errors.Join(checkErr, fmt.Errorf("putting the copied anchors back stopped (run abcp relocate again to finish it): %w", err))
		}
		return summary, fmt.Errorf("%w: %v", ErrUndone, checkErr)
	}
	boundaryHook("checked")
	sequence, err := appendRecord(root, record, manifestData, opts)
	if err != nil {
		return summary, err
	}
	boundaryHook("recorded")
	return cleanUp(root, record, sequence, summary)
}

// cleanUp removes the copied files a recorded move kept, then the gate, then its pending record.
func cleanUp(root string, record pending, sequence int, summary Summary) (Summary, error) {
	for index, file := range record.Files {
		present, identity, err := exists(file.Backup)
		if err != nil {
			return summary, err
		}
		if present {
			if identity != file.Original {
				return summary, refused("%s is not the copied file this relocation kept", file.Backup)
			}
			if err := os.Remove(file.Backup); err != nil {
				return summary, err
			}
		}
		boundaryHook(fmt.Sprintf("file-%d-cleaned", index))
	}
	for _, directory := range stageDirectories(record) {
		if err := syncDirectory(directory); err != nil {
			return summary, err
		}
	}
	if err := os.Remove(applyingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return summary, err
	}
	if err := syncDirectory(stateDirectory(root)); err != nil {
		return summary, err
	}
	boundaryHook("ungated")
	if err := os.Remove(pendingPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return summary, err
	}
	summary.Sequence = sequence
	return summary, syncDirectory(stateDirectory(root))
}

// verify opens the root as ABCP opens it: the catalog and every run and attempt, the journal, the resource guard, the
// activity store and every run's log (and each provider proof of proofs that held, against its progress file), every
// sidecar's owner record, and each run's ledger by its registered generation and its run-transition locks.
func verify(root string, proofs []activity.ProviderProofFile) error {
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
		if err := activity.VerifyRelocatedStore(root, runs, proofs); err != nil {
			return err
		}
	}
	if err := activity.VerifyRelocatedSidecars(root); err != nil {
		return err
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
	// Translation is, on relocate-provider-proofs' record only, what it translated (its manifest's).
	Translation *TranslationV1 `json:"translation,omitempty"`
}

// identitiesV1 is relocation/<sequence>.identities.json: every object's old and new identity.
type identitiesV1 struct {
	Kind       string         `json:"kind"`
	Sequence   int            `json:"sequence"`
	Identities []identityPair `json:"identities"`
}

func readHistory(root string) ([]byte, error) {
	if _, err := checkStateDirectory(root, false); err != nil {
		return nil, err
	}
	history, err := anchor.ReadFile(filepath.Join(stateDirectory(root), "history.jsonl"), 64<<20)
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, refused("the relocation ledger cannot be read: %v", err)
	}
	return history, nil
}

func appendRecord(root string, record pending, manifestData []byte, opts Options) (int, error) {
	history, err := readHistory(root)
	if err != nil {
		return 0, err
	}
	lines, prior, err := checkHistory(root, history, &record)
	if err != nil {
		return 0, err
	}
	if last, found := lastRecord(history); found && matches(entry(last), record) {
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
		Heads: record.Heads, IdentitiesSHA256: sha256Hex(identities), Translation: manifest.Translation})
	if err != nil {
		return 0, err
	}
	next := append(append(append([]byte(nil), history...), line...), '\n')
	if err := replaceFile(filepath.Join(stateDirectory(root), "history.jsonl"), next); err != nil {
		return 0, err
	}
	boundaryHook("history-written")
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

func matches(entry RecordV1, record pending) bool {
	return entry.ManifestSHA256 == record.ManifestSHA256 && entry.StartedAt == record.StartedAt && entry.NewRoot == record.NewRoot
}

// recordedSequence answers whether the relocation ledger already records this relocation, and as which sequence.
func recordedSequence(root string, record pending) (int, bool, error) {
	history, err := readHistory(root)
	if err != nil {
		return 0, false, err
	}
	if _, _, err := checkHistory(root, history, &record); err != nil {
		return 0, false, err
	}
	last, found := lastRecord(history)
	if !found || !matches(entry(last), record) {
		return 0, false, nil
	}
	return entry(last).Sequence, true, nil
}

// checkHistory checks the relocation ledger's chain and its head, and answers how many records it holds and the last
// record's digest. A head one record behind is a crash between the two writes of the record of expect, the relocation in
// progress: it is put right.
func checkHistory(root string, history []byte, expect *pending) (int, string, error) {
	prior, beforeLast := "", ""
	count := 0
	var last []byte
	for _, line := range bytes.Split(bytes.TrimSuffix(history, []byte("\n")), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record RecordV1
		if json.Unmarshal(line, &record) != nil || record.Kind != RecordKind || record.Sequence != count+1 || record.PriorRecordSHA256 != prior {
			return 0, "", refused("the relocation ledger's record %d does not check", count+1)
		}
		count++
		beforeLast, prior, last = prior, sha256Hex(line), line
	}
	headPath := filepath.Join(stateDirectory(root), "head")
	head, err := anchor.ReadFile(headPath, 128)
	missing := errors.Is(err, syscall.ENOENT)
	switch {
	case count == 0 && missing:
		return 0, "", nil
	case err == nil && string(head) == prior:
		return count, prior, nil
	case expect != nil && count > 0 && matches(entry(last), *expect) && ((err == nil && string(head) == beforeLast) || (missing && count == 1)):
		if err := replaceFile(headPath, []byte(prior)); err != nil {
			return 0, "", err
		}
		return count, prior, nil
	}
	return 0, "", refused("the relocation ledger's head is not its last record")
}

// History answers the relocation ledger's records, checked.
func History(root string) ([]RecordV1, error) {
	history, err := readHistory(root)
	if err != nil || history == nil {
		return nil, err
	}
	if _, _, err := checkHistory(root, history, nil); err != nil {
		return nil, err
	}
	var records []RecordV1
	for _, line := range bytes.Split(bytes.TrimSuffix(history, []byte("\n")), []byte("\n")) {
		var record RecordV1
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

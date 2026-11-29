//go:build linux

package relocation

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/actioncontrol"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/anchor"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// anchoredTopLevel are the service root's entries whose whole trees the anchors cover.
var anchoredTopLevel = []string{
	"catalog", "active", "config",
	"actions", ".actions.identity.json",
	actioncontrol.ResourceGuardDirectory, "." + actioncontrol.ResourceGuardDirectory + ".identity.json",
	"activity", "activity.namespace.json", activity.SidecarDirectory,
}

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

func canonicalAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

func identityOf(stat syscall.Stat_t) anchor.Identity {
	return anchor.Identity{Device: uint64(stat.Dev), Inode: stat.Ino}
}

func lstat(path string) (syscall.Stat_t, error) {
	var stat syscall.Stat_t
	if err := syscall.Lstat(path, &stat); err != nil {
		return stat, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return stat, nil
}

// scanner walks the anchored namespaces and records every object, refusing anything ABCP itself would refuse.
type scanner struct {
	namespaces []Namespace
	objects    []Object
	byPath     map[string]int
	bytes      int64
	uid        int
}

func scan(namespaces []Namespace) (*scanner, error) {
	s := &scanner{namespaces: namespaces, byPath: map[string]int{}, uid: os.Geteuid()}
	for index, namespace := range namespaces {
		if resolved, err := filepath.EvalSymlinks(namespace.Path); !canonicalAbsolute(namespace.Path) || err != nil || resolved != namespace.Path {
			return nil, refused("namespace %q is not a canonical absolute path reached through no symlink", namespace.Path)
		}
		switch namespace.Kind {
		case NamespaceServiceRoot:
			if _, err := s.addPath(index, namespace.Path, "."); err != nil {
				return nil, err
			}
			for _, name := range anchoredTopLevel {
				path := filepath.Join(namespace.Path, name)
				if _, err := lstat(path); errors.Is(err, syscall.ENOENT) {
					continue
				}
				if err := s.walk(index, namespace.Path, name); err != nil {
					return nil, err
				}
			}
		case NamespaceRunLedger:
			if err := s.walk(index, namespace.Path, "."); err != nil {
				return nil, err
			}
		default:
			return nil, refused("namespace %q has an unknown kind %q", namespace.Path, namespace.Kind)
		}
	}
	return s, nil
}

func (s *scanner) walk(namespace int, base, relative string) error {
	if len(s.objects) >= MaxObjects {
		return refused("more than %d objects", MaxObjects)
	}
	path := filepath.Join(base, relative)
	directory, err := s.addPath(namespace, path, relative)
	if err != nil || !directory {
		return err
	}
	if relative != "." && relative == activity.SidecarDirectory {
		return s.walkSidecars(namespace, base, relative)
	}
	names, err := readNames(path)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := s.walk(namespace, base, filepath.Join(relative, name)); err != nil {
			return err
		}
	}
	return nil
}

// walkSidecars covers a provider sidecar folder's owner record, which anchors it, and not the runtime files a sidecar
// left there: ABCP removes the whole folder at its next start.
func (s *scanner) walkSidecars(namespace int, base, relative string) error {
	names, err := readNames(filepath.Join(base, relative))
	if err != nil {
		return err
	}
	for _, name := range names {
		child := filepath.Join(relative, name)
		if !strings.HasPrefix(name, "sidecar-") {
			if err := s.walk(namespace, base, child); err != nil {
				return err
			}
			continue
		}
		directory, err := s.addPath(namespace, filepath.Join(base, child), child)
		if err != nil {
			return err
		}
		owner := filepath.Join(child, "owner.json")
		if _, statErr := lstat(filepath.Join(base, owner)); directory && statErr == nil {
			if _, err := s.addPath(namespace, filepath.Join(base, owner), owner); err != nil {
				return err
			}
		}
	}
	return nil
}

// addPath records one object and answers whether it is a directory. No symlink, no other kind of object, no group or
// other access, no other owner and no hard link is accepted: ABCP refuses each of them in what it anchors.
func (s *scanner) addPath(namespace int, path, relative string) (bool, error) {
	stat, err := lstat(path)
	if err != nil {
		return false, refused("%s cannot be read: %v", path, err)
	}
	object := Object{Namespace: namespace, Path: filepath.ToSlash(relative), Mode: fmt.Sprintf("%04o", stat.Mode&0o7777),
		UID: int(stat.Uid), Device: uint64(stat.Dev), Inode: stat.Ino}
	if int(stat.Uid) != s.uid {
		return false, refused("%s is owned by uid %d, not by the user ABCP runs as (%d)", path, stat.Uid, s.uid)
	}
	switch stat.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		object.Type = TypeDirectory
		if stat.Mode&0o7777 != 0o700 {
			return false, refused("%s has mode %04o, not 0700", path, stat.Mode&0o7777)
		}
	case syscall.S_IFREG:
		object.Type = TypeFile
		if stat.Mode&0o7777 != 0o600 {
			return false, refused("%s has mode %04o, not 0600", path, stat.Mode&0o7777)
		}
		if stat.Nlink != 1 {
			return false, refused("%s has %d links, not 1", path, stat.Nlink)
		}
	case syscall.S_IFLNK:
		return false, refused("%s is a symlink", path)
	default:
		return false, refused("%s is neither a directory nor a regular file", path)
	}
	file, err := anchor.OpenNoFollow(path)
	if err != nil {
		return false, refused("%s cannot be opened: %v", path, err)
	}
	defer file.Close()
	var opened syscall.Stat_t
	if syscall.Fstat(int(file.Fd()), &opened) != nil || identityOf(opened) != identityOf(stat) {
		return false, refused("%s changed while it was read", path)
	}
	attributes, err := anchor.UserXattrs(int(file.Fd()))
	if err != nil {
		return false, refused("%s's extended attributes cannot be read: %v", path, err)
	}
	if len(attributes) > 0 {
		object.Xattrs = map[string]string{}
		for name, value := range attributes {
			object.Xattrs[name] = base64.StdEncoding.EncodeToString(value)
		}
	}
	if object.Type == TypeFile {
		hash := sha256.New()
		size, err := io.Copy(hash, file)
		if err != nil || size != stat.Size {
			return false, refused("%s cannot be read whole", path)
		}
		object.Size, object.SHA256 = size, hex.EncodeToString(hash.Sum(nil))
		s.bytes += size
	}
	if _, duplicate := s.byPath[path]; duplicate {
		return false, refused("%s is in two namespaces", path)
	}
	s.byPath[path] = len(s.objects)
	s.objects = append(s.objects, object)
	return object.Type == TypeDirectory, nil
}

func readNames(path string) ([]string, error) {
	file, err := anchor.OpenNoFollow(path)
	if err != nil {
		return nil, refused("%s cannot be opened: %v", path, err)
	}
	defer file.Close()
	names, err := file.Readdirnames(-1)
	if err != nil {
		return nil, refused("%s cannot be listed: %v", path, err)
	}
	sort.Strings(names)
	return names, nil
}

func objectPath(namespaces []Namespace, object Object) string {
	return filepath.Join(namespaces[object.Namespace].Path, filepath.FromSlash(object.Path))
}

func topLevel(root string) ([]Entry, error) {
	names, err := readNames(root)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(names))
	for _, name := range names {
		if name == anchor.StateDirectory {
			continue // the relocation ledger itself, which every relocation writes to
		}
		stat, err := lstat(filepath.Join(root, name))
		if err != nil {
			return nil, refused("%s cannot be read: %v", filepath.Join(root, name), err)
		}
		kind := "other"
		switch stat.Mode & syscall.S_IFMT {
		case syscall.S_IFDIR:
			kind = TypeDirectory
		case syscall.S_IFREG:
			kind = TypeFile
		case syscall.S_IFLNK:
			return nil, refused("%s is a symlink", filepath.Join(root, name))
		}
		entries = append(entries, Entry{Name: name, Type: kind})
	}
	return entries, nil
}

// lockNames are every lock an ABCP holds for its life in a service root and every lock its catalog, journal and
// resource guard take for an operation. relocate holds them all, but lets go of those its own check of the moved root
// takes (check), while the relocation gate keeps every ABCP out; the others it holds from start to end.
var lockNames = []struct {
	name  string
	check bool
}{
	{".", true}, {"catalog/.lock", true}, {"actions/.lock", true}, {"activity.namespace.json", true}, {"activity/.lock", true},
	{actioncontrol.ResourceGuardDirectory, true}, {activity.SidecarDirectory + "/.lock", false}, {"previews/owner.lock", false},
}

type heldLock struct {
	name  string
	check bool
	file  *os.File
}

type lockSet struct {
	root  string
	files []heldLock
}

func lockOne(root, name string) (*os.File, error) {
	file, err := anchor.OpenNoFollow(filepath.Join(root, name))
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, refused("%s cannot be opened to lock: %v", filepath.Join(root, name), err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, refused("an ABCP holds %s in %s: stop it first", name, root)
		}
		return nil, refused("%s cannot be locked: %v", filepath.Join(root, name), err)
	}
	return file, nil
}

func acquireLocks(root string) (*lockSet, error) {
	locks := &lockSet{root: root}
	for _, item := range lockNames {
		file, err := lockOne(root, item.name)
		if err != nil {
			locks.release()
			return nil, err
		}
		if file != nil {
			locks.files = append(locks.files, heldLock{name: item.name, check: item.check, file: file})
		}
	}
	if err := refuseLiveOwners(root); err != nil {
		locks.release()
		return nil, err
	}
	return locks, nil
}

// releaseForCheck lets go of the locks the check of the moved root takes itself.
func (l *lockSet) releaseForCheck() {
	kept := l.files[:0]
	for _, held := range l.files {
		if held.check {
			_ = syscall.Flock(int(held.file.Fd()), syscall.LOCK_UN)
			_ = held.file.Close()
			continue
		}
		kept = append(kept, held)
	}
	l.files = kept
}

// reacquire takes again, without waiting, the locks the check let go of.
func (l *lockSet) reacquire() error {
	for _, item := range lockNames {
		if !item.check {
			continue
		}
		file, err := lockOne(l.root, item.name)
		if err != nil {
			return err
		}
		if file != nil {
			l.files = append(l.files, heldLock{name: item.name, check: true, file: file})
		}
	}
	return refuseLiveOwners(l.root)
}

func (l *lockSet) release() {
	if l == nil {
		return
	}
	for _, held := range l.files {
		_ = syscall.Flock(int(held.file.Fd()), syscall.LOCK_UN)
		_ = held.file.Close()
	}
	l.files = nil
}

// refuseLiveOwners refuses a root where a run's owner process (abcp run) is still alive.
func refuseLiveOwners(root string) error {
	names, err := readNames(filepath.Join(root, "active"))
	if errors.Is(err, ErrRefused) {
		if _, statErr := lstat(filepath.Join(root, "active")); errors.Is(statErr, syscall.ENOENT) {
			return nil
		}
		return err
	}
	for _, name := range names {
		data, err := anchor.ReadFile(filepath.Join(root, "active", name), runtimecatalog.MaxRegistrationSize)
		if err != nil {
			continue
		}
		var lease runtimecatalog.ActiveOwnerLeaseV1
		if json.Unmarshal(data, &lease) != nil {
			continue
		}
		if runtimecatalog.VerifyLiveOwner(lease) == nil {
			return refused("run %s's owner, process %d, is alive: stop it first", lease.RunID, lease.Process.PID)
		}
	}
	return nil
}

// liveTranslator answers the identities objects have now, for a root checked where its anchors were written.
type liveTranslator struct{ recorded map[string]anchor.Identity }

func (t *liveTranslator) Old(path string) (anchor.Identity, error) {
	stat, err := lstat(path)
	if err != nil {
		return anchor.Identity{}, anchor.Unexpected("an anchor names %s, which cannot be read: %v", path, err)
	}
	if t.recorded != nil {
		t.recorded[path] = identityOf(stat)
	}
	return identityOf(stat), nil
}

func (t *liveTranslator) New(path string) (anchor.Identity, error) {
	stat, err := lstat(path)
	if err != nil {
		return anchor.Identity{}, anchor.Unexpected("an anchor names %s, which cannot be read: %v", path, err)
	}
	return identityOf(stat), nil
}

func (t *liveTranslator) Open(path string) (*os.File, error) { return anchor.OpenNoFollow(path) }

type stagedFile struct {
	path     string
	identity anchor.Identity
}

// moveTranslator answers the manifest's identities as the old ones, and the moved objects' (or, for a file being
// rewritten, its staged replacement's) as the new ones.
type moveTranslator struct {
	old, new map[string]anchor.Identity
	staged   map[string]stagedFile
}

func (t *moveTranslator) Old(path string) (anchor.Identity, error) {
	identity, found := t.old[path]
	if !found {
		return anchor.Identity{}, anchor.Unexpected("an anchor names %s, which the manifest does not hold", path)
	}
	return identity, nil
}

func (t *moveTranslator) New(path string) (anchor.Identity, error) {
	if staged, found := t.staged[path]; found {
		return staged.identity, nil
	}
	identity, found := t.new[path]
	if !found {
		return anchor.Identity{}, anchor.Unexpected("an anchor names %s, which the moved root does not hold", path)
	}
	return identity, nil
}

func (t *moveTranslator) Open(path string) (*os.File, error) {
	if staged, found := t.staged[path]; found {
		return anchor.OpenNoFollow(staged.path)
	}
	return anchor.OpenNoFollow(path)
}

// maxPlanBytes bounds the anchor bytes a plan holds in memory.
const maxPlanBytes = 512 << 20

// planAll asks every owner of anchors for its plan: the catalog first, whose relocated registrations the run ledgers
// and the activity store need. proofs are the provider proofs' progress files the activity store translates its proofs
// with (activity.RelocationPlan); none writes every proof as it is.
func planAll(root string, t anchor.Translator, proofs []activity.ProviderProofFile) (anchor.Plan, []runtimecatalog.RelocatedRun, error) {
	var plan anchor.Plan
	catalog, runs, err := runtimecatalog.RelocationPlan(root, t)
	if err != nil {
		return plan, nil, fmt.Errorf("runtime catalog: %w", err)
	}
	plan.Add(catalog)
	journal, err := actioncontrol.JournalRelocationPlan(root, t)
	if err != nil {
		return plan, nil, fmt.Errorf("action journal: %w", err)
	}
	plan.Add(journal)
	guard, err := actioncontrol.ResourceGuardRelocationPlan(root, t)
	if err != nil {
		return plan, nil, fmt.Errorf("read-model resource guard: %w", err)
	}
	plan.Add(guard)
	for _, run := range runs {
		transitions, err := ledger.RunTransitionRelocationPlan(run.Old.CanonicalLedgerPath, t)
		if err != nil {
			return plan, nil, fmt.Errorf("run %s's ledger: %w", run.Old.RunID, err)
		}
		plan.Add(transitions)
	}
	activityPlan, err := activity.RelocationPlan(root, byRunID(runs), t, proofs)
	if err != nil {
		return plan, nil, fmt.Errorf("activity: %w", err)
	}
	plan.Add(activityPlan)
	sort.SliceStable(plan.Changes, func(i, j int) bool {
		if plan.Changes[i].Path != plan.Changes[j].Path {
			return plan.Changes[i].Path < plan.Changes[j].Path
		}
		return plan.Changes[i].Xattr < plan.Changes[j].Xattr
	})
	held := 0
	for index, change := range plan.Changes {
		if index > 0 && change.Path == plan.Changes[index-1].Path && change.Xattr == plan.Changes[index-1].Xattr {
			return plan, nil, refused("two anchors claim %s %s", change.Path, change.Xattr)
		}
		held += len(change.Old) + len(change.New)
	}
	// Activity logs are re-chained when they are written; every other anchor's new bytes are held. ABCP's own limits
	// keep them far below this; the live root holds a few MiB.
	if held > maxPlanBytes {
		return plan, nil, refused("the anchors to rewrite hold %d bytes, over the %d this relocation holds in memory", held, maxPlanBytes)
	}
	return plan, runs, nil
}

// byRunID answers runs keyed by their run ID.
func byRunID(runs []runtimecatalog.RelocatedRun) map[string]runtimecatalog.RelocatedRun {
	result := make(map[string]runtimecatalog.RelocatedRun, len(runs))
	for _, run := range runs {
		result[run.Old.RunID] = run
	}
	return result
}

// ledgerNamespaces answers each registered run's ledger directory, which the catalog's registrations anchor.
func ledgerNamespaces(root string, runs []runtimecatalog.RelocatedRun) ([]Namespace, error) {
	seen := map[string]bool{}
	var namespaces []Namespace
	for _, run := range runs {
		directory := filepath.Dir(run.Old.CanonicalLedgerPath)
		if !canonicalAbsolute(directory) || seen[directory] {
			return nil, refused("run %s's ledger directory %s is not its own", run.Old.RunID, directory)
		}
		if relative, err := filepath.Rel(root, directory); err == nil && relative != ".." && !strings.HasPrefix(relative, "../") {
			return nil, refused("run %s's ledger directory %s is inside the service root", run.Old.RunID, directory)
		}
		seen[directory] = true
		namespaces = append(namespaces, Namespace{Kind: NamespaceRunLedger, Path: directory, RunID: run.Old.RunID})
	}
	return namespaces, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

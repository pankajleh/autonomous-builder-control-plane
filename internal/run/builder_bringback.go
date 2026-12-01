package run

// What a remote run's builder brings back (builder pool PR 3, docs/plans/builder-pool-protocol.md §5), applied on
// df-live-1 by abcp run as a local walled run brings its branch back:
//
//   - each fetch-back bundle is fetched into the product repository under the setup lease, fast-forward only (no "+":
//     Git refuses anything else, which counts as a rewrite) and with transfer.fsckObjects (the objects come from another
//     machine), only while the lease's epoch is current, checked under the setup lease; then into the run's own
//     repository in its local folder (never written by a build on this host: the build runs on the builder), so the
//     folder holds the branch as a local walled run's does, for a later resume here; the review base then moves as
//     today and the builder's follows (move_ref);
//   - each fetch's worktree report is written in the run's local folder (builderproto.WorktreeFileName, 0600), where the
//     activity collector reads it for a run whose attempt runs on a builder;
//   - the progress files are mirrored into <run folder>/repo/.ralphex/progress and the session logs into the meter's
//     folder for the run, by appends only: a file is only ever appended in place, so its identity (device, inode, birth
//     time, generation) is stable and the collector's provider proofs anchor on df-live-1's file, never a disposable
//     machine's. An append that is not one at the file's size, with the file's own bytes before it, is refused.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
)

// remoteBringBack is a remote run's builderproto.BringBack.
type remoteBringBack struct {
	w        *walledRun
	sessions string
	// relayLog is where an open-model build's relay log is mirrored (PR 6), "" for any other build: one file for the run,
	// each dispatch's log appended after what the earlier ones left.
	relayLog string

	mu       sync.Mutex
	files    map[string]*mirroredFile
	failed   error
	fetches  int
	refused  int
	firstOf  map[string]string
	refusals map[string]bool
}

// mirroredFile is one file the mirror appends to: its size and the SHA-256 of its bytes. base is what the file held
// before this dispatch's first append: a relay log goes on after an earlier dispatch's (PR 6); every other file starts
// at 0.
type mirroredFile struct {
	size    int64
	digest  hash.Hash
	refused bool
	base    int64
}

func newRemoteBringBack(w *walledRun) *remoteBringBack {
	sessions, _ := w.evidence["sessions"].(string)
	return &remoteBringBack{w: w, sessions: sessions, files: map[string]*mirroredFile{}, firstOf: map[string]string{}, refusals: map[string]bool{}}
}

// seed starts the mirror of a dispatch that goes on with the run (PR 4) at the progress files it carried: the builder
// appends after the same bytes, so each file goes on growing here in place, with one identity.
func (b *remoteBringBack) seed(resume *resumeBase) {
	if resume == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, file := range resume.progress {
		digest := sha256.New()
		digest.Write(file.data)
		b.files[builderproto.AppendProgress+"/"+file.name] = &mirroredFile{size: int64(len(file.data)), digest: digest}
		first, _, _ := bytes.Cut(file.data, []byte("\n"))
		b.firstOf[file.name] = string(first)
	}
}

// mirroredProgress reads the run's progress files in its local folder (<run folder>/repo/.ralphex/progress) for a
// dispatch that goes on with the run (PR 4): what the mirror brought back, or what a local attempt wrote. Each is a
// regular file of a plain name, read without following a link and within the mirror's limits; anything else there is
// not carried.
func (w *walledRun) mirroredProgress() ([]mirroredProgressFile, error) {
	if err := realDirectory(w.repository); err != nil {
		return nil, fmt.Errorf("%w: the run's repository: %v", ErrBuildWallUnavailable, err)
	}
	dir := filepath.Join(w.repository, ".ralphex", "progress")
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err := realDirectory(dir); err != nil {
		return nil, fmt.Errorf("%w: the run's progress folder: %v", ErrBuildWallUnavailable, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []mirroredProgressFile
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !builderproto.ValidAppendName(builderproto.AppendProgress, entry.Name()) {
			continue
		}
		if len(files) >= builderproto.MaxProgressFiles {
			return nil, fmt.Errorf("%w: more than %d progress files", ErrBuildWallUnavailable, builderproto.MaxProgressFiles)
		}
		file, err := os.OpenFile(filepath.Join(dir, entry.Name()), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > builderproto.MaxProgressBytes {
			file.Close()
			return nil, fmt.Errorf("%w: the progress file %s is not a regular file within the mirror's limit", ErrBuildWallUnavailable, entry.Name())
		}
		data, err := io.ReadAll(io.LimitReader(file, builderproto.MaxProgressBytes+1))
		file.Close()
		if err != nil || int64(len(data)) > builderproto.MaxProgressBytes {
			return nil, fmt.Errorf("%w: read the progress file %s: %v", ErrBuildWallUnavailable, entry.Name(), err)
		}
		files = append(files, mirroredProgressFile{name: entry.Name(), data: data})
	}
	return files, nil
}

// Fetch applies one fetch-back (builderproto.BringBack).
func (b *remoteBringBack) Fetch(ctx context.Context, fetch builderproto.Fetch, bundle string, current func() bool) (string, string, *builderproto.MoveRef) {
	w := b.w
	w.mu.Lock()
	fetched := w.fetched
	w.mu.Unlock()
	refuse := func(code string) (string, string, *builderproto.MoveRef) { return fetched, code, nil }
	if fetch.Previous != fetched {
		// The bundle builds on a commit the product repository's branch is not at: not this run's last fetch.
		return refuse(builderproto.RefusedPrevious)
	}
	if fetch.Head != fetch.Previous {
		if !fetch.Bundle {
			// The branch moved back onto what was brought back: a rewrite, as Git would refuse it.
			w.mu.Lock()
			w.rewrites++
			w.mu.Unlock()
			return refuse(builderproto.RefusedNonFastForward)
		}
		head, code, err := w.applyBundle(ctx, fetch, bundle, current)
		if err != nil {
			b.fail(err)
		}
		if code != "" {
			b.writeReport(fetch.Worktree)
			return head, code, nil
		}
		b.mu.Lock()
		b.fetches++
		b.mu.Unlock()
		fetched = head
	}
	b.writeReport(fetch.Worktree)
	var move *builderproto.MoveRef
	if at, moved := w.moveReviewBase(ctx); moved {
		move = &builderproto.MoveRef{Branch: w.reviewBase, SHA: at}
	}
	return fetched, "", move
}

func (b *remoteBringBack) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failed == nil {
		b.failed = err
	}
}

// applyBundle fetches the bundle's branch into the product repository under the setup lease, then into the run's own
// repository. It answers the branch's head after it, a refusal's code, and an error for a bring-back that failed for
// another reason than a rewrite.
func (w *walledRun) applyBundle(ctx context.Context, fetch builderproto.Fetch, bundle string, current func() bool) (string, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fetched := w.fetched
	ref := "refs/heads/" + w.branch
	// Only a bundle of this run's branch at the fetch's head: another run's bundle names another branch.
	heads, err := gitOutput(ctx, w.product, "bundle", "list-heads", "--", bundle)
	if err != nil || heads != fetch.Head+" "+ref {
		return fetched, builderproto.RefusedBundle, nil
	}
	lease, err := acquireRepositoryExecutionLease(ctx, w.product)
	if err != nil {
		if ctx.Err() != nil {
			// The lease ended (lost, moved, stopped) while the bundle waited for the setup lease: nothing of it is applied,
			// and nothing failed (PR 4: the run goes on from what did come back).
			return fetched, builderproto.RefusedStale, nil
		}
		return fetched, builderproto.RefusedUnavailable, fmt.Errorf("acquire repository execution lease to bring the run's branch back: %w", err)
	}
	defer lease.Close()
	if !current() {
		// The lease's epoch ended while the bundle waited for the setup lease: nothing of it is applied.
		return fetched, builderproto.RefusedStale, nil
	}
	// Once it applies, a bundle applies whole whatever ends the lease meanwhile (a stop, a loss), so the product
	// repository's branch never moves past what the run knows, within applyBound for its size: a fetch that does not
	// end by then is a bring-back that failed, and the run stops (PR 4). Should the lease end between the two fetches,
	// the product repository holds the branch and the run's own lags it a step: the next attempt brings it up first
	// (syncMirror), and this lease brings nothing more.
	applyCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), applyBound(bundle))
	defer stop()
	if code, err := fetchBundle(applyCtx, w.product, bundle, ref); code != "" || err != nil {
		if code == builderproto.RefusedNonFastForward {
			w.rewrites++
		}
		return fetched, code, err
	}
	head, err := gitOutput(applyCtx, w.product, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || head != fetch.Head {
		return fetched, builderproto.RefusedBundle, fmt.Errorf("the brought-back branch is at %q, not the fetch's %s", head, fetch.Head)
	}
	w.fetched = head
	if !current() {
		return head, "", nil
	}
	// The run's own repository on df-live-1 holds the branch too, as a local walled run's folder does.
	if err := realDirectory(filepath.Join(w.repository, ".git")); err != nil {
		return head, "", fmt.Errorf("the run's local repository: %w", err)
	}
	if code, err := fetchBundle(applyCtx, w.repository, bundle, ref); code != "" || err != nil {
		return head, "", errors.Join(err, fmt.Errorf("mirror the branch into the run's local repository: %s", code))
	}
	w.markBroughtBack(head)
	return head, "", nil
}

// applyBound bounds applying a bundle of its size: two minutes, and a second more for each 16 MiB (a bundle is at most
// 2 GiB, so at most about four minutes). A seam: tests shorten it.
var applyBound = func(bundle string) time.Duration {
	size := int64(0)
	if info, err := os.Stat(bundle); err == nil {
		size = min(info.Size(), builderproto.MaxFetchBundleBytes)
	}
	return 2*time.Minute + time.Duration(size/(16<<20))*time.Second
}

// fetchBundle fetches ref from bundle into repository's ref, fast-forward only, every object checked (a seam: tests make
// one never end).
var fetchBundle = func(ctx context.Context, repository, bundle, ref string) (string, error) {
	fetch := exec.CommandContext(ctx, "git", "-c", "transfer.fsckObjects=true", "-c", "fetch.fsckObjects=true",
		"fetch", "--no-progress", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--", bundle, ref+":"+ref)
	fetch.Dir = repository
	fetch.Env = gitexec.Environment()
	output, err := fetch.CombinedOutput()
	if err == nil {
		return "", nil
	}
	if bytes.Contains(output, []byte("rejected")) || bytes.Contains(output, []byte("non-fast-forward")) {
		return builderproto.RefusedNonFastForward, nil
	}
	return builderproto.RefusedBundle, fmt.Errorf("apply the fetch-back bundle: %v: %s", err, bounded(output))
}

// writeReport writes the fetch's worktree report in the run's local folder, whole (beside it, then renamed), once it
// checks: the collector reads it.
func (b *remoteBringBack) writeReport(report *builderproto.WorktreeReport) {
	if report == nil {
		return
	}
	w := b.w
	if !builderWorktreeReportChecks(*report, w.repository, w.branch) {
		b.mu.Lock()
		b.refused++
		b.mu.Unlock()
		return
	}
	data, _ := json.Marshal(builderproto.WorktreeFileV1{Kind: builderproto.WorktreeFileKind, SchemaVersion: 1, RunID: w.runID, Worktree: *report})
	temp, err := os.CreateTemp(w.folder, "."+builderproto.WorktreeFileName+".*")
	if err != nil {
		b.fail(err)
		return
	}
	_, writeErr := temp.Write(append(data, '\n'))
	if err := errors.Join(writeErr, temp.Chmod(0o600), temp.Sync(), temp.Close(), os.Rename(temp.Name(), filepath.Join(w.folder, builderproto.WorktreeFileName))); err != nil {
		os.Remove(temp.Name())
		b.fail(err)
	}
}

// builderWorktreeReportChecks is the collector's check of a report (activity.CheckWorktreeReport), made before the
// report is written: a known state, a present worktree inside the run's repository on its branch at a commit, clean
// paths, at most MaxListedWorktrees of them.
func builderWorktreeReportChecks(report builderproto.WorktreeReport, repository, branch string) bool {
	clean := func(path string) bool { return canonicalWallPath(path) }
	switch report.State {
	case builderproto.WorktreePresent:
		if !clean(report.Path) || !within(repository, report.Path) || report.Branch != "refs/heads/"+branch ||
			!fullCommitSHA.MatchString(report.Head) {
			return false
		}
	case builderproto.WorktreeMissing, builderproto.WorktreeIntegrity, builderproto.WorktreeUnavailable:
		if report.Path != "" || report.Branch != "" || report.Head != "" || report.Clean {
			return false
		}
	default:
		return false
	}
	if len(report.Listed) > builderproto.MaxListedWorktrees || report.BranchHead != "" && !fullCommitSHA.MatchString(report.BranchHead) {
		return false
	}
	for _, path := range report.Listed {
		if !clean(path) {
			return false
		}
	}
	return true
}

// Append mirrors one append (builderproto.BringBack): only at the file's own size, after the file's own bytes, within
// the limits; a progress file's first append under a new name must not start as another mirrored session does.
func (b *remoteBringBack) Append(message builderproto.Append, body []byte) error {
	if !builderproto.ValidAppendName(message.Kind, message.Name) {
		// A name refused is counted, never kept: a builder cannot make df-live-1 hold names without end.
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.counted(fmt.Errorf("%s %q refused: its name", message.Kind, message.Name))
	}
	key := message.Kind + "/" + message.Name
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.files[key]
	if state != nil && state.refused {
		return errors.New("the file's mirror was refused before")
	}
	// A file the mirror holds already (a dispatch that went on with the run seeded it, PR 4, even empty) is there to
	// append to; only a new one is made.
	held := state != nil
	if state == nil {
		count, limit := 0, builderproto.MaxSessionFiles
		switch message.Kind {
		case builderproto.AppendProgress:
			limit = builderproto.MaxProgressFiles
		case builderproto.AppendRelay:
			limit = 1
		}
		for other := range b.files {
			if strings.HasPrefix(other, message.Kind+"/") {
				count++
			}
		}
		if count >= limit || message.Offset != 0 {
			return b.refuseLocked(key, message, "a file that does not start at its beginning, or one more than the mirror takes")
		}
		state = &mirroredFile{digest: sha256.New()}
		// Kept now, refused or not: it counts against the limits on files.
		b.files[key] = state
	}
	limit := int64(builderproto.MaxSessionFileBytes)
	switch message.Kind {
	case builderproto.AppendProgress:
		limit = builderproto.MaxProgressBytes
	case builderproto.AppendRelay:
		limit = builderproto.MaxRelayLogBytes
	}
	switch {
	case len(body) == 0:
		// The builder's notice of a shorter file or a byte changed before the end: the mirror keeps what it had.
		return b.refuseLocked(key, message, "the builder's notice that the file is no longer appended to")
	case message.Size < message.Offset:
		return b.refuseLocked(key, message, "a shorter file")
	case message.Offset != state.size:
		return b.refuseLocked(key, message, "an append that is not at the file's size")
	case message.PrefixSHA256 != hex.EncodeToString(state.digest.Sum(nil)):
		return b.refuseLocked(key, message, "a byte changed before the file's end")
	case message.Offset+int64(len(body)) > min(message.Size, limit):
		return b.refuseLocked(key, message, "past the file's size or the mirror's limit")
	}
	if message.Kind == builderproto.AppendProgress && message.Offset == 0 {
		// Another name for a session already mirrored: its first line is that file's.
		first, _, _ := bytes.Cut(body, []byte("\n"))
		for name, line := range b.firstOf {
			if name != message.Name && line == string(first) {
				return b.refuseLocked(key, message, "another name for a progress session already mirrored")
			}
		}
		b.firstOf[message.Name] = string(first)
	}
	path, err := b.target(message)
	if err != nil {
		return b.refuseLocked(key, message, err.Error())
	}
	if message.Kind == builderproto.AppendRelay {
		// The run's one relay log: this dispatch's first append goes after what the earlier dispatches' left.
		if !held {
			if state.base, err = appendAfter(path, body); err != nil {
				return b.refuseLocked(key, message, err.Error())
			}
		} else if err := appendAt(path, state.base+message.Offset, body, false); err != nil {
			return b.refuseLocked(key, message, err.Error())
		}
	} else if err := appendAt(path, message.Offset, body, !held); err != nil {
		return b.refuseLocked(key, message, err.Error())
	}
	state.digest.Write(body)
	state.size += int64(len(body))
	b.files[key] = state
	return nil
}

// refuseLocked refuses an append and every later one of its file: the mirror keeps what it had. A file the mirror does
// not hold yet is not kept for it (the limits on files hold for refused names too); every refusal is counted.
func (b *remoteBringBack) refuseLocked(key string, message builderproto.Append, why string) error {
	if state := b.files[key]; state != nil {
		state.refused = true
	}
	b.refusals[message.Kind] = true
	return b.counted(fmt.Errorf("%s %s refused: %s", message.Kind, message.Name, why))
}

// counted counts a refusal: past MaxMirrorRefusals the lease ends.
func (b *remoteBringBack) counted(err error) error {
	b.refused++
	if b.refused > builderproto.MaxMirrorRefusals {
		return fmt.Errorf("%w (%d): %v", builderproto.ErrMirrorRefusedOften, b.refused, err)
	}
	return err
}

// BundleDir answers a new private folder for the lease's bundles in the product repository's Git folder,
// abcp-fetch-back/fetch-<run>-*, so a bundle is fetched on its own filesystem; a folder this run left before goes.
func (b *remoteBringBack) BundleDir() (string, error) {
	common, err := gitCommonDirectory(context.Background(), b.w.product)
	if err != nil {
		return "", err
	}
	root := filepath.Join(common, "abcp-fetch-back")
	if err := ensureProtectedRunDirectory(root); err != nil {
		return "", err
	}
	if left, err := filepath.Glob(filepath.Join(root, "fetch-"+b.w.runID+"-*")); err == nil {
		for _, dir := range left {
			os.RemoveAll(dir)
		}
	}
	return os.MkdirTemp(root, "fetch-"+b.w.runID+"-")
}

// target answers where an append goes: a progress file in the run's repository's .ralphex/progress, a session log
// under the meter's folder for the run, its folders made (0700) and never through a link.
func (b *remoteBringBack) target(message builderproto.Append) (string, error) {
	var root string
	var parts []string
	switch message.Kind {
	case builderproto.AppendRelay:
		if b.relayLog == "" {
			return "", errors.New("the run has no relay log here")
		}
		// <codex_home>/relay-logs/<run>.log: codex_home is the model's homes' folder, relay-logs made in it (0700).
		root, parts = filepath.Dir(filepath.Dir(b.relayLog)), []string{filepath.Base(filepath.Dir(b.relayLog))}
		if err := realDirectory(root); err != nil {
			return "", err
		}
		dir := filepath.Join(root, parts[0])
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return "", fmt.Errorf("%s is not a folder", dir)
		}
		return b.relayLog, nil
	case builderproto.AppendProgress:
		root, parts = b.w.repository, []string{".ralphex", "progress"}
	case builderproto.AppendSessions:
		if b.sessions == "" {
			return "", errors.New("the run has no session folder here")
		}
		root = b.sessions
		name := strings.Split(message.Name, "/")
		parts = name[:len(name)-1]
	}
	if err := realDirectory(root); err != nil {
		return "", err
	}
	dir := root
	for _, part := range parts {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return "", fmt.Errorf("%s is not a folder", dir)
		}
	}
	return filepath.Join(dir, filepath.Base(message.Name)), nil
}

// appendAt writes data at the end of path, which must be offset bytes long: made new (fresh) for a file the mirror did
// not hold, appended in place after, never through a link.
func appendAt(path string, offset int64, data []byte, fresh bool) error {
	flags := os.O_WRONLY | os.O_APPEND | syscall.O_NOFOLLOW
	if fresh {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != offset {
		file.Close()
		return errors.New("the mirrored file is not the size its appends made it")
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Close())
}

// appendAfter appends data to path, made (0600) when it is not there, never through a link, and answers its size
// before: the offset this dispatch's relay log starts at in the run's one file.
func appendAfter(path string, data []byte) (int64, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return 0, errors.New("the mirrored file is not a regular file")
	}
	_, writeErr := file.Write(data)
	return info.Size(), errors.Join(writeErr, file.Close())
}

// finally answers how a remote command's bring-back ended: a branch that could not be brought back fast-forward at any
// time is BRANCH_REWRITTEN, as for a local walled run, whatever else failed; otherwise a bring-back that failed, or a
// last commit that never came (the builder's exit head, read afresh, is not the product repository's), is
// ErrBringBackFailed.
func (b *remoteBringBack) finally(head string) error {
	b.w.mu.Lock()
	rewritten, fetched := b.w.rewrites > 0, b.w.fetched
	b.w.mu.Unlock()
	b.mu.Lock()
	failed := b.failed
	b.mu.Unlock()
	switch {
	case rewritten:
		return ErrBranchRewritten
	case failed != nil:
		return fmt.Errorf("%w: %v", builderproto.ErrBringBackFailed, failed)
	case head != "" && head != fetched:
		return fmt.Errorf("%w: %w: the branch's last commit %s on the builder did not come back (the product repository has %s)", builderproto.ErrBringBackFailed, errLastCommitMissing, head, fetched)
	}
	return nil
}

// errLastCommitMissing, with ErrBringBackFailed, says the builder's last commit did not come back, while everything
// that came back applied. A dispatch moved off a builder whose machine was going goes on from what came back (PR 4).
var errLastCommitMissing = errors.New("the last commit did not come back")

// counts answers the fetches applied and the appends and reports refused, for the process metadata.
func (b *remoteBringBack) counts() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fetches, b.refused
}

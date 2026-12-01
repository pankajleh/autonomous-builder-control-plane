package builder

// Bringing a build's work back (builder pool PR 3, docs/plans/builder-pool-protocol.md §5). While the engine's command
// runs, every Timing.FetchEvery, and once more after it ends (before exit), the mirror:
//
//   - fetches the run's branch from the run's repository into a shadow repository of its own, in the dispatch's staging
//     outside the run folder (upload-pack, which Git makes safe on a repository it does not trust, as abcp run's
//     bringBack relies on on df-live-1), and when it moved sends fetch and the bundle <head> ^<last applied>, made from
//     the shadow. Git never runs in the build's repository outside a wall; abcp run applies the bundle fast-forward
//     only and answers fetched, and the builder then writes its brought-back mark so the rewrite guard works here;
//   - reports the worktree with each fetch: the activity collector's own checks, run inside an observer wall here;
//   - sends the appends of each progress file (<run folder>/repo/.ralphex/progress) and of each session log (the
//     engine's session folder's source in the staging), each read through folders opened without following a link.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/gitexec"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

type mirrored struct {
	sent    int64
	digest  hash.Hash
	stopped bool
}

type mirror struct {
	d        *dispatch
	shadow   string
	folder   string
	sessions string

	mu       sync.Mutex
	applied  string
	lastSent string
	seq      uint64
	waiting  uint64
	answered chan struct{}
	files    map[string]*mirrored
	report   *builderproto.WorktreeReport
	reportAt time.Time
	logged   map[string]bool
}

// newMirror makes the dispatch's shadow repository from its base bundle, so the start commit is there for the first
// fetch-back's bundle to build on. A dispatch that goes on with the run (PR 4) builds on the head it carried, and its
// progress files' appends go on after the bytes it carried, as df-live-1's mirror of them holds them.
func newMirror(ctx context.Context, d *dispatch) (*mirror, error) {
	base, from := d.spec.Repository.StartSHA, d.spec.Repository.Branch
	if head := d.spec.Repository.ResumeHead; head != "" {
		base, from = head, d.spec.Repository.RunBranch
	}
	m := &mirror{d: d, shadow: filepath.Join(d.staging, "shadow.git"), folder: d.s.b.workspace.Folder(d.spec),
		sessions: filepath.Join(d.staging, "folders", builderproto.RoleSessions), applied: base,
		lastSent: base, answered: make(chan struct{}), files: map[string]*mirrored{}, logged: map[string]bool{}}
	if _, err := m.git(ctx, "", "init", "--quiet", "--bare", m.shadow); err != nil {
		return nil, err
	}
	bundle := d.streams[builderproto.StreamBundle].path
	if _, err := m.git(ctx, m.shadow, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--", bundle,
		"refs/heads/"+from+":refs/heads/abcp-start"); err != nil {
		return nil, err
	}
	for _, file := range d.spec.Files {
		if file.Role != builderproto.RoleProgress {
			continue
		}
		staged, err := os.Open(d.streams[builderproto.FileStream(file.ID)].path)
		if err != nil {
			return nil, err
		}
		digest := sha256.New()
		n, err := io.Copy(digest, staged)
		staged.Close()
		if err != nil {
			return nil, fmt.Errorf("read the staged progress file %s: %w", file.Target, err)
		}
		if n != file.Size {
			return nil, fmt.Errorf("the staged progress file %s holds %d bytes, not the dispatch's %d", file.Target, n, file.Size)
		}
		m.files[builderproto.AppendProgress+"/"+filepath.Base(file.Target)] = &mirrored{sent: n, digest: digest}
	}
	return m, nil
}

func (m *mirror) git(ctx context.Context, dir string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
	command.Dir = dir
	if dir == "" {
		command.Dir = m.d.staging
	}
	command.Env = gitexec.Environment()
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, bounded(strings.TrimSpace(string(output))))
	}
	return strings.TrimSpace(string(output)), nil
}

// logOnce logs a failure of kind once per dispatch.
func (m *mirror) logOnce(kind string, err error) {
	m.mu.Lock()
	seen := m.logged[kind]
	m.logged[kind] = true
	m.mu.Unlock()
	if !seen {
		m.d.s.logf("abcp builder dispatch %s bring-back %s: %v", shortID(m.d.ref.DispatchID), kind, err)
	}
}

// watch runs a pass every Timing.FetchEvery until stopped; the stop waits for the pass under way.
func (m *mirror) watch(ctx context.Context) func() {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(m.d.s.b.cfg.Timing.FetchEvery)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.pass(ctx, false)
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done); <-finished }) }
}

// pass brings back what is new: the branch, the worktree's report, the progress files and the session logs. The final
// pass, after the command ends, waits for each fetch to be answered.
func (m *mirror) pass(ctx context.Context, final bool) {
	m.fetchBack(ctx, final)
	m.appends(ctx, builderproto.AppendProgress, filepath.Join(m.folder, "repo"), []string{".ralphex", "progress"}, 1)
	m.appends(ctx, builderproto.AppendSessions, m.sessions, nil, builderproto.MaxSessionDepth)
	if m.d.preparedOpenModel() != nil {
		// An open-model dispatch's relay log, from its staging (PR 6): none when its provider asks for no relay.
		m.appends(ctx, builderproto.AppendRelay, filepath.Join(m.d.staging, "relay"), nil, 1)
	}
}

// exitHead answers the run's branch as it is now, read afresh at exit whatever the last fetch did: "" when the build
// never made it, builderproto.UnreadHead when it cannot be read. abcp run checks it is what came back, so a run is never accepted
// without its last commit.
func (m *mirror) exitHead(ctx context.Context) string {
	repository := filepath.Join(m.folder, "repo", ".git")
	if err := runctl.RealFolder(repository); err != nil {
		return builderproto.UnreadHead
	}
	ref := "refs/heads/" + m.d.spec.Repository.RunBranch
	listed, err := m.git(ctx, m.shadow, "ls-remote", "--heads", "--", repository, ref)
	if err != nil {
		return builderproto.UnreadHead
	}
	for _, line := range strings.Split(listed, "\n") {
		if sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && name == ref {
			if !commitSHA.MatchString(sha) {
				return builderproto.UnreadHead
			}
			return sha
		}
	}
	return ""
}

func (m *mirror) fetchBack(ctx context.Context, final bool) {
	m.mu.Lock()
	waiting := m.waiting
	m.mu.Unlock()
	if waiting != 0 && (!final || !m.wait(ctx, waiting)) {
		return
	}
	repository := filepath.Join(m.folder, "repo", ".git")
	if err := runctl.RealFolder(repository); err != nil {
		m.logOnce("repository", err)
		return
	}
	branch := m.d.spec.Repository.RunBranch
	ref := "refs/heads/" + branch
	listed, err := m.git(ctx, m.shadow, "ls-remote", "--heads", "--", repository, ref)
	if err != nil {
		m.logOnce("ls-remote", err)
		return
	}
	head := ""
	for _, line := range strings.Split(listed, "\n") {
		if sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && name == ref {
			head = sha
		}
	}
	m.mu.Lock()
	applied, lastSent, previous, reportAt := m.applied, m.lastSent, m.report, m.reportAt
	m.mu.Unlock()
	moved := head != "" && head != lastSent
	var report *builderproto.WorktreeReport
	if moved || final || previous == nil || time.Since(reportAt) >= m.d.s.b.cfg.Timing.ReportEvery {
		current := m.reportWorktree(ctx)
		m.mu.Lock()
		m.reportAt = time.Now()
		m.mu.Unlock()
		if moved || !reflect.DeepEqual(current, previous) {
			report = &current
		}
	}
	if !moved && report == nil {
		return
	}
	fetch := builderproto.Fetch{Ref: m.d.ref, Head: applied, Previous: applied, Worktree: report}
	bundle := ""
	if moved {
		fetch.Head = head
		if _, err := m.git(ctx, m.shadow, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--",
			repository, "+"+ref+":"+ref); err != nil {
			m.logOnce("fetch", err)
			return
		}
		// A branch moved back onto what was applied carries no bundle: abcp run counts it a rewrite.
		if _, ahead := m.git(ctx, m.shadow, "merge-base", "--is-ancestor", head, applied); ahead != nil {
			bundle = filepath.Join(m.d.staging, "fetch-next.bundle")
			os.Remove(bundle)
			if err := createBundle(ctx, m, bundle, ref, applied); err != nil {
				// Tried again at the next pass, under the same sequence number: abcp run takes fetches in order.
				m.logOnce("bundle", err)
				os.Remove(bundle)
				return
			}
			fetch.Bundle = true
		}
	}
	// The fetch takes its sequence number only now, its bundle made and about to be sent.
	m.mu.Lock()
	m.seq++
	fetch.Seq = m.seq
	m.waiting = fetch.Seq
	if moved {
		m.lastSent = head
	}
	if report != nil {
		m.report = report
	}
	m.mu.Unlock()
	if err := m.d.s.conn.Send(&fetch, nil); err != nil {
		os.Remove(bundle)
		return
	}
	if bundle != "" {
		err := m.sendBundle(ctx, bundle, fetch.Seq)
		os.Remove(bundle)
		if err != nil {
			m.logOnce("send", err)
			return
		}
	}
	if final {
		m.wait(ctx, fetch.Seq)
	}
}

// createBundle makes the bundle <ref> ^<base> from the shadow repository at path (a seam: tests make one fail).
var createBundle = func(ctx context.Context, m *mirror, path, ref, base string) error {
	_, err := m.git(ctx, m.shadow, "bundle", "create", "--quiet", path, ref, "^"+base)
	return err
}

func (m *mirror) sendBundle(ctx context.Context, path string, seq uint64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	_, _, err = builderproto.SendStream(ctx, m.d.s.conn, m.d.window, m.d.ref, builderproto.FetchStream(seq), file, builderproto.MaxFetchBundleBytes)
	return err
}

// wait waits for fetch seq's answer for as long as the dispatch lasts: abcp run may wait for the setup lease behind
// other builds' setup, and a final bundle that is never sent would stop a finished build (Stream B's review of PR 3).
// Past Timing.FinalWait it says so once. It reports whether the answer came.
func (m *mirror) wait(ctx context.Context, seq uint64) bool {
	timer := time.NewTimer(m.d.s.b.cfg.Timing.FinalWait)
	defer timer.Stop()
	for {
		m.mu.Lock()
		if m.waiting != seq {
			m.mu.Unlock()
			return true
		}
		answered := m.answered
		m.mu.Unlock()
		select {
		case <-answered:
		case <-ctx.Done():
			return false
		case <-timer.C:
			m.d.s.logf("abcp builder dispatch %s still waits for fetch %d's answer after %s", shortID(m.d.ref.DispatchID), seq, m.d.s.b.cfg.Timing.FinalWait)
		}
	}
}

// fetched takes abcp run's answer: an applied head becomes the base of the next bundle and the brought-back mark.
func (m *mirror) fetched(message *builderproto.Fetched) error {
	m.mu.Lock()
	if message.Seq != m.waiting {
		m.mu.Unlock()
		return fmt.Errorf("fetched %d, while %d is in flight", message.Seq, m.waiting)
	}
	m.waiting = 0
	applied := message.Refused == "" && commitSHA.MatchString(message.Head)
	if applied {
		m.applied = message.Head
	}
	close(m.answered)
	m.answered = make(chan struct{})
	m.mu.Unlock()
	if !applied {
		m.d.s.logf("abcp builder dispatch %s fetch %d refused: %s", shortID(m.d.ref.DispatchID), message.Seq, bounded(message.Refused))
		return nil
	}
	if runctl.RealFolder(filepath.Join(m.folder, "repo", ".git")) == nil {
		runctl.MarkBuilderBroughtBack(m.folder, m.d.spec.Repository.RunBranch, message.Head)
	}
	return nil
}

// reportWorktree answers the worktree as the collector's checks find it here, its paths named as the dispatch names
// them (the run's folder on df-live-1).
func (m *mirror) reportWorktree(ctx context.Context) builderproto.WorktreeReport {
	report := activity.ReportWorktree(ctx, m.d.s.b.workspace.Observer(), m.folder, m.d.spec.Repository.RunBranch)
	mapPath := func(path string) string {
		if path == m.folder || strings.HasPrefix(path, m.folder+"/") {
			return m.d.spec.RunFolder + strings.TrimPrefix(path, m.folder)
		}
		return path
	}
	report.Path = mapPath(report.Path)
	for index, path := range report.Listed {
		report.Listed[index] = mapPath(path)
	}
	return report
}

// appends sends what is new in each regular file of the folder parts under root (and, to depth, its folders).
func (m *mirror) appends(ctx context.Context, kind, root string, parts []string, depth int) {
	dir, err := openFolderBeneath(root, parts...)
	if err != nil {
		return
	}
	defer dir.Close()
	m.appendsIn(ctx, kind, dir, "", depth)
}

func (m *mirror) appendsIn(ctx context.Context, kind string, dir *os.File, prefix string, depth int) {
	entries, err := dir.ReadDir(builderproto.MaxSessionFiles + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		name := prefix + entry.Name()
		switch {
		case entry.Type().IsRegular() && builderproto.ValidAppendName(kind, name):
			m.appendFile(ctx, kind, dir, entry.Name(), name)
		case entry.IsDir() && depth > 1:
			sub, err := openFolderAt(dir, entry.Name())
			if err != nil {
				continue
			}
			m.appendsIn(ctx, kind, sub, name+"/", depth-1)
			sub.Close()
		}
	}
}

func (m *mirror) appendFile(ctx context.Context, kind string, dir *os.File, base, name string) {
	key := kind + "/" + name
	m.mu.Lock()
	state := m.files[key]
	if state == nil {
		count, limit := 0, builderproto.MaxSessionFiles
		switch kind {
		case builderproto.AppendProgress:
			limit = builderproto.MaxProgressFiles
		case builderproto.AppendRelay:
			limit = 1
		}
		for other := range m.files {
			if strings.HasPrefix(other, kind+"/") {
				count++
			}
		}
		if count >= limit {
			m.mu.Unlock()
			return
		}
		state = &mirrored{digest: sha256.New()}
		m.files[key] = state
	}
	m.mu.Unlock()
	if state.stopped {
		return
	}
	file, size, err := openRegularAt(dir, base)
	if err != nil {
		return
	}
	defer file.Close()
	limit := int64(builderproto.MaxSessionFileBytes)
	switch kind {
	case builderproto.AppendProgress:
		limit = builderproto.MaxProgressBytes
	case builderproto.AppendRelay:
		limit = builderproto.MaxRelayLogBytes
	}
	if size == state.sent || size > limit {
		return
	}
	// A notice carries no body, so no credit: abcp run refuses it, its mirror of the file stays as it was, and nothing
	// more of the file is sent. A refused append never ends the dispatch.
	notice := func(prefix string) {
		state.stopped = true
		_ = m.d.s.conn.Send(&builderproto.Append{Ref: m.d.ref, Kind: kind, Name: name, Offset: state.sent, Size: size, PrefixSHA256: prefix}, nil)
	}
	if size < state.sent {
		// Shorter than what was sent.
		notice("")
		return
	}
	prefix := hex.EncodeToString(state.digest.Sum(nil))
	if kind == builderproto.AppendProgress {
		// A progress file is read again from its start, so a byte changed before its end is seen.
		again := sha256.New()
		if _, err := io.CopyN(again, file, state.sent); err != nil {
			return
		}
		if now := hex.EncodeToString(again.Sum(nil)); now != prefix {
			// A byte changed before the end: the notice names the prefix as it is now.
			notice(now)
			return
		}
	} else if _, err := file.Seek(state.sent, io.SeekStart); err != nil {
		return
	}
	stream := builderproto.AppendStream(kind, name)
	buffer := make([]byte, builderproto.ChunkBytes)
	for state.sent < size {
		n, err := io.ReadFull(file, buffer[:min(size-state.sent, builderproto.ChunkBytes)])
		if n == 0 {
			if err != nil {
				m.logOnce("read", err)
			}
			return
		}
		if m.d.window.Acquire(ctx, stream, int64(n)) != nil {
			return
		}
		chunk := append([]byte(nil), buffer[:n]...)
		message := &builderproto.Append{Ref: m.d.ref, Kind: kind, Name: name, Offset: state.sent, Size: size, PrefixSHA256: hex.EncodeToString(state.digest.Sum(nil))}
		if m.d.s.conn.Send(message, chunk) != nil {
			return
		}
		state.digest.Write(chunk)
		state.sent += int64(n)
	}
}

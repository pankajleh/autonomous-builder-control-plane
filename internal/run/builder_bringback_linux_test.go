//go:build linux

package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
)

// bringBackFixture is a remote run's side on df-live-1 (its product repository, its local folder with its own
// repository, its branch started) and a builder's copy of the run's repository to make bundles from.
type bringBackFixture struct {
	w       *walledRun
	b       *remoteBringBack
	product string
	builder string
	start   string
	dir     string
}

func newBringBackFixture(t *testing.T) *bringBackFixture {
	t.Helper()
	wall, dirs, err := writeTestWall(t, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	product := filepath.Join(dirs.root, "product")
	runGit(t, "", "init", "-q", "-b", "main", product)
	runGit(t, product, "config", "user.email", "product@example.test")
	runGit(t, product, "config", "user.name", "Product")
	writeTestFile(t, filepath.Join(product, "README.md"), []byte("start\n"), 0o600)
	runGit(t, product, "add", "README.md")
	runGit(t, product, "commit", "-qm", "start")
	w := walledRunFor(t, wall, product, "admission-remote")
	if err := w.cloneRepository(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.startBranch(context.Background()); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(dirs.root, "sessions", "runs", w.runID)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	w.evidence = map[string]any{"sessions": sessions}
	builder := filepath.Join(dirs.root, "builder-repo")
	runGit(t, "", "clone", "-q", "--no-local", w.repository, builder)
	runGit(t, builder, "checkout", "-q", "-b", w.branch)
	return &bringBackFixture{w: w, b: newRemoteBringBack(w), product: product, builder: builder, start: w.startSHA, dir: dirs.root}
}

// commit makes a commit on the builder's copy and answers it.
func (f *bringBackFixture) commit(t *testing.T, name string) string {
	t.Helper()
	writeTestFile(t, filepath.Join(f.builder, name), []byte(name+"\n"), 0o600)
	runGit(t, f.builder, "add", name)
	runGit(t, f.builder, "-c", "user.name=B", "-c", "user.email=b@example.test", "commit", "-qm", name)
	return runGit(t, f.builder, "rev-parse", "HEAD")
}

// bundle answers a bundle of the builder's branch on top of base, as abcp builder makes it from its shadow.
func (f *bringBackFixture) bundle(t *testing.T, ref, base string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fetch.bundle")
	runGit(t, f.builder, "bundle", "create", "-q", path, ref, "^"+base)
	return path
}

func (f *bringBackFixture) fetch(t *testing.T, head, previous, bundle string, current bool) (string, string) {
	t.Helper()
	got, refused, _ := f.b.Fetch(context.Background(), builderproto.Fetch{Seq: 1, Head: head, Previous: previous, Bundle: bundle != "",
		Worktree: &builderproto.WorktreeReport{State: builderproto.WorktreePresent, Path: filepath.Join(f.w.repository, ".ralphex", "worktrees", f.w.branch),
			Branch: "refs/heads/" + f.w.branch, Head: head, Clean: true, Listed: []string{f.w.repository}, BranchHead: head}},
		bundle, func() bool { return current })
	return got, refused
}

func TestAFetchBackBundleAppliesFastForwardIntoTheProductRepositoryAndTheRunsOwn(t *testing.T) {
	f := newBringBackFixture(t)
	one := f.commit(t, "one.txt")
	head, refused := f.fetch(t, one, f.start, f.bundle(t, "refs/heads/"+f.w.branch, f.start), true)
	if refused != "" || head != one {
		t.Fatalf("a fast-forward = %s %q", head, refused)
	}
	for _, repository := range []string{f.product, f.w.repository} {
		if got := runGit(t, repository, "rev-parse", "refs/heads/"+f.w.branch); got != one {
			t.Fatalf("%s's branch = %s, want %s", repository, got, one)
		}
	}
	if mark, _ := os.ReadFile(filepath.Join(f.w.repository, ".git", "abcp-brought-back")); strings.TrimSpace(string(mark)) != one {
		t.Fatalf("the brought-back mark = %q", mark)
	}
	// The worktree report is written whole, 0600, as the collector reads it.
	path := filepath.Join(f.w.folder, builderproto.WorktreeFileName)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the worktree report: %v", err)
	}
	var report builderproto.WorktreeFileV1
	data, _ := os.ReadFile(path)
	if json.Unmarshal(data, &report) != nil || report.Kind != builderproto.WorktreeFileKind || report.RunID != f.w.runID || report.Worktree.Head != one {
		t.Fatalf("the worktree report = %s", data)
	}
	// The next builds on it; a fetch that carries only the report applies nothing.
	two := f.commit(t, "two.txt")
	if head, refused := f.fetch(t, two, one, f.bundle(t, "refs/heads/"+f.w.branch, one), true); refused != "" || head != two {
		t.Fatalf("the next fast-forward = %s %q", head, refused)
	}
	if head, refused := f.fetch(t, two, two, "", true); refused != "" || head != two {
		t.Fatalf("a report alone = %s %q", head, refused)
	}
	if err := f.b.finally(two); err != nil {
		t.Fatalf("finally = %v", err)
	}
	if fetches, refused := f.b.counts(); fetches != 2 || refused != 0 {
		t.Fatalf("counts = %d %d", fetches, refused)
	}
}

func TestAFetchBackThatIsNotThisRunsFastForwardIsRefused(t *testing.T) {
	f := newBringBackFixture(t)
	one := f.commit(t, "one.txt")
	if _, refused := f.fetch(t, one, f.start, f.bundle(t, "refs/heads/"+f.w.branch, f.start), true); refused != "" {
		t.Fatal(refused)
	}
	// A stale epoch: the lease ended while the bundle waited for the setup lease.
	two := f.commit(t, "two.txt")
	if head, refused := f.fetch(t, two, one, f.bundle(t, "refs/heads/"+f.w.branch, one), false); refused != builderproto.RefusedStale || head != one {
		t.Fatalf("a stale epoch = %s %q", head, refused)
	}
	// A bundle from another run: another branch.
	runGit(t, f.builder, "branch", "-q", "abcp/admission-other", two)
	if _, refused := f.fetch(t, two, one, f.bundle(t, "refs/heads/abcp/admission-other", one), true); refused != builderproto.RefusedBundle {
		t.Fatalf("another run's bundle = %q", refused)
	}
	// A fetch that builds on another commit than the last applied.
	if _, refused := f.fetch(t, two, f.start, f.bundle(t, "refs/heads/"+f.w.branch, f.start), true); refused != builderproto.RefusedPrevious {
		t.Fatalf("another base = %q", refused)
	}
	if got := runGit(t, f.product, "rev-parse", "refs/heads/"+f.w.branch); got != one {
		t.Fatalf("a refused fetch reached the product repository: %s", got)
	}
	// A non-fast-forward: the build rewrote what was brought back.
	runGit(t, f.builder, "reset", "-q", "--hard", f.start)
	rewritten := f.commit(t, "rewritten.txt")
	if head, refused := f.fetch(t, rewritten, one, f.bundle(t, "refs/heads/"+f.w.branch, one), true); refused != builderproto.RefusedNonFastForward || head != one {
		t.Fatalf("a non-fast-forward = %s %q", head, refused)
	}
	if got := runGit(t, f.product, "rev-parse", "refs/heads/"+f.w.branch); got != one {
		t.Fatalf("the rewrite reached the product repository: %s", got)
	}
	if err := f.b.finally(rewritten); !errors.Is(err, ErrBranchRewritten) {
		t.Fatalf("finally after a rewrite = %v", err)
	}
}

func TestABranchWhoseLastCommitNeverCameBackStopsTheRun(t *testing.T) {
	f := newBringBackFixture(t)
	one := f.commit(t, "one.txt")
	if err := f.b.finally(one); !errors.Is(err, builderproto.ErrBringBackFailed) {
		t.Fatalf("a last commit that did not come back = %v", err)
	}
	if err := f.b.finally(""); err != nil {
		t.Fatalf("a build that made no branch = %v", err)
	}
}

func digestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func TestTheMirrorTakesOnlyAppendsAtTheFilesSize(t *testing.T) {
	f := newBringBackFixture(t)
	appendOf := func(kind, name string, offset, size int64, prefix []byte) builderproto.Append {
		return builderproto.Append{Kind: kind, Name: name, Offset: offset, Size: size, PrefixSHA256: digestHex(prefix)}
	}
	first, second := []byte("# Ralphex progress plan\nstarted\n"), []byte("task 1 done\n")
	if err := f.b.Append(appendOf(builderproto.AppendProgress, "progress-plan.txt", 0, int64(len(first)), nil), first); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.w.repository, ".ralphex", "progress", "progress-plan.txt")
	before := inode(t, path)
	if err := f.b.Append(appendOf(builderproto.AppendProgress, "progress-plan.txt", int64(len(first)), int64(len(first)+len(second)), first), second); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != string(first)+string(second) || inode(t, path) != before {
		t.Fatalf("the mirrored progress = %q (its identity kept: %t)", data, inode(t, path) == before)
	}
	all := append(append([]byte{}, first...), second...)
	other := []byte("# Ralphex progress other\n")
	if err := f.b.Append(appendOf(builderproto.AppendProgress, "progress-other.txt", 0, int64(len(other)), nil), other); err != nil {
		t.Fatal(err)
	}
	// Each refused on a file of its own (a file refused once takes nothing more).
	refused := []struct {
		name    string
		message builderproto.Append
		body    []byte
	}{
		{"a byte changed before its end", appendOf(builderproto.AppendProgress, "progress-plan.txt", int64(len(all)), 100, []byte(strings.Replace(string(all), "1", "2", 1))), []byte("x\n")},
		{"not at the file's size", appendOf(builderproto.AppendProgress, "progress-other.txt", 4, 100, other[:4]), []byte("x\n")},
		{"a shorter file", appendOf(builderproto.AppendProgress, "progress-short.txt", 0, -1, nil), []byte("x\n")},
		{"another name for a session", appendOf(builderproto.AppendProgress, "progress-renamed.txt", 0, int64(len(first)), nil), first},
		{"a name that leaves its root", appendOf(builderproto.AppendSessions, "../escape.jsonl", 0, 2, nil), []byte("x\n")},
		{"a new file not at its start", appendOf(builderproto.AppendSessions, "2026/11/29/late.jsonl", 5, 10, nil), []byte("x\n")},
	}
	for _, c := range refused {
		if err := f.b.Append(c.message, c.body); err == nil {
			t.Errorf("%s was taken", c.name)
		}
	}
	// A file refused once takes nothing more, even a right append.
	if err := f.b.Append(appendOf(builderproto.AppendProgress, "progress-plan.txt", int64(len(all)), int64(len(all)+2), all), []byte("x\n")); err == nil {
		t.Fatal("a file refused before took an append")
	}
	if data, _ := os.ReadFile(path); string(data) != string(all) {
		t.Fatalf("a refused append changed the mirror: %q", data)
	}
	// A session log goes under the meter's folder for the run, its folders made.
	line := []byte(`{"turn":1}` + "\n")
	if err := f.b.Append(appendOf(builderproto.AppendSessions, "2026/11/29/rollout-1.jsonl", 0, int64(len(line)), nil), line); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(f.b.sessions, "2026", "11", "29", "rollout-1.jsonl")); string(data) != string(line) {
		t.Fatalf("the mirrored session log = %q", data)
	}
	if _, refusedCount := f.b.counts(); refusedCount != len(refused) {
		t.Fatalf("refused %d", refusedCount)
	}
}

func TestAReportThatDoesNotCheckIsNotWritten(t *testing.T) {
	f := newBringBackFixture(t)
	f.b.writeReport(&builderproto.WorktreeReport{State: builderproto.WorktreePresent, Path: "/elsewhere", Branch: "refs/heads/" + f.w.branch, Head: f.start})
	if _, err := os.Stat(filepath.Join(f.w.folder, builderproto.WorktreeFileName)); !os.IsNotExist(err) {
		t.Fatalf("a report naming a worktree outside the run's repository was written: %v", err)
	}
}

// From PR 3's review: a rewrite joined onto a failed bring-back went to the builder's failures and could end
// BUILDER_BRING_BACK_UNAVAILABLE. The rewrite wins: BRANCH_REWRITTEN whenever the branch was rewritten.
func TestARewriteWinsOverAFailedBringBack(t *testing.T) {
	f := newBringBackFixture(t)
	one := f.commit(t, "one.txt")
	if _, refused := f.fetch(t, one, f.start, f.bundle(t, "refs/heads/"+f.w.branch, f.start), true); refused != "" {
		t.Fatal(refused)
	}
	runGit(t, f.builder, "reset", "-q", "--hard", f.start)
	rewritten := f.commit(t, "rewritten.txt")
	if _, refused := f.fetch(t, rewritten, one, f.bundle(t, "refs/heads/"+f.w.branch, one), true); refused != builderproto.RefusedNonFastForward {
		t.Fatalf("a non-fast-forward = %q", refused)
	}
	f.b.fail(errors.New("a later bundle that did not apply"))
	for _, head := range []string{rewritten, builderproto.UnreadHead, ""} {
		err := f.b.finally(head)
		if !errors.Is(err, ErrBranchRewritten) || errors.Is(err, builderproto.ErrBringBackFailed) || builderFailure(err) {
			t.Fatalf("finally(%q) after a rewrite and a failure = %v", head, err)
		}
	}
}

// From PR 3's review: a builder whose branch could not be read at exit names no commit, which never came back.
func TestAnExitHeadThatCouldNotBeReadStopsTheRun(t *testing.T) {
	f := newBringBackFixture(t)
	if err := f.b.finally(builderproto.UnreadHead); !errors.Is(err, builderproto.ErrBringBackFailed) {
		t.Fatalf("an unread exit head = %v", err)
	}
}

// A Claude Code session log lives in a project folder named after the working path, starting with "-".
func TestTheMirrorTakesAClaudeSessionLog(t *testing.T) {
	f := newBringBackFixture(t)
	name := "-home-devagent-builds-admission-remote-repo/0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b.jsonl"
	line := []byte(`{"type":"user"}` + "\n")
	if err := f.b.Append(builderproto.Append{Kind: builderproto.AppendSessions, Name: name, Size: int64(len(line)), PrefixSHA256: digestHex(nil)}, line); err != nil {
		t.Fatalf("a Claude session log: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(f.b.sessions, filepath.FromSlash(name))); string(data) != string(line) {
		t.Fatalf("the mirrored Claude session log = %q", data)
	}
}

// Stream B's review of PR 3: a builder could make df-live-1 hold names without end (each refused name was kept) and be
// refused without end. A refused name is counted, never kept; past MaxMirrorRefusals the lease ends.
func TestTheMirrorEndsTheLeaseAfterTooManyRefusals(t *testing.T) {
	f := newBringBackFixture(t)
	var err error
	for i := 0; i < builderproto.MaxMirrorRefusals+1; i++ {
		err = f.b.Append(builderproto.Append{Kind: builderproto.AppendSessions, Name: "../" + strings.Repeat("x", i+1), Size: 1}, []byte("x"))
		if i < builderproto.MaxMirrorRefusals && (err == nil || errors.Is(err, builderproto.ErrMirrorRefusedOften)) {
			t.Fatalf("refusal %d = %v", i+1, err)
		}
	}
	if !errors.Is(err, builderproto.ErrMirrorRefusedOften) || len(f.b.files) != 0 {
		t.Fatalf("after %d refusals: %v, %d files kept", builderproto.MaxMirrorRefusals+1, err, len(f.b.files))
	}
}

// Stream B's review of PR 3: the bundles arrived in the host's /tmp, then were fetched into the product repository:
// they are staged on the product repository's own filesystem, in its Git folder, a folder of the run's own.
func TestABundleIsStagedBesideTheProductRepository(t *testing.T) {
	f := newBringBackFixture(t)
	dir, err := f.b.BundleDir()
	if err != nil {
		t.Fatal(err)
	}
	common := runGit(t, f.product, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if filepath.Dir(dir) != filepath.Join(common, "abcp-fetch-back") || !strings.HasPrefix(filepath.Base(dir), "fetch-"+f.w.runID+"-") {
		t.Fatalf("bundles are staged in %s", dir)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the bundle folder: %v", err)
	}
	// A folder this run left (a run that stopped) goes when the next is made.
	again, _ := f.b.BundleDir()
	if _, err := os.Stat(dir); !os.IsNotExist(err) || again == dir {
		t.Fatalf("the run's earlier bundle folder is still there: %v", err)
	}
}

// Review of PR 4, finding 3: a dispatch that goes on with the run seeds the mirror with its progress files, an empty one
// among them; the builder's first append to it, at offset 0, appends to the file the mirror holds rather than making
// one anew, which the file already there would refuse for good.
func TestAnEmptySeededProgressFileTakesItsFirstAppend(t *testing.T) {
	f := newBringBackFixture(t)
	dir := filepath.Join(f.w.repository, ".ralphex", "progress")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "progress-plan.txt"), nil, 0o600)
	progress, err := f.w.mirroredProgress()
	if err != nil || len(progress) != 1 || len(progress[0].data) != 0 {
		t.Fatalf("the mirrored progress = %+v %v", progress, err)
	}
	f.b.seed(&resumeBase{head: f.start, progress: progress})
	line := []byte("# Ralphex progress plan.md\n")
	if err := f.b.Append(builderproto.Append{Kind: builderproto.AppendProgress, Name: "progress-plan.txt", Offset: 0, Size: int64(len(line)), PrefixSHA256: digestHex(nil)}, line); err != nil {
		t.Fatalf("the first append to an empty seeded file = %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "progress-plan.txt")); string(data) != string(line) {
		t.Fatalf("the progress = %q", data)
	}
}

// Review of PR 4, finding 2: once a bundle has started to apply, neither the lease's end nor a stop cuts it short, but
// it is bounded: a fetch that never ends is ended at its bound, the bring-back fails, and the walled run is free again.
// The lease ending between the two fetches leaves the run's own repository a step behind, for the next attempt's
// syncMirror to bring up.
func TestAStartedBundleAppliesWithinItsBound(t *testing.T) {
	realFetch, realBound := fetchBundle, applyBound
	defer func() { fetchBundle, applyBound = realFetch, realBound }()
	applyBound = func(string) time.Duration { return 300 * time.Millisecond }

	// The second fetch, into the run's own repository, never ends by itself; the apply's own context is stopped too.
	f := newBringBackFixture(t)
	stopped, stop := context.WithCancel(context.Background())
	defer stop()
	fetchBundle = func(ctx context.Context, repository, bundle, ref string) (string, error) {
		if repository == f.w.repository {
			<-ctx.Done()
			return builderproto.RefusedBundle, ctx.Err()
		}
		// The run is stopped once the bundle has started to apply.
		defer stop()
		return realFetch(ctx, repository, bundle, ref)
	}
	one := f.commit(t, "one.txt")
	done := make(chan struct{})
	var head, code string
	var err error
	go func() {
		defer close(done)
		head, code, err = f.w.applyBundle(stopped, builderproto.Fetch{Seq: 1, Head: one, Previous: f.start, Bundle: true},
			f.bundle(t, "refs/heads/"+f.w.branch, f.start), func() bool { return true })
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a fetch that never ends held the apply past its bound")
	}
	if err == nil || head != one || code != "" {
		t.Fatalf("the bounded apply = %s %q %v", head, code, err)
	}
	if got := runGit(t, f.product, "rev-parse", "refs/heads/"+f.w.branch); got != one {
		t.Fatalf("the product repository = %s", got)
	}
	// The walled run is free again: the next attempt brings the run's own repository up to the product repository's.
	if err := f.w.syncMirror(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, f.w.repository, "rev-parse", "refs/heads/"+f.w.branch); got != one {
		t.Fatalf("the run's own repository = %s", got)
	}

	// The lease ends between the two fetches: the run's own repository is not fetched into, nothing failed.
	fetchBundle = realFetch
	g := newBringBackFixture(t)
	two := g.commit(t, "two.txt")
	calls := 0
	head, code, err = g.w.applyBundle(context.Background(), builderproto.Fetch{Seq: 1, Head: two, Previous: g.start, Bundle: true},
		g.bundle(t, "refs/heads/"+g.w.branch, g.start), func() bool { calls++; return calls == 1 })
	if err != nil || code != "" || head != two {
		t.Fatalf("an apply whose lease ended between its fetches = %s %q %v", head, code, err)
	}
	if got := runGit(t, g.product, "rev-parse", "refs/heads/"+g.w.branch); got != two {
		t.Fatalf("the product repository = %s", got)
	}
	if got, _ := gitOutput(context.Background(), g.w.repository, "rev-parse", "--verify", "--quiet", "refs/heads/"+g.w.branch); got == two {
		t.Fatalf("the run's own repository was fetched into after its lease ended: %s", got)
	}
}

// PR 6: an open-model build's relay log comes back as appends of kind relay, to <codex_home>/relay-logs/<run>.log
// (relay-logs made 0700); each dispatch's log goes on after what an earlier dispatch's left in the run's one file (a
// recovery on another builder), checked at its own offsets; any other name, and a relay append of a run that has no
// relay log, are refused.
func TestARelayLogComesBackToTheRunsOneFileAfterAnyEarlierDispatchs(t *testing.T) {
	f := newBringBackFixture(t)
	codexHome := filepath.Join(f.dir, "lanes-deepseek")
	if err := os.Mkdir(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	relayOf := func(name string, offset, size int64, prefix []byte) builderproto.Append {
		return builderproto.Append{Kind: builderproto.AppendRelay, Name: name, Offset: offset, Size: size, PrefixSHA256: digestHex(prefix)}
	}
	one, two := []byte("line 1 of builder a\n"), []byte("line 2 of builder a\n")
	if err := f.b.Append(relayOf(builderproto.RelayLogName, 0, int64(len(one)), nil), one); err == nil {
		t.Fatal("a relay append of a run with no relay log was taken")
	}
	f.b = newRemoteBringBack(f.w)
	f.b.relayLog = filepath.Join(codexHome, "relay-logs", f.w.runID+".log")
	if err := f.b.Append(relayOf(builderproto.RelayLogName, 0, int64(len(one)), nil), one); err != nil {
		t.Fatal(err)
	}
	if err := f.b.Append(relayOf(builderproto.RelayLogName, int64(len(one)), int64(len(one)+len(two)), one), two); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Dir(f.b.relayLog)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("relay-logs: %v %v", info, err)
	}
	if err := f.b.Append(relayOf("relay.log.1", 0, 2, nil), []byte("x\n")); err == nil {
		t.Fatal("a relay append of another name was taken")
	}
	// The next dispatch (another builder): its own offsets, after what the first left.
	next := newRemoteBringBack(f.w)
	next.relayLog = f.b.relayLog
	three := []byte("line 1 of builder b\n")
	if err := next.Append(relayOf(builderproto.RelayLogName, 0, int64(len(three)), nil), three); err != nil {
		t.Fatal(err)
	}
	four := []byte("line 2 of builder b\n")
	if err := next.Append(relayOf(builderproto.RelayLogName, 1, 100, three[:1]), four); err == nil {
		t.Fatal("a relay append not at its file's size was taken")
	}
	if data, _ := os.ReadFile(f.b.relayLog); string(data) != string(one)+string(two)+string(three) {
		t.Fatalf("the run's relay log = %q", data)
	}
	if info, _ := os.Stat(f.b.relayLog); info.Mode().Perm() != 0o600 {
		t.Fatalf("the run's relay log is %v", info.Mode())
	}
}

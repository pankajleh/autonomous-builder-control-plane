//go:build linux

package run_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ralphex"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

// The in-process half of the builder pool's tests (docs/plans/builder-pool-protocol.md §9.3): abcp serve's pool and
// abcp builder run in this process over loopback TCP, and abcp run's Runner dispatches its engine's command through
// them. One process cannot have two builds roots at the same path, so the builder's folder-making and wall are a
// double rooted in a temporary folder: it makes the run's folder from the dispatch as the builder does, elsewhere, and
// runs the engine there unwalled.

const poolCredential = "pool-credential-0123456789-abcdefghijklmnop"

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// doubleWorkspace makes the run's folder under root instead of the builds root and maps the command's paths there.
type doubleWorkspace struct{ root string }

func (d doubleWorkspace) Folder(spec builderproto.Dispatch) string {
	return filepath.Join(d.root, spec.RunID)
}

func (d doubleWorkspace) Prepare(ctx context.Context, staged builder.Staged) ([]string, map[string]any, error) {
	if err := builder.PrepareFolder(ctx, d.Folder(staged.Spec), staged); err != nil {
		return nil, nil, err
	}
	mounts, err := builder.StageMounts(staged)
	if err != nil {
		return nil, nil, err
	}
	// No wall: a writable folder the wall would show inside the run's folder (the session folder) is a link there.
	for _, mount := range mounts {
		if mount.Writable && strings.HasPrefix(mount.Target, staged.Spec.RunFolder+"/") {
			link := strings.Replace(mount.Target, staged.Spec.RunFolder, d.Folder(staged.Spec), 1)
			if _, err := os.Lstat(link); os.IsNotExist(err) {
				if err := os.Symlink(mount.Source, link); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	return []string{}, map[string]any{"kind": runctl.BuildIsolationKindV1, "wall": "a test double", "binds": float64(0)}, nil
}

func (d doubleWorkspace) Command(spec builderproto.Dispatch, argv []string, cwd string, env []string) ([]string, string, []string) {
	mapped := make([]string, len(argv))
	for index, arg := range argv {
		mapped[index] = strings.Replace(arg, spec.RunFolder, d.Folder(spec), 1)
	}
	mappedEnv := make([]string, len(env))
	for index, entry := range env {
		mappedEnv[index] = strings.Replace(entry, spec.RunFolder, d.Folder(spec), 1)
	}
	return mapped, strings.Replace(cwd, spec.RunFolder, d.Folder(spec), 1), mappedEnv
}

func (d doubleWorkspace) Observer() activity.ObserverWall { return unwalled{} }

// unwalled is an observer wall of no wall: the double's reads of the run's folder run as they are.
type unwalled struct{}

func (unwalled) ObserverArgs([]string, []string, bool) ([]string, error) { return []string{}, nil }

func (d doubleWorkspace) Remove(spec builderproto.Dispatch) error {
	return os.RemoveAll(d.Folder(spec))
}

// AcceptFolder makes an acceptance's folder beside the double's run folder (PR 5).
func (d doubleWorkspace) AcceptFolder(spec builderproto.Dispatch, phase string) string {
	return filepath.Join(d.root, builder.AcceptFolderName(spec.RunID, phase))
}

// AcceptWall walls nothing: the acceptance's commands run as they are, in the phase's folder on the double.
func (d doubleWorkspace) AcceptWall(context.Context, string) ([]string, map[string]any, error) {
	return []string{}, map[string]any{"kind": runctl.BuildIsolationKindV1, "wall": "a test double", "binds": float64(0)}, nil
}

type pool struct {
	server     *builderpool.Server
	serveLog   *syncBuffer
	builderLog *syncBuffer
	runtime    string
	builder    context.CancelFunc
	exited     chan int
	builds     string
	reserves   *counting
	socket     string

	// The pool's own parts, to start more builders (PR 4) and to start serve again: its root, its config, the packer's
	// manifest, serve's facts, and the address builders dial now.
	root    string
	config  builderpool.Config
	sync    string
	facts   builderproto.Facts
	addr    atomic.Value
	first   *testBuilder
	started []*testBuilder
}

// testBuilder is one abcp builder of the pool, in the test's process.
type testBuilder struct {
	instance string
	cancel   context.CancelFunc
	exited   chan int
	log      *syncBuffer
	runtime  string
	builds   string
}

// counting counts the reservations a run makes.
type counting struct {
	inner builderproto.Dispatcher
	mu    sync.Mutex
	n     int
}

func (c *counting) Reserve(ctx context.Context, reserve builderproto.Reserve) (builderproto.Lease, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.inner.Reserve(ctx, reserve)
}

// NoteRecovery forwards the run's recovery notes to serve (PR 4).
func (c *counting) NoteRecovery(ctx context.Context, recovery builderproto.Recovery) {
	if noter, ok := c.inner.(builderproto.RecoveryNoter); ok {
		noter.NoteRecovery(ctx, recovery)
	}
}

func (c *counting) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func shortTemp(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// shmDir answers a new folder on tmpfs (/dev/shm), as a builder's runtime folder must be, or skips.
func shmDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "abcp-builder-test-")
	var stat syscall.Statfs_t
	if err != nil || syscall.Statfs(dir, &stat) != nil || stat.Type != 0x01021994 {
		t.Skip("no tmpfs at /dev/shm for the builder's runtime folder")
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func writePrivate(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, mode)
}

// startPool starts serve's pool (dispatch on) and one abcp builder registered with it.
func startPool(t *testing.T, f *runctl.DispatchFixture) *pool {
	t.Helper()
	return startPoolWith(t, f, nil)
}

// startPoolWith is startPool with a last change to serve's pool.
func startPoolWith(t *testing.T, f *runctl.DispatchFixture, edit func(*builderpool.Config)) *pool {
	t.Helper()
	p := startServe(t, f, edit)
	b := p.addBuilder(t, f, "i-0123456789abcdef0", nil)
	p.first, p.builder, p.exited, p.builderLog, p.runtime, p.builds = b, b.cancel, b.exited, b.log, b.runtime, b.builds
	return p
}

// startServe starts serve's pool (dispatch on) with no builder.
func startServe(t *testing.T, f *runctl.DispatchFixture, edit func(*builderpool.Config)) *pool {
	t.Helper()
	root := shortTemp(t, "bpr")
	facts, err := builder.ReadFacts(context.Background(), f.Wall, []string{f.Ralphex})
	if err != nil {
		t.Fatal(err)
	}
	// The packer's manifest: the wall file, a library's fingerprint, Ralphex and serve's abcp.
	manifest := filepath.Join(root, "sync-manifest.json")
	sync := fmt.Sprintf(`{"schema_version":1,"packed_at":"2026-11-29T10:00:00Z","wall_file_sha256":%q,`+
		`"folders":[{"path":"/home/devagent/autobuild-vendor/node","role":"library","fingerprint":"fp-node","entries":1,"size":1,"object":"o","bytes":1,"sha256":%q}],`+
		`"files":[{"path":%q,"role":"ralphex","sha256":%q,"size":1,"mode":"0755","object":"o"},{"path":"/opt/abcp","role":"abcp","sha256":%q,"size":1,"mode":"0755","object":"o"}]}`,
		f.Wall.SHA256(), strings.Repeat("e", 64), f.Ralphex, facts.Ralphex[0].SHA256, facts.AbcpSHA256)
	writePrivate(t, manifest, sync, 0o644)
	peers, _ := builderproto.AllowedPeers([]string{"127.0.0.0/8"})
	config := builderpool.Config{
		Pool: builderpool.Pool{File: builderpool.PoolFileV1{SchemaVersion: 1, Listen: "127.0.0.1:1", AllowedPeers: []string{"127.0.0.0/8"}, MaxBuilders: 2, SlotsPerBuilder: 2,
			Lanes: []string{"codex-api"}, SyncManifestFile: manifest}, Credentials: [][]byte{[]byte(poolCredential)}, KeySHA256: strings.Repeat("f", 64), Peers: peers},
		Root: filepath.Join(root, builderpool.FolderName), Dispatch: true, Log: &syncBuffer{},
		Facts:      func(context.Context) (builderproto.Facts, error) { return facts, nil },
		OwnerCheck: func(string, string, int) error { return nil },
		Timing:     builderpool.Timing{Hello: 5 * time.Second, Heartbeat: time.Second, LostAfter: 3 * time.Second, FactsEvery: time.Hour},
	}
	if edit != nil {
		edit(&config)
	}
	p := &pool{serveLog: config.Log.(*syncBuffer), socket: builderpool.SocketPath(root), root: root, config: config, sync: sync, facts: facts}
	p.listen(t)
	client, err := builderpool.NewClient(p.socket, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	client.ExitGrace, client.CancelGrace = 5*time.Second, 2*time.Second
	p.reserves = &counting{inner: client}
	return p
}

// listen starts serve's pool on a new loopback port, its builders' dialers following it.
func (p *pool) listen(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	config := p.config
	config.Listener = listener
	server, err := builderpool.Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	p.server = server
	p.addr.Store(server.Addr().String())
}

// restartServe stops serve's pool and starts it again in the same folder, as an ABCP restart does: its generation
// rises, and its builders reconnect to it.
func (p *pool) restartServe(t *testing.T) {
	t.Helper()
	p.server.Close()
	p.listen(t)
}

// addBuilder starts one more abcp builder of instance, registered with serve; edit changes its config last.
func (p *pool) addBuilder(t *testing.T, f *runctl.DispatchFixture, instance string, edit func(*builder.Config)) *testBuilder {
	t.Helper()
	b := filepath.Join(p.root, "b-"+instance)
	runtimeDir := filepath.Join(shmDir(t), "run")
	for _, dir := range []string{b, runtimeDir, filepath.Join(b, "state"), filepath.Join(b, "builds")} {
		os.MkdirAll(dir, 0o700)
	}
	writePrivate(t, filepath.Join(b, "instance.json"), `{"schema_version":1,"instance_id":"`+instance+`","private_ip":"127.0.0.1","market":"spot"}`, 0o644)
	writePrivate(t, filepath.Join(b, "pool.credential"), poolCredential+"\n", 0o400)
	writePrivate(t, filepath.Join(b, "sync.json"), p.sync, 0o644)
	uid := os.Getuid()
	if uid == 0 {
		uid = 1000
		os.Chown(f.Home, uid, uid)
	}
	tb := &testBuilder{instance: instance, exited: make(chan int, 1), log: &syncBuffer{}, runtime: runtimeDir, builds: filepath.Join(b, "builds")}
	config := builder.Config{
		CredentialFile: filepath.Join(b, "pool.credential"), InstanceFile: filepath.Join(b, "instance.json"), WallFile: f.WallFile,
		SyncManifestFile: filepath.Join(b, "sync.json"), Slots: 2, Ralphex: []string{f.Ralphex}, RuntimeDir: runtimeDir, StateDir: filepath.Join(b, "state"),
		Log: tb.log, Workspace: doubleWorkspace{root: tb.builds}, Getuid: func() int { return uid },
		Probe: func(context.Context, *runctl.Wall, []string) error { return nil },
		Dialer: builderproto.DialerFunc(func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", p.addr.Load().(string))
		}),
		Timing: builder.Timing{ControllerGone: time.Minute, BackoffMin: 50 * time.Millisecond, BackoffMax: 100 * time.Millisecond, NoticeEvery: 50 * time.Millisecond, Heartbeat: 200 * time.Millisecond,
			FetchEvery: 200 * time.Millisecond, ReportEvery: 200 * time.Millisecond, FinalWait: 10 * time.Second},
	}
	if edit != nil {
		edit(&config)
	}
	started, err := builder.Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tb.cancel = cancel
	registered := len(p.server.Builders())
	go func() { tb.exited <- started.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-tb.exited:
		case <-time.After(10 * time.Second):
		}
	})
	waitFor(t, func() bool { return len(p.server.Builders()) == registered+1 }, func() string { return p.serveLog.String() + tb.log.String() })
	p.started = append(p.started, tb)
	return tb
}

// stateOf reads a builder's state file, written for root's helper.
func (b *testBuilder) stateOf(t *testing.T) builder.StateV1 {
	t.Helper()
	var state builder.StateV1
	data, err := os.ReadFile(filepath.Join(b.runtime, "state.json"))
	if err != nil || json.Unmarshal(data, &state) != nil {
		t.Fatalf("the state file of %s: %s %v", b.instance, data, err)
	}
	return state
}

func waitFor(t *testing.T, condition func() bool, words func() string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out:\n%s", words())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func engineScript(body string) string {
	return "#!/bin/sh\nprintf 'engine stdout line 1\\n'\nprintf 'engine stderr line 1\\n' >&2\n" +
		"ls -d \"$PWD\"/abcp-ralphex-plan-*/plan.md >/dev/null || exit 70\n" + body + "\n"
}

func lastTransition(t *testing.T, events []ledger.Event) ledger.Event {
	t.Helper()
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].StateTo != "" {
			return events[index]
		}
	}
	t.Fatal("no transition")
	return ledger.Event{}
}

func run(t *testing.T, f *runctl.DispatchFixture, p *pool, ctx context.Context) (runctl.Result, error) {
	t.Helper()
	runner := f.Runner(t)
	if err := runner.SetBuilderDispatch(p.reserves); err != nil {
		t.Fatal(err)
	}
	return runner.Run(ctx)
}

// committingEngine is a Ralphex that works as the pinned one does in its repository: it adds the run's worktree on the
// run's branch, commits twice a second apart, appends to its progress file as it goes, and writes a session log.
const committingEngine = `
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
[ -n "$branch" ] || exit 20
root=$(git rev-parse --show-toplevel) || exit 24
worktree="$root/.ralphex/worktrees/$branch"
mkdir -p "$root/.ralphex/worktrees" "$root/.ralphex/progress"
progress="$root/.ralphex/progress/progress-plan.txt"
printf '# Ralphex progress plan.md\nstarted\n' >> "$progress"
git worktree add -q -b "$branch" "$worktree" HEAD || exit 26
cd "$worktree" || exit 27
echo one > one.txt && git add one.txt && git -c user.name=E -c user.email=e@example.test commit -qm 'build: one' || exit 28
printf 'task 1 done\n' >> "$progress"
sleep 1
echo two > two.txt && git add two.txt && git -c user.name=E -c user.email=e@example.test commit -qm 'build: two' || exit 29
printf 'task 2 done\n' >> "$progress"
mkdir -p "$CODEX_HOME/sessions/2026/11/29" && printf '{"turn":1}\n' >> "$CODEX_HOME/sessions/2026/11/29/rollout-1.jsonl"
`

func fileInode(path string) uint64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// PR 3: the build on a builder commits, and its branch comes back fast-forward into the product repository as it
// moves and at its end, its progress file grows here by appends with one identity, its session log appears in the
// meter's folder, its worktree is reported; then the run goes on as a local walled run does and is accepted here.
func TestARunOnABuilderBringsItsWorkBackAndIsAcceptedHere(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(committingEngine), nil)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	folder := f.Wall.RunFolder(f.RunID())
	progress := filepath.Join(folder, "repo", ".ralphex", "progress", "progress-plan.txt")
	var result runctl.Result
	var runErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, runErr = run(t, f, p, context.Background())
	}()
	// While the build runs: the progress file is mirrored here, and the branch comes back as it moves.
	var first uint64
	var whileRunning string
	waitFor(t, func() bool {
		first = fileInode(progress)
		out, _ := exec.Command("git", "-C", f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture").Output()
		whileRunning = string(out)
		return first != 0 && strings.Contains(whileRunning, "build: one")
	}, p.serveLog.String)
	<-done
	if runErr != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("run = %s %q %v\n%s", result.State, result.FailureReason, runErr, stderr)
	}
	if p.reserves.count() != 1 {
		t.Fatalf("%d reservations", p.reserves.count())
	}
	// The branch, fast-forward, in the product repository and in the run's own repository here.
	log := strings.Fields(strings.ReplaceAll(runGitOut(t, f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture"), "build: ", "build:"))
	if strings.Join(log[:2], " ") != "build:two build:one" {
		t.Fatalf("the product repository's branch: %v", log)
	}
	head := runGitOut(t, f.Repository(), "rev-parse", "refs/heads/abcp/run-fixture")
	if mirrored := runGitOut(t, filepath.Join(folder, "repo"), "rev-parse", "refs/heads/abcp/run-fixture"); mirrored != head {
		t.Fatalf("the run's own repository here = %s, want %s", mirrored, head)
	}
	// The progress file grew by appends: the same identity, every line.
	if data, _ := os.ReadFile(progress); string(data) != "# Ralphex progress plan.md\nstarted\ntask 1 done\ntask 2 done\n" || fileInode(progress) != first {
		t.Fatalf("the mirrored progress = %q (identity kept: %t)", data, fileInode(progress) == first)
	}
	// The session log is in the meter's folder for the run, the path the start evidence names.
	if data, _ := os.ReadFile(filepath.Join(f.LaneHome, "sessions", "runs", f.RunID(), "2026", "11", "29", "rollout-1.jsonl")); string(data) != "{\"turn\":1}\n" {
		t.Fatalf("the mirrored session log = %q", data)
	}
	// The worktree report: the run's worktree on its builder, at the head that came back, clean.
	data, err := os.ReadFile(filepath.Join(folder, builderproto.WorktreeFileName))
	var report builderproto.WorktreeFileV1
	if err != nil || json.Unmarshal(data, &report) != nil || report.Worktree.State != builderproto.WorktreePresent ||
		report.Worktree.Path != filepath.Join(folder, "repo", ".ralphex", "worktrees", "abcp", "run-fixture") || report.Worktree.Head != head || !report.Worktree.Clean {
		t.Fatalf("the worktree report = %s %v", data, err)
	}
	// The process metadata names the builder and what came back.
	metadata, _ := os.ReadFile(result.RalphexMetadataRef.URI)
	var process struct {
		Builder struct {
			Kind        string                     `json:"kind"`
			InstanceID  string                     `json:"instance_id"`
			Epoch       uint64                     `json:"epoch"`
			Stdout      builderproto.StreamSummary `json:"stdout"`
			Head        string                     `json:"head"`
			BroughtBack string                     `json:"brought_back"`
			Fetches     int                        `json:"fetches"`
		} `json:"builder"`
	}
	if err := json.Unmarshal(metadata, &process); err != nil {
		t.Fatal(err)
	}
	stdout, _ := os.ReadFile(result.Ralphex.StdoutRef.URI)
	sum := sha256.Sum256(stdout)
	if process.Builder.Kind != "builder" || process.Builder.InstanceID != "i-0123456789abcdef0" || process.Builder.Epoch>>32 != p.server.Generation() ||
		process.Builder.Stdout.SHA256 != hex.EncodeToString(sum[:]) || process.Builder.Head != head || process.Builder.BroughtBack != head || process.Builder.Fetches < 2 {
		t.Fatalf("metadata builder = %+v\n%s", process.Builder, metadata)
	}
	events := f.Events(t)
	var isolation map[string]any
	accepted := false
	for _, event := range events {
		if event.StateTo == domain.StateExecutionStarting {
			isolation, _ = event.Payload["isolation"].(map[string]any)
		}
		accepted = accepted || event.StateTo == domain.StateBranchAccepted
	}
	runsOn, _ := isolation["runs_on"].(map[string]any)
	if !accepted || isolation["wall"] != "a test double" || isolation["repository"] != "own clone of a bundle (git clone --no-local)" || runsOn["kind"] != "builder" {
		t.Fatalf("start isolation = %v, accepted %t", isolation, accepted)
	}
	if sessions, _ := isolation["sessions"].(string); sessions != filepath.Join(f.LaneHome, "sessions", "runs", f.RunID()) {
		t.Fatalf("sessions = %v", isolation["sessions"])
	}
	// The builder gave the slot back and removed the run's folder; the lane's key was recorded nowhere.
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
	if entries, _ := os.ReadDir(p.builds); len(entries) != 0 {
		t.Fatalf("the builder's folder was left: %v", entries)
	}
	for _, root := range []string{f.Evidence(), filepath.Dir(f.Evidence()), folder} {
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				if data, _ := os.ReadFile(path); bytes.Contains(data, []byte(runctl.LaneKeyForTests)) {
					t.Errorf("%s records the lane's key", path)
				}
			}
			return nil
		})
	}
	if strings.Contains(p.serveLog.String(), runctl.LaneKeyForTests) {
		t.Fatal("serve's log holds the lane's key")
	}
}

func runGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A run on a builder cancelled through the API ends CANCELLED; so does one sent SIGTERM whose profile allows no fresh
// attempt (PR 4 stops one that does at RECOVERY_REQUIRED for its resume: TestASigtermedRunOnABuilderStopsAt...).
func TestACancelledOrInterruptedRunOnABuilderEndsCancelled(t *testing.T) {
	for _, name := range []string{"api", "sigterm"} {
		t.Run(name, func(t *testing.T) {
			f := runctl.NewDispatchFixture(t, "", engineScript("echo ready; exec sleep 60"), nil)
			p := startPool(t, f)
			release := runctl.HoldRunSlots(t, f.Repository())
			defer release()
			runner := f.Runner(t)
			if err := runner.SetBuilderDispatch(p.reserves); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			done := make(chan runctl.Result, 1)
			go func() {
				result, _ := runner.Run(ctx)
				done <- result
			}()
			waitFor(t, func() bool {
				for _, event := range f.Events(t) {
					if event.StateTo == domain.StateImplementing {
						return true
					}
				}
				return false
			}, p.serveLog.String)
			if name == "api" {
				cancel(f.RecordAPICancel(t, runner))
			} else {
				cancel(runctl.NewSignalCause(syscall.SIGTERM))
			}
			var result runctl.Result
			select {
			case result = <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the run did not stop")
			}
			stop := lastTransition(t, f.Events(t))
			if result.State != domain.StateCancelled || stop.StateTo != domain.StateCancelled || result.Ralphex.Outcome != supervisor.OutcomeCanceled {
				t.Fatalf("result %s, outcome %s, stop %s %v", result.State, result.Ralphex.Outcome, stop.StateTo, stop.Payload)
			}
			if name == "api" && stop.Payload["operation_id"] != "op-stop" {
				t.Fatalf("the API cancellation is not recorded: %v", stop.Payload)
			}
			waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
		})
	}
}

func TestATimeoutAndTheOutputLimitAreTheBuildersOutcomes(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("exec sleep 30"), func(m *authority.Manifest) { m.Ralphex.Timeout = "1s" })
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	result, err := run(t, f, p, context.Background())
	release()
	if err != nil || result.Ralphex.Outcome != supervisor.OutcomeTimedOut || result.State != domain.StateFailed {
		t.Fatalf("timeout: %s %s %v", result.State, result.Ralphex.Outcome, err)
	}
	if stop := lastTransition(t, f.Events(t)); stop.Payload["outcome"] != "timed_out" || stop.StateFrom != domain.StateImplementing {
		t.Fatalf("stop = %v", stop.Payload)
	}

	f = runctl.NewDispatchFixture(t, "", engineScript(fmt.Sprintf("head -c %d /dev/zero; sleep 5", supervisor.DefaultOutputLimitBytes+4096)), nil)
	p = startPool(t, f)
	release = runctl.HoldRunSlots(t, f.Repository())
	defer release()
	result, err = run(t, f, p, context.Background())
	if err != nil || result.Ralphex.Outcome != supervisor.OutcomeOutputLimit || !result.Ralphex.StdoutTruncated {
		t.Fatalf("output limit: %s truncated %t %v", result.Ralphex.Outcome, result.Ralphex.StdoutTruncated, err)
	}
	if info, _ := os.Stat(result.Ralphex.StdoutRef.URI); info.Size() != supervisor.DefaultOutputLimitBytes {
		t.Fatalf("kept %d bytes of stdout", info.Size())
	}
}

// A run whose profile allows no fresh attempt (so it cannot start again) fails as builder_lost at its first loss, as
// before PR 4.
func TestABuilderLostMidCommandFailsTheRunAsBuilderLost(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("echo ready; exec sleep 60"), nil)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	done := make(chan error, 1)
	var result runctl.Result
	go func() {
		var err error
		result, err = run(t, f, p, context.Background())
		done <- err
	}()
	waitFor(t, func() bool {
		for _, event := range f.Events(t) {
			if event.StateTo == domain.StateImplementing {
				return true
			}
		}
		return false
	}, p.serveLog.String)
	// The builder goes: its connection is cut.
	p.builder()
	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the run did not end")
	}
	if !errors.Is(err, builderproto.ErrBuilderLost) || result.State != domain.StateFailed {
		t.Fatalf("result %s, %v", result.State, err)
	}
	if stop := lastTransition(t, f.Events(t)); stop.Payload["reason"] != runctl.ReasonBuilderLost {
		t.Fatalf("stop = %v", stop.Payload)
	}
}

func TestWithAFreeLocalSlotTheRunStaysLocalAndNeverReserves(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), nil)
	p := startPool(t, f)
	result, _ := run(t, f, p, context.Background())
	if p.reserves.count() != 0 {
		t.Fatalf("a run with a free local slot reserved %d builder slots", p.reserves.count())
	}
	// The fake bubblewrap refuses every local wall: the run took the local path.
	if result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != "BUILD_WALL_FAILED" {
		t.Fatalf("result %s %v", result.State, lastTransition(t, f.Events(t)).Payload)
	}
}

// Stream B's review, finding 2: a dispatch the builder refuses kept its slot on serve for good.
func TestADispatchTheBuilderRefusesGivesItsSlotBack(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), nil)
	p := startPool(t, f)
	// The builder refuses the dispatch: the run's folder is there already where it would make it.
	if err := os.MkdirAll(filepath.Join(p.builds, f.RunID()), 0o700); err != nil {
		t.Fatal(err)
	}
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	result, _ := run(t, f, p, context.Background())
	if result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != runctl.ReasonBuilderPrepareFailed {
		t.Fatalf("result %s %v", result.State, lastTransition(t, f.Events(t)).Payload)
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
}

// A dispatchable run the pool file's dispatch_tasks does not name stays local: it asks once, is told task (which holds
// for its whole life), and waits for a local slot only.
func TestADispatchableRunOutsideTheListedTasksStaysLocal(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), nil)
	p := startPoolWith(t, f, func(c *builderpool.Config) {
		c.Pool.File.DispatchTasks = []string{"0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b"}
	})
	release := runctl.HoldRunSlots(t, f.Repository())
	done := make(chan runctl.Result, 1)
	go func() {
		result, _ := run(t, f, p, context.Background())
		done <- result
	}()
	waitFor(t, func() bool { return strings.Contains(p.serveLog.String(), "reason=task") }, p.serveLog.String)
	time.Sleep(600 * time.Millisecond)
	if p.reserves.count() != 1 {
		t.Fatalf("a run outside the listed tasks asked %d times", p.reserves.count())
	}
	release()
	result := <-done
	// The fake bubblewrap refuses every local wall: the run took the local path.
	if result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != "BUILD_WALL_FAILED" || p.server.Builders()[0].Used != 0 {
		t.Fatalf("result %s %v", result.State, lastTransition(t, f.Events(t)).Payload)
	}
}

// freshEngine keeps the pinned Ralphex's rules: it refuses to start while the branch's worktree is there, adds it from
// the branch when the branch exists, copies the plan into it and commits it, and keeps the worktree. Its first start
// fails as a validation that never passed does; its second commits a candidate.
const freshEngine = `
branch=
plan=
while [ "$#" -gt 0 ]; do
	case "$1" in
		--branch) branch=$2; shift 2 ;;
		--*) shift ;;
		*) plan=$1; shift ;;
	esac
done
[ -n "$branch" ] || exit 20
[ -r "$plan" ] || exit 21
root=$(git rev-parse --show-toplevel) || exit 24
rel=${plan#"$root"/}
worktree="$root/.ralphex/worktrees/$branch"
if [ -e "$worktree" ]; then
	echo "error: create worktree: worktree already exists at $worktree" >&2
	exit 1
fi
mkdir -p "$root/.ralphex/worktrees"
if git rev-parse --verify -q "refs/heads/$branch" > /dev/null; then
	git worktree add -q "$worktree" "$branch" || exit 26
else
	git worktree add -q -b "$branch" "$worktree" HEAD || exit 26
fi
mkdir -p "$worktree/$(dirname "$rel")" || exit 27
cp "$plan" "$worktree/$rel" || exit 28
cd "$worktree" || exit 29
commit() { git -c user.name=E -c user.email=e@example.test commit -qm "$1"; }
git add "$rel" && commit 'add execution plan' || exit 32
n=$(cat "$root/.ralphex/starts" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$root/.ralphex/starts"
if [ "$n" = 1 ]; then
	printf 'first\n' > attempt-1.txt
	git add attempt-1.txt && commit 'attempt 1: work in progress' || exit 33
	printf '[26-11-07 10:00:00] validation started: unit\n'
	printf '[26-11-07 10:00:05] deterministic validation failed; returning evidence to model for one repair turn: validation unit exit 1: not ok 2 - totals\n'
	printf '[26-11-07 10:01:00] task failed, retrying...\n'
	echo 'error: runner: task phase: task execution failed after retry (FAILED signal received)' >&2
	exit 1
fi
printf 'candidate\n' > candidate.txt
git add candidate.txt && commit 'attempt 2: candidate' || exit 34
`

// R3 on a builder (PR 3): the first attempt's worktree is removed through the same dispatch, inside the builder's
// wall, the attempt's own plan copy and Ralphex settings go there, and a second start makes the candidate; the
// branch comes back with both attempts' commits and is accepted here. The run keeps its one builder slot throughout.
func TestAFreshAttemptOnABuilderGoesThroughTheSameDispatch(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(freshEngine), func(m *authority.Manifest) {
		m.Ralphex.SourceSHA, m.Ralphex.FreshAttempts = ralphex.TaskPromptSourceSHA, 1
	})
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	result, err := run(t, f, p, context.Background())
	if err != nil || !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("a fresh attempt on a builder = %s %q %v\nstderr:\n%s\nserve:\n%s", result.State, result.FailureReason, err, stderr, p.serveLog)
	}
	if p.reserves.count() != 1 || strings.Count(p.serveLog.String(), "abcp builder pool reserved") != 1 {
		t.Fatalf("the fresh attempt took another slot: %d reservations\n%s", p.reserves.count(), p.serveLog)
	}
	log := runGitOut(t, f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture")
	if !strings.Contains(log, "attempt 1: work in progress") || !strings.Contains(log, "attempt 2: candidate") {
		t.Fatalf("the product repository's branch:\n%s", log)
	}
	retrying, starts := 0, 0
	for _, event := range f.Events(t) {
		if event.StateTo == domain.StateRetrying {
			retrying++
		}
		if event.StateTo == domain.StateExecutionStarting {
			starts++
			if isolation, _ := event.Payload["isolation"].(map[string]any); isolation["runs_on"] == nil {
				t.Fatalf("an attempt's start names no builder: %v", event.Payload)
			}
			if starts == 2 && event.Payload["retained_worktree_removed"] != true {
				t.Fatalf("the second start = %v", event.Payload)
			}
		}
	}
	if retrying != 1 || starts != 2 {
		t.Fatalf("RETRYING %d times, %d starts", retrying, starts)
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
}

// prefer_builder (for the go-live: df-live-1's local slots are mostly free, so a listed proof build never reached a
// builder): a run launched preferring a builder asks for one before a local slot, and takes the builder even with a
// local slot free.
func TestARunPreferringABuilderTakesOneWhileALocalSlotIsFree(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript(committingEngine), nil)
	p := startPoolWith(t, f, func(c *builderpool.Config) { c.Pool.File.PreferBuilder = true })
	runner := f.Runner(t)
	if err := runner.SetBuilderDispatch(p.reserves); err != nil {
		t.Fatal(err)
	}
	if err := runner.SetBuilderPreferred(); err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background())
	if err != nil || !result.Accepted() || p.reserves.count() != 1 {
		t.Fatalf("a run preferring a builder = %s %q %v, %d reservations", result.State, result.FailureReason, err, p.reserves.count())
	}
	for _, event := range f.Events(t) {
		if event.StateTo == domain.StateExecutionStarting {
			if isolation, _ := event.Payload["isolation"].(map[string]any); isolation["runs_on"] == nil {
				t.Fatalf("the run did not run on the builder: %v", event.Payload)
			}
		}
	}
	waitFor(t, func() bool {
		return strings.Contains(p.serveLog.String(), "builder preferred: reserved run="+f.RunID())
	}, p.serveLog.String)
	if !strings.Contains(p.serveLog.String(), "prefer_builder=true") {
		t.Fatalf("serve's ready line:\n%s", p.serveLog)
	}
}

// With no builder slot free, a run preferring a builder takes a free local slot in the same pass, never waiting.
func TestARunPreferringABuilderWithNoneFreeTakesTheLocalSlotAtOnce(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), nil)
	p := startPoolWith(t, f, func(c *builderpool.Config) { c.Pool.File.PreferBuilder = true })
	// Both of the builder's slots are taken.
	client, _ := builderpool.NewClient(p.socket, strings.Repeat("1", 64))
	for _, runID := range []string{"run-busy-1", "run-busy-2"} {
		if _, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)}); err != nil {
			t.Fatal(err)
		}
	}
	runner := f.Runner(t)
	runner.SetBuilderDispatch(p.reserves)
	runner.SetBuilderPreferred()
	result, _ := runner.Run(context.Background())
	// The fake bubblewrap refuses every local wall: the run took the local slot after one ask.
	if p.reserves.count() != 1 || result.State != domain.StateFailed || lastTransition(t, f.Events(t)).Payload["reason"] != "BUILD_WALL_FAILED" {
		t.Fatalf("%d reservations, result %s %v", p.reserves.count(), result.State, lastTransition(t, f.Events(t)).Payload)
	}
	if strings.Count(p.serveLog.String(), "builder preferred: none free, local run="+f.RunID()+" reason=all_busy") != 1 {
		t.Fatalf("serve's log:\n%s", p.serveLog)
	}
}

// beforePrepare runs before its lease's first Prepare: what happens between a reservation and its dispatch.
type beforePrepare struct {
	inner  builderproto.Dispatcher
	before func()
}

func (b *beforePrepare) NoteRecovery(ctx context.Context, recovery builderproto.Recovery) {
	if noter, ok := b.inner.(builderproto.RecoveryNoter); ok {
		noter.NoteRecovery(ctx, recovery)
	}
}

func (b *beforePrepare) Reserve(ctx context.Context, reserve builderproto.Reserve) (builderproto.Lease, error) {
	lease, err := b.inner.Reserve(ctx, reserve)
	if err != nil {
		return nil, err
	}
	return &preparingLease{Lease: lease, before: b.before}, nil
}

type preparingLease struct {
	builderproto.Lease
	before func()
	once   sync.Once
}

func (l *preparingLease) Prepare(ctx context.Context, dispatch builderproto.Dispatch, streams []builderproto.StreamSource) (builderproto.Prepared, error) {
	l.once.Do(l.before)
	return l.Lease.Prepare(ctx, dispatch, streams)
}

// Stream B's review of PR 3: a builder that refuses the dispatch as draining (its notice came between the reservation
// and the dispatch) failed the run BUILDER_PREPARE_FAILED. The run gives the slot back and waits for another: here the
// local slot that has come free.
func TestARunWhoseBuilderStartsDrainingWaitsForAnotherSlot(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("exit 0"), nil)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	runner := f.Runner(t)
	runner.SetBuilderDispatch(&beforePrepare{inner: p.reserves, before: func() {
		writePrivate(t, filepath.Join(p.runtime, "notice.json"), `{"kind":"terminating","action_at":"2026-11-29T20:00:00Z"}`, 0o600)
		waitFor(t, func() bool {
			return strings.Contains(p.builderLog.String(), "abcp builder draining reason=terminating")
		}, p.builderLog.String)
		release()
	}})
	result, _ := runner.Run(context.Background())
	stop := lastTransition(t, f.Events(t))
	// The fake bubblewrap refuses every local wall: the run took the local slot.
	if result.State != domain.StateFailed || stop.Payload["reason"] != "BUILD_WALL_FAILED" {
		t.Fatalf("result %s %v\nserve:\n%s", result.State, stop.Payload, p.serveLog)
	}
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
	// serve took the notice at once: the builder is draining, and leased nothing more.
	if numbers := p.server.Capacity(); numbers.Draining != 1 {
		t.Fatalf("capacity = %+v", numbers)
	}
}

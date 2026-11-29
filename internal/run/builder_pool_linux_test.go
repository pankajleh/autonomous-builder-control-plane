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
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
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
	if err := builder.MakeFolder(ctx, d.Folder(staged.Spec), staged); err != nil {
		return nil, nil, err
	}
	if _, err := builder.StageMounts(staged); err != nil {
		return nil, nil, err
	}
	return []string{}, map[string]any{"kind": runctl.BuildIsolationKindV1, "wall": "a test double", "binds": float64(0)}, nil
}

func (d doubleWorkspace) Command(spec builderproto.Dispatch, argv []string, cwd string) ([]string, string) {
	mapped := make([]string, len(argv))
	for index, arg := range argv {
		mapped[index] = strings.Replace(arg, spec.RunFolder, d.Folder(spec), 1)
	}
	return mapped, strings.Replace(cwd, spec.RunFolder, d.Folder(spec), 1)
}

func (d doubleWorkspace) Remove(spec builderproto.Dispatch) error {
	return os.RemoveAll(d.Folder(spec))
}

type pool struct {
	server   *builderpool.Server
	serveLog *syncBuffer
	builder  context.CancelFunc
	exited   chan int
	builds   string
	reserves *counting
	socket   string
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

// startPool starts serve's pool (dispatch on, as PR 3's will be) and one abcp builder registered with it.
func startPool(t *testing.T, f *runctl.DispatchFixture) *pool {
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
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peers, _ := builderproto.AllowedPeers([]string{"127.0.0.0/8"})
	log := &syncBuffer{}
	server, err := builderpool.Start(context.Background(), builderpool.Config{
		Pool: builderpool.Pool{File: builderpool.PoolFileV1{SchemaVersion: 1, Listen: "127.0.0.1:1", AllowedPeers: []string{"127.0.0.0/8"}, MaxBuilders: 2, SlotsPerBuilder: 2,
			Lanes: []string{"codex-api"}, SyncManifestFile: manifest}, Credentials: [][]byte{[]byte(poolCredential)}, KeySHA256: strings.Repeat("f", 64), Peers: peers},
		Listener: listener, Root: filepath.Join(root, builderpool.FolderName), Dispatch: true, Log: log,
		Facts:      func(context.Context) (builderproto.Facts, error) { return facts, nil },
		OwnerCheck: func(string, string, int) error { return nil },
		Timing:     builderpool.Timing{Hello: 5 * time.Second, Heartbeat: time.Second, LostAfter: 3 * time.Second, FactsEvery: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	// The builder: its own runtime and state folders, root's files, the same wall file as the run's.
	b := filepath.Join(root, "b")
	runtimeDir := filepath.Join(shmDir(t), "run")
	for _, dir := range []string{b, runtimeDir, filepath.Join(b, "state"), filepath.Join(b, "builds")} {
		os.MkdirAll(dir, 0o700)
	}
	writePrivate(t, filepath.Join(b, "instance.json"), `{"schema_version":1,"instance_id":"i-0123456789abcdef0","private_ip":"127.0.0.1","market":"spot"}`, 0o644)
	writePrivate(t, filepath.Join(b, "pool.credential"), poolCredential+"\n", 0o400)
	writePrivate(t, filepath.Join(b, "sync.json"), sync, 0o644)
	uid := os.Getuid()
	if uid == 0 {
		uid = 1000
		os.Chown(f.Home, uid, uid)
	}
	builderLog := &syncBuffer{}
	started, err := builder.Start(context.Background(), builder.Config{
		CredentialFile: filepath.Join(b, "pool.credential"), InstanceFile: filepath.Join(b, "instance.json"), WallFile: f.WallFile,
		SyncManifestFile: filepath.Join(b, "sync.json"), Slots: 2, Ralphex: []string{f.Ralphex}, RuntimeDir: runtimeDir, StateDir: filepath.Join(b, "state"),
		Log: builderLog, Workspace: doubleWorkspace{root: filepath.Join(b, "builds")}, Getuid: func() int { return uid },
		Probe: func(context.Context, *runctl.Wall, []string) error { return nil },
		Dialer: builderproto.DialerFunc(func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Addr().String())
		}),
		Timing: builder.Timing{ControllerGone: time.Minute, BackoffMin: 50 * time.Millisecond, BackoffMax: 100 * time.Millisecond, NoticeEvery: time.Second, Heartbeat: 200 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &pool{server: server, serveLog: log, builder: cancel, exited: make(chan int, 1), builds: filepath.Join(b, "builds"), socket: builderpool.SocketPath(root)}
	go func() { p.exited <- started.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-p.exited:
		case <-time.After(10 * time.Second):
		}
	})
	waitFor(t, func() bool { return len(server.Builders()) == 1 }, func() string { return log.String() + builderLog.String() })
	client, err := builderpool.NewClient(p.socket, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	client.ExitGrace, client.CancelGrace = 5*time.Second, 2*time.Second
	p.reserves = &counting{inner: client}
	return p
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

func TestARunOnABuilderGoesThroughTheProtocolAndStopsWithNothingBroughtBack(t *testing.T) {
	f := runctl.NewDispatchFixture(t, "", engineScript("head -c 300000 /dev/zero | tr '\\0' 'x'; printf '\\nengine done\\n'"), nil)
	p := startPool(t, f)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	result, err := run(t, f, p, context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if p.reserves.count() != 1 {
		t.Fatalf("%d reservations", p.reserves.count())
	}
	if result.State != domain.StateFailed || !strings.Contains(result.FailureReason, "builder_bring_back_unavailable") {
		t.Fatalf("result = %s %q", result.State, result.FailureReason)
	}
	// The output is in the sinks byte for byte.
	stdout, _ := os.ReadFile(result.Ralphex.StdoutRef.URI)
	want := "engine stdout line 1\n" + strings.Repeat("x", 300000) + "\nengine done\n"
	if string(stdout) != want {
		t.Fatalf("stdout evidence: %d bytes, want %d", len(stdout), len(want))
	}
	if stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI); string(stderr) != "engine stderr line 1\n" {
		t.Fatalf("stderr evidence = %q", stderr)
	}
	if result.Ralphex.Outcome != supervisor.OutcomeSucceeded || result.Ralphex.PID <= 0 || result.Ralphex.Argv[0] != f.Ralphex ||
		result.Ralphex.Cwd != filepath.Join(f.Wall.RunFolder(f.RunID()), "repo") {
		t.Fatalf("process = %+v", result.Ralphex)
	}
	// The process metadata names the builder; a local run's has no builder field.
	metadata, _ := os.ReadFile(result.RalphexMetadataRef.URI)
	var process struct {
		Builder struct {
			Kind       string                     `json:"kind"`
			InstanceID string                     `json:"instance_id"`
			Epoch      uint64                     `json:"epoch"`
			Stdout     builderproto.StreamSummary `json:"stdout"`
		} `json:"builder"`
	}
	if err := json.Unmarshal(metadata, &process); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(stdout)
	if process.Builder.Kind != "builder" || process.Builder.InstanceID != "i-0123456789abcdef0" || process.Builder.Epoch>>32 != p.server.Generation() ||
		process.Builder.Stdout.Bytes != int64(len(stdout)) || process.Builder.Stdout.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("metadata builder = %+v\n%s", process.Builder, metadata)
	}
	events := f.Events(t)
	var isolation map[string]any
	var states []domain.State
	for _, event := range events {
		states = append(states, event.StateTo)
		if event.StateTo == domain.StateExecutionStarting {
			isolation, _ = event.Payload["isolation"].(map[string]any)
		}
	}
	runsOn, _ := isolation["runs_on"].(map[string]any)
	if isolation["wall"] != "a test double" || isolation["repository"] != "own clone of a bundle (git clone --no-local)" ||
		isolation["run_folder"] != f.Wall.RunFolder(f.RunID()) || runsOn["kind"] != "builder" || runsOn["instance_id"] != "i-0123456789abcdef0" {
		t.Fatalf("start isolation = %v", isolation)
	}
	// The session folder is the one on df-live-1, which forget reads and PR 3 mirrors.
	if sessions, _ := isolation["sessions"].(string); !strings.HasPrefix(sessions, filepath.Join(f.LaneHome, "sessions", "runs")) {
		t.Fatalf("sessions = %v", isolation["sessions"])
	}
	stop := lastTransition(t, events)
	if stop.StateFrom != domain.StateImplementing || stop.StateTo != domain.StateFailed || stop.Payload["reason"] != runctl.ReasonBuilderBringBackUnavailable || stop.Payload["outcome"] != "succeeded" {
		t.Fatalf("stop = %s -> %s %v", stop.StateFrom, stop.StateTo, stop.Payload)
	}
	for _, state := range states {
		if state == domain.StateBranchAcceptancePending || state == domain.StateImplementationCompleted {
			t.Fatalf("acceptance started on a run brought nothing back: %v", states)
		}
	}
	// The builder gave the slot back and removed the run's folder; the lane's key was recorded nowhere.
	waitFor(t, func() bool { return p.server.Builders()[0].Used == 0 }, p.serveLog.String)
	if entries, _ := os.ReadDir(p.builds); len(entries) != 0 {
		t.Fatalf("the builder's folder was left: %v", entries)
	}
	for _, root := range []string{f.Evidence(), filepath.Dir(f.Evidence())} {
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
	if stop := lastTransition(t, f.Events(t)); stop.Payload["outcome"] != "timed_out" || stop.Payload["reason"] != runctl.ReasonBuilderBringBackUnavailable {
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

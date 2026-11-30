//go:build linux

package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

const (
	testApp        = "3f2a1b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b"
	testCredential = "pool-credential-0123456789-abcdefghijklmnop"
	laneKey        = "sk-lane-key-never-written-on-a-builder-9QZ"
)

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

// bwrapHere answers a bubblewrap that starts a wall here, or "" (the folder tests then use a fake one).
func bwrapHere(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("bwrap")
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if exec.Command(path, "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--proc", "/proc", "--dev", "/dev", "--", "/usr/bin/true").Run() != nil {
		return ""
	}
	return path
}

func requireBwrap(t *testing.T) string {
	t.Helper()
	path := bwrapHere(t)
	if path == "" {
		t.Skip("bubblewrap cannot start a wall here")
	}
	return path
}

const fakeBwrap = "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'bubblewrap 0.9.0'; exit 0; fi\necho 'bwrap: setting up uid map: Permission denied' >&2\nexit 1\n"

type world struct {
	root, builds, home, tools, reads, runtime, state, wallFile, ralphex, readPath string
	uid                                                                           int
	wall                                                                          *runctl.Wall
}

// newWorld writes a builder's wall file of real folders, its runtime and state folders, its instance, credential and
// sync manifest files, and a fake Ralphex.
func newWorld(t *testing.T, bwrap string, script string) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{root: root, builds: filepath.Join(root, "builds"), home: filepath.Join(root, "home"), tools: filepath.Join(root, "home", ".nvm"),
		reads: filepath.Join(root, "vendor", "versions"), runtime: filepath.Join(shmDir(t), "run"), state: filepath.Join(root, "state"), wallFile: filepath.Join(root, "build-wall.json")}
	for _, dir := range []string{w.home, w.tools, w.reads, filepath.Join(root, "vendor", "node"), filepath.Join(root, "bin")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if bwrap == "" {
		bwrap = filepath.Join(root, "bin", "bwrap")
		os.WriteFile(bwrap, []byte(fakeBwrap), 0o700)
	}
	file := runctl.BuildWallFileV1{SchemaVersion: 1, Bwrap: bwrap, BuildsRoot: w.builds, Home: w.home, System: []string{"/usr", "/etc"},
		Tools: []string{w.tools}, Libraries: []string{filepath.Join(root, "vendor", "node")}, ReadRoots: []runctl.ReadRootV1{{Path: w.reads}},
		Canaries: []string{filepath.Join(root, "abcp-config")}}
	data, _ := json.Marshal(file)
	os.WriteFile(w.wallFile, data, 0o600)
	wall, err := runctl.LoadBuildWall(w.wallFile)
	if err != nil {
		t.Fatal(err)
	}
	w.wall = wall
	w.uid = os.Getuid()
	if w.uid == 0 {
		// abcp builder refuses root and runs as its home's owner: the test's builder is user 1000.
		w.uid = 1000
		os.Chown(w.home, w.uid, w.uid)
	}
	// Stream B's boot sync writes the instance file without a schema version.
	writeSmall(t, filepath.Join(root, "instance.json"), `{"instance_id":"i-0123456789abcdef0","private_ip":"127.0.0.1","market":"spot"}`, 0o644)
	writeSmall(t, filepath.Join(root, "pool.credential"), testCredential+"\n", 0o400)
	writeSmall(t, filepath.Join(root, "sync-manifest.json"), `{"schema_version":1,"packed_at":"2026-11-29T10:00:00Z","wall_file_sha256":"`+strings.Repeat("e", 64)+
		`","folders":[{"path":"/x","role":"library","fingerprint":"fp-x","entries":1,"size":2,"object":"o","bytes":3,"sha256":"`+strings.Repeat("e", 64)+`"}],"files":[]}`, 0o644)
	w.ralphex = filepath.Join(root, "bin", "ralphex")
	os.WriteFile(w.ralphex, []byte(script), 0o700)
	w.readPath = filepath.Join(w.reads, testApp, "v1", "files")
	os.MkdirAll(w.readPath, 0o700)
	os.WriteFile(filepath.Join(w.readPath, "index.html"), []byte("<p>the app's earlier version</p>\n"), 0o600)
	os.Symlink("index.html", filepath.Join(w.readPath, "home.html"))
	return w
}

// shmDir answers a new folder on tmpfs (/dev/shm), as a builder's runtime folder must be, or skips.
func shmDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "abcp-builder-test-")
	if err != nil || !isTmpfs(t, dir) {
		t.Skip("no tmpfs at /dev/shm for the builder's runtime folder")
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// isTmpfs reports whether path is on tmpfs.
func isTmpfs(t *testing.T, path string) bool {
	t.Helper()
	var stat syscall.Statfs_t
	return syscall.Statfs(path, &stat) == nil && stat.Type == 0x01021994
}

func writeSmall(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, mode)
}

func (w *world) config(log *syncBuffer) Config {
	return Config{Controller: "127.0.0.1:1", Pins: []string{strings.Repeat("a", 64)}, CredentialFile: filepath.Join(w.root, "pool.credential"),
		InstanceFile: filepath.Join(w.root, "instance.json"), WallFile: w.wallFile, SyncManifestFile: filepath.Join(w.root, "sync-manifest.json"),
		Slots: 2, Ralphex: []string{w.ralphex}, RuntimeDir: w.runtime, StateDir: w.state, Log: log,
		Getuid: func() int { return w.uid }, Probe: func(context.Context, *runctl.Wall, []string) error { return nil },
		Timing: Timing{ControllerGone: time.Minute, BackoffMin: 10 * time.Millisecond, BackoffMax: 20 * time.Millisecond, NoticeEvery: 20 * time.Millisecond}}
}

// fakeServe is serve's side of one builder connection, on a pipe.
type fakeServe struct {
	t      *testing.T
	conn   *builderproto.Conn
	hello  *builderproto.Hello
	window *builderproto.Window
	frames chan builderproto.Frame
	silent atomic.Bool
	// draining is the last heartbeat's. holdAfterBundle stops answering fetches once a bundle's fetch was answered;
	// answerDelay (nanoseconds) answers each fetch that much later.
	draining        atomic.Bool
	holdAfterBundle atomic.Bool
	holding         atomic.Bool
	answerDelay     atomic.Int64

	mu      sync.Mutex
	brought []builderproto.Frame
}

// broughtBack answers the frames of what the builder brought back so far.
func (f *fakeServe) broughtBack() []builderproto.Frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]builderproto.Frame(nil), f.brought...)
}

type served struct {
	accepted chan *fakeServe
	exit     chan int
	cancel   context.CancelFunc
	log      *syncBuffer
}

// serveBuilder runs abcp builder against fake serves; answer decides each connection's first answer (nil welcomes).
func serveBuilder(t *testing.T, config Config, answer func(*builderproto.Hello) builderproto.Message) *served {
	t.Helper()
	s := &served{accepted: make(chan *fakeServe, 8), exit: make(chan int, 1), log: config.Log.(*syncBuffer)}
	config.Dialer = builderproto.DialerFunc(func(ctx context.Context) (net.Conn, error) {
		builderSide, serveSide := net.Pipe()
		go func() {
			frame, err := builderproto.ReadFrame(serveSide)
			if err != nil {
				serveSide.Close()
				return
			}
			hello := frame.Message.(*builderproto.Hello)
			var reply builderproto.Message = &builderproto.Welcome{SessionID: strings.Repeat("5", 32), Generation: 7, HeartbeatSeconds: 10, LostAfterSeconds: 30,
				MaxHeaderBytes: builderproto.MaxHeaderBytes, MaxBodyBytes: builderproto.MaxBodyBytes, WindowBytes: builderproto.WindowBytes}
			if answer != nil {
				if refused := answer(hello); refused != nil {
					reply = refused
				}
			}
			header, _ := builderproto.Encode(reply)
			builderproto.WriteFrame(serveSide, header, nil)
			if _, ok := reply.(*builderproto.Refused); ok {
				serveSide.Close()
				return
			}
			f := &fakeServe{t: t, conn: builderproto.NewConn(serveSide), hello: hello, window: builderproto.NewWindow(builderproto.WindowBytes), frames: make(chan builderproto.Frame, 256)}
			go f.read()
			s.accepted <- f
		}()
		return builderSide, nil
	})
	b, err := Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.exit <- b.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})
	return s
}

func (s *served) next(t *testing.T) *fakeServe {
	t.Helper()
	select {
	case f := <-s.accepted:
		return f
	case <-time.After(10 * time.Second):
		t.Fatalf("the builder did not connect:\n%s", s.log)
	}
	return nil
}

func (f *fakeServe) read() {
	defer close(f.frames)
	for {
		frame, err := f.conn.Receive()
		if err != nil {
			f.window.Close()
			return
		}
		switch message := frame.Message.(type) {
		case *builderproto.Credit:
			f.window.Credit(message.Stream, message.Bytes)
		case *builderproto.Heartbeat:
			f.draining.Store(message.Draining)
			if !f.silent.Load() {
				_ = f.conn.Send(&builderproto.HeartbeatAck{Seq: message.Seq}, nil)
			}
		case *builderproto.Output:
			// serve's run gives the credit back as it keeps the output.
			_ = f.conn.Send(&builderproto.Credit{Ref: message.Ref, Stream: message.Stream, Bytes: int64(len(frame.Body))}, nil)
			f.frames <- frame
		case *builderproto.Fetch, *builderproto.Data, *builderproto.End, *builderproto.Append:
			// What the builder brings back: kept, each chunk credited, each fetch answered applied.
			f.mu.Lock()
			f.brought = append(f.brought, frame)
			f.mu.Unlock()
			switch message := message.(type) {
			case *builderproto.Fetch:
				if delay := time.Duration(f.answerDelay.Load()); delay > 0 {
					go func(message *builderproto.Fetch) {
						time.Sleep(delay)
						_ = f.conn.Send(&builderproto.Fetched{Ref: message.Ref, Seq: message.Seq, Head: message.Head}, nil)
					}(message)
				} else if !f.holding.Load() {
					_ = f.conn.Send(&builderproto.Fetched{Ref: message.Ref, Seq: message.Seq, Head: message.Head}, nil)
					if message.Bundle && f.holdAfterBundle.Load() {
						f.holding.Store(true)
					}
				}
			case *builderproto.Data:
				_ = f.conn.Send(&builderproto.Credit{Ref: message.Ref, Stream: message.Stream, Bytes: int64(len(frame.Body))}, nil)
			case *builderproto.Append:
				if len(frame.Body) > 0 {
					_ = f.conn.Send(&builderproto.Credit{Ref: message.Ref, Stream: builderproto.AppendStream(message.Kind, message.Name), Bytes: int64(len(frame.Body))}, nil)
				}
			}
		default:
			f.frames <- frame
		}
	}
}

// expect answers the next frame of the type of want, failing on another first.
func expect[T builderproto.Message](f *fakeServe) T {
	f.t.Helper()
	for {
		select {
		case frame, ok := <-f.frames:
			if !ok {
				f.t.Fatal("the builder's connection closed")
			}
			if message, ok := frame.Message.(T); ok {
				return message
			}
			if _, notice := frame.Message.(*builderproto.Notice); notice {
				continue
			}
			// A command's output streams as it comes, and may come before its started frame.
			if _, output := frame.Message.(*builderproto.Output); output {
				continue
			}
			var zero T
			f.t.Fatalf("a %s frame came, not %T: %#v", builderproto.TypeOf(frame.Message), zero, frame.Message)
		case <-time.After(15 * time.Second):
			var zero T
			f.t.Fatalf("no %T came", zero)
		}
	}
}

// job is a dispatch and the bytes of its streams.
type job struct {
	spec    builderproto.Dispatch
	streams map[string][]byte
	start   string
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// newJob makes the run's own repository as df-live-1 would, bundles it, and describes the run's folder.
func newJob(t *testing.T, w *world, runID string) job {
	t.Helper()
	source := filepath.Join(t.TempDir(), "repo")
	git(t, "", "init", "-q", "-b", "main", source)
	git(t, source, "config", "user.email", "builder@example.test")
	git(t, source, "config", "user.name", "Builder Test")
	os.WriteFile(filepath.Join(source, "README.md"), []byte("app\n"), 0o600)
	git(t, source, "add", "README.md")
	git(t, source, "commit", "-qm", "start")
	start := git(t, source, "rev-parse", "HEAD")
	bundle := filepath.Join(t.TempDir(), "base.bundle")
	git(t, source, "bundle", "create", "-q", bundle, "refs/heads/main")
	bundleData, _ := os.ReadFile(bundle)
	folder := w.wall.RunFolder(runID)
	config := "/tmp/abcp-ralphex-config-" + runID
	files := map[string][]byte{
		"f0": []byte("### Task 1: build it\n"),
		"f1": []byte("# governed plan\n"),
		"f2": []byte("model = \"test\"\n"),
		"f3": []byte("task_retry_count = 1\n"),
	}
	product := filepath.Join(w.root, "product", ".abcp-input", runID)
	spec := builderproto.Dispatch{Ref: builderproto.Ref{DispatchID: strings.Repeat("d", 32), Epoch: 7<<32 | 1}, RunID: runID, Slot: 0, RunFolder: folder,
		Repository: builderproto.RepositorySpec{Branch: "main", RunBranch: "abcp/" + runID, StartSHA: start,
			HistorySHA256: runctl.HistorySHA256(git(t, source, "rev-list", start)), UserName: "Builder Test", UserEmail: "builder@example.test"},
		ReviewBase: &builderproto.ReviewBaseSpec{Branch: "abcp-review-base", At: start},
		Files: []builderproto.FileSpec{
			{ID: "f0", Role: builderproto.RolePlanCopy, Target: filepath.Join(folder, "repo", "abcp-ralphex-plan-x", "plan.md")},
			{ID: "f1", Role: builderproto.RolePlan, Target: filepath.Join(product, "plan.md")},
			{ID: "f2", Role: builderproto.RoleEngineSettings, Target: filepath.Join(folder, "engine-home", "config.toml")},
			{ID: "f3", Role: builderproto.RoleRalphexConfig, Target: filepath.Join(config, "config")},
		},
		Folders:   []builderproto.FolderSpec{{Role: builderproto.RoleSessions, Target: filepath.Join(folder, "engine-home", "sessions")}, {Role: builderproto.RoleRalphexConfig, Target: config}},
		ReadPaths: []builderproto.ReadPathSpec{{ID: "r0", Target: w.readPath, App: testApp}},
		SignIn:    &builderproto.SignInSpec{Kind: builderproto.SignInKindCodexAPIKey, Target: filepath.Join(folder, "engine-home", "auth.json"), AuthMode: "apikey"},
		Ralphex:   builderproto.Binary{Path: w.ralphex, SHA256: fileDigest(t, w.ralphex)}, WallFileSHA256: w.wall.SHA256()}
	streams := map[string][]byte{builderproto.StreamBundle: bundleData}
	for index := range spec.Files {
		file := &spec.Files[index]
		file.Size, file.SHA256 = int64(len(files[file.ID])), digest(files[file.ID])
		streams[builderproto.FileStream(file.ID)] = files[file.ID]
	}
	var tree bytes.Buffer
	if _, err := builderproto.WriteTree(&tree, w.readPath); err != nil {
		t.Fatal(err)
	}
	streams[builderproto.ReadStream("r0")] = tree.Bytes()
	return job{spec: spec, streams: streams, start: start}
}

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest(data)
}

// send sends the dispatch and its streams, in the order abcp run sends them.
func (f *fakeServe) send(j job) {
	f.t.Helper()
	spec := j.spec
	if err := f.conn.Send(&spec, nil); err != nil {
		f.t.Fatal(err)
	}
	names := []string{builderproto.StreamBundle}
	for _, file := range spec.Files {
		names = append(names, builderproto.FileStream(file.ID))
	}
	for _, read := range spec.ReadPaths {
		names = append(names, builderproto.ReadStream(read.ID))
	}
	for _, name := range names {
		if _, _, err := builderproto.SendStream(context.Background(), f.conn, f.window, spec.Ref, name, bytes.NewReader(j.streams[name]), 1<<30); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (w *world) start(spec builderproto.Dispatch, argv ...string) *builderproto.Start {
	return &builderproto.Start{Ref: spec.Ref, CommandID: "c1", Argv: append([]string{w.ralphex}, argv...), Cwd: filepath.Join(spec.RunFolder, "repo"),
		Env:       []string{"PATH=/usr/bin:/bin:" + w.tools, "HOME=" + w.home, "OPENAI_API_KEY=" + laneKey, "CODEX_HOME=" + filepath.Join(spec.RunFolder, "engine-home")},
		TimeoutMS: 20_000, WaitDelayMS: 2000, OutputLimitBytes: 1 << 20}
}

// output collects a command's output until its exit, checking offsets.
func (f *fakeServe) output() (map[string]*bytes.Buffer, *builderproto.Exit) {
	f.t.Helper()
	got := map[string]*bytes.Buffer{"stdout": {}, "stderr": {}}
	for {
		select {
		case frame, ok := <-f.frames:
			if !ok {
				f.t.Fatal("the builder's connection closed")
			}
			switch message := frame.Message.(type) {
			case *builderproto.Output:
				if message.Offset != int64(got[message.Stream].Len()) {
					f.t.Fatalf("%s output at %d after %d bytes", message.Stream, message.Offset, got[message.Stream].Len())
				}
				got[message.Stream].Write(frame.Body)
			case *builderproto.Started:
				if message.PID <= 0 || message.PGID != message.PID {
					f.t.Fatalf("started = %#v", message)
				}
			case *builderproto.Exit:
				return got, message
			case *builderproto.Failed:
				f.t.Fatalf("failed: %#v", message)
			}
		case <-time.After(30 * time.Second):
			f.t.Fatal("no exit came")
		}
	}
}

const engineScript = `#!/bin/sh
printf 'engine stdout: %%s\n' "$*"
printf 'engine stderr\n' >&2
cat abcp-ralphex-plan-x/plan.md
grep -q 'earlier version' %s/home.html && echo 'OWN read-path link'
grep -q '"OPENAI_API_KEY"' "$CODEX_HOME/auth.json" && echo 'OWN sign-in'
mkdir -p "$CODEX_HOME/sessions/2026/11/29" && echo '{}' > "$CODEX_HOME/sessions/2026/11/29/rollout.jsonl" && echo 'OWN sessions'
cat /tmp/abcp-ralphex-config-run-1/config
touch /tmp/abcp-ralphex-config-run-1/defaults && echo 'OWN settings-folder'
if touch /tmp/abcp-ralphex-config-run-1/config 2>/dev/null; then echo 'OPEN settings-file-write'; fi
`

func searchFor(t *testing.T, root string, secret []byte) []string {
	t.Helper()
	var found []string
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if data, _ := os.ReadFile(path); bytes.Contains(data, secret) {
				found = append(found, path)
			}
		}
		return nil
	})
	return found
}

func TestADispatchMakesTheRunsFolderWallsTheEngineAndReleasesIt(t *testing.T) {
	bwrap := requireBwrap(t)
	w := newWorld(t, bwrap, "")
	os.WriteFile(w.ralphex, []byte(fmt.Sprintf(engineScript, w.readPath)), 0o700)
	log := &syncBuffer{}
	s := serveBuilder(t, w.config(log), nil)
	f := s.next(t)
	if f.hello.Credential != testCredential || f.hello.InstanceID != "i-0123456789abcdef0" || f.hello.Slots != 2 || f.hello.Wall.FileSHA256 != w.wall.SHA256() ||
		f.hello.Wall.Probe != "passed" || len(f.hello.Sync.Folders) != 1 || f.hello.Sync.Folders[0].Fingerprint != "fp-x" || f.hello.Ralphex[0].SHA256 != fileDigest(t, w.ralphex) {
		t.Fatalf("hello = %+v", f.hello.Wall)
	}
	j := newJob(t, w, "run-1")
	f.send(j)
	prepared := expect[*builderproto.Prepared](f)
	if len(prepared.ArgvPrefix) == 0 || prepared.ArgvPrefix[0] != bwrap || prepared.ArgvPrefix[len(prepared.ArgvPrefix)-1] != "--" ||
		prepared.Isolation["kind"] != runctl.BuildIsolationKindV1 || prepared.Isolation["wall_file_sha256"] != w.wall.SHA256() {
		t.Fatalf("prepared = %#v", prepared)
	}
	// The folder is the run's, made from the bundle as cloneRepository makes it on df-live-1.
	repo := filepath.Join(j.spec.RunFolder, "repo")
	if head := git(t, repo, "rev-parse", "HEAD"); head != j.start {
		t.Fatalf("HEAD %s, not the start commit", head)
	}
	if remotes := git(t, repo, "remote"); remotes != "" {
		t.Fatalf("remotes: %q", remotes)
	}
	if name := git(t, repo, "config", "user.name"); name != "Builder Test" {
		t.Fatalf("user.name = %q", name)
	}
	if hook, err := os.ReadFile(filepath.Join(repo, ".git", "hooks", "reference-transaction")); err != nil || !strings.Contains(string(hook), "'refs/heads/abcp/run-1'") {
		t.Fatalf("rewrite guard: %v", err)
	}
	if mark, _ := os.ReadFile(filepath.Join(repo, ".git", "abcp-brought-back")); strings.TrimSpace(string(mark)) != j.start {
		t.Fatalf("mark = %q", mark)
	}
	if base, _ := os.ReadFile(filepath.Join(repo, ".git", "refs", "heads", "abcp-review-base")); strings.TrimSpace(string(base)) != j.start {
		t.Fatalf("review base = %q", base)
	}
	if copy, _ := os.ReadFile(filepath.Join(repo, "abcp-ralphex-plan-x", "plan.md")); string(copy) != "### Task 1: build it\n" {
		t.Fatalf("plan copy = %q", copy)
	}
	for _, dir := range []string{"home", "tmp", "engine-home"} {
		if info, err := os.Stat(filepath.Join(j.spec.RunFolder, dir)); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v", dir, err)
		}
	}
	if state := readState(t, w); !state.Registered || state.Dispatches != 1 || state.SessionID != strings.Repeat("5", 32) {
		t.Fatalf("state = %+v", state)
	}
	if err := f.conn.Send(w.start(j.spec, "--plan", "abcp-ralphex-plan-x/plan.md"), nil); err != nil {
		t.Fatal(err)
	}
	got, exit := f.output()
	if exit.Outcome != "succeeded" || exit.ExitCode != 0 {
		t.Fatalf("exit = %#v\nstdout:\n%s\nstderr:\n%s", exit, got["stdout"], got["stderr"])
	}
	stdout := got["stdout"].String()
	for _, want := range []string{"engine stdout: --plan abcp-ralphex-plan-x/plan.md", "### Task 1: build it", "OWN read-path link", "OWN sign-in", "OWN sessions", "task_retry_count = 1", "OWN settings-folder"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("the engine did not see %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "OPEN") {
		t.Errorf("the engine wrote what it must not:\n%s", stdout)
	}
	if exit.Stdout.Bytes != int64(got["stdout"].Len()) || exit.Stdout.SHA256 != digest(got["stdout"].Bytes()) || got["stderr"].String() != "engine stderr\n" {
		t.Fatalf("the exit's counts are not the output: %#v", exit)
	}
	// The lane's key is only in the runtime folder (tmpfs): never in the builds root or the staging.
	for _, root := range []string{w.builds, w.state} {
		if found := searchFor(t, root, []byte(laneKey)); len(found) != 0 {
			t.Fatalf("the lane's key is written in %v", found)
		}
	}
	if found := searchFor(t, w.runtime, []byte(laneKey)); len(found) != 1 {
		t.Fatalf("the sign-in made from the key: %v", found)
	}
	if strings.Contains(log.String(), laneKey) {
		t.Fatal("the log holds the lane's key")
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	if released := expect[*builderproto.Released](f); !released.Removed {
		t.Fatal("not removed")
	}
	for _, gone := range []string{j.spec.RunFolder, filepath.Join(w.state, "runs", runKey("run-1")), filepath.Join(w.runtime, "runs", runKey("run-1"))} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there", gone)
		}
	}
	if state := readState(t, w); state.Dispatches != 0 {
		t.Fatalf("state = %+v", state)
	}
}

func readState(t *testing.T, w *world) StateV1 {
	t.Helper()
	var state StateV1
	data, err := os.ReadFile(filepath.Join(w.runtime, "state.json"))
	if err != nil || json.Unmarshal(data, &state) != nil {
		t.Fatalf("state file: %v %s", err, data)
	}
	return state
}

func TestTheFolderIsMadeFromTheBundleWithoutAWall(t *testing.T) {
	w := newWorld(t, "", "")
	j := newJob(t, w, "run-1")
	bundle := filepath.Join(t.TempDir(), "bundle")
	os.WriteFile(bundle, j.streams[builderproto.StreamBundle], 0o600)
	folder := filepath.Join(t.TempDir(), "run-1")
	staged := Staged{Spec: j.spec, Bundle: bundle, Files: map[string]string{}}
	for _, file := range j.spec.Files {
		path := filepath.Join(t.TempDir(), file.ID)
		os.WriteFile(path, j.streams[builderproto.FileStream(file.ID)], 0o600)
		staged.Files[file.ID] = path
	}
	staged.Spec.RunFolder = folder
	for index := range staged.Spec.Files {
		staged.Spec.Files[index].Target = strings.Replace(staged.Spec.Files[index].Target, j.spec.RunFolder, folder, 1)
	}
	if err := MakeFolder(context.Background(), folder, staged); err != nil {
		t.Fatal(err)
	}
	if head := git(t, filepath.Join(folder, "repo"), "rev-parse", "HEAD"); head != j.start {
		t.Fatalf("HEAD %s", head)
	}
	if data, _ := os.ReadFile(filepath.Join(folder, "engine-home", "config.toml")); string(data) != "model = \"test\"\n" {
		t.Fatalf("engine settings = %q", data)
	}
	// Another history than the dispatch names is refused, and a folder already there.
	other := j.spec
	other.Repository.HistorySHA256 = strings.Repeat("0", 64)
	staged.Spec = other
	staged.Spec.RunFolder = filepath.Join(t.TempDir(), "run-1")
	if err := MakeFolder(context.Background(), staged.Spec.RunFolder, staged); err == nil || !strings.Contains(err.Error(), "another history") {
		t.Fatalf("another history: %v", err)
	}
	if err := MakeFolder(context.Background(), folder, staged); err == nil {
		t.Fatal("a folder already there was made again")
	}
}

func TestADispatchTheBuilderMustNotTakeIsRefused(t *testing.T) {
	w := newWorld(t, "", "")
	log := &syncBuffer{}
	s := serveBuilder(t, w.config(log), nil)
	f := s.next(t)
	cases := map[string]func(*builderproto.Dispatch){
		"a folder not the run's":      func(d *builderproto.Dispatch) { d.RunFolder = filepath.Join(w.builds, "other") },
		"another wall file":           func(d *builderproto.Dispatch) { d.WallFileSHA256 = strings.Repeat("0", 64) },
		"a Ralphex it lacks":          func(d *builderproto.Dispatch) { d.Ralphex.Path = "/opt/other-ralphex" },
		"a Ralphex of another digest": func(d *builderproto.Dispatch) { d.Ralphex.SHA256 = strings.Repeat("0", 64) },
		"a plan in the builds root":   func(d *builderproto.Dispatch) { d.Files[1].Target = filepath.Join(w.builds, "x", "plan.md") },
		"a plan over a tool":          func(d *builderproto.Dispatch) { d.Files[1].Target = filepath.Join(w.tools, "bin", "node") },
		"a plan copy outside":         func(d *builderproto.Dispatch) { d.Files[0].Target = filepath.Join(w.root, "elsewhere", "plan.md") },
		"settings outside":            func(d *builderproto.Dispatch) { d.Files[2].Target = filepath.Join(d.RunFolder, "home", "config.toml") },
		"a settings folder off /tmp":  func(d *builderproto.Dispatch) { d.Folders[1].Target = filepath.Join(w.root, "abcp-ralphex-config-x") },
		"a read path of another app": func(d *builderproto.Dispatch) {
			d.ReadPaths[0].Target = filepath.Join(w.reads, "4f2a1b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b", "v1")
		},
		"a read path under no root": func(d *builderproto.Dispatch) { d.ReadPaths[0].Target = filepath.Join(w.root, testApp) },
		"a sign-in elsewhere":       func(d *builderproto.Dispatch) { d.SignIn.Target = filepath.Join(d.RunFolder, "home", "auth.json") },
		"a sign-in with tokens":     func(d *builderproto.Dispatch) { d.SignIn.Kind = "codex_tokens" },
		"a slot it does not have":   func(d *builderproto.Dispatch) { d.Slot = 2 },
		"a file of another role":    func(d *builderproto.Dispatch) { d.Files[3].Role = "secret" },
	}
	for name, edit := range cases {
		j := newJob(t, w, "run-1")
		edit(&j.spec)
		_ = f.conn.Send(&j.spec, nil)
		if failed := expect[*builderproto.Failed](f); failed.Stage != "prepare" || failed.Code != "spec" {
			t.Errorf("%s: %#v", name, failed)
		}
	}
	// A run folder already there (another run's leftover) is refused.
	j := newJob(t, w, "run-1")
	os.MkdirAll(j.spec.RunFolder, 0o700)
	_ = f.conn.Send(&j.spec, nil)
	if failed := expect[*builderproto.Failed](f); failed.Code != "spec" {
		t.Errorf("an existing run folder: %#v", failed)
	}
	os.RemoveAll(j.spec.RunFolder)
	// A file whose bytes are not what the dispatch names is refused when it ends.
	j = newJob(t, w, "run-2")
	j.streams[builderproto.FileStream("f1")] = []byte("# another plan\n")
	f.send(j)
	if failed := expect[*builderproto.Failed](f); failed.Code != "protocol" || !strings.Contains(failed.Words, "file:f1") {
		t.Errorf("a file of other bytes: %#v", failed)
	}
	waitFor(t, func() bool {
		_, err := os.Lstat(filepath.Join(w.state, "runs", runKey("run-2")))
		return os.IsNotExist(err)
	})
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stubWorkspace makes the run's folder from the bundle where the dispatch says, without a wall.
type stubWorkspace struct{}

func (stubWorkspace) Folder(spec builderproto.Dispatch) string { return spec.RunFolder }

func (stubWorkspace) Prepare(ctx context.Context, staged Staged) ([]string, map[string]any, error) {
	if err := PrepareFolder(ctx, staged.Spec.RunFolder, staged); err != nil {
		return nil, nil, err
	}
	if _, err := StageMounts(staged); err != nil {
		return nil, nil, err
	}
	return []string{}, map[string]any{"kind": "test"}, nil
}

func (stubWorkspace) Command(_ builderproto.Dispatch, argv []string, cwd string, env []string) ([]string, string, []string) {
	return argv, cwd, env
}

func (stubWorkspace) Observer() activity.ObserverWall { return unwalled{} }

// unwalled is an observer wall of no wall: the test's reads of the run's folder run as they are.
type unwalled struct{}

func (unwalled) ObserverArgs([]string, []string, bool) ([]string, error) { return []string{}, nil }

func (stubWorkspace) Remove(spec builderproto.Dispatch) error { return removeTree(spec.RunFolder) }

func (stubWorkspace) AcceptFolder(spec builderproto.Dispatch, phase string) string {
	return filepath.Join(filepath.Dir(spec.RunFolder), AcceptFolderName(spec.RunID, phase))
}

// AcceptWall walls nothing: the acceptance's commands run as they are, in the phase's folder.
func (stubWorkspace) AcceptWall(context.Context, string) ([]string, map[string]any, error) {
	return []string{}, map[string]any{"kind": "test"}, nil
}

func TestAStartThatIsNotTheEnginesCommandIsRefused(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\necho engine\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	cases := map[string]func(*builderproto.Start){
		"argv[0] not Ralphex": func(s *builderproto.Start) { s.Argv[0] = "/bin/sh" },
		"another folder":      func(s *builderproto.Start) { s.Cwd = w.root },
		"a PATH folder it lacks": func(s *builderproto.Start) {
			s.Env[0] = "PATH=/usr/bin:" + filepath.Join(w.tools, "versions", "node", "v99.0.0", "bin")
		},
		"no lane key for a sign-in":  func(s *builderproto.Start) { s.Env[2] = "OTHER=x" },
		"an output limit past 64 MB": func(s *builderproto.Start) { s.OutputLimitBytes = 1 << 30 },
	}
	index := 0
	for name, edit := range cases {
		index++
		j := newJob(t, w, fmt.Sprintf("run-%d", index))
		j.spec.DispatchID = strings.Repeat(fmt.Sprint(index), 32)
		f.send(j)
		expect[*builderproto.Prepared](f)
		start := w.start(j.spec)
		edit(start)
		_ = f.conn.Send(start, nil)
		if failed := expect[*builderproto.Failed](f); failed.Stage != "start" {
			t.Errorf("%s: %#v", name, failed)
		}
		_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
		expect[*builderproto.Released](f)
	}
}

func TestAWallThatDoesNotStartAnswersFailedAtPrepare(t *testing.T) {
	w := newWorld(t, "", "")
	s := serveBuilder(t, w.config(&syncBuffer{}), nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	failed := expect[*builderproto.Failed](f)
	if failed.Stage != "prepare" || failed.Code != "prepare" || !strings.Contains(failed.Words, "the build's wall does not start") {
		t.Fatalf("failed = %#v", failed)
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)
	if _, err := os.Lstat(j.spec.RunFolder); !os.IsNotExist(err) {
		t.Fatal("the run's folder was left")
	}
}

func TestACancelEndsTheCommandAndAStaleDispatchIsRemoved(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\necho started\nexec sleep 60\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(w.start(j.spec), nil)
	expect[*builderproto.Started](f)
	_ = f.conn.Send(&builderproto.Cancel{Ref: j.spec.Ref, CommandID: "c1", Reason: "cancelled"}, nil)
	_, exit := f.output()
	if exit.Outcome != "canceled" {
		t.Fatalf("exit = %#v", exit)
	}
	// serve says the dispatch is stale: the builder removes it without an answer, its folder first, then its staging
	// (the shadow repository with it), then its place in the builder's table.
	_ = f.conn.Send(&builderproto.Stale{Ref: j.spec.Ref}, nil)
	waitFor(t, func() bool {
		_, err := os.Lstat(j.spec.RunFolder)
		return os.IsNotExist(err) && readState(t, w).Dispatches == 0
	})
	// A frame for a dispatch it no longer has is answered stale.
	_ = f.conn.Send(&builderproto.Cancel{Ref: j.spec.Ref, CommandID: "c1", Reason: "cancelled"}, nil)
	if stale := expect[*builderproto.Stale](f); stale.Ref != j.spec.Ref {
		t.Fatalf("stale = %#v", stale)
	}
	// A cancel right behind its start, before the command is under way, still ends it cancelled.
	for i := 0; i < 5; i++ {
		next := newJob(t, w, fmt.Sprintf("run-early-%d", i))
		next.spec.DispatchID = strings.Repeat(fmt.Sprint(i), 32)
		f.send(next)
		expect[*builderproto.Prepared](f)
		_ = f.conn.Send(w.start(next.spec), nil)
		_ = f.conn.Send(&builderproto.Cancel{Ref: next.spec.Ref, CommandID: "c1", Reason: "cancelled"}, nil)
		if _, exit := f.output(); exit.Outcome != "canceled" {
			t.Fatalf("an early cancel: %#v", exit)
		}
		_ = f.conn.Send(&builderproto.Release{Ref: next.spec.Ref}, nil)
		expect[*builderproto.Released](f)
	}
}

func TestWithoutAcksTheBuilderRemovesEverythingAndReconnects(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\nexec sleep 60\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	config.Timing.ControllerGone, config.Timing.Heartbeat = 300*time.Millisecond, 50*time.Millisecond
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(w.start(j.spec), nil)
	expect[*builderproto.Started](f)
	// From here no ack comes: the controller is gone, the command stops, the folder goes, and the builder connects again.
	// The acks stop only once the command runs: silenced from the start, a prepare slower than ControllerGone on a loaded
	// machine closed the connection before prepared came (14 of 30 runs failed under load on main).
	f.silent.Store(true)
	again := s.next(t)
	again.conn.Close()
	for _, gone := range []string{j.spec.RunFolder, filepath.Join(w.state, "runs", runKey("run-1"))} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there", gone)
		}
	}
	if !strings.Contains(s.log.String(), "controller gone after") {
		t.Fatalf("log:\n%s", s.log)
	}
}

func TestARestartRemovesWhatItMadeAndRefusesWhatItDidNot(t *testing.T) {
	w := newWorld(t, "", "")
	log := &syncBuffer{}
	os.MkdirAll(filepath.Join(w.builds, ".wall-probe-0011"), 0o700)
	os.MkdirAll(filepath.Join(w.builds, "run-1", "repo"), 0o700)
	os.MkdirAll(filepath.Join(w.state, "runs", runKey("run-1")), 0o700)
	os.WriteFile(filepath.Join(w.state, "runs", runKey("run-1"), "run"), []byte("run-1\n"), 0o600)
	os.Chmod(w.state, 0o700)
	os.MkdirAll(filepath.Join(w.runtime, "runs", runKey("run-1")), 0o700)
	os.Chmod(w.runtime, 0o700)
	// A canary that exists is reported, so serve refuses it.
	os.MkdirAll(filepath.Join(w.root, "abcp-config"), 0o700)
	b, err := Start(context.Background(), w.config(log))
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{filepath.Join(w.builds, ".wall-probe-0011"), filepath.Join(w.builds, "run-1"), filepath.Join(w.state, "runs", runKey("run-1")), filepath.Join(w.runtime, "runs", runKey("run-1"))} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there", gone)
		}
	}
	if b.hello.Wall.CanariesPresent != 1 {
		t.Fatalf("canaries present = %d", b.hello.Wall.CanariesPresent)
	}
	os.MkdirAll(filepath.Join(w.builds, "admission-someone-elses"), 0o700)
	if _, err := Start(context.Background(), w.config(log)); err == nil || !strings.Contains(err.Error(), "not a builder") {
		t.Fatalf("an unmarked entry: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(w.builds, "admission-someone-elses")); err != nil {
		t.Fatal("abcp builder removed what it did not make")
	}
}

func TestAStartRefusesRootAndAHomeOfAnotherUser(t *testing.T) {
	w := newWorld(t, "", "")
	config := w.config(&syncBuffer{})
	config.Getuid = func() int { return 0 }
	if _, err := Start(context.Background(), config); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("root: %v", err)
	}
	config.Getuid = func() int { return w.uid + 1 }
	if _, err := Start(context.Background(), config); err == nil || !strings.Contains(err.Error(), "home owner") {
		t.Fatalf("another user's home: %v", err)
	}
	config = w.config(&syncBuffer{})
	os.Chmod(config.CredentialFile, 0o644)
	if _, err := Start(context.Background(), config); err == nil || strings.Contains(err.Error(), testCredential) {
		t.Fatalf("a credential others read: %v", err)
	}
}

func TestRefusalsExitWithTheCodeOfWhatFixesThem(t *testing.T) {
	for code, exit := range map[string]int{builderproto.CodeAbcpMismatch: ExitResync, builderproto.CodeSyncMismatch: ExitResync, builderproto.CodeWallMismatch: ExitResync,
		builderproto.CodeIdentityMissing: ExitResync, builderproto.CodeIdentity: ExitResync, builderproto.CodeProtocol: ExitResync, builderproto.CodeVersion: ExitResync,
		builderproto.CodeBwrapMismatch: ExitImage, builderproto.CodeCanaries: ExitImage} {
		w := newWorld(t, "", "")
		s := serveBuilder(t, w.config(&syncBuffer{}), func(*builderproto.Hello) builderproto.Message { return &builderproto.Refused{Code: code} })
		select {
		case got := <-s.exit:
			if got != exit {
				t.Errorf("%s: exit %d, want %d", code, got, exit)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: no exit", code)
		}
	}
	// Any other refusal is retried with backoff until stopped.
	w := newWorld(t, "", "")
	tries := make(chan struct{}, 16)
	s := serveBuilder(t, w.config(&syncBuffer{}), func(*builderproto.Hello) builderproto.Message {
		tries <- struct{}{}
		return &builderproto.Refused{Code: builderproto.CodeDuplicate}
	})
	for i := 0; i < 3; i++ {
		select {
		case <-tries:
		case <-time.After(10 * time.Second):
			t.Fatal("the builder did not try again")
		}
	}
	s.cancel()
	if got := <-s.exit; got != ExitStopped {
		t.Fatalf("stopped: %d", got)
	}
}

// --identity-file (§14): the document goes in hello as PEM; without the flag hello names none; a file that does not
// read stops the builder at start with the exit of a refusal a re-sync fixes (3), since the sync fetches it again.
func TestTheIdentityFileGoesInHelloAndOneThatDoesNotReadExitsForAResync(t *testing.T) {
	der := bytes.Repeat([]byte("signed identity document "), 40)
	want := string(pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: der}))
	// As root writes it at boot: IMDS's base64 lines (76 characters) between the PEM lines.
	encoded := base64.StdEncoding.EncodeToString(der)
	var lines []string
	for len(encoded) > 76 {
		lines, encoded = append(lines, encoded[:76]), encoded[76:]
	}
	file := "-----BEGIN PKCS7-----\n" + strings.Join(append(lines, encoded), "\n") + "\n-----END PKCS7-----\n"
	for name, flag := range map[string]bool{"with the flag": true, "without it": false} {
		w := newWorld(t, "", "")
		config := w.config(&syncBuffer{})
		if flag {
			config.IdentityFile = filepath.Join(w.root, "identity.p7")
			writeSmall(t, config.IdentityFile, file, 0o644)
		}
		hellos := make(chan *builderproto.Hello, 1)
		serveBuilder(t, config, func(hello *builderproto.Hello) builderproto.Message {
			hellos <- hello
			return nil
		})
		select {
		case hello := <-hellos:
			if flag && hello.IdentityDocument != want || !flag && hello.IdentityDocument != "" {
				t.Fatalf("%s: hello's document %q", name, hello.IdentityDocument)
			}
			if header, _ := builderproto.Encode(hello); !flag && strings.Contains(string(header), "identity_document") {
				t.Fatalf("%s: hello names a document: %s", name, header)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no hello", name)
		}
	}
	tooLarge := string(pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: bytes.Repeat([]byte{1}, builderproto.MaxIdentityDocumentBytes)}))
	bad := map[string]struct {
		content string
		mode    os.FileMode
	}{
		"empty":                {"", 0o644},
		"only space":           {"\n \n", 0o644},
		"too large":            {tooLarge, 0o644},
		"a certificate":        {strings.ReplaceAll(want, "PKCS7", "CERTIFICATE"), 0o644},
		"not PEM":              {base64.StdEncoding.EncodeToString(der), 0o644},
		"words before the PEM": {"note\n" + want, 0o644},
		"two blocks":           {want + want, 0o644},
		"an empty block":       {"-----BEGIN PKCS7-----\n-----END PKCS7-----\n", 0o644},
		"others may write it":  {want, 0o666},
		"missing":              {"", 0},
	}
	for name, c := range bad {
		w := newWorld(t, "", "")
		log := &syncBuffer{}
		config := w.config(log)
		config.IdentityFile = filepath.Join(w.root, "identity.p7")
		if c.mode != 0 {
			writeSmall(t, config.IdentityFile, c.content, c.mode)
		}
		if _, err := Start(context.Background(), config); !errors.Is(err, errIdentityFile) {
			t.Errorf("%s: start: %v", name, err)
			continue
		}
		if code := Run(context.Background(), config); code != ExitResync || !strings.Contains(log.String(), "abcp builder refused at start: identity file: ") ||
			!strings.Contains(log.String(), "abcp builder exit code=3 ") {
			t.Errorf("%s: exit %d:\n%s", name, code, log)
		}
	}
	// Any other start refusal still exits 1.
	w := newWorld(t, "", "")
	config := w.config(&syncBuffer{})
	config.Slots = 0
	if code := Run(context.Background(), config); code != ExitRefusedAtStart {
		t.Fatalf("slots 0: exit %d", code)
	}
}

func TestANoticeFileBecomesANoticeFrame(t *testing.T) {
	w := newWorld(t, "", "")
	s := serveBuilder(t, w.config(&syncBuffer{}), nil)
	f := s.next(t)
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"terminating","action_at":"2026-11-29T10:02:00Z"}`, 0o644)
	select {
	case frame := <-f.frames:
		notice, ok := frame.Message.(*builderproto.Notice)
		if !ok || notice.Kind != "terminating" || notice.ActionAt != "2026-11-29T10:02:00Z" {
			t.Fatalf("frame = %#v", frame.Message)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no notice came")
	}
}

// slowWorkspace makes the folder as the wall's workspace does, after a pause: a release can come while it prepares.
type slowWorkspace struct{ stubWorkspace }

func (slowWorkspace) Prepare(ctx context.Context, staged Staged) ([]string, map[string]any, error) {
	time.Sleep(300 * time.Millisecond)
	return stubWorkspace{}.Prepare(ctx, staged)
}

// Stream B's review, finding 3: a release during prepare left a run folder without its marker, and the builder then
// would not start.
func TestAReleaseDuringPrepareLeavesNothingAndTheBuilderStartsAgain(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\nexit 0\n")
	config := w.config(&syncBuffer{})
	config.Workspace = slowWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	for {
		frame := <-f.frames
		if released, ok := frame.Message.(*builderproto.Released); ok {
			if !released.Removed {
				t.Fatal("not removed")
			}
			break
		}
	}
	time.Sleep(500 * time.Millisecond)
	if entries, _ := os.ReadDir(w.builds); len(entries) != 0 {
		t.Fatalf("the builds root holds %v after a release during prepare", entries)
	}
	s.cancel()
	<-time.After(100 * time.Millisecond)
	if _, err := Start(context.Background(), w.config(&syncBuffer{})); err != nil {
		t.Fatalf("the builder does not start again: %v", err)
	}
}

// Stream B's review, finding 5: the runtime folder, where the lane's sign-in is made, was not checked to be tmpfs.
func TestTheRuntimeFolderMustBeTmpfs(t *testing.T) {
	w := newWorld(t, "", "")
	config := w.config(&syncBuffer{})
	onDisk := filepath.Join(t.TempDir(), "run")
	if isTmpfs(t, filepath.Dir(onDisk)) {
		t.Skip("the test's temporary folder is tmpfs here")
	}
	config.RuntimeDir, config.StateFile, config.NoticeFile = onDisk, "", ""
	if _, err := Start(context.Background(), config); err == nil || !strings.Contains(err.Error(), "tmpfs") {
		t.Fatalf("a runtime folder on disk: %v", err)
	}
}

// stuckWorkspace cannot remove a run's folder (a build left something it may not remove).
type stuckWorkspace struct{ stubWorkspace }

func (stuckWorkspace) Remove(builderproto.Dispatch) error {
	return errors.New("the folder cannot be removed")
}

// Stream B's re-check, item 2: a release of a dispatch the builder dropped answered removed=true even when the run's
// marked folder was kept.
func TestAReleaseOfADroppedDispatchSaysWhetherItsFolderIsGone(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\nexit 0\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stuckWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	expect[*builderproto.Prepared](f)
	// A bad frame: data after its stream ended. The builder drops the dispatch, and cannot remove its folder.
	_ = f.conn.Send(&builderproto.Data{Ref: j.spec.Ref, Stream: builderproto.StreamBundle, Offset: 0}, []byte("x"))
	expect[*builderproto.Failed](f)
	time.Sleep(200 * time.Millisecond)
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	if released := expect[*builderproto.Released](f); released.Removed {
		t.Fatal("a release said removed while the run's folder is still there")
	}
	// A release of a dispatch the builder never held has nothing left: removed.
	_ = f.conn.Send(&builderproto.Release{Ref: builderproto.Ref{DispatchID: strings.Repeat("9", 32), Epoch: 1}}, nil)
	if released := expect[*builderproto.Released](f); !released.Removed {
		t.Fatal("a release of a dispatch never held said not removed")
	}
}

// committingRalphex works in the run's repository as Ralphex does: a worktree on the run's branch, two commits, its
// progress file appended to as it goes, and a session log in the staged session folder ($SESSIONS: the test's stand-in
// for the wall's bind).
const committingRalphex = `#!/bin/sh
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
root=$(git rev-parse --show-toplevel) || exit 24
mkdir -p "$root/.ralphex/progress"
progress="$root/.ralphex/progress/progress-plan.txt"
printf '# progress\nstarted\n' >> "$progress"
git worktree add -q -b "$branch" "$root/.ralphex/worktrees/$branch" HEAD || exit 26
cd "$root/.ralphex/worktrees/$branch" || exit 27
echo one > one.txt && git add one.txt && git -c user.name=E -c user.email=e@example.test commit -qm one || exit 28
printf 'one done\n' >> "$progress"
sleep 1
echo two > two.txt && git add two.txt && git -c user.name=E -c user.email=e@example.test commit -qm two || exit 29
printf 'two done\n' >> "$progress"
mkdir -p "$SESSIONS/2026/11/29" && printf '{"turn":1}\n' > "$SESSIONS/2026/11/29/rollout.jsonl"
`

// PR 3: while the engine's command runs, and once more before exit, the builder fetches the run's branch into a
// shadow repository outside the run folder and sends what is new as a bundle on the last applied commit, reports the
// worktree, and sends the progress file and the session log as appends; an applied fetch leaves its brought-back mark,
// and move_ref moves the review base.
func TestABuildersWorkComesBackAsBundlesAndAppends(t *testing.T) {
	w := newWorld(t, "", committingRalphex)
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	config.Timing.FetchEvery, config.Timing.ReportEvery, config.Timing.FinalWait = 100*time.Millisecond, 100*time.Millisecond, 5*time.Second
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-commits")
	f.send(j)
	expect[*builderproto.Prepared](f)
	start := w.start(j.spec, "--branch", j.spec.Repository.RunBranch)
	staging := filepath.Join(w.state, "runs", runKey(j.spec.RunID))
	start.Env = append(start.Env, "SESSIONS="+filepath.Join(staging, "folders", builderproto.RoleSessions))
	_ = f.conn.Send(start, nil)
	_, exit := f.output()
	if exit.Outcome != "succeeded" {
		t.Fatalf("exit = %#v\n%s", exit, s.log)
	}
	repository := filepath.Join(j.spec.RunFolder, "repo")
	head := git(t, repository, "rev-parse", "refs/heads/"+j.spec.Repository.RunBranch)
	if exit.Head != head {
		t.Fatalf("exit's head = %q, want %s", exit.Head, head)
	}
	// The bundles, each on the last applied commit, end at the branch's head; the shadow is outside the run folder.
	var fetches []*builderproto.Fetch
	bundles := map[string]*bytes.Buffer{}
	appends := map[string]*bytes.Buffer{}
	for _, frame := range f.broughtBack() {
		switch message := frame.Message.(type) {
		case *builderproto.Fetch:
			fetches = append(fetches, message)
		case *builderproto.Data:
			if bundles[message.Stream] == nil {
				bundles[message.Stream] = &bytes.Buffer{}
			}
			bundles[message.Stream].Write(frame.Body)
		case *builderproto.Append:
			key := message.Kind + "/" + message.Name
			if appends[key] == nil {
				appends[key] = &bytes.Buffer{}
			}
			if message.Offset != int64(appends[key].Len()) || message.PrefixSHA256 != digest(appends[key].Bytes()) {
				t.Fatalf("an append of %s at %d after %d bytes", key, message.Offset, appends[key].Len())
			}
			appends[key].Write(frame.Body)
		}
	}
	previous, last := j.start, ""
	for _, fetch := range fetches {
		if fetch.Previous != previous {
			t.Fatalf("fetch %d builds on %s, the last applied was %s", fetch.Seq, fetch.Previous, previous)
		}
		if fetch.Bundle {
			bundle := filepath.Join(t.TempDir(), "fetch.bundle")
			os.WriteFile(bundle, bundles[builderproto.FetchStream(fetch.Seq)].Bytes(), 0o600)
			if heads := git(t, repository, "bundle", "list-heads", bundle); heads != fetch.Head+" refs/heads/"+j.spec.Repository.RunBranch {
				t.Fatalf("bundle %d lists %q", fetch.Seq, heads)
			}
			last = fetch.Head
		}
		previous = fetch.Head
	}
	if last != head || len(fetches) < 2 {
		t.Fatalf("%d fetches, the last bundle at %s, the branch at %s", len(fetches), last, head)
	}
	report := fetches[len(fetches)-1].Worktree
	if report == nil || report.State != builderproto.WorktreePresent || report.Head != head || !report.Clean ||
		report.Path != filepath.Join(repository, ".ralphex", "worktrees", j.spec.Repository.RunBranch) {
		t.Fatalf("the last worktree report = %+v", report)
	}
	if _, err := os.Stat(filepath.Join(staging, "shadow.git")); err != nil || strings.HasPrefix(filepath.Join(staging, "shadow.git"), j.spec.RunFolder) {
		t.Fatalf("the shadow repository: %v", err)
	}
	if got := appends["progress/progress-plan.txt"]; got == nil || got.String() != "# progress\nstarted\none done\ntwo done\n" {
		t.Fatalf("the progress appends = %q", got)
	}
	if got := appends["sessions/2026/11/29/rollout.jsonl"]; got == nil || got.String() != "{\"turn\":1}\n" {
		t.Fatalf("the session log's appends = %q", got)
	}
	// The applied fetch left the brought-back mark, so the rewrite guard refuses dropping it here.
	if mark, _ := os.ReadFile(filepath.Join(repository, ".git", "abcp-brought-back")); strings.TrimSpace(string(mark)) != head {
		t.Fatalf("the brought-back mark = %q, want %s", mark, head)
	}
	// The plan copy went once the command ended, as on df-live-1.
	if _, err := os.Stat(filepath.Dir(j.spec.Files[0].Target)); !os.IsNotExist(err) {
		t.Fatalf("the plan copy is still there: %v", err)
	}
	// move_ref moves the review base; another branch is refused.
	_ = f.conn.Send(&builderproto.MoveRef{Ref: j.spec.Ref, Branch: "abcp-review-base", SHA: head}, nil)
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(repository, ".git", "refs", "heads", "abcp-review-base"))
		return strings.TrimSpace(string(data)) == head
	})
	_ = f.conn.Send(&builderproto.MoveRef{Ref: j.spec.Ref, Branch: "main", SHA: head}, nil)
	if failed := expect[*builderproto.Failed](f); failed.Code != "protocol" {
		t.Fatalf("a move of another branch = %#v", failed)
	}
}

// From Stream B's drain test on a real builder (2026-11-29): a builder's journal held only its registered line. It
// now logs each event once: the notice it sent, that it is draining and then drained, its bye or how its connection
// was lost, and one exit line. A notice of termination or Spot's interruption drains it: the state file says
// draining until it exits, its heartbeats say so, and it takes no new dispatch.
func TestABuilderLogsItsEventsAndDrainsOnANoticeOfTermination(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\nexit 0\n")
	log := &syncBuffer{}
	config := w.config(log)
	config.Workspace = stubWorkspace{}
	config.Timing.Heartbeat = 50 * time.Millisecond
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	expect[*builderproto.Prepared](f)
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"terminating","action_at":"2026-11-29T18:25:00Z"}`, 0o644)
	expect[*builderproto.Notice](f)
	waitFor(t, func() bool { return strings.Contains(log.String(), "abcp builder draining reason=terminating") })
	if !strings.Contains(log.String(), `abcp builder notice sent kind="terminating" action_at="2026-11-29T18:25:00Z"`) || strings.Contains(log.String(), "drained") {
		t.Fatalf("log:\n%s", log)
	}
	readState := func() StateV1 {
		var state StateV1
		data, _ := os.ReadFile(filepath.Join(w.runtime, "state.json"))
		json.Unmarshal(data, &state)
		return state
	}
	if state := readState(); !state.Draining || state.Dispatches != 1 {
		t.Fatalf("state = %+v", state)
	}
	// It takes no new dispatch.
	other := newJob(t, w, "run-2")
	other.spec.Ref, other.spec.Slot = builderproto.Ref{DispatchID: strings.Repeat("e", 32), Epoch: 7<<32 | 2}, 1
	_ = f.conn.Send(&other.spec, nil)
	if failed := expect[*builderproto.Failed](f); failed.Code != "draining" {
		t.Fatalf("a dispatch while draining = %#v", failed)
	}
	// Its heartbeats say it drains, so serve leases it nothing more.
	waitFor(t, f.draining.Load)
	// Its last dispatch ends: drained, once; the state file still says draining.
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)
	waitFor(t, func() bool { return strings.Contains(log.String(), "abcp builder drained\n") })
	if state := readState(); !state.Draining || state.Dispatches != 0 {
		t.Fatalf("state after the last dispatch = %+v", state)
	}
	// serve drops the connection: the builder says why, and stays draining when it connects again.
	f.conn.Close()
	s.next(t)
	waitFor(t, func() bool { return strings.Contains(log.String(), "abcp builder connection lost reason=connection") })
	waitFor(t, func() bool { state := readState(); return state.Registered && state.Draining })
	s.cancel()
	<-s.exit
	waitFor(t, func() bool { return strings.Contains(log.String(), "abcp builder bye sent reason=stopping") })
	if strings.Count(log.String(), "abcp builder drained") != 1 || strings.Count(log.String(), "abcp builder draining") != 1 {
		t.Fatalf("log:\n%s", log)
	}
	// One exit line, with its code and reason.
	log.mu.Lock()
	log.b.Reset()
	log.mu.Unlock()
	bad := w.config(log)
	bad.WallFile = filepath.Join(t.TempDir(), "missing.json")
	if code := Run(context.Background(), bad); code != ExitRefusedAtStart || !strings.Contains(log.String(), `abcp builder exit code=1 reason="refused at start"`) {
		t.Fatalf("exit %d:\n%s", code, log)
	}
}

// fetchesOf answers the fetches the fake serve got, in order, and checks their sequence numbers have no gap: abcp
// run's client takes them only in order.
func fetchesOf(t *testing.T, f *fakeServe) []*builderproto.Fetch {
	t.Helper()
	var fetches []*builderproto.Fetch
	for _, frame := range f.broughtBack() {
		if fetch, ok := frame.Message.(*builderproto.Fetch); ok {
			if fetch.Seq != uint64(len(fetches)+1) {
				t.Fatalf("fetch %d came after %d fetches", fetch.Seq, len(fetches))
			}
			fetches = append(fetches, fetch)
		}
	}
	return fetches
}

func bringBackConfig(w *world) Config {
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	config.Timing.FetchEvery, config.Timing.ReportEvery, config.Timing.FinalWait = 100*time.Millisecond, 100*time.Millisecond, 500*time.Millisecond
	return config
}

// From PR 3's review: a bundle that could not be made had taken its sequence number, so the next fetch skipped one,
// abcp run's client refused it as out of order, and the run failed BUILDER_LOST. The fetch now takes its number only
// once its bundle is made.
func TestABundleThatCouldNotBeMadeIsTriedAgainUnderTheSameNumber(t *testing.T) {
	failed := atomic.Int32{}
	real := createBundle
	createBundle = func(ctx context.Context, m *mirror, path, ref, base string) error {
		if failed.Add(1) == 1 {
			return errors.New("the disk was full for a moment")
		}
		return real(ctx, m, path, ref, base)
	}
	defer func() { createBundle = real }()
	w := newWorld(t, "", committingRalphex)
	s := serveBuilder(t, bringBackConfig(w), nil)
	f := s.next(t)
	j := newJob(t, w, "run-commits")
	f.send(j)
	expect[*builderproto.Prepared](f)
	start := w.start(j.spec, "--branch", j.spec.Repository.RunBranch)
	start.Env = append(start.Env, "SESSIONS="+filepath.Join(w.state, "runs", runKey(j.spec.RunID), "folders", builderproto.RoleSessions))
	_ = f.conn.Send(start, nil)
	_, exit := f.output()
	head := git(t, filepath.Join(j.spec.RunFolder, "repo"), "rev-parse", "refs/heads/"+j.spec.Repository.RunBranch)
	if exit.Outcome != "succeeded" || exit.Head != head || failed.Load() < 2 {
		t.Fatalf("exit = %#v, %d bundles tried", exit, failed.Load())
	}
	bundles := 0
	for _, fetch := range fetchesOf(t, f) {
		if fetch.Bundle {
			bundles++
		}
	}
	if bundles == 0 {
		t.Fatal("no bundle came after the one that failed")
	}
}

// rewritingRalphex appends to its progress file, then rewrites a byte of what was already sent and goes on.
const rewritingRalphex = `#!/bin/sh
root=$(git rev-parse --show-toplevel) || exit 24
mkdir -p "$root/.ralphex/progress"
printf '# progress\nstarted\n' > "$root/.ralphex/progress/progress-plan.txt"
sleep 1
printf '# PROGRESS\nstarted\nmore\n' > "$root/.ralphex/progress/progress-plan.txt"
sleep 1
`

// From PR 3's review: the notice of a byte changed before a progress file's end carried a body it had taken no credit
// for, so abcp run's credit for it broke the builder's window and the dispatch was removed mid-build. A refused append
// never ends the dispatch: the notice has no body.
func TestAProgressFileChangedBeforeItsEndIsNoticedWithoutEndingTheDispatch(t *testing.T) {
	w := newWorld(t, "", rewritingRalphex)
	s := serveBuilder(t, bringBackConfig(w), nil)
	f := s.next(t)
	j := newJob(t, w, "run-rewrites")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(w.start(j.spec), nil)
	if _, exit := f.output(); exit.Outcome != "succeeded" {
		t.Fatalf("exit = %#v", exit)
	}
	var notices, bodies int
	for _, frame := range f.broughtBack() {
		if message, ok := frame.Message.(*builderproto.Append); ok {
			if len(frame.Body) == 0 {
				notices++
				if message.Offset != int64(len("# progress\nstarted\n")) || message.PrefixSHA256 == digest([]byte("# progress\nstarted\n")) {
					t.Fatalf("the notice = %#v", message)
				}
			} else {
				bodies++
			}
		}
	}
	if notices != 1 || bodies != 1 {
		t.Fatalf("%d notices and %d appends with bytes", notices, bodies)
	}
	// The dispatch is still the builder's: it is released as any other.
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	if released := expect[*builderproto.Released](f); !released.Removed {
		t.Fatalf("released = %#v", released)
	}
}

// committingThenMovingRalphex commits, then commits again, then puts a link where its repository's Git folder was, so
// the branch can no longer be read at exit.
const committingThenMovingRalphex = `#!/bin/sh
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
root=$(git rev-parse --show-toplevel) || exit 24
git worktree add -q -b "$branch" "$root/.ralphex/worktrees/$branch" HEAD || exit 26
cd "$root/.ralphex/worktrees/$branch" || exit 27
echo one > one.txt && git add one.txt && git -c user.name=E -c user.email=e@example.test commit -qm one || exit 28
sleep 1
echo two > two.txt && git add two.txt && git -c user.name=E -c user.email=e@example.test commit -qm two && mv "$root/.git" "$root/.git-moved" && ln -s .git-moved "$root/.git"
`

// From PR 3's review: an exit named the head of the last look, so a final pass that ended early named the head
// df-live-1 had applied, and the build's last commit was lost silently. The head is read afresh at exit: here it can
// no longer be read, and the exit says so (UnreadHead), which stops the run rather than accept it without its commit.
func TestAnExitNamesTheBranchAsItIsAtExit(t *testing.T) {
	w := newWorld(t, "", committingThenMovingRalphex)
	s := serveBuilder(t, bringBackConfig(w), nil)
	f := s.next(t)
	j := newJob(t, w, "run-late")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(w.start(j.spec, "--branch", j.spec.Repository.RunBranch), nil)
	_, exit := f.output()
	if exit.Head != builderproto.UnreadHead {
		t.Fatalf("the exit names %s for a branch it could not read", exit.Head)
	}
}

// committingTwiceRalphex commits, then commits again and exits.
const committingTwiceRalphex = `#!/bin/sh
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
root=$(git rev-parse --show-toplevel) || exit 24
git worktree add -q -b "$branch" "$root/.ralphex/worktrees/$branch" HEAD || exit 26
cd "$root/.ralphex/worktrees/$branch" || exit 27
echo one > one.txt && git add one.txt && git -c user.name=E -c user.email=e@example.test commit -qm one || exit 28
sleep 1
echo two > two.txt && git add two.txt && git -c user.name=E -c user.email=e@example.test commit -qm two || exit 29
`

// Stream B's review of PR 3: a fetch whose answer took longer than FinalWait (abcp run waiting for the setup lease)
// ended the final pass without the last bundle, and a finished build stopped BUILDER_BRING_BACK_UNAVAILABLE. The final
// pass waits for as long as the dispatch lasts, then sends the last bundle.
func TestTheFinalPassWaitsForASlowAnswerAndSendsTheLastBundle(t *testing.T) {
	w := newWorld(t, "", committingTwiceRalphex)
	s := serveBuilder(t, bringBackConfig(w), nil)
	f := s.next(t)
	f.answerDelay.Store(int64(1500 * time.Millisecond))
	j := newJob(t, w, "run-slow")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(w.start(j.spec, "--branch", j.spec.Repository.RunBranch), nil)
	_, exit := f.output()
	head := git(t, filepath.Join(j.spec.RunFolder, "repo"), "rev-parse", "refs/heads/"+j.spec.Repository.RunBranch)
	last := ""
	for _, fetch := range fetchesOf(t, f) {
		if fetch.Bundle {
			last = fetch.Head
		}
	}
	if last != head || exit.Head != head {
		t.Fatalf("the last bundle at %s, the exit names %s, the branch at %s", last, exit.Head, head)
	}
}

// Stream B's review of PR 3: the state file counts the slots serve holds leases on, so a slot reserved before its
// dispatch arrives keeps scale-in protection on; once a dispatch runs it counts whichever is more.
func TestTheStateFileCountsTheSlotsServeLeases(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\nexit 0\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	_ = f.conn.Send(&builderproto.Leases{Count: 1}, nil)
	waitFor(t, func() bool { return readState(t, w).Dispatches == 1 })
	j := newJob(t, w, "run-1")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(&builderproto.Leases{Count: 2}, nil)
	waitFor(t, func() bool { return readState(t, w).Dispatches == 2 })
	_ = f.conn.Send(&builderproto.Leases{Count: 0}, nil)
	// The dispatch still runs here: it counts.
	waitFor(t, func() bool { return readState(t, w).Dispatches == 1 })
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)
	waitFor(t, func() bool { return readState(t, w).Dispatches == 0 })
}

// Stream B's review of PR 3: after a restart (an exit 3 among others) the builder wrote draining false and read its
// notice file only once its session was up. It reads it before anything else: its first state file and its hello say
// it drains.
func TestABuilderStartedAfterANoticeDrainsFromItsFirstStateFileAndHello(t *testing.T) {
	w := newWorld(t, "", "")
	if err := os.MkdirAll(w.runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"spot_interruption","action_at":"2026-11-29T20:02:00Z"}`, 0o644)
	if _, err := Start(context.Background(), w.config(&syncBuffer{})); err != nil {
		t.Fatal(err)
	}
	if state := readState(t, w); !state.Draining {
		t.Fatalf("the first state file = %+v", state)
	}
	s := serveBuilder(t, w.config(&syncBuffer{}), nil)
	if f := s.next(t); !f.hello.Draining {
		t.Fatalf("hello = %+v", f.hello)
	}
}

// Stream B's review of PR 3: the notice file was read strictly, so a field root's helper adds dropped every notice
// without a word. Unknown fields are accepted (a notice only ever drains the builder); a file that does not read, or
// names another kind, is said once per change of the file.
func TestANoticeWithAnExtraFieldIsSentAndARefusedOneSaidOnce(t *testing.T) {
	w := newWorld(t, "", "")
	log := &syncBuffer{}
	s := serveBuilder(t, w.config(log), nil)
	f := s.next(t)
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"shutting-down","action_at":"x"}`, 0o644)
	waitFor(t, func() bool { return strings.Contains(log.String(), "abcp builder notice refused") })
	time.Sleep(150 * time.Millisecond)
	if strings.Count(log.String(), "abcp builder notice refused") != 1 {
		t.Fatalf("log:\n%s", log)
	}
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"terminating","action_at":"2026-11-29T20:02:00Z","source":"asg-lifecycle-hook"}`, 0o644)
	if notice := expect[*builderproto.Notice](f); notice.Kind != "terminating" {
		t.Fatalf("notice = %#v", notice)
	}
}

// movingRalphex commits once and writes its progress, then works on until it is stopped.
const movingRalphex = `#!/bin/sh
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
root=$(git rev-parse --show-toplevel) || exit 24
mkdir -p "$root/.ralphex/progress"
progress="$root/.ralphex/progress/progress-plan.txt"
printf '# progress\nstarted\n' >> "$progress"
git worktree add -q -b "$branch" "$root/.ralphex/worktrees/$branch" HEAD || exit 26
cd "$root/.ralphex/worktrees/$branch" || exit 27
echo one > one.txt && git add one.txt && git -c user.name=E -c user.email=e@example.test commit -qm one || exit 28
printf 'one done\n' >> "$progress"
exec sleep 60
`

// PR 4: Spot's notice (or the termination hook's) moves a running dispatch: the builder stops the engine as a cancel
// stops it, sends its last bundle and the progress (its periodic fetch-back is off here, so all of it comes in that last
// pass), and its exit says it moved, with the branch's head. Logged once.
func TestASpotNoticeStopsTheRunningCommandOnceItsWorkHasComeBack(t *testing.T) {
	w := newWorld(t, "", movingRalphex)
	config := bringBackConfig(w)
	config.Timing.FetchEvery, config.Timing.ReportEvery = time.Hour, time.Hour
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-move")
	f.send(j)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(w.start(j.spec, "--branch", j.spec.Repository.RunBranch), nil)
	repository := filepath.Join(j.spec.RunFolder, "repo")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(repository, ".ralphex", "progress", "progress-plan.txt"))
		return strings.Contains(string(data), "one done")
	})
	if len(fetchesOf(t, f)) != 0 {
		t.Fatal("a fetch came before the notice: the test shows nothing")
	}
	head := git(t, repository, "rev-parse", "refs/heads/"+j.spec.Repository.RunBranch)
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"spot_interruption","action_at":"`+time.Now().Add(2*time.Minute).UTC().Format(time.RFC3339)+`"}`, 0o644)
	_, exit := f.output()
	if exit.Moved != "spot_interruption" || exit.Outcome != "canceled" || exit.Head != head {
		t.Fatalf("the moved exit = %#v (head %s)\n%s", exit, head, s.log)
	}
	fetches := fetchesOf(t, f)
	if len(fetches) != 1 || !fetches[0].Bundle || fetches[0].Head != head || fetches[0].Previous != j.start {
		t.Fatalf("the last pass's fetches = %+v", fetches)
	}
	progress := &bytes.Buffer{}
	for _, frame := range f.broughtBack() {
		if message, ok := frame.Message.(*builderproto.Append); ok && message.Kind == builderproto.AppendProgress {
			progress.Write(frame.Body)
		}
	}
	if progress.String() != "# progress\nstarted\none done\n" {
		t.Fatalf("the progress that came back = %q", progress)
	}
	if got := strings.Count(s.log.String(), "abcp builder dispatch dddddddd moving run=run-move reason=spot_interruption within="); got != 1 {
		t.Fatalf("the move logged %d times:\n%s", got, s.log)
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)
	waitFor(t, func() bool { state := readState(t, w); return state.Draining && state.Dispatches == 0 })
}

// PR 4: a dispatch prepared but not started when its machine goes never starts there: its start is refused as draining,
// and the run goes on elsewhere.
func TestADispatchNotStartedWhenItsMachineGoesIsRefusedAsDraining(t *testing.T) {
	w := newWorld(t, "", "#!/bin/sh\necho started\nexec sleep 60\n")
	config := w.config(&syncBuffer{})
	config.Workspace = stubWorkspace{}
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, "run-1")
	f.send(j)
	expect[*builderproto.Prepared](f)
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), `{"kind":"terminating","action_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`, 0o644)
	waitFor(t, func() bool { return strings.Contains(s.log.String(), "moving run=run-1 reason=terminating") })
	_ = f.conn.Send(w.start(j.spec), nil)
	if failed := expect[*builderproto.Failed](f); failed.Stage != "start" || failed.Code != "draining" {
		t.Fatalf("a start once the machine goes = %#v", failed)
	}
}

// PR 4: a move is done well before the notice's time: at most 90 s from now, and 30 s before action_at; never less than
// 5 s; with no action_at, 90 s.
func TestAMoveIsDoneWellBeforeTheNoticesTime(t *testing.T) {
	b := &Builder{cfg: Config{Timing: DefaultTiming}}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	for actionAt, want := range map[string]time.Duration{
		now.Add(2 * time.Minute).Format(time.RFC3339):      90 * time.Second,
		now.Add(time.Minute).Format(time.RFC3339):          30 * time.Second,
		now.Add(10 * time.Second).Format(time.RFC3339Nano): 5 * time.Second,
		now.Add(-time.Hour).Format(time.RFC3339):           5 * time.Second,
		"":                                                 90 * time.Second,
		"tomorrow":                                         90 * time.Second,
	} {
		if got := b.moveBy(actionAt, now).Sub(now); got != want {
			t.Errorf("action_at %q: done within %s, want %s", actionAt, got, want)
		}
	}
}

// resumeJob is a dispatch that goes on with a run (PR 4): the run's branch, a commit past the start, bundled from the
// product repository, with its progress file.
func resumeJob(t *testing.T, w *world, runID, progress string) (job, string) {
	t.Helper()
	j := newJob(t, w, runID)
	source := t.TempDir()
	bundle := filepath.Join(t.TempDir(), "base.bundle")
	os.WriteFile(bundle, j.streams[builderproto.StreamBundle], 0o600)
	git(t, "", "clone", "-q", "--branch", "main", bundle, filepath.Join(source, "repo"))
	repo := filepath.Join(source, "repo")
	git(t, repo, "checkout", "-q", "-b", j.spec.Repository.RunBranch)
	os.WriteFile(filepath.Join(repo, "one.txt"), []byte("one\n"), 0o600)
	git(t, repo, "add", "one.txt")
	git(t, repo, "-c", "user.name=E", "-c", "user.email=e@example.test", "commit", "-qm", "one")
	head := git(t, repo, "rev-parse", "HEAD")
	resume := filepath.Join(t.TempDir(), "resume.bundle")
	git(t, repo, "bundle", "create", "-q", resume, "refs/heads/"+j.spec.Repository.RunBranch)
	data, _ := os.ReadFile(resume)
	j.streams[builderproto.StreamBundle] = data
	j.spec.Repository.ResumeHead = head
	j.spec.Repository.ResumeHistorySHA256 = runctl.HistorySetSHA256(git(t, repo, "rev-list", j.start, head))
	j.spec.ReviewBase = nil
	j.spec.Files = append(j.spec.Files, builderproto.FileSpec{ID: "p0", Role: builderproto.RoleProgress,
		Target: filepath.Join(j.spec.RunFolder, "repo", ".ralphex", "progress", "progress-plan.txt"), Size: int64(len(progress)), SHA256: digest([]byte(progress))})
	j.streams[builderproto.FileStream("p0")] = []byte(progress)
	return j, head
}

// resumedRalphex goes on with the run's branch as the pinned Ralphex does (its worktree added from the branch), and
// appends to its progress.
const resumedRalphex = `#!/bin/sh
branch=
while [ "$#" -gt 0 ]; do case "$1" in --branch) branch=$2; shift 2 ;; *) shift ;; esac; done
root=$(git rev-parse --show-toplevel) || exit 24
progress="$root/.ralphex/progress/progress-plan.txt"
grep -q 'one done' "$progress" || exit 40
git worktree add -q "$root/.ralphex/worktrees/$branch" "$branch" || exit 26
cd "$root/.ralphex/worktrees/$branch" || exit 27
[ -f one.txt ] || exit 41
echo two > two.txt && git add two.txt && git -c user.name=E -c user.email=e@example.test commit -qm two || exit 29
printf 'two done\n' >> "$progress"
`

// PR 4: a dispatch that goes on with the run makes its folder with the run's branch at the head df-live-1 holds (the
// start branch checked out at the start commit) and its progress file, marks that head brought back, and brings back
// only what is new: the first bundle builds on that head, and the progress's appends start after the bytes it carried.
// Another history than the dispatch names, or a progress file elsewhere, is refused.
func TestADispatchThatGoesOnWithTheRunStartsAtItsBranchAndProgress(t *testing.T) {
	w := newWorld(t, "", resumedRalphex)
	s := serveBuilder(t, bringBackConfig(w), nil)
	f := s.next(t)
	seed := "# progress\nstarted\none done\n"
	j, head := resumeJob(t, w, "run-resumed", seed)
	f.send(j)
	expect[*builderproto.Prepared](f)
	repository := filepath.Join(j.spec.RunFolder, "repo")
	if branch, at := git(t, repository, "symbolic-ref", "--short", "HEAD"), git(t, repository, "rev-parse", "HEAD"); branch != "main" || at != j.start {
		t.Fatalf("the run's repository is on %s at %s", branch, at)
	}
	if got := git(t, repository, "rev-parse", "refs/heads/"+j.spec.Repository.RunBranch); got != head {
		t.Fatalf("the run's branch = %s, want %s", got, head)
	}
	if mark, _ := os.ReadFile(filepath.Join(repository, ".git", "abcp-brought-back")); strings.TrimSpace(string(mark)) != head {
		t.Fatalf("the brought-back mark = %q", mark)
	}
	_ = f.conn.Send(w.start(j.spec, "--branch", j.spec.Repository.RunBranch), nil)
	_, exit := f.output()
	if exit.Outcome != "succeeded" {
		t.Fatalf("exit = %#v\n%s", exit, s.log)
	}
	fetches := fetchesOf(t, f)
	if len(fetches) == 0 || fetches[0].Previous != head {
		t.Fatalf("the first fetch builds on %+v, want %s", fetches, head)
	}
	var progress bytes.Buffer
	first := int64(-1)
	for _, frame := range f.broughtBack() {
		if message, ok := frame.Message.(*builderproto.Append); ok && message.Kind == builderproto.AppendProgress {
			if first < 0 {
				first = message.Offset
				if message.PrefixSHA256 != digest([]byte(seed)) {
					t.Fatalf("the first append's prefix = %s", message.PrefixSHA256)
				}
			}
			progress.Write(frame.Body)
		}
	}
	if first != int64(len(seed)) || progress.String() != "two done\n" {
		t.Fatalf("the progress appends from %d = %q", first, progress.String())
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)

	for name, edit := range map[string]func(*job){
		"another history": func(j *job) { j.spec.Repository.ResumeHistorySHA256 = strings.Repeat("0", 64) },
		"another head":    func(j *job) { j.spec.Repository.ResumeHead = j.start },
	} {
		bad, _ := resumeJob(t, w, "run-bad", seed)
		edit(&bad)
		f.send(bad)
		if failed := expect[*builderproto.Failed](f); failed.Stage != "prepare" || failed.Code != "prepare" {
			t.Fatalf("%s: %#v", name, failed)
		}
		_ = f.conn.Send(&builderproto.Release{Ref: bad.spec.Ref}, nil)
		expect[*builderproto.Released](f)
	}
	elsewhere, _ := resumeJob(t, w, "run-bad", seed)
	elsewhere.spec.Files[len(elsewhere.spec.Files)-1].Target = filepath.Join(elsewhere.spec.RunFolder, "repo", ".git", "hooks", "progress-plan.txt")
	_ = f.conn.Send(&elsewhere.spec, nil)
	if failed := expect[*builderproto.Failed](f); failed.Code != "spec" {
		t.Fatalf("a progress file elsewhere = %#v", failed)
	}
}

// Review of PR 4, finding 7: a staged progress file of another size than the dispatch names says both sizes.
func TestAStagedProgressFileOfAnotherSizeSaysBoth(t *testing.T) {
	w := newWorld(t, "", "")
	j, _ := resumeJob(t, w, "run-sizes", "# progress\nstarted\none done\n")
	staging := t.TempDir()
	d := &dispatch{s: &session{b: &Builder{workspace: stubWorkspace{}}}, spec: j.spec, staging: staging, streams: map[string]*inbound{}}
	for name, data := range j.streams {
		path := filepath.Join(staging, strings.ReplaceAll(name, ":", "-"))
		os.WriteFile(path, data, 0o600)
		d.streams[name] = &inbound{path: path}
	}
	// The staged file lost a byte after it was checked.
	progress := d.streams[builderproto.FileStream("p0")].path
	os.WriteFile(progress, []byte("# progress\nstarted\none done"), 0o600)
	_, err := newMirror(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), "holds 27 bytes, not the dispatch's 28") || strings.Contains(err.Error(), "<nil>") {
		t.Fatalf("newMirror = %v", err)
	}
}

// acceptanceRun dispatches a committing run on the stub workspace, runs its engine to its exit, and answers the
// connection, the job and the head that came back.
func acceptanceRun(t *testing.T, w *world, runID string) (*served, *fakeServe, job, string) {
	t.Helper()
	config := bringBackConfig(w)
	s := serveBuilder(t, config, nil)
	f := s.next(t)
	j := newJob(t, w, runID)
	f.send(j)
	expect[*builderproto.Prepared](f)
	start := w.start(j.spec, "--branch", j.spec.Repository.RunBranch)
	start.Env = append(start.Env, "SESSIONS="+filepath.Join(w.state, "runs", runKey(j.spec.RunID), "folders", builderproto.RoleSessions))
	_ = f.conn.Send(start, nil)
	_, exit := f.output()
	if exit.Outcome != "succeeded" || !commitSHA.MatchString(exit.Head) || exit.Phase != "" {
		t.Fatalf("the engine's exit = %#v\n%s", exit, s.log)
	}
	return s, f, j, exit.Head
}

// acceptStart is an acceptance command in the phase's checkout with acceptance-env-v1, as abcp run sends it.
func acceptStart(prepared *builderproto.AcceptPrepared, id string, argv ...string) *builderproto.Start {
	env := []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8", "ABCP_REPOSITORY_BASE_SHA=" + strings.Repeat("0", 40)}
	for _, key := range []string{"HOME", "TMPDIR", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "GOCACHE"} {
		env = append(env, key+"="+prepared.Folders[key])
	}
	return &builderproto.Start{Ref: prepared.Ref, CommandID: id, Phase: prepared.Phase, Argv: argv, Cwd: prepared.Checkout, Env: env,
		TimeoutMS: 20_000, WaitDelayMS: 2000, OutputLimitBytes: 1 << 20}
}

// PR 5: once the engine has ended, the run's acceptance runs on the builder: each phase in a folder of its own beside the
// run's folder, a fresh clone at the candidate head (detached, the run's branch there, no remote), with
// acceptance-env-v1's folders in it; its commands stream their output and exit marked with the phase, naming no head;
// R5's second run gets a second folder; a head other than the one the builder brought back is refused; both folders go
// with the run's at release.
func TestAnAcceptanceRunsInAFreshCheckoutOfItsOwnBesideTheRunsFolder(t *testing.T) {
	w := newWorld(t, "", committingRalphex)
	s, f, j, head := acceptanceRun(t, w, "run-accept")
	_ = f.conn.Send(&builderproto.Accept{Ref: j.spec.Ref, Phase: builderproto.PhaseAccept, Head: strings.Repeat("e", 40)}, nil)
	if failed := expect[*builderproto.Failed](f); failed.Stage != "accept" || failed.Code != "head" {
		t.Fatalf("an accept of another head = %#v", failed)
	}
	// Refused, the phase is not made again: the run accepts here.
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	expect[*builderproto.Released](f)

	j = newJob(t, w, "run-accept-2")
	j.spec.DispatchID = strings.Repeat("e", 32)
	f.send(j)
	expect[*builderproto.Prepared](f)
	start := w.start(j.spec, "--branch", j.spec.Repository.RunBranch)
	start.Env = append(start.Env, "SESSIONS="+filepath.Join(w.state, "runs", runKey(j.spec.RunID), "folders", builderproto.RoleSessions))
	_ = f.conn.Send(start, nil)
	_, exit := f.output()
	head = exit.Head
	_ = f.conn.Send(&builderproto.Accept{Ref: j.spec.Ref, Phase: builderproto.PhaseAccept, Head: head}, nil)
	prepared := expect[*builderproto.AcceptPrepared](f)
	folder := filepath.Join(w.builds, AcceptFolderName(j.spec.RunID, builderproto.PhaseAccept))
	if prepared.Phase != builderproto.PhaseAccept || prepared.Checkout != filepath.Join(folder, "checkout") || prepared.Folders["HOME"] != filepath.Join(folder, "home") ||
		len(prepared.Folders) != 5 || filepath.Dir(folder) != filepath.Dir(j.spec.RunFolder) {
		t.Fatalf("accept_prepared = %#v", prepared)
	}
	if got := git(t, prepared.Checkout, "rev-parse", "HEAD"); got != head {
		t.Fatalf("the checkout is at %s, not the candidate %s", got, head)
	}
	if got := git(t, prepared.Checkout, "show-ref", "--verify", "--hash", "refs/heads/"+j.spec.Repository.RunBranch); got != head {
		t.Fatalf("the run's branch in the checkout = %s", got)
	}
	if remotes := git(t, prepared.Checkout, "remote"); remotes != "" || git(t, prepared.Checkout, "status", "--porcelain") != "" {
		t.Fatalf("the checkout's remotes %q, or it is not clean", remotes)
	}
	if data, _ := os.ReadFile(filepath.Join(prepared.Checkout, "two.txt")); string(data) != "two\n" {
		t.Fatalf("the checkout lacks the build's work: %q", data)
	}
	if strings.Count(s.log.String(), "accepting run=run-accept-2 phase=accept") != 1 {
		t.Fatalf("log:\n%s", s.log)
	}
	command := acceptStart(prepared, "a1", "/bin/sh", "-c", `printf 'in %s with %s\n' "$PWD" "$HOME"; echo checked >&2; touch "$TMPDIR/ran"`)
	_ = f.conn.Send(command, nil)
	got, acceptExit := f.output()
	if acceptExit.Outcome != "succeeded" || acceptExit.Phase != builderproto.PhaseAccept || acceptExit.Head != "" ||
		got["stdout"].String() != "in "+prepared.Checkout+" with "+prepared.Folders["HOME"]+"\n" || got["stderr"].String() != "checked\n" ||
		acceptExit.Stdout.SHA256 != digest(got["stdout"].Bytes()) {
		t.Fatalf("an acceptance command's exit = %#v\n%s", acceptExit, got["stdout"])
	}
	if _, err := os.Stat(filepath.Join(prepared.Folders["TMPDIR"], "ran")); err != nil {
		t.Fatal("the command did not run in the phase's folders")
	}
	// A failing command is its exit, as a local one's.
	_ = f.conn.Send(acceptStart(prepared, "a2", "/bin/sh", "-c", "exit 3"), nil)
	if _, failing := f.output(); failing.Outcome != "exited_nonzero" || failing.ExitCode != 3 {
		t.Fatalf("a failing acceptance command = %#v", failing)
	}
	// R5's second run: a folder of its own.
	_ = f.conn.Send(&builderproto.Accept{Ref: j.spec.Ref, Phase: builderproto.PhaseAcceptAgain, Head: head}, nil)
	again := expect[*builderproto.AcceptPrepared](f)
	if again.Checkout != filepath.Join(w.builds, AcceptFolderName(j.spec.RunID, builderproto.PhaseAcceptAgain), "checkout") || git(t, again.Checkout, "rev-parse", "HEAD") != head {
		t.Fatalf("the second run's accept_prepared = %#v", again)
	}
	_ = f.conn.Send(acceptStart(again, "a3", "/bin/sh", "-c", "pwd"), nil)
	if out, againExit := f.output(); againExit.Phase != builderproto.PhaseAcceptAgain || out["stdout"].String() != again.Checkout+"\n" {
		t.Fatalf("the second run's command = %#v %q", againExit, out["stdout"])
	}
	_ = f.conn.Send(&builderproto.Release{Ref: j.spec.Ref}, nil)
	if released := expect[*builderproto.Released](f); !released.Removed {
		t.Fatal("not removed")
	}
	for _, gone := range []string{j.spec.RunFolder, folder, filepath.Dir(again.Checkout), filepath.Join(w.state, "runs", runKey(j.spec.RunID))} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there", gone)
		}
	}
}

// PR 5: in an acceptance phase the builder runs only that phase's commands: a working folder in the phase's checkout,
// an argv[0] its wall shows and never a Ralphex, acceptance-env-v1's keys alone (no engine key) with its folders the
// phase's own; and once the acceptance has begun, the engine's command never starts again. Each is refused at start,
// and the dispatch goes on. The engine's phase still runs only Ralphex in the run's repository
// (TestAStartThatIsNotTheEnginesCommandIsRefused).
func TestAStartThatIsNotTheAcceptancesCommandIsRefused(t *testing.T) {
	w := newWorld(t, "", committingRalphex)
	other := filepath.Join(w.root, "bin", "other-tool")
	os.WriteFile(other, []byte("#!/bin/sh\nexit 0\n"), 0o700)
	s, f, j, head := acceptanceRun(t, w, "run-refused")
	_ = f.conn.Send(&builderproto.Accept{Ref: j.spec.Ref, Phase: builderproto.PhaseAccept, Head: head}, nil)
	prepared := expect[*builderproto.AcceptPrepared](f)
	cases := map[string]func(*builderproto.Start){
		"a folder outside the checkout":  func(s *builderproto.Start) { s.Cwd = filepath.Join(j.spec.RunFolder, "repo") },
		"the builder's root":             func(s *builderproto.Start) { s.Cwd = w.root },
		"a folder that climbs out":       func(s *builderproto.Start) { s.Cwd = prepared.Checkout + "/../home" },
		"the engine's Ralphex":           func(s *builderproto.Start) { s.Argv = []string{w.ralphex, "--branch", "x"} },
		"the engine's Ralphex, no phase": func(s *builderproto.Start) { s.Phase, s.Argv = "", []string{w.ralphex} },
		"the engine's start in its folder": func(s *builderproto.Start) {
			s.Phase, s.Argv, s.Cwd = "", []string{w.ralphex}, filepath.Join(j.spec.RunFolder, "repo")
		},
		"a phase not under way":             func(s *builderproto.Start) { s.Phase = builderproto.PhaseAcceptAgain },
		"a tool the wall does not show":     func(s *builderproto.Start) { s.Argv = []string{other} },
		"a name on no folder the wall show": func(s *builderproto.Start) { s.Argv = []string{"no-such-tool-anywhere"} },
		"the lane's key":                    func(s *builderproto.Start) { s.Env = append(s.Env, "OPENAI_API_KEY="+laneKey) },
		"the engine's home": func(s *builderproto.Start) {
			s.Env = append(s.Env, "CODEX_HOME="+filepath.Join(j.spec.RunFolder, "engine-home"))
		},
		"a home outside the phase": func(s *builderproto.Start) { s.Env[3] = "HOME=" + w.home },
		"a PATH folder it lacks": func(s *builderproto.Start) {
			s.Env[0] = "PATH=/usr/bin:" + filepath.Join(w.tools, "versions", "node", "v99.0.0", "bin")
		},
	}
	index := 0
	for name, edit := range cases {
		index++
		start := acceptStart(prepared, fmt.Sprintf("r%d", index), "/bin/sh", "-c", "echo ran > ran-anyway")
		edit(start)
		_ = f.conn.Send(start, nil)
		if failed := expect[*builderproto.Failed](f); failed.Stage != "start" || failed.Code != "refused" {
			t.Errorf("%s: %#v", name, failed)
		}
	}
	if _, err := os.Stat(filepath.Join(prepared.Checkout, "ran-anyway")); !os.IsNotExist(err) {
		t.Fatal("a refused command ran")
	}
	for _, why := range []string{"the command's folder is not in the phase's checkout", "the engine's Ralphex never runs in an acceptance",
		"the command is not of the acceptance phase under way", "the acceptance's wall does not show " + other, "is on no PATH folder the acceptance's wall shows",
		"the environment holds OPENAI_API_KEY", "the environment holds CODEX_HOME", "the command's HOME is not in the phase's folder", "is not on this builder"} {
		found := false
		for _, line := range strings.Split(s.log.String(), "\n") {
			found = found || strings.Contains(line, "refused an acceptance command: ") && strings.Contains(line, why)
		}
		if !found {
			t.Errorf("no refusal for %q:\n%s", why, s.log)
		}
	}
	if strings.Contains(s.log.String(), laneKey) {
		t.Fatal("the log holds the lane's key")
	}
	// The dispatch goes on: the phase's own command runs, by its name on a PATH folder the wall shows too.
	_ = f.conn.Send(acceptStart(prepared, "ok", "sh", "-c", "echo fine"), nil)
	if out, exit := f.output(); exit.Outcome != "succeeded" || out["stdout"].String() != "fine\n" {
		t.Fatalf("the phase's own command = %#v %q", exit, out["stdout"])
	}
	// The second run before the first's folder, or an acceptance's start before accept_prepared, breaks the protocol.
	j2 := newJob(t, w, "run-early")
	j2.spec.DispatchID, j2.spec.Slot = strings.Repeat("e", 32), 1
	f.send(j2)
	expect[*builderproto.Prepared](f)
	_ = f.conn.Send(&builderproto.Accept{Ref: j2.spec.Ref, Phase: builderproto.PhaseAccept, Head: head}, nil)
	if failed := expect[*builderproto.Failed](f); failed.Code != "protocol" {
		t.Fatalf("an accept before the engine ran = %#v", failed)
	}
}

// PR 5: an acceptance's folder in the builds root is its run's, marked by the run's staging: one left by a builder that
// stopped is removed at the next start with its run's folder, and one that no run of this builder marks stops it.
func TestARestartRemovesAnAcceptancesFolderOnlyWithItsRunsMark(t *testing.T) {
	w := newWorld(t, "", "")
	log := &syncBuffer{}
	marked := filepath.Join(w.builds, AcceptFolderName("run-1", builderproto.PhaseAccept))
	os.MkdirAll(filepath.Join(marked, "checkout"), 0o700)
	os.MkdirAll(filepath.Join(w.builds, AcceptFolderName("run-1", builderproto.PhaseAcceptAgain)), 0o700)
	os.MkdirAll(filepath.Join(w.state, "runs", runKey("run-1")), 0o700)
	os.WriteFile(filepath.Join(w.state, "runs", runKey("run-1"), "run"), []byte("run-1\n"), 0o600)
	os.Chmod(w.state, 0o700)
	if _, err := Start(context.Background(), w.config(log)); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(w.builds); len(entries) != 0 {
		t.Fatalf("left in the builds root: %v", entries)
	}
	unmarked := filepath.Join(w.builds, AcceptFolderName("run-2", builderproto.PhaseAccept))
	os.MkdirAll(unmarked, 0o700)
	if _, err := Start(context.Background(), w.config(log)); err == nil || !strings.Contains(err.Error(), "not a builder") {
		t.Fatalf("an acceptance folder of no run's: %v", err)
	}
	if _, err := os.Lstat(unmarked); err != nil {
		t.Fatal("abcp builder removed an acceptance folder it did not mark")
	}
}

// PR 5: a builder whose machine is going stops an acceptance command as it stops the engine's, and its exit says it
// moved: the run accepts again from the start on df-live-1.
func TestASpotNoticeStopsAnAcceptanceCommand(t *testing.T) {
	w := newWorld(t, "", committingRalphex)
	_, f, j, head := acceptanceRun(t, w, "run-accept-move")
	_ = f.conn.Send(&builderproto.Accept{Ref: j.spec.Ref, Phase: builderproto.PhaseAccept, Head: head}, nil)
	prepared := expect[*builderproto.AcceptPrepared](f)
	_ = f.conn.Send(acceptStart(prepared, "m1", "/bin/sh", "-c", "echo started; exec sleep 60"), nil)
	expect[*builderproto.Started](f)
	notice, _ := json.Marshal(NoticeV1{Kind: "spot_interruption", ActionAt: time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339)})
	writeSmall(t, filepath.Join(w.runtime, "notice.json"), string(notice), 0o644)
	_, exit := f.output()
	if exit.Moved != "spot_interruption" || exit.Outcome != "canceled" || exit.Phase != builderproto.PhaseAccept {
		t.Fatalf("a moved acceptance command's exit = %#v", exit)
	}
	// Its next command is refused as draining.
	_ = f.conn.Send(acceptStart(prepared, "m2", "/bin/sh", "-c", "true"), nil)
	if failed := expect[*builderproto.Failed](f); failed.Code != "draining" {
		t.Fatalf("a command after the notice = %#v", failed)
	}
}

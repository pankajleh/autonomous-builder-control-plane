//go:build linux

package run_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/activity"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builder"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/domain"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
)

// The two-process half (docs/plans/builder-pool-protocol.md §9.3): the real abcp binary runs `abcp builder` as a
// second process, in a mount namespace of its own (bwrap --dev-bind / / with its own builds root), as another user when
// the test is root, against serve's pool over real TLS on 127.0.0.1. Its builds start their walls inside it.

func requireRealBwrap(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bubblewrap is not installed")
	}
	path, _ = filepath.EvalSymlinks(path)
	if exec.Command(path, "--dev-bind", "/", "/", "--", path, "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib",
		"--symlink", "usr/lib64", "/lib64", "--proc", "/proc", "--dev", "/dev", "--", "/usr/bin/true").Run() != nil {
		t.Skip("bubblewrap cannot start a wall inside a mount namespace here")
	}
	return path
}

// buildAbcp builds the abcp binary the builder process runs.
func buildAbcp(t *testing.T, dir string) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("the go tool is not here to build abcp")
	}
	binary := filepath.Join(dir, "abcp")
	build := exec.Command(goTool, "build", "-o", binary, "github.com/pankajleh/autonomous-builder-control-plane/cmd/abcp")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build abcp: %v\n%s", err, output)
	}
	os.Chmod(binary, 0o755)
	return binary
}

// openTo lets another user reach path: every folder above it, up to /tmp, can be searched.
func openTo(path string) {
	for dir := filepath.Dir(path); dir != "/" && dir != "/tmp" && dir != os.TempDir(); dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			os.Chmod(dir, info.Mode().Perm()|0o055)
		}
	}
}

func digestOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type builderProcess struct {
	command *exec.Cmd
	log     *syncBuffer
	exited  chan int
}

// canaryScript is the one Ralphex every run of the test shares, as builders share one: a run whose folder is named
// run-sleep-* waits to be stopped; any other reports what its wall shows it, by label only, so the report from a
// builder's wall and from a local one can be compared line for line. f's paths are the canaries.
func canaryScript(f *runctl.DispatchFixture, extra []string) string {
	blocked := []string{
		"secrets " + filepath.Join(f.Root, "runtime", "secrets"),
		"other-run " + filepath.Join(f.Builds, "admission-other"),
		"product-git " + filepath.Join(f.Repository(), ".git", "HEAD"),
		"wall-file " + f.WallFile,
		"evidence " + f.Evidence(),
		"docker /var/run/docker.sock",
		"docker-run /run/docker.sock",
		"home-codex " + filepath.Join(f.Home, ".codex"),
		"home-ssh " + filepath.Join(f.Home, ".ssh"),
	}
	blocked = append(blocked, extra...)
	var checks strings.Builder
	checks.WriteString("commits() {" + committingEngine + "}\n")
	checks.WriteString("case \"$PWD\" in */run-sleep-*/repo) echo ready; exec sleep 60 ;; */run-commits-*/repo) commits \"$@\"; exit $? ;; esac\n")
	for _, entry := range blocked {
		label, path, _ := strings.Cut(entry, " ")
		fmt.Fprintf(&checks, "if [ -e %q ] || [ -L %q ]; then echo 'OPEN %s'; else echo 'BLOCKED %s'; fi\n", path, path, label, label)
	}
	return engineScript(checks.String() + fmt.Sprintf(`
if [ -e "/run/user/$(id -u)" ]; then echo 'OPEN user-systemd'; else echo 'BLOCKED user-systemd'; fi
if (echo x > %q/write-attempt) 2>/dev/null; then echo 'OPEN read-path-write'; else echo 'BLOCKED read-path-write'; fi
[ "$HOME" = %q ] && touch "$HOME/own-home" && echo 'OWN home'
touch /tmp/own-tmp && echo 'OWN tmp'
touch "$PWD/own-repository" && echo 'OWN repository' && rm -f "$PWD/own-repository"
grep -q 'earlier version' %q/index.html && echo 'OWN read-path'
mkdir -p "$CODEX_HOME/sessions/2026/11/29" && echo '{}' > "$CODEX_HOME/sessions/2026/11/29/rollout.jsonl" && echo 'OWN sessions'
[ "$(ls /proc | grep -c '^[0-9]')" -lt 10 ] && echo 'OWN pid-namespace'
fds=$(ls /proc/self/fd | tr '\n' ' ')
if [ "$fds" = "0 1 2 3 " ]; then echo 'BLOCKED inherited-files'; else echo "OPEN inherited-files $fds"; fi
`, f.ReadPath, f.Home, f.ReadPath))
}

// shareRalphex writes script as f's Ralphex and answers the edit that makes another run use it. The wall file's
// canary is left absent: on a builder it must be (one that exists refuses the builder).
func shareRalphex(t *testing.T, f *runctl.DispatchFixture, script string) func(*authority.Manifest) {
	t.Helper()
	os.MkdirAll(f.Evidence(), 0o700)
	writePrivate(t, f.Ralphex, script, 0o700)
	sum := digestOf(t, f.Ralphex)
	return func(m *authority.Manifest) { m.Ralphex.BinaryPath, m.Ralphex.BinarySHA256 = f.Ralphex, sum }
}

func reportOf(t *testing.T, result runctl.Result) []string {
	t.Helper()
	data, err := os.ReadFile(result.Ralphex.StdoutRef.URI)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "OPEN ") || strings.HasPrefix(line, "BLOCKED ") || strings.HasPrefix(line, "OWN ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestARealBuilderProcessRunsTheEngineInItsWallAsALocalWallDoes(t *testing.T) {
	bwrap := requireRealBwrap(t)
	bin := buildAbcp(t, shortTemp(t, "abcp-bin"))
	t.Setenv("PATH", "/usr/bin:/bin")
	// The builder's runtime folder is tmpfs, as abcp builder requires.
	bRun := filepath.Join(shmDir(t), "b-run")
	os.Chmod(filepath.Dir(bRun), 0o755)
	builderPaths := func(f *runctl.DispatchFixture, runtime string) []string {
		return []string{"builder-runtime " + runtime, "builder-state " + filepath.Join(f.Root, "b-state"), "builder-credential " + filepath.Join(runtime, "pool.credential")}
	}
	base := runctl.NewDispatchFixture(t, bwrap, "#!/bin/sh\nexit 0\n", nil)
	shared := shareRalphex(t, base, canaryScript(base, builderPaths(base, bRun)))
	remote := base.Another(t, "run-remote", "", shared)
	// The same script in a local wall, for its report.
	localBase := runctl.NewDispatchFixture(t, bwrap, "#!/bin/sh\nexit 0\n", nil)
	local := localBase.Another(t, "run-local", "", shareRalphex(t, localBase, canaryScript(localBase, builderPaths(localBase, filepath.Join(localBase.Root, "b-run")))))

	openTo(bin)
	uid := os.Getuid()
	if uid == 0 {
		uid = 1000
	}
	// The builder's files, as root's boot script leaves them, and its own builds root bound over the wall's.
	bBuilds, bState := filepath.Join(base.Root, "b-builds"), filepath.Join(base.Root, "b-state")
	for _, dir := range []string{bBuilds, bRun, bState} {
		os.MkdirAll(dir, 0o700)
	}
	wallData, _ := os.ReadFile(base.WallFile)
	builderWall := filepath.Join(bState, "build-wall.json")
	writePrivate(t, builderWall, string(wallData), 0o600)
	writePrivate(t, filepath.Join(bRun, "pool.credential"), poolCredential+"\n", 0o400)
	writePrivate(t, filepath.Join(bRun, "instance.json"), `{"schema_version":1,"instance_id":"i-0123456789abcdef0","private_ip":"127.0.0.1","market":"on-demand"}`, 0o644)
	facts, err := builder.ReadFacts(context.Background(), base.Wall, []string{base.Ralphex})
	if err != nil {
		t.Fatal(err)
	}
	facts.AbcpSHA256 = digestOf(t, bin)
	manifest := filepath.Join(base.Root, "sync-manifest.json")
	writePrivate(t, manifest, fmt.Sprintf(`{"schema_version":1,"packed_at":"2026-11-29T10:00:00Z","wall_file_sha256":%q,"folders":[],`+
		`"files":[{"path":%q,"role":"ralphex","sha256":%q},{"path":%q,"role":"abcp","sha256":%q}]}`,
		base.Wall.SHA256(), base.Ralphex, facts.Ralphex[0].SHA256, bin, facts.AbcpSHA256), 0o644)
	for _, path := range []string{base.Home, filepath.Join(base.Home, ".nvm"), bBuilds, bRun, bState, builderWall, filepath.Join(bRun, "pool.credential"), filepath.Join(bRun, "instance.json")} {
		os.Chown(path, uid, uid)
	}
	for _, path := range []string{base.Ralphex, builderWall, filepath.Join(base.Root, "runtime", "builds"), filepath.Join(base.Root, "vendor", "node", "x"),
		filepath.Join(base.Root, "vendor", "versions", "x"), filepath.Join(base.Root, "vendor", "brands", "x"), manifest} {
		openTo(path)
	}
	os.Chmod(base.Ralphex, 0o755)
	// The builder's own folders stay private to it.
	for _, dir := range []string{bBuilds, bRun, bState} {
		os.Chmod(dir, 0o700)
	}
	// serve's pool over real TLS, dispatch on (as PR 3's will be).
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	pin, _ := builderproto.KeySHA256(key.Public())
	peers, _ := builderproto.AllowedPeers([]string{"127.0.0.0/8"})
	serveRoot := shortTemp(t, "bpp")
	listen := freeLoopback(t)
	serveLog := &syncBuffer{}
	server, err := builderpool.Start(context.Background(), builderpool.Config{
		Pool: builderpool.Pool{File: builderpool.PoolFileV1{SchemaVersion: 1, Listen: listen, AllowedPeers: []string{"127.0.0.0/8"}, MaxBuilders: 2, SlotsPerBuilder: 2,
			Lanes: []string{"codex-api"}, SyncManifestFile: manifest}, Key: key, KeySHA256: pin, Credentials: [][]byte{[]byte(poolCredential)}, Peers: peers},
		Root: filepath.Join(serveRoot, builderpool.FolderName), Dispatch: true, Log: serveLog,
		Facts:      func(context.Context) (builderproto.Facts, error) { return facts, nil },
		OwnerCheck: func(string, string, int) error { return nil },
		Timing:     builderpool.Timing{Hello: 10 * time.Second, Heartbeat: time.Second, LostAfter: 3 * time.Second, FactsEvery: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	startBuilder := func() *builderProcess {
		command := exec.Command(bwrap, "--dev-bind", "/", "/", "--bind", bBuilds, base.Builds, "--die-with-parent", "--",
			bin, "builder", "--controller", listen, "--server-key-sha256", pin, "--credential-file", filepath.Join(bRun, "pool.credential"),
			"--instance-file", filepath.Join(bRun, "instance.json"), "--wall-file", builderWall, "--sync-manifest-file", manifest,
			"--slots", "2", "--ralphex", base.Ralphex, "--runtime-dir", bRun, "--state-dir", bState)
		command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + base.Home}
		command.Dir = "/"
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if os.Getuid() == 0 {
			command.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}
		}
		p := &builderProcess{command: command, log: &syncBuffer{}, exited: make(chan int, 1)}
		command.Stdout, command.Stderr = p.log, p.log
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			command.Wait()
			p.exited <- command.ProcessState.ExitCode()
		}()
		t.Cleanup(func() { syscall.Kill(-command.Process.Pid, syscall.SIGKILL) })
		waitFor(t, func() bool { return len(server.Builders()) == 1 }, func() string { return serveLog.String() + "\nbuilder:\n" + p.log.String() })
		return p
	}
	process := startBuilder()
	client, err := builderpool.NewClient(builderpool.SocketPath(serveRoot), strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	// Another run's folder on the builder, made after the builder started, as a canary.
	os.MkdirAll(filepath.Join(bBuilds, "admission-other"), 0o700)
	os.MkdirAll(filepath.Join(local.Builds, "admission-other"), 0o700)

	release := runctl.HoldRunSlots(t, remote.Repository())
	runner := remote.Runner(t)
	if err := runner.SetBuilderDispatch(client); err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background())
	release()
	// The canary engine commits nothing: brought back, the run goes on to acceptance here, which finds no commit, as
	// the local run's does.
	if result.State != domain.StateFailed || !strings.Contains(result.FailureReason, "did not advance") || result.Ralphex.Outcome != "succeeded" {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("remote run = %s %q %v\n%s\nserve:\n%s\nbuilder:\n%s", result.State, result.FailureReason, err, stderr, serveLog, process.log)
	}
	remoteReport := reportOf(t, result)
	// The local run's engine commits nothing, so its acceptance fails; its report is what is compared.
	localResult, err := local.Runner(t).Run(context.Background())
	if localResult.Ralphex.Outcome != "succeeded" {
		t.Fatalf("local run = %s %s %v", localResult.State, localResult.Ralphex.Outcome, err)
	}
	localReport := reportOf(t, localResult)
	if strings.Join(remoteReport, "\n") != strings.Join(localReport, "\n") || len(remoteReport) < 15 {
		t.Fatalf("the builder's wall reports\n%s\nand a local wall\n%s", strings.Join(remoteReport, "\n"), strings.Join(localReport, "\n"))
	}
	for _, line := range remoteReport {
		if strings.HasPrefix(line, "OPEN ") {
			t.Errorf("the builder's wall shows what it must not: %s", line)
		}
	}
	waitFor(t, func() bool {
		entries, _ := os.ReadDir(bBuilds)
		return len(entries) == 1
	}, func() string { return process.log.String() })

	// A build that commits on the builder: its branch comes back fast-forward into the product repository as it moves
	// and at its end, its progress file grows here by appends with one identity, its session log appears in the
	// meter's folder, and its worktree report is written here and read by the collector; the run is accepted here.
	commits := base.Another(t, "run-commits-1", "", shared)
	folder := commits.Wall.RunFolder(commits.RunID())
	progress := filepath.Join(folder, "repo", ".ralphex", "progress", "progress-plan.txt")
	release = runctl.HoldRunSlots(t, commits.Repository())
	runner = commits.Runner(t)
	runner.SetBuilderDispatch(client)
	committed := make(chan runctl.Result, 1)
	go func() {
		result, _ := runner.Run(context.Background())
		committed <- result
	}()
	var identity uint64
	waitFor(t, func() bool {
		identity = fileInode(progress)
		out, _ := exec.Command("git", "-C", commits.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture").Output()
		return identity != 0 && strings.Contains(string(out), "build: one")
	}, func() string { return serveLog.String() + "\nbuilder:\n" + process.log.String() })
	result = <-committed
	release()
	if !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("a committing run on the builder = %s %q\n%s\nbuilder:\n%s", result.State, result.FailureReason, stderr, process.log)
	}
	head := runGitOut(t, commits.Repository(), "rev-parse", "refs/heads/abcp/run-fixture")
	if log := runGitOut(t, commits.Repository(), "log", "--format=%s", "-2", head); log != "build: two\nbuild: one" {
		t.Fatalf("the product repository's branch: %q", log)
	}
	if data, _ := os.ReadFile(progress); string(data) != "# Ralphex progress plan.md\nstarted\ntask 1 done\ntask 2 done\n" || fileInode(progress) != identity {
		t.Fatalf("the mirrored progress = %q (identity kept: %t)", data, fileInode(progress) == identity)
	}
	if data, _ := os.ReadFile(filepath.Join(commits.LaneHome, "sessions", "runs", commits.RunID(), "2026", "11", "29", "rollout-1.jsonl")); string(data) != "{\"turn\":1}\n" {
		t.Fatalf("the mirrored session log = %q", data)
	}
	worktree := filepath.Join(folder, "repo", ".ralphex", "worktrees", "abcp", "run-fixture")
	scope := activity.Scope{RunID: commits.RunID(), Repository: commits.Repository(), RunFolder: folder, RunRepository: filepath.Join(folder, "repo"),
		Branch: "abcp/run-fixture", OnBuilder: true}
	if path, err := activity.WorktreePath(context.Background(), scope); err != nil || path != worktree {
		data, _ := os.ReadFile(filepath.Join(folder, builderproto.WorktreeFileName))
		t.Fatalf("the collector reads the builder's worktree as %q %v\n%s", path, err, data)
	}
	if info, err := os.Stat(filepath.Join(folder, builderproto.WorktreeFileName)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the worktree report: %v", err)
	}
	waitFor(t, func() bool {
		entries, _ := os.ReadDir(bBuilds)
		return len(entries) == 1
	}, func() string { return process.log.String() })

	// A cancel: the run ends CANCELLED and the builder removes the folder.
	cancelled := base.Another(t, "run-sleep-cancel", "", shared)
	release = runctl.HoldRunSlots(t, cancelled.Repository())
	runner = cancelled.Runner(t)
	runner.SetBuilderDispatch(client)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan runctl.Result, 1)
	go func() {
		result, _ := runner.Run(ctx)
		done <- result
	}()
	waitImplementing(t, cancelled, serveLog)
	cancel()
	if result := <-done; result.State != domain.StateCancelled {
		t.Fatalf("a cancelled run on a builder = %s", result.State)
	}
	release()

	// kill -9 of the builder mid-command: the run sees builder_lost within the lost-after time, and the builder, started
	// again, removes the folder it left.
	killed := base.Another(t, "run-sleep-killed", "", shared)
	release = runctl.HoldRunSlots(t, killed.Repository())
	defer release()
	runner = killed.Runner(t)
	runner.SetBuilderDispatch(client)
	lost := make(chan error, 1)
	go func() {
		_, err := runner.Run(context.Background())
		lost <- err
	}()
	waitImplementing(t, killed, serveLog)
	if _, err := os.Lstat(filepath.Join(bBuilds, "run-sleep-killed")); err != nil {
		t.Fatalf("the builder made no folder for the run: %v", err)
	}
	syscall.Kill(-process.command.Process.Pid, syscall.SIGKILL)
	select {
	case err := <-lost:
		if !strings.Contains(fmt.Sprint(err), "builder_lost") || lastTransition(t, killed.Events(t)).Payload["reason"] != runctl.ReasonBuilderLost {
			t.Fatalf("a killed builder's run = %v %v", err, lastTransition(t, killed.Events(t)).Payload)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the run did not see its builder lost")
	}
	<-process.exited
	os.RemoveAll(filepath.Join(bBuilds, "admission-other"))
	waitFor(t, func() bool { return len(server.Builders()) == 0 }, serveLog.String)
	again := startBuilder()
	if _, err := os.Lstat(filepath.Join(bBuilds, "run-sleep-killed")); !os.IsNotExist(err) {
		t.Fatalf("the builder started again left the killed run's folder:\n%s", again.log)
	}
	if !strings.Contains(again.log.String(), "abcp builder removed 1 folders it left") {
		t.Fatalf("builder:\n%s", again.log)
	}
}

func waitImplementing(t *testing.T, f *runctl.DispatchFixture, log *syncBuffer) {
	t.Helper()
	waitFor(t, func() bool {
		for _, event := range f.Events(t) {
			if event.StateTo == domain.StateImplementing {
				return true
			}
		}
		return false
	}, log.String)
	time.Sleep(300 * time.Millisecond)
}

func freeLoopback(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

// realPool is serve's pool over real TLS on 127.0.0.1 and the real abcp builder processes registered with it (PR 4):
// each in a mount namespace of its own, its own builds root bound over the wall's, its own runtime and state folders.
type realPool struct {
	t                     *testing.T
	bwrap, bin            string
	base                  *runctl.DispatchFixture
	server                *builderpool.Server
	serveLog              *syncBuffer
	client                *builderpool.Client
	listen, pin, manifest string
	uid                   int
	builders              map[string]*realBuilder
}

// realBuilder is one abcp builder process and its folders.
type realBuilder struct {
	*builderProcess
	instance, builds, runtime, state, wall string
}

func startRealPool(t *testing.T, script string) *realPool {
	t.Helper()
	return startRealPoolWith(t, script, nil)
}

// startRealPoolWith is startRealPool with a last change to serve's pool.
func startRealPoolWith(t *testing.T, script string, edit func(*builderpool.Config)) *realPool {
	t.Helper()
	bwrap := requireRealBwrap(t)
	bin := buildAbcp(t, shortTemp(t, "abcp-bin"))
	t.Setenv("PATH", "/usr/bin:/bin")
	base := runctl.NewDispatchFixture(t, bwrap, "#!/bin/sh\nexit 0\n", nil)
	shareRalphex(t, base, script)
	openTo(bin)
	p := &realPool{t: t, bwrap: bwrap, bin: bin, base: base, uid: os.Getuid(), builders: map[string]*realBuilder{}}
	if p.uid == 0 {
		p.uid = 1000
	}
	facts, err := builder.ReadFacts(context.Background(), base.Wall, []string{base.Ralphex})
	if err != nil {
		t.Fatal(err)
	}
	facts.AbcpSHA256 = digestOf(t, bin)
	p.manifest = filepath.Join(base.Root, "sync-manifest.json")
	writePrivate(t, p.manifest, fmt.Sprintf(`{"schema_version":1,"packed_at":"2026-11-29T10:00:00Z","wall_file_sha256":%q,"folders":[],`+
		`"files":[{"path":%q,"role":"ralphex","sha256":%q},{"path":%q,"role":"abcp","sha256":%q}]}`,
		base.Wall.SHA256(), base.Ralphex, facts.Ralphex[0].SHA256, bin, facts.AbcpSHA256), 0o644)
	for _, path := range []string{base.Home, filepath.Join(base.Home, ".nvm")} {
		os.Chown(path, p.uid, p.uid)
	}
	for _, path := range []string{base.Ralphex, filepath.Join(base.Root, "runtime", "builds"), filepath.Join(base.Root, "vendor", "node", "x"),
		filepath.Join(base.Root, "vendor", "versions", "x"), filepath.Join(base.Root, "vendor", "brands", "x"), p.manifest} {
		openTo(path)
	}
	os.Chmod(base.Ralphex, 0o755)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	p.pin, _ = builderproto.KeySHA256(key.Public())
	peers, _ := builderproto.AllowedPeers([]string{"127.0.0.0/8"})
	serveRoot := shortTemp(t, "bpp")
	p.listen = freeLoopback(t)
	p.serveLog = &syncBuffer{}
	config := builderpool.Config{
		Pool: builderpool.Pool{File: builderpool.PoolFileV1{SchemaVersion: 1, Listen: p.listen, AllowedPeers: []string{"127.0.0.0/8"}, MaxBuilders: 3, SlotsPerBuilder: 2,
			Lanes: []string{"codex-api"}, SyncManifestFile: p.manifest}, Key: key, KeySHA256: p.pin, Credentials: [][]byte{[]byte(poolCredential)}, Peers: peers},
		Root: filepath.Join(serveRoot, builderpool.FolderName), Dispatch: true, Log: p.serveLog,
		Facts:      func(context.Context) (builderproto.Facts, error) { return facts, nil },
		OwnerCheck: func(string, string, int) error { return nil },
		Timing:     builderpool.Timing{Hello: 10 * time.Second, Heartbeat: time.Second, LostAfter: 3 * time.Second, FactsEvery: time.Hour},
	}
	if edit != nil {
		edit(&config)
	}
	p.server, err = builderpool.Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.server.Close() })
	if p.client, err = builderpool.NewClient(builderpool.SocketPath(serveRoot), strings.Repeat("1", 64)); err != nil {
		t.Fatal(err)
	}
	return p
}

// start starts (or starts again) the abcp builder of instance, and waits until it is registered.
func (p *realPool) start(instance string) *realBuilder {
	t := p.t
	t.Helper()
	b := p.builders[instance]
	if b == nil {
		b = &realBuilder{instance: instance, builds: filepath.Join(p.base.Root, "b-"+instance+"-builds"), runtime: filepath.Join(shmDir(t), "run"),
			state: filepath.Join(p.base.Root, "b-"+instance+"-state")}
		os.Chmod(filepath.Dir(b.runtime), 0o755)
		for _, dir := range []string{b.builds, b.runtime, b.state} {
			os.MkdirAll(dir, 0o700)
		}
		wallData, _ := os.ReadFile(p.base.WallFile)
		b.wall = filepath.Join(b.state, "build-wall.json")
		writePrivate(t, b.wall, string(wallData), 0o600)
		writePrivate(t, filepath.Join(b.runtime, "pool.credential"), poolCredential+"\n", 0o400)
		writePrivate(t, filepath.Join(b.runtime, "instance.json"), `{"schema_version":1,"instance_id":"`+instance+`","private_ip":"127.0.0.1","market":"spot"}`, 0o644)
		for _, path := range []string{b.builds, b.runtime, b.state, b.wall, filepath.Join(b.runtime, "pool.credential"), filepath.Join(b.runtime, "instance.json")} {
			os.Chown(path, p.uid, p.uid)
		}
		openTo(b.wall)
		for _, dir := range []string{b.builds, b.runtime, b.state} {
			os.Chmod(dir, 0o700)
		}
		p.builders[instance] = b
	}
	command := exec.Command(p.bwrap, "--dev-bind", "/", "/", "--bind", b.builds, p.base.Builds, "--die-with-parent", "--",
		p.bin, "builder", "--controller", p.listen, "--server-key-sha256", p.pin, "--credential-file", filepath.Join(b.runtime, "pool.credential"),
		"--instance-file", filepath.Join(b.runtime, "instance.json"), "--wall-file", b.wall, "--sync-manifest-file", p.manifest,
		"--slots", "2", "--ralphex", p.base.Ralphex, "--runtime-dir", b.runtime, "--state-dir", b.state)
	command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + p.base.Home}
	command.Dir = "/"
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if os.Getuid() == 0 {
		command.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(p.uid), Gid: uint32(p.uid)}
	}
	b.builderProcess = &builderProcess{command: command, log: &syncBuffer{}, exited: make(chan int, 1)}
	command.Stdout, command.Stderr = b.log, b.log
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	process := b.builderProcess
	go func() {
		command.Wait()
		process.exited <- command.ProcessState.ExitCode()
	}()
	t.Cleanup(func() { syscall.Kill(-command.Process.Pid, syscall.SIGKILL) })
	waitFor(t, func() bool {
		for _, registered := range p.server.Builders() {
			if registered.InstanceID == instance {
				return true
			}
		}
		return false
	}, func() string { return p.serveLog.String() + "\nbuilder:\n" + b.log.String() })
	return b
}

// kill kills the builder's process group, as kill -9 would, and waits until serve has lost it.
func (p *realPool) kill(b *realBuilder) {
	p.t.Helper()
	syscall.Kill(-b.command.Process.Pid, syscall.SIGKILL)
	<-b.exited
	waitFor(p.t, func() bool {
		for _, registered := range p.server.Builders() {
			if registered.InstanceID == b.instance {
				return false
			}
		}
		return true
	}, p.serveLog.String)
}

// run starts a run of the shared Ralphex on the pool, its local slots held so it goes to a builder.
func (p *realPool) run(f *runctl.DispatchFixture, resume func(*runctl.Runner) (runctl.Result, error)) chan runctl.Result {
	p.t.Helper()
	release := runctl.HoldRunSlots(p.t, f.Repository())
	runner := f.Runner(p.t)
	if err := runner.SetBuilderDispatch(p.client); err != nil {
		p.t.Fatal(err)
	}
	done := make(chan runctl.Result, 1)
	go func() {
		defer release()
		var result runctl.Result
		if resume != nil {
			result, _ = resume(runner)
		} else {
			result, _ = runner.Run(context.Background())
		}
		done <- result
	}()
	return done
}

func (p *realPool) wait(done chan runctl.Result, f *runctl.DispatchFixture) runctl.Result {
	p.t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(3 * time.Minute):
		p.t.Fatalf("the run did not end:\n%s", p.serveLog)
	}
	return runctl.Result{}
}

func (p *realPool) builderOf(f *runctl.DispatchFixture, start int) *realBuilder {
	p.t.Helper()
	var instance string
	waitFor(p.t, func() bool {
		starts := startsOf(f.Events(p.t))
		if len(starts) < start {
			return false
		}
		instance, _ = runsOn(starts[start-1])["instance_id"].(string)
		return instance != ""
	}, p.serveLog.String)
	return p.builders[instance]
}

// recoveryScript is the Ralphex every run of the PR 4 two-process test shares, by its folder's name: a first start that
// is lost works on until it is killed; one that moves works on until its builder's machine goes; one that pauses asks
// for a person. Each start that goes on with its run checks its branch and progress came with it, and finishes.
func recoveryScript() string {
	return engineScript(`
lost() {` + resumingEngine("echo waiting; exec sleep 60") + `}
pause() {` + resumingEngine("echo 'human decision required: authority is unavailable' >&2; exit 17") + `}
case "$PWD" in
	*/run-lost-*/repo|*/run-move-*/repo) lost "$@"; exit $? ;;
	*/run-pause-*/repo) pause "$@"; exit $? ;;
esac
exit 64`)
}

func (p *realPool) accepted(result runctl.Result, f *runctl.DispatchFixture, what string) {
	p.t.Helper()
	if !result.Accepted() {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		var logs strings.Builder
		for name, b := range p.builders {
			fmt.Fprintf(&logs, "\nbuilder %s:\n%s", name, b.log)
		}
		p.t.Fatalf("%s = %s %q\n%s\nserve:\n%s%s", what, result.State, result.FailureReason, stderr, p.serveLog, logs.String())
	}
	if log := runGitOut(p.t, f.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture"); !strings.HasPrefix(log, "build: two\nadd execution plan\nbuild: one\nadd execution plan") {
		p.t.Fatalf("%s: the product repository's branch:\n%s", what, log)
	}
	progress := filepath.Join(f.Wall.RunFolder(f.RunID()), "repo", ".ralphex", "progress", "progress-plan.txt")
	if data, _ := os.ReadFile(progress); string(data) != "# Ralphex progress plan.md\nstarted\ntask 1 done\nresumed\ntask 2 done\n" {
		p.t.Fatalf("%s: the mirrored progress = %q", what, data)
	}
}

// PR 4 with real builders: the real abcp builder binary, its walls inside its own mount namespace, over TLS.
//   - a builder killed mid-run (kill -9): the run goes on, in the same abcp run, on the second builder, from the branch
//     and progress that came back, intact;
//   - Spot's notice: the builder stops the engine once its last bundle and progress came back, and the run goes on on
//     the other builder with nothing lost and no loss counted; the builder drains to 0;
//   - a pause for a person: its slot given back, nothing left on its builder; its resume is dispatched to another
//     builder, with a plan copy of its own, from the branch and progress that came back.
func TestRealBuildersRecoverALostBuilderASpotNoticeAndAPause(t *testing.T) {
	p := startRealPool(t, recoveryScript())
	first := p.start("i-0123456789abcdef0")
	second := p.start("i-0fedcba9876543210")
	edit := func(m *authority.Manifest) {
		recoverable(m)
		m.Ralphex.BinaryPath, m.Ralphex.BinarySHA256 = p.base.Ralphex, digestOf(t, p.base.Ralphex)
	}

	// A builder killed mid-run.
	lost := p.base.Another(t, "run-lost-1", "", edit)
	done := p.run(lost, nil)
	ran := p.builderOf(lost, 1)
	waitFor(t, func() bool {
		out, _ := exec.Command("git", "-C", lost.Repository(), "log", "--format=%s", "refs/heads/abcp/run-fixture").Output()
		data, _ := os.ReadFile(filepath.Join(lost.Wall.RunFolder(lost.RunID()), "repo", ".ralphex", "progress", "progress-plan.txt"))
		return strings.Contains(string(out), "build: one") && strings.Contains(string(data), "task 1 done")
	}, p.serveLog.String)
	p.kill(ran)
	result := p.wait(done, lost)
	p.accepted(result, lost, "a run whose builder was killed")
	if other := p.builderOf(lost, 2); other == ran || !strings.Contains(p.serveLog.String(), "abcp builder pool recovery starting run=run-lost-1 reason=builder_lost attempt=2 losses=1 of 2") {
		t.Fatalf("the recovery ran on %v:\n%s", other, p.serveLog)
	}
	p.start(ran.instance)

	// Spot's notice.
	moved := p.base.Another(t, "run-move-1", "", edit)
	done = p.run(moved, nil)
	ran = p.builderOf(moved, 1)
	onBuilder := filepath.Join(ran.builds, moved.RunID(), "repo", ".ralphex", "progress", "progress-plan.txt")
	waitFor(t, func() bool {
		data, _ := os.ReadFile(onBuilder)
		return strings.Contains(string(data), "task 1 done")
	}, ran.log.String)
	// Root's helper writes it; the builder's own user owns it here, since root is no user in the builder's namespace.
	writeNotice(t, ran.runtime, "spot_interruption", time.Now().Add(2*time.Minute), p.uid)
	result = p.wait(done, moved)
	p.accepted(result, moved, "a run moved off a Spot notice")
	if other := p.builderOf(moved, 2); other == ran {
		t.Fatal("the moved run went back to its draining builder")
	}
	for _, line := range []string{"abcp builder pool dispatch moved run=run-move-1 instance=" + ran.instance + " slot=0 reason=spot_interruption",
		"abcp builder pool recovery starting run=run-move-1 reason=draining attempt=2 losses=0 of 2"} {
		if strings.Count(p.serveLog.String(), line) != 1 {
			t.Fatalf("%q:\n%s", line, p.serveLog)
		}
	}
	if facts := runctl.InterruptionOf(moved.Events(t)); facts.BuilderLosses != 0 {
		t.Fatalf("the move counted as a loss: %+v", facts)
	}
	waitFor(t, func() bool { return strings.Contains(ran.log.String(), "abcp builder drained") }, ran.log.String)
	var state builder.StateV1
	if data, err := os.ReadFile(filepath.Join(ran.runtime, "state.json")); err != nil || json.Unmarshal(data, &state) != nil || !state.Draining || state.Dispatches != 0 {
		t.Fatalf("the drained builder's state = %s %v", data, err)
	}
	draining := ran

	// A pause for a person: on the builder not draining.
	paused := p.base.Another(t, "run-pause-1", "", edit)
	done = p.run(paused, nil)
	result = p.wait(done, paused)
	if result.State != domain.StateHumanDecisionRequired {
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("the paused run = %s %q\n%s\nserve:\n%s", result.State, result.FailureReason, stderr, p.serveLog)
	}
	ran = p.builderOf(paused, 1)
	if ran == draining || strings.Count(p.serveLog.String(), "abcp builder pool slot given back run=run-pause-1 instance="+ran.instance) != 1 {
		t.Fatalf("the paused run's slot on %s:\n%s", ran.instance, p.serveLog)
	}
	waitFor(t, func() bool {
		_, err := os.Lstat(filepath.Join(ran.builds, paused.RunID()))
		return os.IsNotExist(err)
	}, ran.log.String)
	// Elsewhere: its builder goes, and the drained one comes back without its notice.
	p.kill(ran)
	p.kill(draining)
	os.Remove(filepath.Join(draining.runtime, "notice.json"))
	p.start(draining.instance)
	paused.RecordDecision(t, "proceed")
	done = p.run(paused, func(r *runctl.Runner) (runctl.Result, error) { return r.RunResume(context.Background()) })
	result = p.wait(done, paused)
	p.accepted(result, paused, "a paused run's resume")
	if other := p.builderOf(paused, 2); other == ran || other.instance != draining.instance {
		t.Fatalf("the resume ran on %v", other)
	}
	_ = first
	_ = second
}

// PR 5 with a real builder: the real abcp builder binary runs a run's acceptance command in a bubblewrap wall of the
// acceptance's own, apart from the engine's: in the acceptance's checkout beside the run's folder, with the build's
// work there; the run's folder, its engine's sign-in, its Ralphex settings and the lane's key not in it; and the tool
// folders read-only, as in the engine's wall: a write into one (as pnpm writing its shared store) fails inside the
// wall, and the shared folder stays as it was. The run is accepted from it.
func TestARealBuilderRunsAnAcceptanceCommandInAWallOfItsOwn(t *testing.T) {
	p := startRealPool(t, engineScript(committingEngine))
	b := p.start("i-0123456789abcdef0")
	tools := filepath.Join(p.base.Home, ".nvm")
	runFolder := p.base.Wall.RunFolder("run-accept-real")
	check := fmt.Sprintf(`case "$PWD" in %[1]s/.accept-*/checkout) ;; *) echo "not in the acceptance's checkout: $PWD" >&2; exit 11 ;; esac
test -f two.txt || exit 12
for shown in %[2]s %[2]s/engine-home %[2]s/engine-home/auth.json; do
  if [ -e "$shown" ]; then echo "OPEN $shown" >&2; exit 13; fi
done
if ls -d /tmp/abcp-ralphex-config-* >/dev/null 2>&1; then echo 'OPEN ralphex-settings' >&2; exit 14; fi
if env | grep -q -e OPENAI_API_KEY -e CODEX_HOME -e %[3]s; then echo 'OPEN engine-key' >&2; exit 15; fi
if (echo written > %[4]s/store-index) 2>/dev/null; then echo 'OPEN tool-write' >&2; exit 16; fi
echo 'BLOCKED tool-write'
echo "ACCEPTED in $PWD"`, p.base.Builds, runFolder, runctl.LaneKeyForTests, tools)
	toolsBefore := listing(t, tools)
	edit := func(m *authority.Manifest) {
		m.Ralphex.BinaryPath, m.Ralphex.BinarySHA256 = p.base.Ralphex, digestOf(t, p.base.Ralphex)
		m.Acceptance = []authority.AcceptanceCommand{{Name: "on-the-builder", Class: "unit", Required: true, Timeout: "1m", Argv: []string{"/usr/bin/sh", "-c", check}}}
	}
	f := p.base.Another(t, "run-accept-real", "", edit)
	release := runctl.HoldRunSlots(t, f.Repository())
	defer release()
	runner := f.Runner(t)
	if err := runner.SetBuilderDispatch(p.client); err != nil {
		t.Fatal(err)
	}
	if err := runner.SetBuilderAcceptance(); err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(context.Background())
	if err != nil || !result.Accepted() {
		var words string
		for _, command := range result.Acceptance.Commands() {
			stderr, _ := os.ReadFile(command.Process.StderrRef.URI)
			words += string(stderr)
		}
		t.Fatalf("a run accepted on a real builder = %s %q %v\n%s\nserve:\n%s\nbuilder:\n%s", result.State, result.FailureReason, err, words, p.serveLog, b.log)
	}
	commands := result.Acceptance.Commands()
	stdout, _ := os.ReadFile(commands[0].Process.StdoutRef.URI)
	if !strings.HasPrefix(string(stdout), "BLOCKED tool-write\nACCEPTED in "+filepath.Join(p.base.Builds, ".accept-")) ||
		!strings.HasSuffix(strings.TrimSpace(string(stdout)), "/checkout") || commands[0].Process.Argv[0] != p.bwrap {
		t.Fatalf("the acceptance ran as %q: %s", commands[0].Process.Argv, stdout)
	}
	if !strings.Contains(b.log.String(), "accepting run=run-accept-real phase=accept") {
		t.Fatalf("builder:\n%s", b.log)
	}
	// The shared tool folder was never written: it is read-only in the acceptance's wall.
	if _, err := os.Lstat(filepath.Join(tools, "store-index")); !os.IsNotExist(err) {
		t.Fatalf("the acceptance wrote the shared tool folder: %v", err)
	}
	if after := listing(t, tools); after != toolsBefore {
		t.Fatalf("the shared tool folder changed:\nbefore %s\nafter %s", toolsBefore, after)
	}
	waitFor(t, func() bool {
		entries, _ := os.ReadDir(b.builds)
		return len(entries) == 0
	}, b.log.String)
}

// PR 6 with a real builder (Stream B's review): an open-model run's relay is served by the real abcp builder process,
// beside the wall and never inside it, on the builder's own 127.0.0.1; the engine inside its bubblewrap wall reaches it
// at the address its Codex home names (the wall keeps the host's network), and through it the provider, with the
// model's fix and Codex's key. The key reached the builder only in the start frame: nothing of the builder's holds it.
// The relay's log comes back to df-live-1, and the run is accepted.
func TestARealBuilderServesAnOpenModelRunsRelayBesideItsWall(t *testing.T) {
	needCurl(t)
	fake := &deepseekFake{}
	server := httptest.NewServer(fake)
	defer server.Close()
	p := startRealPoolWith(t, engineScript(throughTheRelay("")+committingEngine), openModelsPooled)
	b := p.start("i-0123456789abcdef0")
	edit, provider := openModelRun(t, server.URL+"/v1", nil, func(m *authority.Manifest) {
		m.Ralphex.BinaryPath, m.Ralphex.BinarySHA256 = p.base.Ralphex, digestOf(t, p.base.Ralphex)
	})
	f := p.base.Another(t, "run-open-real", "", edit)
	result := p.wait(p.run(f, nil), f)
	if !result.Accepted() {
		stdout, _ := os.ReadFile(result.Ralphex.StdoutRef.URI)
		stderr, _ := os.ReadFile(result.Ralphex.StderrRef.URI)
		t.Fatalf("an open-model run on a real builder = %s %q\n%s\n%s\nserve:\n%s\nbuilder:\n%s", result.State, result.FailureReason, stdout, stderr, p.serveLog, b.log)
	}
	fake.mu.Lock()
	bodies, keys := append([]string(nil), fake.bodies...), append([]string(nil), fake.keys...)
	fake.mu.Unlock()
	if len(bodies) != 1 || bodies[0] != `{"model":"deepseek-v4.1-flash","input":[{"type":"reasoning","id":"rs_1","summary":[]}],"stream":true}` || keys[0] != "Bearer "+deepseekKey {
		t.Fatalf("the provider got %q with %q", bodies, keys)
	}
	starts := startsOf(f.Events(t))
	if len(starts) != 1 || runsOn(starts[0])["kind"] != "builder" {
		t.Fatalf("starts = %v", starts)
	}
	_, relay := openModelOf(starts[0])
	if address, _ := relay["address"].(string); !strings.HasPrefix(address, "127.0.0.1:") || relay["on"] != "builder" {
		t.Fatalf("the start's relay = %v", relay)
	}
	if logged, err := os.ReadFile(filepath.Join(provider.CodexHome, "relay-logs", f.RunID()+".log")); err != nil || !strings.Contains(string(logged), "POST /v1/responses model=deepseek-v4.1-flash status=200") {
		t.Fatalf("the mirrored relay log = %q %v", logged, err)
	}
	noSecretIn(t, deepseekKey, []string{p.serveLog.String(), b.log.String()}, b.builds, b.runtime, b.state)
	waitFor(t, func() bool {
		entries, _ := os.ReadDir(b.builds)
		return len(entries) == 0
	}, b.log.String)
}

// listing answers every entry under root with its size and mode, one per line, to tell whether a folder changed.
func listing(t *testing.T, root string) string {
	t.Helper()
	var entries strings.Builder
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil {
			fmt.Fprintf(&entries, "%s %d %s\n", path, info.Size(), info.Mode())
		}
		return nil
	})
	return entries.String()
}

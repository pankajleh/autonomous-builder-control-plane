//go:build linux

package run_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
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

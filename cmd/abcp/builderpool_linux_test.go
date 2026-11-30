//go:build linux

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/authority"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderpool"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
)

// TestBuilderSubprocess runs abcp builder (the CLI's own code) as a test's second process.
func TestBuilderSubprocess(t *testing.T) {
	if os.Getenv("ABCP_BUILDER_TEST") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(builderCommand(os.Args[i+1:], os.Stderr))
		}
	}
	os.Exit(2)
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func realBwrap(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bubblewrap is not installed")
	}
	path, _ = filepath.EvalSymlinks(path)
	if exec.Command(path, "--dev-bind", "/", "/", "--", "/usr/bin/true").Run() != nil {
		t.Skip("bubblewrap cannot make a mount namespace here")
	}
	return path
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

// serveFiles writes serve's protected files in root and answers serve's arguments.
func serveFiles(t *testing.T, root string, extra ...string) []string {
	t.Helper()
	serviceRoot := filepath.Join(root, "service")
	os.Mkdir(serviceRoot, 0o700)
	writeCLIFile(t, filepath.Join(root, "token"), []byte(strings.Repeat("t", 32)), 0o600)
	data, _ := json.Marshal(map[string]string{"key_id": "pool-test", "key_base64": base64.StdEncoding.EncodeToString(make([]byte, 32))})
	writeCLIFile(t, filepath.Join(root, "cursor"), data, 0o600)
	writeCLIFile(t, filepath.Join(root, "grants"), []byte(`{"principals":[]}`), 0o600)
	return append([]string{"--service-root", serviceRoot, "--listen", freeAddress(t), "--token-file", filepath.Join(root, "token"), "--principal-id", "pool-test",
		"--cursor-key-file", filepath.Join(root, "cursor"), "--authority-grants-file", filepath.Join(root, "grants")}, extra...)
}

// startServe starts abcp serve as binary and waits for its log to say want.
func startServe(t *testing.T, binary string, args []string, want string) *lockedBuffer {
	t.Helper()
	command := exec.Command(binary, append([]string{"-test.run=^TestActivityServeSubprocess$", "--"}, args...)...)
	command.Env = []string{"ABCP_ACTIVITY_SERVE_TEST=1", "PATH=/usr/bin:/bin", "HOME=" + os.TempDir()}
	log := &lockedBuffer{}
	command.Stderr = log
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		command.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { command.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			command.Process.Kill()
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(log.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("serve did not say %q:\n%s", want, log)
		}
		time.Sleep(25 * time.Millisecond)
	}
	return log
}

func TestWithoutThePoolFileServeStartsNothingOfThePool(t *testing.T) {
	root := t.TempDir()
	args := serveFiles(t, root)
	log := startServe(t, os.Args[0], args, "abcp build wall ready=false")
	time.Sleep(time.Second)
	if strings.Contains(log.String(), "builder") {
		t.Fatalf("serve without a pool file logged the pool:\n%s", log)
	}
	if _, err := os.Lstat(filepath.Join(root, "service", "builders")); !os.IsNotExist(err) {
		t.Fatal("serve without a pool file made builders/")
	}
}

func TestAPoolFileWhoseDispatchAccountsOrTasksDoNotCheckIsNotReady(t *testing.T) {
	root := t.TempDir()
	pool := filepath.Join(root, "builder-pool.json")
	writeCLIFile(t, pool, []byte(`{"schema_version":1,"listen":"127.0.0.1:18890","allowed_peers":["127.0.0.0/8"],"tls_key_file":"/x","credential_files":["/x"],"max_builders":1,"slots_per_builder":2,"lanes":["codex-api"],"dispatch":true,"dispatch_accounts":["qa user"]}`), 0o600)
	log := startServe(t, os.Args[0], serveFiles(t, root, "--builder-pool-file", pool), "abcp builder pool ready=false")
	if !strings.Contains(log.String(), "dispatch_accounts must name each account once") {
		t.Fatalf("log:\n%s", log)
	}
	writeCLIFile(t, pool, []byte(`{"schema_version":1,"listen":"127.0.0.1:18890","allowed_peers":["127.0.0.0/8"],"tls_key_file":"/x","credential_files":["/x"],"max_builders":1,"slots_per_builder":2,"lanes":["codex-api"],"dispatch":true,"dispatch_tasks":["qa-task"]}`), 0o600)
	log = startServe(t, os.Args[0], serveFiles(t, t.TempDir(), "--builder-pool-file", pool), "abcp builder pool ready=false")
	if !strings.Contains(log.String(), "dispatch_tasks must name each product task once") {
		t.Fatalf("log:\n%s", log)
	}
	if _, err := os.Lstat(filepath.Join(root, "service", "builders")); !os.IsNotExist(err) {
		t.Fatal("a refused pool file made builders/")
	}
}

func TestAbcpBuilderExitCodes(t *testing.T) {
	var stderr bytes.Buffer
	if code := runCLI([]string{"builder"}, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "exit codes:") {
		t.Fatalf("no flags = %d %s", code, stderr.String())
	}
	stderr.Reset()
	code := runCLI([]string{"builder", "--controller", "127.0.0.1:1", "--server-key-sha256", strings.Repeat("a", 64), "--ralphex", "/bin/true",
		"--wall-file", filepath.Join(t.TempDir(), "missing.json"), "--runtime-dir", t.TempDir(), "--state-dir", t.TempDir()}, &bytes.Buffer{}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "abcp builder refused at start") {
		t.Fatalf("refused at start = %d %s", code, stderr.String())
	}
}

// Stream B's launcher passes --identity-file only when `abcp builder -h` lists -identity-file (§14).
func TestAbcpBuilderListsItsIdentityFileFlag(t *testing.T) {
	var stderr bytes.Buffer
	if code := runCLI([]string{"builder", "-h"}, &bytes.Buffer{}, &stderr); code != 2 || !strings.Contains(stderr.String(), "\n  -identity-file string\n") {
		t.Fatalf("abcp builder -h = %d:\n%s", code, stderr.String())
	}
	stderr.Reset()
	if runCLI([]string{"builder"}, &bytes.Buffer{}, &stderr); !strings.Contains(stderr.String(), "[--identity-file <file>]") ||
		!strings.Contains(stderr.String(), "sync_mismatch, identity_missing, identity, protocol, version) or an --identity-file that does not read, 4 ") {
		t.Fatalf("usage:\n%s", stderr.String())
	}
}

// TestServeRegistersARealBuilderAndAnotherWallExitsIt runs abcp serve with a pool file ("dispatch": false, what PR 2
// can put live) and abcp builder as two processes over real TLS on 127.0.0.1. The builder runs in a mount namespace
// of its own (bwrap --dev-bind / /) with its own builds root, so the same path is two folders as on two machines, and
// as another user when the test is root (abcp builder refuses root).
func TestServeRegistersARealBuilderAndAnotherWallExitsIt(t *testing.T) {
	bwrap := realBwrap(t)
	root, err := os.MkdirTemp("", "abcp-pool-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	os.Chmod(root, 0o755)
	uid := os.Getuid()
	if uid == 0 {
		uid = 1000
	}
	// One binary both processes run, so abcp's SHA-256 is the same on both sides.
	binary := filepath.Join(root, "abcp.test")
	data, _ := os.ReadFile(os.Args[0])
	writeCLIFile(t, binary, data, 0o755)
	home, builds, bBuilds := filepath.Join(root, "home"), filepath.Join(root, "builds"), filepath.Join(root, "b-builds")
	// The builder's runtime folder is tmpfs, as abcp builder requires.
	shm, err := os.MkdirTemp("/dev/shm", "abcp-pool-")
	var stat syscall.Statfs_t
	if err != nil || syscall.Statfs(shm, &stat) != nil || stat.Type != 0x01021994 {
		t.Skip("no tmpfs at /dev/shm for the builder's runtime folder")
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	os.Chmod(shm, 0o755)
	bRun := filepath.Join(shm, "b-run")
	for _, dir := range []string{home, filepath.Join(home, ".nvm"), builds, bBuilds, bRun, filepath.Join(root, "b-state"), filepath.Join(root, "serve")} {
		os.MkdirAll(dir, 0o700)
	}
	wall, _ := json.Marshal(runctl.BuildWallFileV1{SchemaVersion: 1, Bwrap: bwrap, BuildsRoot: builds, Home: home, System: []string{"/usr", "/etc"},
		Tools: []string{filepath.Join(home, ".nvm")}, Canaries: []string{filepath.Join(root, "abcp-config")}})
	serveWall := filepath.Join(root, "serve", "build-wall.json")
	writeCLIFile(t, serveWall, wall, 0o600)
	// serve's key, credential and the packer's manifest.
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	writeCLIFile(t, filepath.Join(root, "serve", "server.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	pin, _ := builderproto.KeySHA256(key.Public())
	credential := "pool-credential-0123456789-abcdefghijklmnop"
	writeCLIFile(t, filepath.Join(root, "serve", "pool.credential"), []byte(credential+"\n"), 0o600)
	sum := sha256.Sum256(wall)
	manifest, _ := json.Marshal(map[string]any{"schema_version": 1, "packed_at": "2026-11-29T10:00:00Z", "wall_file_sha256": hex.EncodeToString(sum[:]),
		"folders": []map[string]any{{"path": filepath.Join(home, ".nvm"), "role": "tools", "fingerprint": "fp-nvm", "entries": 1, "size": 1, "object": "o", "bytes": 1, "sha256": strings.Repeat("e", 64)}},
		"files":   []map[string]any{{"path": binary, "role": "abcp", "sha256": sha256File(t, binary), "size": 1, "mode": "0755", "object": "o"}}})
	writeCLIFile(t, filepath.Join(root, "manifest.json"), manifest, 0o644)
	listen := freeAddress(t)
	pool, _ := json.Marshal(map[string]any{"schema_version": 1, "listen": listen, "allowed_peers": []string{"127.0.0.0/8"},
		"tls_key_file": filepath.Join(root, "serve", "server.key"), "credential_files": []string{filepath.Join(root, "serve", "pool.credential")},
		"sync_manifest_file": filepath.Join(root, "manifest.json"), "max_builders": 4, "slots_per_builder": 2, "lanes": []string{"codex-api"}, "dispatch": false})
	writeCLIFile(t, filepath.Join(root, "serve", "builder-pool.json"), pool, 0o600)
	serveLog := startServe(t, binary, serveFiles(t, filepath.Join(root, "serve"), "--build-wall-file", serveWall, "--builder-pool-file", filepath.Join(root, "serve", "builder-pool.json")),
		"abcp builder pool ready=true listen="+listen+" key_sha256="+pin+" max_builders=4 dispatch=false")
	if info, err := os.Stat(filepath.Join(root, "serve", "service", "builders", "generation")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the pool's generation: %v", err)
	}
	// The builder's own files, as root's boot script leaves them; its wall file has serve's bytes.
	builderWall := filepath.Join(root, "b-state", "build-wall.json")
	writeCLIFile(t, builderWall, wall, 0o600)
	writeCLIFile(t, filepath.Join(bRun, "pool.credential"), []byte(credential+"\n"), 0o400)
	writeCLIFile(t, filepath.Join(bRun, "instance.json"), []byte(`{"schema_version":1,"instance_id":"i-0123456789abcdef0","private_ip":"127.0.0.1","market":"spot"}`), 0o644)
	ralphex := filepath.Join(root, "ralphex")
	writeCLIFile(t, ralphex, []byte("#!/bin/sh\n"), 0o755)
	for _, path := range []string{home, filepath.Join(home, ".nvm"), bBuilds, bRun, filepath.Join(root, "b-state"), builderWall,
		filepath.Join(bRun, "pool.credential"), filepath.Join(bRun, "instance.json")} {
		os.Chown(path, uid, uid)
	}
	runBuilder := func(wallFile string) (*exec.Cmd, *lockedBuffer, chan int) {
		args := []string{"--dev-bind", "/", "/", "--bind", bBuilds, builds, "--", binary, "-test.run=^TestBuilderSubprocess$", "--",
			"--controller", listen, "--server-key-sha256", pin, "--credential-file", filepath.Join(bRun, "pool.credential"),
			"--instance-file", filepath.Join(bRun, "instance.json"), "--wall-file", wallFile, "--sync-manifest-file", filepath.Join(root, "manifest.json"),
			"--slots", "2", "--ralphex", ralphex, "--runtime-dir", bRun, "--state-dir", filepath.Join(root, "b-state")}
		command := exec.Command(bwrap, args...)
		command.Env = []string{"ABCP_BUILDER_TEST=1", "PATH=/usr/bin:/bin", "HOME=" + home}
		command.Dir = "/"
		if os.Getuid() == 0 {
			command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}}
		}
		log := &lockedBuffer{}
		command.Stdout, command.Stderr = log, log
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		exit := make(chan int, 1)
		go func() {
			command.Wait()
			exit <- command.ProcessState.ExitCode()
		}()
		t.Cleanup(func() { command.Process.Kill() })
		return command, log, exit
	}
	_, builderLog, exited := runBuilder(builderWall)
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(serveLog.String(), "abcp builder registered instance=i-0123456789abcdef0 slots=2 session=") {
		select {
		case code := <-exited:
			t.Fatalf("the builder exited %d:\n%s\nserve:\n%s", code, builderLog, serveLog)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no registration:\nserve:\n%s\nbuilder:\n%s", serveLog, builderLog)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var state map[string]any
	waitState := time.Now().Add(10 * time.Second)
	for state["registered"] != true && time.Now().Before(waitState) {
		data, _ := os.ReadFile(filepath.Join(bRun, "state.json"))
		json.Unmarshal(data, &state)
		time.Sleep(20 * time.Millisecond)
	}
	if state["registered"] != true || state["dispatches"] != float64(0) {
		t.Fatalf("the builder's state file = %v", state)
	}
	if strings.Contains(serveLog.String(), credential) || strings.Contains(builderLog.String(), credential) {
		t.Fatal("a log holds the pool credential")
	}
	// A builder whose wall file has one more byte is refused, and exits 3 for a re-sync.
	otherWall := filepath.Join(root, "b-state", "other-wall.json")
	writeCLIFile(t, otherWall, append(append([]byte{}, wall...), '\n'), 0o600)
	os.Chown(otherWall, uid, uid)
	instance := filepath.Join(bRun, "instance.json")
	writeCLIFile(t, instance, []byte(`{"schema_version":1,"instance_id":"i-0123456789abcdef1","private_ip":"127.0.0.1","market":"spot"}`), 0o644)
	_, otherLog, otherExit := runBuilder(otherWall)
	select {
	case code := <-otherExit:
		if code != 3 {
			t.Fatalf("a builder of another wall exited %d:\n%s", code, otherLog)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("a builder of another wall did not exit:\n%s", otherLog)
	}
	if !strings.Contains(serveLog.String(), "abcp builder refused peer=127.0.0.1 instance=i-0123456789abcdef1 reason=wall_mismatch") {
		t.Fatalf("serve:\n%s", serveLog)
	}
}

// abcp run --builder-prefer asks for a builder slot first: it needs the pool's socket.
func TestAbcpRunPrefersABuilderOnlyWithThePoolsSocket(t *testing.T) {
	var stderr bytes.Buffer
	dir := t.TempDir()
	code := runCLI([]string{"run", "--manifest", filepath.Join(dir, "manifest.json"), "--ledger", filepath.Join(dir, "events.jsonl"),
		"--evidence-root", dir, "--builder-prefer"}, &bytes.Buffer{}, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--builder-dispatch-socket is required") {
		t.Fatalf("--builder-prefer alone = %d %s", code, stderr.String())
	}
}

// abcp run --builder-accept accepts a run on the builder its engine ran on: it needs the pool's socket.
func TestAbcpRunAcceptsOnABuilderOnlyWithThePoolsSocket(t *testing.T) {
	var stderr bytes.Buffer
	dir := t.TempDir()
	code := runCLI([]string{"run", "--manifest", filepath.Join(dir, "manifest.json"), "--ledger", filepath.Join(dir, "events.jsonl"),
		"--evidence-root", dir, "--builder-accept"}, &bytes.Buffer{}, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--builder-accept accepts a run on the builder its engine ran on: --builder-dispatch-socket is required") {
		t.Fatalf("--builder-accept alone = %d %s", code, stderr.String())
	}
}

// PR 5: a pool file with accept_on_builders and no dispatch does not load: serve says so and runs as without it.
func TestAPoolFileAcceptingOnBuildersWithoutDispatchIsNotReady(t *testing.T) {
	root := t.TempDir()
	pool := filepath.Join(root, "builder-pool.json")
	writeCLIFile(t, pool, []byte(`{"schema_version":1,"listen":"127.0.0.1:18890","allowed_peers":["127.0.0.0/8"],"tls_key_file":"/x","credential_files":["/x"],"max_builders":1,"slots_per_builder":2,"lanes":["codex-api"],"accept_on_builders":true}`), 0o600)
	log := startServe(t, os.Args[0], serveFiles(t, root, "--builder-pool-file", pool), "abcp builder pool ready=false")
	if !strings.Contains(log.String(), "accept_on_builders is only for a pool file with") {
		t.Fatalf("log:\n%s", log)
	}
	if _, err := os.Lstat(filepath.Join(root, "service", "builders")); !os.IsNotExist(err) {
		t.Fatal("a refused pool file made builders/")
	}
}

// Stream B's review of PR 3: serve started the admission queue (R7) and the resumer (R6) long before the builder pool,
// so a run launched at a restart was never given the dispatch socket. What launches runs starts after the pool: the
// serve command's own order, read from its source (a run launched by either can only be watched in a live serve).
func TestServeStartsWhatLaunchesRunsOnlyAfterTheBuilderPool(t *testing.T) {
	data, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(data)
	pool := strings.Index(source, "startBuilderPool(ctx")
	launchers := strings.Index(source, "startLaunchers(ctx, admissions.RunQueue, admissions.Resumer(")
	if pool < 0 || launchers < pool {
		t.Fatalf("the pool at %d, what launches runs at %d", pool, launchers)
	}
	for _, early := range []string{"go admissions.RunQueue(", ".Resumer(interruptedRuns{catalog: catalog, states: readService}, stderr).Run(ctx)"} {
		if at := strings.Index(source, early); at >= 0 && at < pool {
			t.Fatalf("%q starts before the builder pool", early)
		}
	}
}

// Stream B's review of PR 3: a run whose lane file or auth.json did not read for a moment was kept as one a builder
// could never take. Only a final answer is kept; a read that failed is asked again at the next count.
func TestAReadThatFailedIsNotKeptAsARunsEligibility(t *testing.T) {
	reads := 0
	facts := func(string) (runctl.BuilderCandidate, error) {
		reads++
		if reads == 1 {
			// A lane file missing for a moment, as BuilderCandidateOf answers it.
			_, err := runctl.BuilderCandidateOf(authority.Manifest{Worktree: authority.WorktreePolicy{Enabled: true}, Isolation: &authority.IsolationManifest{RunFolder: "/b/run-1"},
				Executor: authority.ExecutorPolicy{Executor: "codex", Lane: "codex-api", LaneFile: filepath.Join(t.TempDir(), "missing.env")}}, "", nil)
			return runctl.BuilderCandidate{}, err
		}
		return runctl.BuilderCandidate{Lane: "codex-api"}, nil
	}
	eligible := builderEligible(facts, func(candidate runctl.BuilderCandidate) bool { return candidate.Lane == "codex-api" })
	if eligible("run-1") || !eligible("run-1") || !eligible("run-1") || reads != 2 {
		t.Fatalf("eligibility after a failed read: %d reads", reads)
	}
	// A final answer is kept: an exact edit is never one a builder takes.
	finals := 0
	final := builderEligible(func(string) (runctl.BuilderCandidate, error) {
		finals++
		_, err := runctl.BuilderCandidateOf(authority.Manifest{Worktree: authority.WorktreePolicy{Enabled: true}, ExactEdit: &authority.ExactEditManifest{}}, "", nil)
		return runctl.BuilderCandidate{}, err
	}, func(runctl.BuilderCandidate) bool { return true })
	if final("run-2") || final("run-2") || finals != 1 {
		t.Fatalf("a final answer read %d times", finals)
	}
}

// Serve's owner check answers "not the owner" only from a catalog it read; a catalog it could not read (here closed,
// in life its lock busy past its timeout) is ErrOwnerUnread, which reserve answers as owner_unread, asked again, never as
// not_owner, which keeps a run local for its whole life (2026-11-30).
func TestTheOwnerCheckTellsAnUnreadCatalogFromAnotherOwner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "service")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	catalog, err := runtimecatalog.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	check := ownerCheck(catalog)
	err = check("run-1", strings.Repeat("1", 64), os.Getpid())
	if err == nil || errors.Is(err, builderpool.ErrOwnerUnread) {
		t.Fatalf("a run with no active owner lease in a catalog that reads: %v", err)
	}
	catalog.Close()
	if err := check("run-1", strings.Repeat("1", 64), os.Getpid()); !errors.Is(err, builderpool.ErrOwnerUnread) {
		t.Fatalf("a catalog that does not read: %v", err)
	}
}

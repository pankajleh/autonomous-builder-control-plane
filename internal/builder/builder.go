package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/enginelane"
	runctl "github.com/pankajleh/autonomous-builder-control-plane/internal/run"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/strictjson"
)

// Exit codes of abcp builder.
const (
	// ExitStopped: stopped by a signal.
	ExitStopped = 0
	// ExitRefusedAtStart: a start check refused (§3.4), or the folders it keeps do not check.
	ExitRefusedAtStart = 1
	// ExitUsage: a flag is missing or wrong.
	ExitUsage = 2
	// ExitResync: serve refused it for what a re-sync from df-live-1 fixes (abcp_mismatch above all: every ABCP deploy
	// changes abcp's SHA-256), or its --identity-file does not read (the sync fetches the document again, §14). Stream
	// B's unit re-syncs and restarts it.
	ExitResync = 3
	// ExitImage: serve refused it for what only a new image fixes (bubblewrap, a canary on the machine).
	ExitImage = 4
)

// Defaults of abcp builder's folders and files.
const (
	DefaultRuntimeDir = "/run/abcp-builder"
	DefaultStateDir   = "/var/lib/abcp-builder"
	MaxSlots          = 8
	maxSmallFileBytes = 4 << 10
)

// Config is abcp builder's settings.
type Config struct {
	// Controller is serve's address and port; Pins serve's key's SHA-256 (one, or two during a rotation).
	Controller string
	Pins       []string
	// CredentialFile is the pool credential (0400, this user's, written by root at boot); InstanceFile root's facts of
	// the instance (instance_id, private_ip, market).
	CredentialFile, InstanceFile string
	// IdentityFile, when given, is the instance's signed identity document root fetched at boot (AWS's rsa2048 PKCS#7, in
	// PEM), sent in hello (§14); without it hello carries none.
	IdentityFile string
	// WallFile is the builder's wall file, with the same bytes as df-live-1's; SyncManifestFile the packer's manifest
	// the boot sync extracted the synced folders by.
	WallFile, SyncManifestFile string
	Slots                      int
	Ralphex                    []string
	// RuntimeDir (tmpfs) holds the run's sign-in files; StateDir the dispatches' staging. StateFile is written whole on
	// every change for root's helper (scale-in protection while dispatches > 0); NoticeFile is root's helper's notice
	// (Spot's, a rebalance, the termination hook), sent to serve as a notice frame.
	RuntimeDir, StateDir, StateFile, NoticeFile string
	Log                                         io.Writer

	// Seams for tests; zero is live.
	Dialer    builderproto.Dialer
	Workspace Workspace
	Getuid    func() int
	Probe     func(context.Context, *runctl.Wall, []string) error
	Timing    Timing
}

// Timing is abcp builder's clock: monotonic timers only.
type Timing struct {
	// ControllerGone: without an ack for this long the builder cancels every command, removes every run folder and
	// reconnects (§3.5).
	ControllerGone time.Duration
	// BackoffMin and BackoffMax bound the reconnect backoff; NoticeEvery how often the notice file is looked at.
	BackoffMin, BackoffMax, NoticeEvery time.Duration
	// Heartbeat overrides welcome's heartbeat_seconds (tests).
	Heartbeat time.Duration
	// FetchEvery is how often a running build's work is brought back (§5.1); ReportEvery how often its worktree is
	// reported when its branch has not moved; FinalWait how long the last fetch-back waits for an answer before it says
	// so (it waits on, for as long as the dispatch lasts).
	FetchEvery, ReportEvery, FinalWait time.Duration
	// MoveMax bounds a move's last bring-back (PR 4), and MoveMargin is how long before the notice's action_at it must
	// be done: Spot gives 2 minutes, so a move is done within 90 s and 30 s before the machine goes.
	MoveMax, MoveMargin time.Duration
}

// DefaultTiming is §3.3, §3.5, §5.1's and §13's.
var DefaultTiming = Timing{ControllerGone: 60 * time.Second, BackoffMin: time.Second, BackoffMax: 30 * time.Second, NoticeEvery: time.Second,
	FetchEvery: 2 * time.Second, ReportEvery: 10 * time.Second, FinalWait: 2 * time.Minute, MoveMax: 90 * time.Second, MoveMargin: 30 * time.Second}

// minMove is the least a move's last bring-back is given, whatever the notice says.
const minMove = 5 * time.Second

// moveBy answers when a move's work must have come back (PR 4): MoveMax from now, and MoveMargin before the notice's
// action_at when it names one. action_at is root's helper's, from this machine's own metadata, read with this
// machine's clock: no clock of another machine is compared.
func (b *Builder) moveBy(actionAt string, now time.Time) time.Time {
	budget := b.cfg.Timing.MoveMax
	if at, err := time.Parse(time.RFC3339, actionAt); err == nil {
		budget = min(budget, at.Sub(now)-b.cfg.Timing.MoveMargin)
	}
	return now.Add(max(budget, minMove))
}

// InstanceV1 is root's instance file, /run/abcp-builder/instance.json: {instance_id, private_ip, market}, with
// schema_version 1 or none.
type InstanceV1 struct {
	SchemaVersion int    `json:"schema_version,omitempty"`
	InstanceID    string `json:"instance_id"`
	PrivateIP     string `json:"private_ip"`
	Market        string `json:"market"`
}

// StateV1 is the state file for root's helper.
type StateV1 struct {
	SessionID  string `json:"session_id"`
	Registered bool   `json:"registered"`
	Dispatches int    `json:"dispatches"`
	Draining   bool   `json:"draining"`
	UpdatedAt  string `json:"updated_at"`
}

// NoticeV1 is root's helper's notice file.
type NoticeV1 struct {
	Kind     string `json:"kind"`
	ActionAt string `json:"action_at"`
}

// Builder is one running abcp builder.
type Builder struct {
	cfg        Config
	wall       *runctl.Wall
	hello      builderproto.Hello
	workspace  Workspace
	ralphex    map[string]string
	runtimeRun string
	stateRun   string

	stateMu sync.Mutex
	state   StateV1
	// drained says the drained line was logged; draining, that this builder takes no new dispatch until it exits (a
	// notice of termination or Spot's interruption, or serve's drain). exitReason is Serve's, for the exit line.
	drained    bool
	draining   atomic.Bool
	exitReason string
}

// startDraining makes the builder take no new dispatch until it exits, says so in the state file and in every
// heartbeat, and logs it once. The state file is written first: whoever reads the draining line (a person, Stream B's
// watch) finds the state file saying so too.
func (b *Builder) startDraining(why string) {
	if !b.draining.CompareAndSwap(false, true) {
		return
	}
	b.writeState(func(state *StateV1) { state.Draining = true })
	fmt.Fprintf(b.cfg.Log, "abcp builder draining reason=%s\n", why)
}

func (c *Config) defaults() {
	if c.RuntimeDir == "" {
		c.RuntimeDir = DefaultRuntimeDir
	}
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir
	}
	if c.StateFile == "" {
		c.StateFile = filepath.Join(c.RuntimeDir, "state.json")
	}
	if c.NoticeFile == "" {
		c.NoticeFile = filepath.Join(c.RuntimeDir, "notice.json")
	}
	if c.SyncManifestFile == "" {
		// The boot sync leaves the manifest it extracted by in the state folder.
		c.SyncManifestFile = filepath.Join(c.StateDir, "manifest.json")
	}
	if c.Getuid == nil {
		c.Getuid = os.Geteuid
	}
	if c.Probe == nil {
		c.Probe = func(ctx context.Context, wall *runctl.Wall, extra []string) error { return wall.Probe(ctx, extra) }
	}
	if c.Timing == (Timing{}) {
		c.Timing = DefaultTiming
	}
	if c.Timing.FetchEvery <= 0 {
		c.Timing.FetchEvery = DefaultTiming.FetchEvery
	}
	if c.Timing.ReportEvery <= 0 {
		c.Timing.ReportEvery = DefaultTiming.ReportEvery
	}
	if c.Timing.FinalWait <= 0 {
		c.Timing.FinalWait = DefaultTiming.FinalWait
	}
	if c.Timing.MoveMax <= 0 {
		c.Timing.MoveMax = DefaultTiming.MoveMax
	}
	if c.Timing.MoveMargin <= 0 {
		c.Timing.MoveMargin = DefaultTiming.MoveMargin
	}
}

// Run starts abcp builder and keeps it connected until ctx ends; it answers its exit code, and logs it in one line
// with its reason.
func Run(ctx context.Context, cfg Config) int {
	cfg.defaults()
	b, err := Start(ctx, cfg)
	if err != nil {
		code, reason := ExitRefusedAtStart, "refused at start"
		if errors.Is(err, errIdentityFile) {
			// The exit of a refusal a re-sync fixes: Stream B's sync fetches the document again (§14).
			code, reason = ExitResync, "refused at start for its identity file, which a re-sync fixes"
		}
		fmt.Fprintf(cfg.Log, "abcp builder refused at start: %v\n", err)
		fmt.Fprintf(cfg.Log, "abcp builder exit code=%d reason=%q\n", code, reason)
		return code
	}
	code := b.Serve(ctx)
	fmt.Fprintf(cfg.Log, "abcp builder exit code=%d reason=%q\n", code, b.exitReason)
	return code
}

// Start runs the start checks of §3.4 and answers a builder ready to connect.
func Start(ctx context.Context, cfg Config) (*Builder, error) {
	cfg.defaults()
	if cfg.Log == nil {
		return nil, errors.New("a log is required")
	}
	if cfg.Getuid() == 0 {
		return nil, errors.New("abcp builder refuses to run as root")
	}
	if cfg.Slots < 1 || cfg.Slots > MaxSlots {
		return nil, fmt.Errorf("slots must be between 1 and %d", MaxSlots)
	}
	wall, err := runctl.LoadBuildWall(cfg.WallFile)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(wall.Home()); err != nil {
		return nil, err
	} else if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != cfg.Getuid() {
		return nil, fmt.Errorf("abcp builder runs as the wall file's home owner, and %s is another user's", wall.Home())
	}
	b := &Builder{cfg: cfg, wall: wall, ralphex: map[string]string{}}
	for _, dir := range []string{cfg.RuntimeDir, cfg.StateDir} {
		if err := privateFolder(dir); err != nil {
			return nil, err
		}
	}
	if err := requireTmpfs(cfg.RuntimeDir); err != nil {
		return nil, err
	}
	b.runtimeRun, b.stateRun = filepath.Join(cfg.RuntimeDir, "runs"), filepath.Join(cfg.StateDir, "runs")
	for _, dir := range []string{b.runtimeRun, b.stateRun} {
		if err := privateFolder(dir); err != nil {
			return nil, err
		}
	}
	if err := b.clearBuildsRoot(); err != nil {
		return nil, err
	}
	instance, err := readInstance(cfg.InstanceFile)
	if err != nil {
		return nil, err
	}
	credential, err := readCredential(cfg.CredentialFile)
	if err != nil {
		return nil, err
	}
	identity := ""
	if cfg.IdentityFile != "" {
		if identity, err = readIdentity(cfg.IdentityFile); err != nil {
			return nil, err
		}
	}
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, errors.New("read the boot ID")
	}
	canaries := 0
	for _, canary := range wall.Canaries() {
		if _, err := os.Lstat(canary); err == nil {
			canaries++
		}
	}
	probe := "passed"
	if err := cfg.Probe(ctx, wall, []string{cfg.RuntimeDir, cfg.StateDir, cfg.CredentialFile}); err != nil {
		probe = "failed"
		fmt.Fprintf(cfg.Log, "abcp builder probe failed: %v\n", err)
	}
	facts, err := ReadFacts(ctx, wall, cfg.Ralphex)
	if err != nil {
		return nil, err
	}
	for _, binary := range facts.Ralphex {
		b.ralphex[binary.Path] = binary.SHA256
	}
	facts.Wall.Probe, facts.Wall.CanariesPresent = probe, canaries
	sync, err := builderproto.ReadSyncManifest(cfg.SyncManifestFile)
	if err != nil {
		// Serve refuses it as sync_mismatch, and a re-sync writes it.
		fmt.Fprintf(cfg.Log, "abcp builder sync manifest unavailable: %v\n", err)
		sync = builderproto.SyncFacts{Folders: []builderproto.SyncFolder{}, Files: []builderproto.SyncFile{}}
	}
	b.hello = builderproto.Hello{Protocol: builderproto.Protocol, InstanceID: instance.InstanceID, PrivateIP: instance.PrivateIP, Market: instance.Market,
		Credential: credential, BootID: strings.TrimSpace(string(bootID)), AbcpSHA256: facts.AbcpSHA256, Slots: cfg.Slots, Wall: facts.Wall,
		Ralphex: facts.Ralphex, Tools: facts.Tools, Sync: sync, IdentityDocument: identity, OpenModels: true}
	if b.workspace = cfg.Workspace; b.workspace == nil {
		b.workspace = WallWorkspace{Wall: wall}
	}
	// A notice of termination read before anything else: a builder started again after one (an exit 3 among others)
	// drains from its first state file and its hello on.
	b.readNoticeAtStart()
	b.writeState(func(*StateV1) {})
	return b, nil
}

// readNoticeAtStart drains the builder when its notice file already says the machine is going.
func (b *Builder) readNoticeAtStart() {
	notice, _, err := readNotice(b.cfg.NoticeFile)
	if err == nil && (notice.Kind == "terminating" || notice.Kind == "spot_interruption") {
		b.startDraining(notice.Kind)
	}
}

// clearBuildsRoot removes the run folders this builder made (each marked in its staging), their staging and a probe's
// leftovers. Any other entry stops it: it is not on a builder, and it removes nothing it did not make.
func (b *Builder) clearBuildsRoot() error {
	entries, err := os.ReadDir(b.wall.BuildsRoot())
	if err != nil {
		return err
	}
	var marked []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".wall-probe-") {
			marked = append(marked, filepath.Join(b.wall.BuildsRoot(), name))
			continue
		}
		if key := acceptFolderKey(name); key != "" {
			// An acceptance's folder (PR 5) is its run's: marked by the run's staging.
			if mark, err := os.ReadFile(filepath.Join(b.stateRun, key, "run")); err != nil || runKey(strings.TrimSuffix(string(mark), "\n")) != key {
				return fmt.Errorf("not a builder: %s holds %s, which abcp builder did not make", b.wall.BuildsRoot(), name)
			}
			marked = append(marked, filepath.Join(b.wall.BuildsRoot(), name))
			continue
		}
		mark, err := os.ReadFile(filepath.Join(b.stateRun, runKey(name), "run"))
		if err != nil || string(mark) != name+"\n" {
			return fmt.Errorf("not a builder: %s holds %s, which abcp builder did not make", b.wall.BuildsRoot(), name)
		}
		marked = append(marked, filepath.Join(b.wall.BuildsRoot(), name))
	}
	for _, path := range marked {
		if err := removeTree(path); err != nil {
			return err
		}
	}
	for _, dir := range []string{b.stateRun, b.runtimeRun} {
		staged, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range staged {
			if err := removeTree(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	if len(marked) > 0 {
		fmt.Fprintf(b.cfg.Log, "abcp builder removed %d folders it left\n", len(marked))
	}
	return nil
}

func runKey(runID string) string {
	sum := sha256.Sum256([]byte(runID))
	return hex.EncodeToString(sum[:])
}

// removeTree removes path, making its folders writable first when a build left one read-only. It never follows a link.
func removeTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(name string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(name, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

func privateFolder(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("%s is not an absolute clean path", path)
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path {
		return fmt.Errorf("%s has a link in its path", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is not a private folder of this user (0700)", path)
	}
	return nil
}

// readSmall reads a regular file of root's or this user's, with no link in its path, written by its owner alone, and
// decodes it strictly.
func readSmall(path string, target any) error {
	data, err := readSmallBytes(path)
	if err != nil {
		return err
	}
	return strictjson.Decode(data, target)
}

// errNoFile says a small file is not there (a notice file before any notice).
var errNoFile = errors.New("not there")

func readSmallBytes(path string) ([]byte, error) { return readOwnBytes(path, maxSmallFileBytes) }

// readOwnBytes reads a regular file of root's or this user's of at most maxBytes, with no link in its path, written by
// its owner alone.
func readOwnBytes(path string, maxBytes int64) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("%s is not an absolute clean path", path)
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, errNoFile
	}
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path {
		return nil, fmt.Errorf("%s is not there or has a link in its path", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || (stat.Uid != 0 && int(stat.Uid) != os.Getuid()) || info.Mode().Perm()&0o022 != 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("%s is not a small regular file of root's or this user's, written by its owner alone", path)
	}
	data, err := os.ReadFile(path)
	if err == nil && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxBytes)
	}
	return data, err
}

// readNotice reads root's helper's notice file. Unknown fields are accepted (decision, Stream B's review of PR 3): a
// field the helper adds must never drop a notice of termination, and a notice only ever makes the builder drain. Its
// kind must be one of the three. It answers the file's digest too, so a refusal is logged once per change of the file.
func readNotice(path string) (NoticeV1, string, error) {
	data, err := readSmallBytes(path)
	if err != nil {
		return NoticeV1{}, "", err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	var notice NoticeV1
	if err := json.Unmarshal(data, &notice); err != nil {
		return NoticeV1{}, digest, errors.New("it does not decode as {kind, action_at}")
	}
	switch notice.Kind {
	case "spot_interruption", "rebalance", "terminating":
		return notice, digest, nil
	}
	return NoticeV1{}, digest, fmt.Errorf("its kind %q is not spot_interruption, rebalance or terminating", bounded(notice.Kind))
}

func readInstance(path string) (InstanceV1, error) {
	var instance InstanceV1
	if err := readSmall(path, &instance); err != nil {
		return instance, fmt.Errorf("instance file: %w", err)
	}
	if instance.SchemaVersion > 1 || net.ParseIP(instance.PrivateIP) == nil || instance.InstanceID == "" || instance.Market != "spot" && instance.Market != "on-demand" {
		return instance, errors.New("instance file: instance_id, private_ip and market (spot or on-demand) are required")
	}
	return instance, nil
}

// errIdentityFile says the identity file does not read: abcp builder exits ExitResync, not ExitRefusedAtStart.
var errIdentityFile = errors.New("identity file")

// readIdentity reads the instance's signed identity document (§14): a file as the instance file is (root's or this
// user's, written by its owner alone), of at most builderproto.MaxIdentityDocumentBytes, holding one PEM "PKCS7"
// block and nothing else. It answers the block in PEM again (64-character lines, no headers): serve checks the rest.
func readIdentity(path string) (string, error) {
	data, err := readOwnBytes(path, builderproto.MaxIdentityDocumentBytes)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errIdentityFile, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return "", fmt.Errorf("%w: %s is empty", errIdentityFile, path)
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PKCS7" || len(block.Bytes) == 0 || len(bytes.TrimSpace(rest)) != 0 || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN PKCS7-----")) {
		return "", fmt.Errorf("%w: %s is not one PEM \"PKCS7\" block", errIdentityFile, path)
	}
	document := pem.EncodeToMemory(&pem.Block{Type: "PKCS7", Bytes: block.Bytes})
	if len(document) > builderproto.MaxIdentityDocumentBytes {
		return "", fmt.Errorf("%w: %s is larger than %d bytes", errIdentityFile, path, builderproto.MaxIdentityDocumentBytes)
	}
	return string(document), nil
}

// readCredential reads the pool credential: a 0400 or 0600 file of this user's, 32 to 512 bytes of printable ASCII
// with no space. Never the value in an error.
func readCredential(path string) (string, error) {
	data, err := enginelane.ReadPrivate(path, 1024)
	if err != nil {
		return "", errors.New("the pool credential file does not read as this user's private file")
	}
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
	}
	if len(data) < 32 || len(data) > 512 {
		return "", errors.New("the pool credential is not 32 to 512 bytes")
	}
	for _, value := range data {
		if value <= ' ' || value >= 0x7f {
			return "", errors.New("the pool credential holds bytes it must not")
		}
	}
	return string(data), nil
}

// writeState changes the state and writes the state file whole (temp, then rename) for root's helper.
func (b *Builder) writeState(change func(*StateV1)) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	change(&b.state)
	drainedNow := false
	if b.draining.Load() {
		// A draining builder stays draining in the state file until it exits.
		b.state.Draining = true
		if b.state.Dispatches == 0 && !b.drained {
			b.drained, drainedNow = true, true
		}
	}
	// The drained line comes after the state file says so (as the draining line does, startDraining).
	defer func() {
		if drainedNow {
			fmt.Fprintf(b.cfg.Log, "abcp builder drained\n")
		}
	}()
	b.state.UpdatedAt = builderproto.FormatTime(time.Now())
	data, _ := json.Marshal(b.state)
	dir := filepath.Dir(b.cfg.StateFile)
	temp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		fmt.Fprintf(b.cfg.Log, "abcp builder state file not written: %v\n", err)
		return
	}
	_, writeErr := temp.Write(append(data, '\n'))
	if err := errors.Join(writeErr, temp.Chmod(0o600), temp.Close(), os.Rename(temp.Name(), b.cfg.StateFile)); err != nil {
		os.Remove(temp.Name())
		fmt.Fprintf(b.cfg.Log, "abcp builder state file not written: %v\n", err)
	}
}

// Serve connects to serve and stays connected, reconnecting with backoff, until ctx ends or serve refuses it for a
// reason only a re-sync or a new image fixes.
func (b *Builder) Serve(ctx context.Context) int {
	backoff := b.cfg.Timing.BackoffMin
	for {
		code, registered := b.connect(ctx)
		if ctx.Err() != nil {
			b.exitReason = "stopped by a signal"
			return ExitStopped
		}
		switch {
		case builderproto.ResyncFixes[code]:
			b.exitReason = "refused " + code + ", which a re-sync from df-live-1 fixes"
			return ExitResync
		case builderproto.ImageFixes[code]:
			b.exitReason = "refused " + code + ", which only a new image fixes"
			return ExitImage
		}
		if registered {
			backoff = b.cfg.Timing.BackoffMin
		}
		wait := backoff/2 + rand.N(backoff/2+1)
		select {
		case <-ctx.Done():
			b.exitReason = "stopped by a signal"
			return ExitStopped
		case <-time.After(wait):
		}
		backoff = min(backoff*2, b.cfg.Timing.BackoffMax)
	}
}

func (b *Builder) dialer() (builderproto.Dialer, error) {
	if b.cfg.Dialer != nil {
		return b.cfg.Dialer, nil
	}
	config, err := builderproto.ClientTLS(b.cfg.Pins)
	if err != nil {
		return nil, err
	}
	return builderproto.TLSDialer(b.cfg.Controller, config), nil
}

// connect makes one connection: hello, then welcome or refused, then the session until it ends. It answers the
// refusal's code, if any, and whether it registered.
func (b *Builder) connect(ctx context.Context) (string, bool) {
	dialer, err := b.dialer()
	if err != nil {
		fmt.Fprintf(b.cfg.Log, "abcp builder cannot dial: %v\n", err)
		return "", false
	}
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	raw, err := dialer.Dial(dialCtx)
	cancel()
	if err != nil {
		fmt.Fprintf(b.cfg.Log, "abcp builder cannot reach the controller: %v\n", err)
		return "", false
	}
	hello := b.hello
	hello.Draining = b.draining.Load()
	header, err := builderproto.Encode(&hello)
	if err != nil {
		raw.Close()
		return "", false
	}
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	if err := builderproto.WriteFrame(raw, header, nil); err != nil {
		raw.Close()
		return "", false
	}
	frame, err := builderproto.ReadFrame(raw)
	if err != nil {
		raw.Close()
		fmt.Fprintf(b.cfg.Log, "abcp builder got no answer to hello: %v\n", err)
		return "", false
	}
	_ = raw.SetDeadline(time.Time{})
	switch answer := frame.Message.(type) {
	case *builderproto.Refused:
		raw.Close()
		fmt.Fprintf(b.cfg.Log, "abcp builder refused reason=%s detail=%q\n", answer.Code, answer.Detail)
		return answer.Code, false
	case *builderproto.Welcome:
		fmt.Fprintf(b.cfg.Log, "abcp builder registered session=%s generation=%d\n", answer.SessionID[:min(8, len(answer.SessionID))], answer.Generation)
		s := newSession(b, builderproto.NewConn(raw), *answer)
		s.run(ctx)
		return "", true
	default:
		raw.Close()
		return builderproto.CodeProtocol, false
	}
}

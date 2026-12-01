package builderpool

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/ledger"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/supervisor"
)

const testCredential = "pool-credential-0123456789-abcdefghijklmnop"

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

func testFacts() builderproto.Facts {
	return builderproto.Facts{
		AbcpSHA256: strings.Repeat("a", 64),
		Wall:       builderproto.WallFacts{FileSHA256: strings.Repeat("b", 64), BwrapSHA256: strings.Repeat("c", 64), BwrapVersion: "bubblewrap 0.9.0", Links: [][2]string{{"usr/bin", "/bin"}}},
		Ralphex:    []builderproto.Binary{{Path: "/opt/ralphex", SHA256: strings.Repeat("d", 64)}},
		Tools:      []builderproto.Tool{{Name: "git", Version: "git version 2.43.0"}, {Name: "node", Version: "v22.1.0"}},
	}
}

var testSync = builderproto.SyncFacts{WallFileSHA256: strings.Repeat("b", 64),
	Folders: []builderproto.SyncFolder{{Path: "/home/devagent/autobuild-vendor/node", Role: "library", Fingerprint: "fp-node-1"}},
	Files:   []builderproto.SyncFile{{Path: "/opt/abcp", Role: "abcp", SHA256: strings.Repeat("a", 64)}, {Path: "/opt/ralphex", Role: "ralphex", SHA256: strings.Repeat("d", 64)}}}

// writeManifest writes the packer's manifest in its own shape, with the fields ABCP does not read.
func writeManifest(t *testing.T, path string, facts builderproto.SyncFacts) {
	t.Helper()
	folders, files := []map[string]any{}, []map[string]any{}
	for _, folder := range facts.Folders {
		folders = append(folders, map[string]any{"path": folder.Path, "role": folder.Role, "fingerprint": folder.Fingerprint, "entries": 207000, "size": 3 << 30,
			"object": "s3://pack/node.tar.zst", "bytes": 1 << 30, "sha256": strings.Repeat("9", 64)})
	}
	for _, file := range facts.Files {
		files = append(files, map[string]any{"path": file.Path, "role": file.Role, "sha256": file.SHA256, "size": 1024, "mode": "0755", "object": "s3://pack/x"})
	}
	data, _ := json.Marshal(map[string]any{"schema_version": 1, "packed_at": "2026-11-29T10:00:00Z", "wall_file_sha256": facts.WallFileSHA256, "folders": folders, "files": files})
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type harness struct {
	t      *testing.T
	server *Server
	config Config
	log    *syncBuffer
	addr   string
}

func shortTemp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newConfig(t *testing.T, root string) Config {
	t.Helper()
	manifest := filepath.Join(root, "sync-manifest.json")
	writeManifest(t, manifest, testSync)
	peers, _ := builderproto.AllowedPeers([]string{"127.0.0.0/8"})
	pool := Pool{File: PoolFileV1{SchemaVersion: 1, Listen: "127.0.0.1:0", AllowedPeers: []string{"127.0.0.0/8"}, MaxBuilders: 3, SlotsPerBuilder: 2,
		Lanes: []string{"codex-api"}, SyncManifestFile: manifest}, Credentials: [][]byte{[]byte(testCredential)}, KeySHA256: strings.Repeat("f", 64), Peers: peers}
	return Config{Pool: pool, Root: filepath.Join(root, FolderName), Dispatch: true, Facts: func(context.Context) (builderproto.Facts, error) { return testFacts(), nil },
		OwnerCheck: func(runID, _ string, pid int) error {
			if runID == "run-not-owned" || pid != os.Getpid() {
				return errors.New("not the owner")
			}
			return nil
		},
		Timing: Timing{Hello: 2 * time.Second, Heartbeat: time.Second, LostAfter: 5 * time.Second, FactsEvery: time.Hour}}
}

func start(t *testing.T, edit func(*Config)) *harness {
	t.Helper()
	root := shortTemp(t)
	config := newConfig(t, root)
	if edit != nil {
		edit(&config)
	}
	return startWith(t, config)
}

func startWith(t *testing.T, config Config) *harness {
	t.Helper()
	log := &syncBuffer{}
	config.Log = log
	if config.Listener == nil {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		config.Listener = listener
	}
	server, err := Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return &harness{t: t, server: server, config: config, log: log, addr: server.Addr().String()}
}

func goodHello(instance string) *builderproto.Hello {
	facts := testFacts()
	facts.Wall.Probe = "passed"
	return &builderproto.Hello{Protocol: builderproto.Protocol, InstanceID: instance, PrivateIP: "127.0.0.1", Market: "spot", Credential: testCredential,
		BootID: "0b3c2f1e-0000-4000-8000-000000000001", AbcpSHA256: facts.AbcpSHA256, Slots: 2, Wall: facts.Wall, Ralphex: facts.Ralphex, Tools: facts.Tools, Sync: testSync}
}

type fakeBuilder struct {
	conn    *builderproto.Conn
	welcome *builderproto.Welcome
	frames  chan builderproto.Frame
	// leases is the last leases frame's count (-1 before one came); those frames are not queued.
	leases atomic.Int32
}

// connect sends hello and answers the first frame: welcome or refused.
func (h *harness) connect(hello builderproto.Message) (*fakeBuilder, builderproto.Message) {
	h.t.Helper()
	raw, err := net.Dial("tcp", h.addr)
	if err != nil {
		h.t.Fatal(err)
	}
	if hello != nil {
		header, _ := builderproto.Encode(hello)
		if err := builderproto.WriteFrame(raw, header, nil); err != nil {
			h.t.Fatal(err)
		}
	}
	_ = raw.SetReadDeadline(time.Now().Add(10 * time.Second))
	frame, err := builderproto.ReadFrame(raw)
	if err != nil {
		raw.Close()
		return nil, nil
	}
	_ = raw.SetReadDeadline(time.Time{})
	welcome, ok := frame.Message.(*builderproto.Welcome)
	if !ok {
		raw.Close()
		return nil, frame.Message
	}
	b := &fakeBuilder{conn: builderproto.NewConn(raw), welcome: welcome, frames: make(chan builderproto.Frame, 64)}
	b.leases.Store(-1)
	go func() {
		defer close(b.frames)
		for {
			frame, err := b.conn.Receive()
			if err != nil {
				return
			}
			if _, ack := frame.Message.(*builderproto.HeartbeatAck); ack {
				continue
			}
			if leases, ok := frame.Message.(*builderproto.Leases); ok {
				b.leases.Store(int32(leases.Count))
				continue
			}
			b.frames <- frame
		}
	}()
	h.t.Cleanup(func() { b.conn.Close() })
	return b, welcome
}

func (b *fakeBuilder) next(t *testing.T) builderproto.Frame {
	t.Helper()
	select {
	case frame, ok := <-b.frames:
		if !ok {
			t.Fatal("the builder's connection closed")
		}
		return frame
	case <-time.After(10 * time.Second):
		t.Fatal("no frame reached the builder")
	}
	return builderproto.Frame{}
}

func (b *fakeBuilder) quiet(t *testing.T) {
	t.Helper()
	select {
	case frame, ok := <-b.frames:
		if ok {
			t.Fatalf("a %s frame reached the builder", builderproto.TypeOf(frame.Message))
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func (h *harness) socket() string { return filepath.Join(h.config.Root, socketName) }

func (h *harness) reserve(runID string) (builderproto.Lease, error) {
	h.t.Helper()
	client, err := NewClient(h.socket(), strings.Repeat("1", 64))
	if err != nil {
		h.t.Fatal(err)
	}
	client.ReleaseWait = 2 * time.Second
	return client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
}

func noBuilderReason(err error) string {
	var none *builderproto.ErrNoBuilder
	if errors.As(err, &none) {
		return none.Reason
	}
	return fmt.Sprint(err)
}

func TestTheRightHelloIsWelcomed(t *testing.T) {
	h := start(t, nil)
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	if b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	w := b.welcome
	if len(w.SessionID) != 32 || w.Generation != h.server.Generation() || w.HeartbeatSeconds != 1 || w.LostAfterSeconds != 5 ||
		w.MaxHeaderBytes != builderproto.MaxHeaderBytes || w.MaxBodyBytes != builderproto.MaxBodyBytes || w.WindowBytes != builderproto.WindowBytes {
		t.Fatalf("welcome = %#v", w)
	}
	want := fmt.Sprintf("abcp builder registered instance=i-0123456789abcdef0 slots=2 session=%s\n", w.SessionID[:8])
	// serve logs the registration after its welcome.
	waitFor(t, func() bool { return strings.Contains(h.log.String(), "abcp builder registered ") })
	if !strings.Contains(h.log.String(), want) {
		t.Fatalf("log:\n%s", h.log)
	}
	if !strings.Contains(h.log.String(), "abcp builder pool ready=true listen=127.0.0.1:") || !strings.Contains(h.log.String(), "dispatch=true") {
		t.Fatalf("no start line:\n%s", h.log)
	}
	if builders := h.server.Builders(); len(builders) != 1 || builders[0].Slots != 2 || builders[0].SessionID != w.SessionID {
		t.Fatalf("registry = %#v", builders)
	}
}

func TestEveryRefusalHasItsCodeAndTheLogNeverTheCredential(t *testing.T) {
	cases := []struct {
		code  string
		hello func(*builderproto.Hello)
		edit  func(*Config)
	}{
		{builderproto.CodeVersion, func(h *builderproto.Hello) { h.Protocol = "abcp-builder/2" }, nil},
		{builderproto.CodeCredential, func(h *builderproto.Hello) { h.Credential = "another-credential-0123456789-abcdefghijk" }, nil},
		{builderproto.CodeInstanceID, func(h *builderproto.Hello) { h.InstanceID = "i-012345" }, nil},
		{builderproto.CodeAddress, func(h *builderproto.Hello) { h.PrivateIP = "10.40.0.9" }, nil},
		{builderproto.CodeSlots, func(h *builderproto.Hello) { h.Slots = 0 }, nil},
		{builderproto.CodeSlots, func(h *builderproto.Hello) { h.Slots = 3 }, nil},
		{builderproto.CodeWallMismatch, func(h *builderproto.Hello) { h.Wall.FileSHA256 = strings.Repeat("0", 64) }, nil},
		{builderproto.CodeBwrapMismatch, func(h *builderproto.Hello) { h.Wall.BwrapVersion = "bubblewrap 0.8.0" }, nil},
		{builderproto.CodeBwrapMismatch, func(h *builderproto.Hello) { h.Wall.Links = nil }, nil},
		{builderproto.CodeAbcpMismatch, func(h *builderproto.Hello) { h.AbcpSHA256 = strings.Repeat("0", 64) }, nil},
		{builderproto.CodeRalphexMismatch, func(h *builderproto.Hello) { h.Ralphex = nil }, nil},
		{builderproto.CodeRalphexMismatch, func(h *builderproto.Hello) { h.Ralphex[0].SHA256 = strings.Repeat("0", 64) }, nil},
		{builderproto.CodeToolsMismatch, func(h *builderproto.Hello) { h.Tools[1].Version = "v20.0.0" }, nil},
		{builderproto.CodeCanaries, func(h *builderproto.Hello) { h.Wall.CanariesPresent = 1 }, nil},
		{builderproto.CodeProbe, func(h *builderproto.Hello) { h.Wall.Probe = "failed" }, nil},
		{builderproto.CodeSyncMismatch, func(h *builderproto.Hello) { h.Sync = builderproto.SyncFacts{} }, nil},
		{builderproto.CodeSyncMismatch, func(h *builderproto.Hello) {
			h.Sync.Folders = []builderproto.SyncFolder{{Path: testSync.Folders[0].Path, Fingerprint: "fp-node-0"}}
		}, nil},
		{builderproto.CodeSyncMismatch, func(h *builderproto.Hello) {
			h.Sync.Folders = append(append([]builderproto.SyncFolder{}, h.Sync.Folders...), builderproto.SyncFolder{Path: "/x", Fingerprint: "fp"})
		}, nil},
		{builderproto.CodeSyncMismatch, func(h *builderproto.Hello) { h.Sync.Files = h.Sync.Files[:1] }, nil},
		{builderproto.CodeSyncUnavailable, nil, func(c *Config) { c.Pool.File.SyncManifestFile = "/nonexistent/sync-manifest.json" }},
		{builderproto.CodeSyncUnavailable, nil, func(c *Config) {
			other := testSync
			other.WallFileSHA256 = strings.Repeat("0", 64)
			writeManifest(t, c.Pool.File.SyncManifestFile, other)
		}},
		{builderproto.CodeSyncUnavailable, nil, func(c *Config) {
			other := testSync
			other.Files = []builderproto.SyncFile{{Path: "/opt/abcp", Role: "abcp", SHA256: strings.Repeat("0", 64)}, testSync.Files[1]}
			writeManifest(t, c.Pool.File.SyncManifestFile, other)
		}},
		{builderproto.CodeRalphexMismatch, nil, func(c *Config) {
			other := testSync
			other.Files = []builderproto.SyncFile{testSync.Files[0], {Path: "/opt/ralphex-v2", Role: "ralphex", SHA256: strings.Repeat("d", 64)}}
			writeManifest(t, c.Pool.File.SyncManifestFile, other)
		}},
	}
	for _, c := range cases {
		h := start(t, c.edit)
		hello := goodHello("i-0123456789abcdef0")
		if c.hello != nil {
			c.hello(hello)
		}
		b, answer := h.connect(hello)
		refused, ok := answer.(*builderproto.Refused)
		if b != nil || !ok || refused.Code != c.code {
			t.Errorf("%s: answer %#v\n%s", c.code, answer, h.log)
			continue
		}
		if !strings.Contains(h.log.String(), "abcp builder refused peer=127.0.0.1 instance=") || !strings.Contains(h.log.String(), "reason="+c.code) {
			t.Errorf("%s: log:\n%s", c.code, h.log)
		}
		if strings.Contains(h.log.String(), testCredential) || strings.Contains(h.log.String(), "another-credential") || strings.Contains(refused.Detail, "credential-0") {
			t.Errorf("%s: the log or the detail holds a credential", c.code)
		}
	}
}

func TestAFirstFrameThatIsNotHelloOrNoneInTimeIsRefused(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.Hello = 200 * time.Millisecond })
	if _, answer := h.connect(&builderproto.Heartbeat{}); answer == nil || answer.(*builderproto.Refused).Code != builderproto.CodeProtocol {
		t.Fatalf("another frame first: %#v", answer)
	}
	if _, answer := h.connect(nil); answer == nil || answer.(*builderproto.Refused).Code != builderproto.CodeProtocol {
		t.Fatalf("no hello in time: %#v", answer)
	}
}

func TestADuplicateInstanceAndAFullPoolAreRefused(t *testing.T) {
	h := start(t, func(c *Config) { c.Pool.File.MaxBuilders = 1 })
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatal("the first builder was refused")
	}
	if _, answer := h.connect(goodHello("i-0123456789abcdef0")); answer.(*builderproto.Refused).Code != builderproto.CodeDuplicate {
		t.Fatalf("a duplicate: %#v", answer)
	}
	if _, answer := h.connect(goodHello("i-0123456789abcdef1")); answer.(*builderproto.Refused).Code != builderproto.CodePoolFull {
		t.Fatalf("a full pool: %#v", answer)
	}
}

func TestABuilderSilentPastItsTimeIsLostAndItsDispatchGetsLost(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = 400 * time.Millisecond })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	if b == nil {
		t.Fatal("refused")
	}
	lease, err := h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	// The builder sends nothing: within its lost-after time it is lost, and so is the dispatch.
	_, err = lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-1"}, nil)
	if !errors.Is(err, builderproto.ErrBuilderLost) || !strings.Contains(err.Error(), "heartbeat") {
		t.Fatalf("prepare on a lost builder = %v", err)
	}
	waitFor(t, func() bool {
		return strings.Contains(h.log.String(), "abcp builder lost instance=i-0123456789abcdef0 reason=heartbeat after=")
	})
	if !strings.Contains(h.log.String(), "dispatches=1 draining=false") {
		t.Fatalf("log:\n%s", h.log)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.config.Root, leasesName)); len(entries) != 0 {
		t.Fatalf("the lost dispatch's lease is still there: %v", entries)
	}
	if len(h.server.Builders()) != 0 {
		t.Fatal("the lost builder is still registered")
	}
}

func TestHeartbeatsKeepABuilderRegistered(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = 300 * time.Millisecond })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	for i := 0; i < 8; i++ {
		_ = b.conn.Send(&builderproto.Heartbeat{Seq: uint64(i), Dispatches: []builderproto.DispatchState{}}, nil)
		time.Sleep(100 * time.Millisecond)
	}
	if len(h.server.Builders()) != 1 {
		t.Fatalf("a builder sending heartbeats was lost:\n%s", h.log)
	}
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

func TestTheGenerationRisesAtEachStartAndSoDoEpochs(t *testing.T) {
	root := shortTemp(t)
	config := newConfig(t, root)
	first := startWith(t, config)
	if b, _ := first.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatal("refused")
	}
	lease, err := first.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	// The lease file is written before reserved is answered.
	data, err := os.ReadFile(filepath.Join(config.Root, leasesName, leaseName("run-1")))
	if err != nil {
		t.Fatalf("no lease file when reserved came: %v", err)
	}
	var record LeaseV1
	if err := json.Unmarshal(data, &record); err != nil || record.Kind != leaseKind || record.Epoch != lease.Reserved().Epoch || record.State != leaseReserved ||
		record.InstanceID != "i-0123456789abcdef0" || record.OwnerLeaseID != strings.Repeat("1", 64) {
		t.Fatalf("lease file = %s", data)
	}
	if info, _ := os.Stat(filepath.Join(config.Root, leasesName, leaseName("run-1"))); info.Mode().Perm() != 0o600 {
		t.Fatalf("lease file mode %v", info.Mode())
	}
	firstEpoch, firstGeneration := lease.Reserved().Epoch, first.server.Generation()
	if firstEpoch>>32 != firstGeneration {
		t.Fatalf("epoch %d is not of generation %d", firstEpoch, firstGeneration)
	}
	first.server.Close()
	// A serve that stopped without freeing its leases (killed) leaves their files; the next start clears them.
	if err := writeLease(config.Root, record); err != nil {
		t.Fatal(err)
	}
	config.Listener = nil
	second := startWith(t, config)
	if second.server.Generation() != firstGeneration+1 {
		t.Fatalf("generation %d after %d", second.server.Generation(), firstGeneration)
	}
	if !strings.Contains(second.log.String(), "stale_leases=1 kept in builders/leases.previous") {
		t.Fatalf("the last start's lease was not cleared:\n%s", second.log)
	}
	if b, _ := second.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatal("refused")
	}
	again, err := second.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if again.Reserved().Epoch <= firstEpoch {
		t.Fatalf("epoch %d after a restart is not above %d", again.Reserved().Epoch, firstEpoch)
	}
}

func TestReservationsPackTheBusiestBuilderAndAnswerNoBuilderWhenAllAreBusy(t *testing.T) {
	h := start(t, nil)
	if _, err := h.reserve("run-0"); noBuilderReason(err) != ReasonNoneRegistered {
		t.Fatalf("no builder registered: %v", err)
	}
	a, _ := h.connect(goodHello("i-0123456789abcdef0"))
	b, _ := h.connect(goodHello("i-0123456789abcdef1"))
	if a == nil || b == nil {
		t.Fatal("refused")
	}
	var instances []string
	for i := 1; i <= 4; i++ {
		lease, err := h.reserve(fmt.Sprintf("run-%d", i))
		if err != nil {
			t.Fatalf("run-%d: %v", i, err)
		}
		instances = append(instances, fmt.Sprintf("%s/%d", lease.Reserved().InstanceID, lease.Reserved().Slot))
	}
	want := []string{"i-0123456789abcdef0/0", "i-0123456789abcdef0/1", "i-0123456789abcdef1/0", "i-0123456789abcdef1/1"}
	if strings.Join(instances, " ") != strings.Join(want, " ") {
		t.Fatalf("slots %v, want %v", instances, want)
	}
	if _, err := h.reserve("run-5"); noBuilderReason(err) != ReasonAllBusy {
		t.Fatalf("all busy: %v", err)
	}
	// A waiting run asks every 250 ms: all_busy is answered, never logged.
	if strings.Contains(h.log.String(), "no_builder run=run-5") {
		t.Fatalf("log:\n%s", h.log)
	}
}

// An owner check that could not read the runtime catalog this time (its lock busy past its timeout, as five runs
// starting at once did on 2026-11-30) answers owner_unread, which the run asks again after, never not_owner, which
// would keep it local for its whole life. It is logged with its error once a minute at most, and never counts as a run
// waiting for a builder (a lasting one would hold the scaling signal up). Once a check passed, the same run, lease and
// process are not checked against the catalog again for OwnerCheckEvery.
func TestAnOwnerCheckThatCannotReadIsAskedAgainNotRefusedForGood(t *testing.T) {
	var unread atomic.Bool
	var checks atomic.Int32
	unread.Store(true)
	h := start(t, func(c *Config) {
		c.OwnerCheck = func(runID, _ string, pid int) error {
			checks.Add(1)
			if unread.Load() {
				return fmt.Errorf("%w: runtime catalog: %v", ErrOwnerUnread, errors.New("the catalog's lock is busy"))
			}
			if pid != os.Getpid() {
				return errors.New("not the owner")
			}
			return nil
		}
	})
	for i := 0; i < 3; i++ {
		if _, err := h.reserve("run-1"); noBuilderReason(err) != ReasonOwnerUnread {
			t.Fatalf("an unread owner (no builder registered yet): %v", err)
		}
	}
	if builderproto.PermanentNoBuilder[ReasonOwnerUnread] {
		t.Fatal("owner_unread must not hold for the run's whole life")
	}
	if h.server.Capacity().Asking["run-1"] {
		t.Fatal("owner_unread counted as a run waiting for a builder")
	}
	line := "abcp builder pool owner unread run=run-1: the run's owner could not be read: runtime catalog: the catalog's lock is busy"
	if n := strings.Count(h.log.String(), line); n != 1 {
		t.Fatalf("logged %d times, want once a minute:\n%s", n, h.log)
	}
	if strings.Contains(h.log.String(), "no_builder run=run-1") {
		t.Fatalf("owner_unread is logged as a refusal:\n%s", h.log)
	}
	unread.Store(false)
	if _, err := h.reserve("run-1"); noBuilderReason(err) != ReasonNoneRegistered {
		t.Fatalf("asked again once the catalog reads, none registered: %v", err)
	}
	if !h.server.Capacity().Asking["run-1"] {
		t.Fatal("none_registered not counted as waiting")
	}
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatal("refused")
	}
	before := checks.Load()
	if _, err := h.reserve("run-1"); err != nil {
		t.Fatalf("served once a builder is there: %v", err)
	}
	if _, err := h.reserve("run-1"); noBuilderReason(err) != ReasonHeld {
		t.Fatalf("a run holding a lease asks again: %v", err)
	}
	if checks.Load() != before {
		t.Fatalf("the catalog was read again for the same run, lease and process: %d checks after %d", checks.Load(), before)
	}
}

func TestReservationsTheRunMayNotHaveAreRefused(t *testing.T) {
	h := start(t, func(c *Config) { c.Pool.File.MaxBuilders = 3 })
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatal("refused")
	}
	if _, err := h.reserve("run-not-owned"); noBuilderReason(err) != ReasonNotOwner {
		t.Fatalf("not the owner: %v", err)
	}
	client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
	if _, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-1", Lane: "claude-bedrock", RepositoryIdentityDigest: strings.Repeat("2", 64)}); noBuilderReason(err) != ReasonLane {
		t.Fatalf("a lane not pooled: %v", err)
	}
	if _, err := h.reserve("run-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.reserve("run-1"); noBuilderReason(err) != ReasonHeld {
		t.Fatalf("a run holding a lease asks again: %v", err)
	}
	off := start(t, func(c *Config) { c.Dispatch = false })
	if _, err := os.Lstat(off.socket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a pool without dispatch opened its socket")
	}
	if !strings.Contains(off.log.String(), "dispatch=false") {
		t.Fatalf("log:\n%s", off.log)
	}
}

// TestReserveHelperOfAnotherUser connects to the socket as another user (started by the test below).
func TestReserveHelperOfAnotherUser(t *testing.T) {
	socket := os.Getenv("BUILDERPOOL_TEST_SOCKET")
	if socket == "" {
		return
	}
	conn, err := net.Dial("unix", socket)
	if err != nil {
		fmt.Println("REFUSED", err)
		return
	}
	header, _ := builderproto.Encode(&builderproto.Reserve{RunID: "run-1", OwnerLeaseID: strings.Repeat("1", 64), Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
	_ = builderproto.WriteFrame(conn, header, nil)
	frame, err := builderproto.ReadFrame(conn)
	if err != nil {
		fmt.Println("CLOSED", err)
		return
	}
	if none, ok := frame.Message.(*builderproto.NoBuilder); ok {
		fmt.Println("NO_BUILDER", none.Reason)
		return
	}
	fmt.Println("RESERVED")
}

func TestAnotherUserNeverReservesASlot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root can start a process of another user here")
	}
	h := start(t, nil)
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatal("refused")
	}
	// Let another user reach the socket itself, so the uid check is what refuses it.
	for dir := h.config.Root; dir != "/" && dir != os.TempDir(); dir = filepath.Dir(dir) {
		os.Chmod(dir, 0o755)
	}
	os.Chmod(h.socket(), 0o666)
	binary := filepath.Join(shortTemp(t), "builderpool.test")
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(binary, data, 0o755)
	os.Chmod(filepath.Dir(binary), 0o755)
	helper := exec.Command(binary, "-test.run=^TestReserveHelperOfAnotherUser$")
	helper.Dir = "/"
	helper.Env = append(os.Environ(), "BUILDERPOOL_TEST_SOCKET="+h.socket())
	helper.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1000, Gid: 1000}}
	output, _ := helper.CombinedOutput()
	if !strings.Contains(string(output), "NO_BUILDER not_owner") {
		t.Fatalf("another user: %s", output)
	}
	if builders := h.server.Builders(); builders[0].Used != 0 {
		t.Fatal("another user's reservation took a slot")
	}
}

func TestReleaseFreesTheSlotAndAClosedRunSocketCancelsAndReleases(t *testing.T) {
	h := start(t, func(c *Config) { c.Pool.File.MaxBuilders = 1 })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	// A release before anything reached the builder frees the slot at once.
	lease, err := h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.quiet(t)
	waitFor(t, func() bool { return h.server.Builders()[0].Used == 0 })

	// A dispatched lease's release reaches the builder; its released frees the slot.
	lease, err = h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	ref := lease.Reserved().Ref
	prepared := make(chan error, 1)
	go func() {
		_, err := lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-1"}, nil)
		prepared <- err
	}()
	dispatch := b.next(t).Message.(*builderproto.Dispatch)
	if dispatch.Ref != ref || dispatch.RunID != "run-1" || dispatch.Slot != lease.Reserved().Slot {
		t.Fatalf("dispatch = %#v", dispatch)
	}
	_ = b.conn.Send(&builderproto.Prepared{Ref: ref, ArgvPrefix: []string{"/usr/bin/bwrap", "--"}, Isolation: map[string]any{"kind": "bwrap-v1"}}, nil)
	if err := <-prepared; err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() { released <- lease.Release(context.Background()) }()
	if _, ok := b.next(t).Message.(*builderproto.Release); !ok {
		t.Fatal("the release did not reach the builder")
	}
	_ = b.conn.Send(&builderproto.Released{Ref: ref, Removed: true}, nil)
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.server.Builders()[0].Used == 0 })

	// A run whose socket closes has its command cancelled and its slot released by serve.
	lease, err = h.reserve("run-2")
	if err != nil {
		t.Fatal(err)
	}
	ref = lease.Reserved().Ref
	go lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-2"}, nil)
	b.next(t)
	lease.(*clientLease).conn.Close()
	if cancel, ok := b.next(t).Message.(*builderproto.Cancel); !ok || cancel.Ref != ref {
		t.Fatal("serve did not cancel a gone run's command")
	}
	if _, ok := b.next(t).Message.(*builderproto.Release); !ok {
		t.Fatal("serve did not release a gone run's slot")
	}
	if h.server.Builders()[0].Used != 1 {
		t.Fatal("the slot was freed before the builder released it")
	}
	_ = b.conn.Send(&builderproto.Released{Ref: ref, Removed: true}, nil)
	waitFor(t, func() bool { return h.server.Builders()[0].Used == 0 })
}

func rawRun(t *testing.T, h *harness, runID string) (*builderproto.Conn, builderproto.Ref) {
	t.Helper()
	raw, err := net.Dial("unix", h.socket())
	if err != nil {
		t.Fatal(err)
	}
	header, _ := builderproto.Encode(&builderproto.Reserve{RunID: runID, OwnerLeaseID: strings.Repeat("1", 64), Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
	if err := builderproto.WriteFrame(raw, header, nil); err != nil {
		t.Fatal(err)
	}
	frame, err := builderproto.ReadFrame(raw)
	if err != nil {
		t.Fatal(err)
	}
	reserved, ok := frame.Message.(*builderproto.Reserved)
	if !ok {
		t.Fatalf("answer %#v", frame.Message)
	}
	conn := builderproto.NewConn(raw)
	t.Cleanup(func() { conn.Close() })
	return conn, reserved.Ref
}

func TestFramesOfAnotherEpochOrDispatchAreAnsweredStaleAndDropped(t *testing.T) {
	h := start(t, nil)
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	run, ref := rawRun(t, h, "run-1")
	other, otherRef := rawRun(t, h, "run-2")
	_ = other
	old := builderproto.Ref{DispatchID: ref.DispatchID, Epoch: ref.Epoch - 1}
	// From the run: an old epoch, then another run's dispatch.
	for _, bad := range []builderproto.Ref{old, otherRef} {
		_ = run.Send(&builderproto.Cancel{Ref: bad, CommandID: "c", Reason: "cancelled"}, nil)
		frame, err := run.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if stale, ok := frame.Message.(*builderproto.Stale); !ok || stale.Ref != bad {
			t.Fatalf("answer %#v", frame.Message)
		}
	}
	b.quiet(t)
	// The run's own frame passes.
	_ = run.Send(&builderproto.Cancel{Ref: ref, CommandID: "c", Reason: "cancelled"}, nil)
	if cancel, ok := b.next(t).Message.(*builderproto.Cancel); !ok || cancel.Ref != ref {
		t.Fatal("the run's own frame did not pass")
	}
	// From the builder: an old epoch and an unknown dispatch are answered stale and never reach a run.
	for _, bad := range []builderproto.Ref{old, {DispatchID: strings.Repeat("9", 32), Epoch: ref.Epoch}} {
		_ = b.conn.Send(&builderproto.Exit{Ref: bad, CommandID: "c", Outcome: "succeeded"}, nil)
		if stale, ok := b.next(t).Message.(*builderproto.Stale); !ok || stale.Ref != bad {
			t.Fatal("serve did not answer the builder stale")
		}
	}
	_ = b.conn.Send(&builderproto.Exit{Ref: ref, CommandID: "c", Outcome: "succeeded"}, nil)
	frame, err := run.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if exit, ok := frame.Message.(*builderproto.Exit); !ok || exit.Ref != ref {
		t.Fatalf("the run got %#v, not its own exit", frame.Message)
	}
	// A frame from the builder for a dispatch of another builder is stale too.
	second, _ := h.connect(goodHello("i-0123456789abcdef1"))
	_ = second.conn.Send(&builderproto.Exit{Ref: ref, CommandID: "c", Outcome: "succeeded"}, nil)
	if _, ok := second.next(t).Message.(*builderproto.Stale); !ok {
		t.Fatal("another builder's frame for this dispatch was not stale")
	}
}

func TestTheRunsClientRefusesAFrameOfAnotherDispatch(t *testing.T) {
	h := start(t, nil)
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	lease, err := h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	ref := lease.Reserved().Ref
	prepared := make(chan error, 1)
	go func() {
		_, err := lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-1"}, nil)
		prepared <- err
	}()
	b.next(t)
	// serve relays only the lease's own frames; the client checks again, with serve's relay bypassed here.
	client := lease.(*clientLease)
	client.ref = builderproto.Ref{DispatchID: ref.DispatchID, Epoch: ref.Epoch + 1}
	_ = b.conn.Send(&builderproto.Prepared{Ref: ref, ArgvPrefix: []string{"--"}, Isolation: map[string]any{}}, nil)
	select {
	case err := <-prepared:
		t.Fatalf("the client acted on another epoch's prepared: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}

func writePoolFile(t *testing.T, edit func(map[string]any)) (string, string) {
	t.Helper()
	dir := t.TempDir()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	keyFile := filepath.Join(dir, "server.key")
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	credential := filepath.Join(dir, "pool.credential")
	os.WriteFile(credential, []byte(testCredential+"\n"), 0o600)
	file := map[string]any{"schema_version": 1, "listen": "10.40.0.5:18890", "allowed_peers": []string{"10.40.0.0/24", "10.40.1.0/24"},
		"tls_key_file": keyFile, "credential_files": []string{credential}, "sync_manifest_file": filepath.Join(dir, "sync-manifest.json"),
		"max_builders": 20, "slots_per_builder": 2, "lanes": []string{"claude-api", "codex-api"}, "dispatch": false}
	if edit != nil {
		edit(file)
	}
	data, _ := json.Marshal(file)
	path := filepath.Join(dir, "builder-pool.json")
	os.WriteFile(path, data, 0o600)
	pin, _ := builderproto.KeySHA256(key.Public())
	return path, pin
}

func TestThePoolFileLoadsAndRefusesWhatItMustNot(t *testing.T) {
	path, pin := writePoolFile(t, nil)
	pool, err := Load(path, []string{"claude-own"})
	if err != nil {
		t.Fatal(err)
	}
	if pool.KeySHA256 != pin || len(pool.Credentials) != 1 || string(pool.Credentials[0]) != testCredential || pool.File.Dispatch {
		t.Fatalf("pool = %+v", pool.File)
	}
	if !pool.Peers(net.ParseIP("10.40.1.7")) || pool.Peers(net.ParseIP("10.41.0.7")) {
		t.Fatal("allowed_peers")
	}
	refused := map[string]func(map[string]any){
		"a bad account":                       func(f map[string]any) { f["dispatch_accounts"] = []string{"qa user"} },
		"an account twice":                    func(f map[string]any) { f["dispatch_accounts"] = []string{"qa-user-1", "qa-user-1"} },
		"a task not a UUID":                   func(f map[string]any) { f["dispatch_tasks"] = []string{"qa-task"} },
		"an uppercase task":                   func(f map[string]any) { f["dispatch_tasks"] = []string{"0F8E2C1A-6B7D-4E3F-9A1B-2C3D4E5F6A7B"} },
		"prefer_builder without dispatch":     func(f map[string]any) { f["prefer_builder"] = true },
		"accept_on_builders without dispatch": func(f map[string]any) { f["accept_on_builders"] = true },
		"a bring-back budget too small":       func(f map[string]any) { f["bring_back_budget_bytes"] = 1 << 20 },
		"a bring-back budget too large":       func(f map[string]any) { f["bring_back_budget_bytes"] = int64(65) << 30 },
		"a task twice": func(f map[string]any) {
			f["dispatch_tasks"] = []string{"0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b", "0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b"}
		},
		"a wildcard":       func(f map[string]any) { f["listen"] = "0.0.0.0:18890" },
		"a public address": func(f map[string]any) { f["listen"] = "8.8.8.8:18890" },
		"no port":          func(f map[string]any) { f["listen"] = "10.40.0.5" },
		"an account lane":  func(f map[string]any) { f["lanes"] = []string{"claude-own"} },
		"a lane twice":     func(f map[string]any) { f["lanes"] = []string{"codex-api", "codex-api"} },
		"no lanes":         func(f map[string]any) { f["lanes"] = []string{} },
		"a bad CIDR":       func(f map[string]any) { f["allowed_peers"] = []string{"10.40.0.1/24"} },
		"too many slots":   func(f map[string]any) { f["slots_per_builder"] = 9 },
		"an unknown field": func(f map[string]any) { f["extra"] = 1 },
		"no key":           func(f map[string]any) { f["tls_key_file"] = "/nonexistent/server.key" },
		"three credentials": func(f map[string]any) {
			c := f["credential_files"].([]string)
			f["credential_files"] = []string{c[0], c[0], c[0]}
		},
	}
	for name, edit := range refused {
		path, _ := writePoolFile(t, edit)
		_, err := Load(path, []string{"claude-own"})
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	os.Chmod(path, 0o644)
	if _, err := Load(path, nil); err == nil {
		t.Error("a pool file others can read was accepted")
	}
	// PR 3 accepts dispatch, limited to the accounts dispatch_accounts names or not.
	dispatching, _ := writePoolFile(t, func(f map[string]any) {
		f["dispatch"], f["dispatch_accounts"], f["dispatch_tasks"] = true, []string{"stream-a-proof"}, []string{"0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b"}
	})
	if pool, err := Load(dispatching, nil); err != nil || !pool.File.Dispatch || len(pool.File.DispatchAccounts) != 1 || len(pool.File.DispatchTasks) != 1 ||
		pool.File.BringBackBudgetBytes != builderproto.DefaultBringBackBudgetBytes {
		t.Fatalf("dispatch true: %+v %v", pool.File, err)
	}
	many := make([]string, MaxDispatchAccounts+1)
	for index := range many {
		many[index] = fmt.Sprintf("account-%d", index)
	}
	tooMany, _ := writePoolFile(t, func(f map[string]any) { f["dispatch"], f["dispatch_accounts"] = true, many })
	if _, err := Load(tooMany, nil); err == nil {
		t.Error("more accounts than dispatch_accounts may name were accepted")
	}
}

// dispatch_accounts, when it names any, limits builders to the runs made for those accounts; without it any
// dispatchable run may take one.
func TestOnlyTheRunsOfTheAccountsDispatchAccountsNamesTakeABuilder(t *testing.T) {
	h := start(t, func(c *Config) { c.Pool.File.DispatchAccounts = []string{"repo-c-user-qa"} })
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	reserve := func(runID, account string) (builderproto.Lease, error) {
		client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
		return client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), Account: account})
	}
	for _, account := range []string{"repo-c-user-other", ""} {
		if _, err := reserve("run-other-"+fmt.Sprint(len(account)), account); noBuilderReason(err) != ReasonAccount {
			t.Fatalf("account %q: %v", account, err)
		}
	}
	if !builderproto.PermanentNoBuilder[ReasonAccount] || builderproto.PermanentNoBuilder[ReasonAllBusy] {
		t.Fatal("an account not named holds for the run's whole life; all builders busy does not")
	}
	lease, err := reserve("run-qa", "repo-c-user-qa")
	if err != nil {
		t.Fatalf("the named account's run: %v", err)
	}
	lease.Release(context.Background())
	if !strings.Contains(h.log.String(), "reason=account") || !strings.Contains(h.log.String(), "dispatch_accounts=1") {
		t.Fatalf("log:\n%s", h.log)
	}
	// Without the list, any account's run takes one.
	open := start(t, nil)
	if b, _ := open.connect(goodHello("i-0123456789abcdef1")); b == nil {
		t.Fatalf("refused:\n%s", open.log)
	}
	client, _ := NewClient(open.socket(), strings.Repeat("1", 64))
	if _, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-any", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), Account: "repo-c-user-other"}); err != nil {
		t.Fatalf("without dispatch_accounts: %v", err)
	}
	// All builders busy is not logged at every ask.
	if _, err := open.reserve("run-busy-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := open.reserve("run-busy-2"); noBuilderReason(err) != ReasonAllBusy {
		t.Fatalf("a full pool: %v", err)
	}
	if strings.Contains(open.log.String(), "reason=all_busy") {
		t.Fatalf("all_busy was logged:\n%s", open.log)
	}
}

func TestServeRefusesItsOwnAddresses(t *testing.T) {
	addresses, _ := net.InterfaceAddrs()
	var own net.IP
	for _, address := range addresses {
		if ip, _, err := net.ParseCIDR(address.String()); err == nil && !ip.IsLoopback() && ip.To4() != nil {
			own = ip
		}
	}
	if own == nil {
		t.Skip("no address but loopback here")
	}
	cidr := own.String() + "/32"
	peers, _ := builderproto.AllowedPeers([]string{cidr})
	pool := Pool{File: PoolFileV1{Listen: own.String() + ":18890", AllowedPeers: []string{cidr}}, Peers: peers}
	check, err := pool.PeerCheck()
	if err != nil {
		t.Fatal(err)
	}
	if check(own) {
		t.Fatalf("serve accepted its own address %s, which a build on df-live-1 shares", own)
	}
	if check(net.ParseIP("127.0.0.1")) {
		t.Fatal("serve listening on a private address accepted loopback")
	}
	loopback, _ := builderproto.AllowedPeers([]string{"127.0.0.0/8"})
	tests := Pool{File: PoolFileV1{Listen: "127.0.0.1:18890"}, Peers: loopback}
	if check, _ := tests.PeerCheck(); !check(net.ParseIP("127.0.0.1")) {
		t.Fatal("a loopback listener (tests) refused loopback")
	}
}

func TestServeListensWithTLSOnThePoolFilesAddress(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	free.Close()
	path, pin := writePoolFile(t, func(f map[string]any) {
		f["listen"], f["allowed_peers"] = address, []string{"127.0.0.0/8"}
	})
	pool, err := Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeManifest(t, pool.File.SyncManifestFile, testSync)
	config := newConfig(t, shortTemp(t))
	config.Pool = pool
	log := &syncBuffer{}
	config.Log = log
	server, err := Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	tlsConfig, _ := builderproto.ClientTLS([]string{pin})
	conn, err := builderproto.TLSDialer(server.Addr().String(), tlsConfig).Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	header, _ := builderproto.Encode(goodHello("i-0123456789abcdef0"))
	builderproto.WriteFrame(conn, header, nil)
	frame, err := builderproto.ReadFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := frame.Message.(*builderproto.Welcome); !ok {
		t.Fatalf("answer %#v\n%s", frame.Message, log)
	}
	if !strings.Contains(log.String(), "key_sha256="+pin) {
		t.Fatalf("log:\n%s", log)
	}
}

// Stream B's review, finding 2: a stale from a lease's own builder (it no longer holds the dispatch) frees the lease.
func TestAStaleFromTheLeasesOwnBuilderFreesTheSlot(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	freed := func() bool { builders := h.server.Builders(); return len(builders) == 1 && builders[0].Used == 0 }
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	run, ref := rawRun(t, h, "run-1")
	_ = run.Send(&builderproto.Release{Ref: ref}, nil)
	// Nothing reached the builder: serve frees it at once. Dispatch, then release: the builder answers stale.
	waitFor(t, freed)
	run, ref = rawRun(t, h, "run-2")
	_ = run.Send(&builderproto.Dispatch{Ref: ref, RunID: "run-2", Slot: 0}, nil)
	b.next(t)
	_ = run.Send(&builderproto.Release{Ref: ref}, nil)
	b.next(t)
	_ = b.conn.Send(&builderproto.Stale{Ref: ref}, nil)
	waitFor(t, freed)
	if frame, err := run.Receive(); err != nil {
		t.Fatal(err)
	} else if _, ok := frame.Message.(*builderproto.Stale); !ok {
		t.Fatalf("the run got %#v", frame.Message)
	}
}

// flakyListener fails its first accepts with a temporary error, as a process out of file descriptors does.
type flakyListener struct {
	net.Listener
	mu    sync.Mutex
	fails int
}

func (f *flakyListener) Accept() (net.Conn, error) {
	f.mu.Lock()
	if f.fails > 0 {
		f.fails--
		f.mu.Unlock()
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	}
	f.mu.Unlock()
	return f.Listener.Accept()
}

// Stream B's review, finding 4: an accept error ended the listener for good, with no log.
func TestATemporaryAcceptErrorIsRetriedAndLogged(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := start(t, func(c *Config) { c.Listener = &flakyListener{Listener: inner, fails: 3} })
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatalf("no builder registers after the listener's accept failed:\n%s", h.log)
	}
	if strings.Count(h.log.String(), "accept retried") != 1 || !strings.Contains(h.log.String(), "too many open files") {
		t.Fatalf("log:\n%s", h.log)
	}
}

// Stream B's review, finding 6: serve's own addresses were read once, at listen; an address the host gains later was
// accepted as a builder's.
func TestServeRereadsItsOwnAddresses(t *testing.T) {
	gained := net.ParseIP("10.40.0.9")
	addresses := []net.Addr{}
	var mu sync.Mutex
	defer func(saved func() ([]net.Addr, error), every time.Duration) {
		interfaceAddrs, ownAddressesEvery = saved, every
	}(interfaceAddrs, ownAddressesEvery)
	interfaceAddrs = func() ([]net.Addr, error) {
		mu.Lock()
		defer mu.Unlock()
		return append([]net.Addr{}, addresses...), nil
	}
	ownAddressesEvery = 50 * time.Millisecond
	peers, _ := builderproto.AllowedPeers([]string{"10.40.0.0/24"})
	pool := Pool{File: PoolFileV1{Listen: "10.40.0.5:18890", AllowedPeers: []string{"10.40.0.0/24"}}, Peers: peers}
	check, err := pool.PeerCheck()
	if err != nil {
		t.Fatal(err)
	}
	if !check(gained) {
		t.Fatal("a builder's address was refused")
	}
	mu.Lock()
	addresses = append(addresses, &net.IPNet{IP: gained, Mask: net.CIDRMask(24, 32)})
	mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	if check(gained) {
		t.Fatal("an address serve gained after it started listening was accepted as a builder's")
	}
}

// Stream B's review, finding 7: the relay did not hold a run to its credit, so a run sending past its window filled the
// builder's queue (32 MiB) and closed the whole builder session, the other slot's run with it.
func TestARunPastItsCreditLosesItsOwnRelayNotTheBuilders(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	// A builder that registers and then reads nothing more.
	raw, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	header, _ := builderproto.Encode(goodHello("i-0123456789abcdef0"))
	builderproto.WriteFrame(raw, header, nil)
	if frame, err := builderproto.ReadFrame(raw); err != nil {
		t.Fatal(err)
	} else if _, ok := frame.Message.(*builderproto.Welcome); !ok {
		t.Fatalf("answer %#v", frame.Message)
	}
	flooding, floodRef := rawRun(t, h, "run-flood")
	other, otherRef := rawRun(t, h, "run-other")
	_ = other.Send(&builderproto.Dispatch{Ref: otherRef, RunID: "run-other", Slot: 1}, nil)
	_ = flooding.Send(&builderproto.Dispatch{Ref: floodRef, RunID: "run-flood", Slot: 0}, nil)
	chunk := make([]byte, builderproto.ChunkBytes)
	for offset := int64(0); offset < 40<<20; offset += int64(len(chunk)) {
		if flooding.Send(&builderproto.Data{Ref: floodRef, Stream: builderproto.StreamBundle, Offset: offset}, chunk) != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-flooding.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("serve kept relaying a run past its credit")
	}
	time.Sleep(200 * time.Millisecond)
	if builders := h.server.Builders(); len(builders) != 1 {
		t.Fatalf("one run past its credit closed the builder's session:\n%s", h.log)
	}
	select {
	case <-other.Done():
		t.Fatal("the other slot's run lost its relay")
	default:
	}
	if !strings.Contains(h.log.String(), "past its credit") {
		t.Fatalf("log:\n%s", h.log)
	}
}

// Stream B's review, finding 8: a notice's kind was logged as it came, so a builder could put a line of its own in
// serve's log.
func TestANoticeCannotWriteALineOfItsOwnInServesLog(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	_ = b.conn.Send(&builderproto.Notice{Kind: "terminating\nabcp builder registered instance=i-0000000000000000f slots=8 session=forged00", ActionAt: "x"}, nil)
	_ = b.conn.Send(&builderproto.Notice{Kind: "terminating", ActionAt: "2026-11-29T10:02:00Z"}, nil)
	waitFor(t, func() bool { return strings.Contains(h.log.String(), `kind="terminating"`) })
	for _, line := range strings.Split(h.log.String(), "\n") {
		if strings.HasPrefix(line, "abcp builder registered instance=i-0000000000000000f") {
			t.Fatalf("a builder wrote a line in serve's log:\n%s", h.log)
		}
	}
	if !strings.Contains(h.log.String(), "abcp builder notice instance=i-0123456789abcdef0 refused: an unknown kind") {
		t.Fatalf("log:\n%s", h.log)
	}
}

// Stream B's re-check: with the live manifest (it lists the wall file among its files), a builder whose report matches
// registers.
func TestABuilderRegistersAgainstTheLiveManifest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "builderproto", "testdata", "live-sync-manifest-20261129.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(t.TempDir(), "manifest.json")
	os.WriteFile(manifest, data, 0o600)
	os.Chmod(manifest, 0o644)
	live, err := builderproto.ReadSyncManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var abcp, ralphex builderproto.SyncFile
	for _, file := range live.Files {
		switch file.Role {
		case "abcp":
			abcp = file
		case "ralphex":
			ralphex = file
		}
	}
	h := start(t, func(c *Config) {
		c.Pool.File.SyncManifestFile = manifest
		c.Facts = func(context.Context) (builderproto.Facts, error) {
			facts := testFacts()
			facts.AbcpSHA256, facts.Wall.FileSHA256 = abcp.SHA256, live.WallFileSHA256
			facts.Ralphex = []builderproto.Binary{{Path: ralphex.Target, SHA256: ralphex.SHA256}}
			return facts, nil
		}
	})
	hello := goodHello("i-0123456789abcdef0")
	hello.AbcpSHA256, hello.Wall.FileSHA256, hello.Sync = abcp.SHA256, live.WallFileSHA256, live
	hello.Ralphex = []builderproto.Binary{{Path: ralphex.Target, SHA256: ralphex.SHA256}}
	if b, answer := h.connect(hello); b == nil {
		t.Fatalf("a matching builder was refused: %#v\n%s", answer, h.log)
	}
	// The same report with the abcp the builder runs at /usr/local/bin/abcp of another digest is refused.
	other := *hello
	other.InstanceID, other.AbcpSHA256 = "i-0123456789abcdef1", strings.Repeat("0", 64)
	if _, answer := h.connect(&other); answer == nil || answer.(*builderproto.Refused).Code != builderproto.CodeAbcpMismatch {
		t.Fatalf("another abcp: %#v", answer)
	}
}

// Stream B's re-check, item 3: the relay's credit was per stream name the run gave, with no check that the dispatch
// declared it and no total.
func TestTheRelayHoldsARunToItsDeclaredStreamsAndATotal(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	chunk := make([]byte, 512<<10)
	// A stream the dispatch does not declare.
	run, ref := rawRun(t, h, "run-undeclared")
	_ = run.Send(&builderproto.Dispatch{Ref: ref, RunID: "run-undeclared", Slot: 0, Files: []builderproto.FileSpec{{ID: "f0"}}}, nil)
	b.next(t)
	_ = run.Send(&builderproto.Data{Ref: ref, Stream: "file:f9", Offset: 0}, chunk)
	go func(run *builderproto.Conn) {
		for {
			if _, err := run.Receive(); err != nil {
				return
			}
		}
	}(run)
	select {
	case <-run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("serve relayed a stream the dispatch does not declare")
	}
	b.next(t) // its cancel
	b.next(t) // its release
	_ = b.conn.Send(&builderproto.Released{Ref: ref, Removed: true}, nil)
	waitFor(t, func() bool { return h.server.Builders()[0].Used == 0 })
	// Many declared streams, each within its window, past the lease's total.
	var files []builderproto.FileSpec
	for i := 0; i < 20; i++ {
		files = append(files, builderproto.FileSpec{ID: fmt.Sprintf("f%d", i)})
	}
	run, ref = rawRun(t, h, "run-total")
	_ = run.Send(&builderproto.Dispatch{Ref: ref, RunID: "run-total", Slot: 0, Files: files}, nil)
	go func(run *builderproto.Conn) {
		for {
			if _, err := run.Receive(); err != nil {
				return
			}
		}
	}(run)
	for _, file := range files {
		if run.Send(&builderproto.Data{Ref: ref, Stream: builderproto.FileStream(file.ID), Offset: 0}, chunk) != nil {
			break
		}
	}
	select {
	case <-run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("serve relayed past the lease's total")
	}
	if len(h.server.Builders()) != 1 || !strings.Contains(h.log.String(), "past what a run may owe") || !strings.Contains(h.log.String(), "undeclared stream") {
		t.Fatalf("log:\n%s", h.log)
	}
}

// Stream B's re-check, item 4: the previous start's lease files were deleted; they are moved aside for PR 4's resume,
// the last set only.
func TestThePreviousStartsLeasesAreKeptAside(t *testing.T) {
	root := shortTemp(t)
	config := newConfig(t, root)
	first := startWith(t, config)
	first.server.Close()
	lease := LeaseV1{RunID: "run-1", OwnerLeaseID: strings.Repeat("1", 64), InstanceID: "i-0123456789abcdef0", DispatchID: strings.Repeat("d", 32), Epoch: 1<<32 | 1, State: leaseDispatched}
	if err := writeLease(config.Root, lease); err != nil {
		t.Fatal(err)
	}
	config.Listener = nil
	second := startWith(t, config)
	if !strings.Contains(second.log.String(), "stale_leases=1 kept in "+filepath.Join(FolderName, previousLeasesName)) {
		t.Fatalf("log:\n%s", second.log)
	}
	kept, err := os.ReadFile(filepath.Join(config.Root, previousLeasesName, leaseName("run-1")))
	if err != nil || !strings.Contains(string(kept), `"run_id":"run-1"`) {
		t.Fatalf("the previous start's lease was not kept aside: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(config.Root, leasesName)); len(entries) != 0 {
		t.Fatalf("this start's leases hold %v", entries)
	}
	if info, err := os.Stat(filepath.Join(config.Root, previousLeasesName)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("leases.previous: %v", err)
	}
	// A start that finds no lease file keeps the set an earlier start kept aside (Stream B's review of PR 2), and removes
	// only a write's leftovers.
	second.server.Close()
	if err := os.WriteFile(filepath.Join(config.Root, leasesName, ".lease.json.tmp-1"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	config.Listener = nil
	third := startWith(t, config)
	if strings.Contains(third.log.String(), "stale_leases=") {
		t.Fatalf("a start with nothing leased logged stale leases:\n%s", third.log)
	}
	if entries, _ := os.ReadDir(filepath.Join(config.Root, previousLeasesName)); len(entries) != 1 {
		t.Fatalf("leases.previous lost the set kept aside: %v", entries)
	}
	if entries, _ := os.ReadDir(filepath.Join(config.Root, leasesName)); len(entries) != 0 {
		t.Fatalf("a write's leftover was kept: %v", entries)
	}
	// Only the last set is kept: a start that finds lease files replaces it.
	third.server.Close()
	lease.RunID = "run-2"
	if err := writeLease(config.Root, lease); err != nil {
		t.Fatal(err)
	}
	config.Listener = nil
	startWith(t, config)
	entries, _ := os.ReadDir(filepath.Join(config.Root, previousLeasesName))
	if len(entries) != 1 || entries[0].Name() != leaseName("run-2") {
		t.Fatalf("leases.previous = %v, want only run-2's", entries)
	}
}

// Stream B's review of PR 2: the run's client held each stream to its window but not the lease's streams together, so
// an honest run on a builder of many slots (serve's per-lease cap is then small) could go past serve's cap while its
// earlier streams waited for credit, and lose its relay. The client now holds them to the cap serve answers.
func TestAnHonestRunOnABuilderOfManySlotsIsNeverCutOff(t *testing.T) {
	h := start(t, func(c *Config) {
		c.Pool.File.SlotsPerBuilder = 8
		c.Timing.LostAfter = time.Minute
	})
	hello := goodHello("i-0123456789abcdef0")
	hello.Slots = 8
	b, _ := h.connect(hello)
	if b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	lease, err := h.reserve("run-many-slots")
	if err != nil {
		t.Fatal(err)
	}
	if got := lease.Reserved().LeaseWindowBytes; got != maxOwed(8) || got >= 6*builderproto.WindowBytes {
		t.Fatalf("lease window = %d", got)
	}
	// Six declared files of 1 MiB each: their windows together are three times what the lease may owe.
	var files []builderproto.FileSpec
	var streams []builderproto.StreamSource
	data := bytes.Repeat([]byte("x"), builderproto.WindowBytes)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("f%d", i)
		files = append(files, builderproto.FileSpec{ID: id})
		streams = append(streams, builderproto.StreamSource{Name: builderproto.FileStream(id), Limit: int64(len(data)),
			Open: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }})
	}
	// The builder gives credit back late, as a slow disk does.
	go func() {
		ended := 0
		for frame := range b.frames {
			switch message := frame.Message.(type) {
			case *builderproto.Data:
				go func(message *builderproto.Data, n int) {
					time.Sleep(30 * time.Millisecond)
					_ = b.conn.Send(&builderproto.Credit{Ref: message.Ref, Stream: message.Stream, Bytes: int64(n)}, nil)
				}(message, len(frame.Body))
			case *builderproto.End:
				if ended++; ended == len(files) {
					_ = b.conn.Send(&builderproto.Prepared{Ref: message.Ref, ArgvPrefix: []string{"--"}, Isolation: map[string]any{}}, nil)
				}
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := lease.Prepare(ctx, builderproto.Dispatch{RunID: "run-many-slots", Files: files}, streams); err != nil {
		t.Fatalf("an honest dispatch: %v\n%s", err, h.log)
	}
	if strings.Contains(h.log.String(), "closed") {
		t.Fatalf("serve cut the run off:\n%s", h.log)
	}
}

// From live (2026-11-29, 18:27Z): a builder that sent its notice and then stopped was logged "lost ... after=0s" with no
// reason, so its bye could not be told from a dropped connection. The log names the reason and whether it was draining,
// and says once when a builder starts draining; a run's lost frame keeps the protocol's reasons.
func TestServesLogSaysWhyABuilderWasLostAndWhenItStartedDraining(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	if b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	lease, err := h.reserve("run-bye")
	if err != nil {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 4; seq++ {
		_ = b.conn.Send(&builderproto.Heartbeat{Seq: seq, Draining: seq > 1, Dispatches: []builderproto.DispatchState{}}, nil)
	}
	waitFor(t, func() bool {
		return strings.Contains(h.log.String(), "abcp builder draining instance=i-0123456789abcdef0")
	})
	_ = b.conn.Send(&builderproto.Bye{Reason: "stopping"}, nil)
	waitFor(t, func() bool {
		return strings.Contains(h.log.String(), "abcp builder lost instance=i-0123456789abcdef0 reason=bye after=")
	})
	if !strings.Contains(h.log.String(), "dispatches=1 draining=true") || strings.Count(h.log.String(), "abcp builder draining") != 1 {
		t.Fatalf("log:\n%s", h.log)
	}
	// The run is told connection, one of the lost frame's reasons.
	if _, err := lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-bye"}, nil); !errors.Is(err, builderproto.ErrBuilderLost) || !strings.Contains(err.Error(), "connection") {
		t.Fatalf("the run of a builder that said bye = %v", err)
	}
	// A connection that drops is lost as connection, not draining.
	other, _ := h.connect(goodHello("i-0123456789abcdef1"))
	other.conn.Close()
	waitFor(t, func() bool {
		return strings.Contains(h.log.String(), "abcp builder lost instance=i-0123456789abcdef1 reason=connection after=")
	})
	if !strings.Contains(h.log.String(), "reason=connection after=0s dispatches=0 draining=false") {
		t.Fatalf("log:\n%s", h.log)
	}
}

// serve says once when a builder starts draining, never at every heartbeat; a builder that drains drains until it
// goes (Stream B's review of PR 3): a later heartbeat cannot undo it.
func TestServeLogsABuilderStartingToDrainOnlyOnTheChange(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	if b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	for seq, draining := range []bool{false, true, true, true, false, true, true} {
		_ = b.conn.Send(&builderproto.Heartbeat{Seq: uint64(seq + 1), Draining: draining, Dispatches: []builderproto.DispatchState{}}, nil)
	}
	count := func() int {
		return strings.Count(h.log.String(), "abcp builder draining instance=i-0123456789abcdef0\n")
	}
	waitFor(t, func() bool { return count() >= 1 })
	time.Sleep(200 * time.Millisecond)
	if got := count(); got != 1 || h.server.Capacity().Draining != 1 {
		t.Fatalf("draining logged %d times:\n%s", got, h.log)
	}
}

const qaTask = "0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b"

// From live (2026-11-29): Repo C submits every customer build as its operator (operator-p1), so the delegated actor
// never names the person. dispatch_tasks names the product tasks that may go to builders; dispatch_accounts still
// names delegated actors (a proof's own admissions), and a run named by either may go. With both empty any may.
func TestOnlyTheRunsOfTheTasksOrActorsThePoolFileNamesTakeABuilder(t *testing.T) {
	h := start(t, func(c *Config) {
		c.Pool.File.DispatchTasks, c.Pool.File.DispatchAccounts = []string{qaTask}, []string{"stream-a-proof"}
	})
	if b, _ := h.connect(goodHello("i-0123456789abcdef0")); b == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	if !strings.Contains(h.log.String(), "dispatch_accounts=1 dispatch_tasks=1") {
		t.Fatalf("ready line:\n%s", h.log)
	}
	reserve := func(runID, account, task string) (builderproto.Lease, error) {
		client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
		return client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64),
			Account: account, ProductTaskID: task})
	}
	// An unlisted task of the operator stays local, as task; a development run (no task) of another actor, as account.
	if _, err := reserve("run-other-task", "operator-p1", "11111111-2222-4333-8444-555555555555"); noBuilderReason(err) != ReasonTask {
		t.Fatalf("an unlisted task: %v", err)
	}
	if _, err := reserve("run-development", "operator-p1", ""); noBuilderReason(err) != ReasonAccount {
		t.Fatalf("a development run of another actor: %v", err)
	}
	if !builderproto.PermanentNoBuilder[ReasonTask] || !strings.Contains(h.log.String(), "reason=task") || !strings.Contains(h.log.String(), "reason=account") {
		t.Fatalf("log:\n%s", h.log)
	}
	// QA's task goes, whoever the actor; so does a run of a listed actor without a listed task.
	lease, err := reserve("run-qa", "operator-p1", qaTask)
	if err != nil {
		t.Fatalf("the listed task's run: %v", err)
	}
	lease.Release(context.Background())
	waitFor(t, func() bool { return h.server.Builders()[0].Used == 0 })
	lease, err = reserve("run-proof", "stream-a-proof", "")
	if err != nil {
		t.Fatalf("the listed actor's run: %v", err)
	}
	lease.Release(context.Background())
	// Tasks only: a development run has no task to match.
	tasksOnly := start(t, func(c *Config) { c.Pool.File.DispatchTasks = []string{qaTask} })
	tasksOnly.connect(goodHello("i-0123456789abcdef1"))
	client, _ := NewClient(tasksOnly.socket(), strings.Repeat("1", 64))
	if _, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-dev", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), Account: "stream-a-proof"}); noBuilderReason(err) != ReasonTask {
		t.Fatalf("a development run with tasks only: %v", err)
	}
	// Both lists empty: anything dispatchable goes.
	open := start(t, nil)
	open.connect(goodHello("i-0123456789abcdef2"))
	client, _ = NewClient(open.socket(), strings.Repeat("1", 64))
	if _, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-any", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), Account: "operator-p1", ProductTaskID: "11111111-2222-4333-8444-555555555555"}); err != nil {
		t.Fatalf("with both lists empty: %v", err)
	}
}

// GET /v1/capacity's builder numbers (PR 3): every registered builder's slots, the held and free ones, and the slots
// any build may use, which are 0 while dispatch is limited by dispatch_tasks or dispatch_accounts.
func TestThePoolsCapacityNumbersKnowWhetherDispatchIsLimited(t *testing.T) {
	for _, limited := range []bool{true, false} {
		h := start(t, func(c *Config) {
			if limited {
				c.Pool.File.DispatchTasks = []string{qaTask}
			}
		})
		first, _ := h.connect(goodHello("i-0123456789abcdef0"))
		second, _ := h.connect(goodHello("i-0123456789abcdef1"))
		if first == nil || second == nil {
			t.Fatalf("refused:\n%s", h.log)
		}
		client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
		if _, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-qa", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), ProductTaskID: qaTask}); err != nil {
			t.Fatal(err)
		}
		_ = second.conn.Send(&builderproto.Heartbeat{Seq: 1, Draining: true, Dispatches: []builderproto.DispatchState{}}, nil)
		waitFor(t, func() bool { return h.server.Capacity().Draining == 1 })
		numbers := h.server.Capacity()
		want := Capacity{Registered: 2, Draining: 1, Slots: 4, Running: 1, Free: 1, OpenSlots: 2}
		if limited {
			want.OpenSlots = 0
		}
		leased := numbers.Leased
		numbers.Leased, numbers.Asking = nil, nil
		if !reflect.DeepEqual(numbers, want) || !leased["run-qa"] || len(leased) != 1 {
			t.Fatalf("limited %t: %+v, want %+v", limited, numbers, want)
		}
		if h.server.Dispatches(Candidate{Lane: "codex-api", Account: "operator-p1", Task: qaTask}) != true ||
			h.server.Dispatches(Candidate{Lane: "claude-own", Account: "operator-p1", Task: qaTask}) ||
			h.server.Dispatches(Candidate{Lane: "codex-api", Account: "operator-p1", Task: "11111111-2222-4333-8444-555555555555"}) == limited {
			t.Fatalf("limited %t: who a builder could take", limited)
		}
	}
}

// memorySink keeps a command's output for the client's tests.
type memorySink struct{}

func (memorySink) WriteBytes(name, kind string, data []byte) (ledger.EvidenceRef, error) {
	return ledger.EvidenceRef{URI: "memory:" + name, Kind: kind}, nil
}

// waitingBringBack is a run whose fetches wait for the setup lease another run holds: until their context ends.
type waitingBringBack struct{ started chan struct{} }

func (b *waitingBringBack) Fetch(ctx context.Context, fetch builderproto.Fetch, _ string, _ func() bool) (string, string, *builderproto.MoveRef) {
	close(b.started)
	<-ctx.Done()
	return fetch.Previous, builderproto.RefusedUnavailable, nil
}

func (b *waitingBringBack) Append(builderproto.Append, []byte) error { return errors.New("refused") }

func (b *waitingBringBack) BundleDir() (string, error) {
	return os.MkdirTemp("", "abcp-test-fetch-back-")
}

// runOnFakeBuilder reserves, prepares and starts a command on a fake builder, and answers the lease, the builder and
// the command's result when Run returns.
func runOnFakeBuilder(t *testing.T, h *harness, b *fakeBuilder, bringBack builderproto.BringBack, ctx context.Context) (builderproto.Lease, chan error) {
	t.Helper()
	client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
	client.CancelGrace = 200 * time.Millisecond
	lease, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-1", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
	if err != nil {
		t.Fatal(err)
	}
	lease.SetBringBack(bringBack)
	prepared := make(chan error, 1)
	go func() {
		_, err := lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-1"}, nil)
		prepared <- err
	}()
	dispatch := b.next(t).Message.(*builderproto.Dispatch)
	_ = b.conn.Send(&builderproto.Prepared{Ref: dispatch.Ref, ArgvPrefix: []string{"--"}, Isolation: map[string]any{}}, nil)
	if err := <-prepared; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := lease.Run(ctx, supervisor.Command{Argv: []string{"/r"}, Cwd: "/b/run-1/repo", Timeout: time.Minute,
			Stdout: supervisor.EvidenceSink{Writer: memorySink{}, Name: "stdout"}, Stderr: supervisor.EvidenceSink{Writer: memorySink{}, Name: "stderr"}})
		done <- err
	}()
	return lease, done
}

func emptyExit(ref builderproto.Ref, command string) *builderproto.Exit {
	empty := builderproto.StreamSummary{SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	now := builderproto.FormatTime(time.Now())
	return &builderproto.Exit{Ref: ref, CommandID: command, Outcome: "canceled", ExitCode: -1, StartedAt: now, EndedAt: now, Stdout: empty, Stderr: empty}
}

// From PR 3's review: at exit the run waited for the fetch being applied, which waits for the setup lease, with no way
// to stop: a cancel could wait minutes behind another run's setup. A run being stopped waits CancelGrace at most.
func TestACancelledRunDoesNotWaitForeverForAFetchBeingApplied(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := &waitingBringBack{started: make(chan struct{})}
	_, done := runOnFakeBuilder(t, h, b, waiting, ctx)
	start := b.next(t).Message.(*builderproto.Start)
	head := strings.Repeat("a", 40)
	_ = b.conn.Send(&builderproto.Fetch{Ref: start.Ref, Seq: 1, Head: head, Previous: head}, nil)
	<-waiting.started
	cancel()
	b.next(t) // the cancel
	_ = b.conn.Send(emptyExit(start.Ref, start.CommandID), nil)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled run waited for its fetch's setup lease")
	}
}

// From PR 3's review: the builder's notice that a mirrored file is no longer appended to has no body; the run refuses
// it, owes no credit for it, and keeps its lease.
func TestANoticeWithNoBodyIsRefusedAndTheLeaseKept(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lease, done := runOnFakeBuilder(t, h, b, &waitingBringBack{started: make(chan struct{})}, ctx)
	start := b.next(t).Message.(*builderproto.Start)
	for _, notice := range []*builderproto.Append{
		{Ref: start.Ref, Kind: builderproto.AppendProgress, Name: "progress-plan.txt", Offset: 20, Size: 31, PrefixSHA256: strings.Repeat("c", 64)},
		{Ref: start.Ref, Kind: builderproto.AppendProgress, Name: "progress-other.txt", Offset: 20, Size: 4},
	} {
		_ = b.conn.Send(notice, nil)
	}
	_ = b.conn.Send(emptyExit(start.Ref, start.CommandID), nil)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a run told of a mirror's notices = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit")
	}
	b.quiet(t)
	if refused := lease.(interface{ Refused() int }).Refused(); refused != 2 {
		t.Fatalf("refused %d", refused)
	}
}

// prefer_builder loads only with dispatch, shows in the ready line, and a preferring run's choice is logged once.
func TestAPoolPreferringBuildersSaysSoAndLogsEachRunsChoiceOnce(t *testing.T) {
	preferring, _ := writePoolFile(t, func(f map[string]any) { f["dispatch"], f["prefer_builder"] = true, true })
	if pool, err := Load(preferring, nil); err != nil || !pool.File.PreferBuilder {
		t.Fatalf("prefer_builder with dispatch: %+v %v", pool.File, err)
	}
	h := start(t, func(c *Config) { c.Pool.File.PreferBuilder = true })
	if !strings.Contains(h.log.String(), "prefer_builder=true") {
		t.Fatalf("ready line:\n%s", h.log)
	}
	client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
	reserve := func(runID string) error {
		_, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), Prefer: true})
		return err
	}
	for i := 0; i < 3; i++ {
		if err := reserve("run-early"); noBuilderReason(err) != ReasonNoneRegistered {
			t.Fatalf("no builder yet: %v", err)
		}
	}
	h.connect(goodHello("i-0123456789abcdef0"))
	if err := reserve("run-late"); err != nil {
		t.Fatal(err)
	}
	// serve logs the choice once it has answered.
	waitFor(t, func() bool { return strings.Contains(h.log.String(), "builder preferred: reserved run=run-late") })
	if strings.Count(h.log.String(), "builder preferred: none free, local run=run-early reason=none_registered") != 1 ||
		!strings.Contains(h.log.String(), "builder preferred: reserved run=run-late instance=i-0123456789abcdef0") {
		t.Fatalf("log:\n%s", h.log)
	}
	// Without prefer_builder the ready line says so.
	if plain := start(t, nil); !strings.Contains(plain.log.String(), "prefer_builder=false") {
		t.Fatalf("ready line:\n%s", plain.log)
	}
}

// Stream B's review of PR 3: a slot serve reserves is a build about to come, but the builder counted a dispatch only
// once its frame arrived, so its state file said 0 and scale-in could take it. serve tells each builder its leases at
// once: after welcome, on every reservation and every release.
func TestServeTellsEachBuilderItsLeasesAtOnce(t *testing.T) {
	h := start(t, nil)
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	waitFor(t, func() bool { return b.leases.Load() == 0 })
	lease, err := h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return b.leases.Load() == 1 })
	if _, err := h.reserve("run-2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return b.leases.Load() == 2 })
	// A release before anything reached the builder frees the slot at once.
	if err := lease.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return b.leases.Load() == 1 })
}

// Stream B's review of PR 3 at d137938: tellLeases read the count under the lock and sent it after, so a reserve's 1
// could reach the builder after a later release's 0, leaving a held lease unprotected or, here, a free builder counted
// busy. Reserves and releases racing on two goroutines must always leave the builder told the count serve holds.
func TestTheLastLeaseCountABuilderGetsIsServesOwn(t *testing.T) {
	h := start(t, nil)
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	waitFor(t, func() bool { return b.leases.Load() == 0 })
	for i := 0; i < 50; i++ {
		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(run string) {
				defer wg.Done()
				lease, err := h.reserve(run)
				if err != nil {
					return
				}
				_ = lease.Release(context.Background())
			}(fmt.Sprintf("run-%d-%d", i, g))
		}
		wg.Wait()
		waitFor(t, func() bool { return b.leases.Load() == 0 })
	}
}

// Stream B's review of PR 3: serve learned a builder drains only from its next heartbeat, and a builder started again
// after a notice was taken as not draining. A notice of termination or Spot's interruption drains it at once, and so
// does its hello saying it drains; a rebalance does not.
func TestServeTakesABuildersDrainFromItsNoticeAndItsHello(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	_ = b.conn.Send(&builderproto.Notice{Kind: "rebalance", ActionAt: "2026-11-29T20:00:00Z"}, nil)
	waitFor(t, func() bool { return strings.Contains(h.log.String(), `kind="rebalance"`) })
	if h.server.Capacity().Draining != 0 {
		t.Fatal("a rebalance drained the builder")
	}
	_ = b.conn.Send(&builderproto.Notice{Kind: "terminating", ActionAt: "2026-11-29T20:02:00Z"}, nil)
	waitFor(t, func() bool { return h.server.Capacity().Draining == 1 })
	if _, err := h.reserve("run-1"); noBuilderReason(err) != ReasonAllBusy {
		t.Fatalf("a draining builder was leased: %v", err)
	}
	hello := goodHello("i-0123456789abcdef1")
	hello.Draining = true
	if again, _ := h.connect(hello); again == nil {
		t.Fatalf("refused:\n%s", h.log)
	}
	waitFor(t, func() bool { return h.server.Capacity().Draining == 2 })
}

// Stream B's review of PR 3: waiting_for_builder counted runs that would never take a builder. serve keeps the runs
// that asked in the last seconds and were told no builder slot is free; a run refused for good (its task, its owner)
// or reserved one is not among them.
func TestServeKnowsWhichRunsAskedAndFoundNoBuilderFree(t *testing.T) {
	h := start(t, func(c *Config) { c.Pool.File.DispatchTasks = []string{qaTask} })
	client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
	ask := func(runID, task string) error {
		_, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: runID, Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64), ProductTaskID: task})
		return err
	}
	if err := ask("run-qa", qaTask); noBuilderReason(err) != ReasonNoneRegistered {
		t.Fatalf("no builder yet: %v", err)
	}
	if err := ask("run-customer", "11111111-2222-4333-8444-555555555555"); noBuilderReason(err) != ReasonTask {
		t.Fatalf("an unlisted task: %v", err)
	}
	if err := ask("run-not-owned", qaTask); noBuilderReason(err) != ReasonNotOwner {
		t.Fatalf("not the owner: %v", err)
	}
	asking := h.server.Capacity().Asking
	if !asking["run-qa"] || asking["run-customer"] || asking["run-not-owned"] || len(asking) != 1 {
		t.Fatalf("asking = %v", asking)
	}
	h.connect(goodHello("i-0123456789abcdef0"))
	if err := ask("run-qa", qaTask); err != nil {
		t.Fatal(err)
	}
	if asking := h.server.Capacity().Asking; asking["run-qa"] {
		t.Fatalf("a run reserved a slot is still asking: %v", asking)
	}
}

// stagingBringBack stages bundles in its own folder and records where each arrived.
type stagingBringBack struct {
	dir     string
	bundles chan string
	refuse  error
}

func (b *stagingBringBack) Fetch(_ context.Context, fetch builderproto.Fetch, bundle string, _ func() bool) (string, string, *builderproto.MoveRef) {
	b.bundles <- bundle
	return fetch.Head, "", nil
}

func (b *stagingBringBack) Append(builderproto.Append, []byte) error { return b.refuse }

func (b *stagingBringBack) BundleDir() (string, error) { return os.MkdirTemp(b.dir, "fetch-") }

// Stream B's review of PR 3: a lease's bundles arrive where its run stages them (on the product repository's own
// filesystem), never in the host's /tmp; past the dispatch's bring-back budget, or too many refused appends, the lease
// ends and the run stops as its bring-back failing.
func TestALeaseStagesBundlesWhereItsRunSaysAndHoldsItsBudget(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter, c.Pool.File.BringBackBudgetBytes = time.Minute, 64<<10 })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	staging := &stagingBringBack{dir: t.TempDir(), bundles: make(chan string, 1)}
	lease, done := runOnFakeBuilder(t, h, b, staging, context.Background())
	if got := lease.Reserved().BringBackBudgetBytes; got != 64<<10 {
		t.Fatalf("the budget serve answered = %d", got)
	}
	start := b.next(t).Message.(*builderproto.Start)
	previous, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	_ = b.conn.Send(&builderproto.Fetch{Ref: start.Ref, Seq: 1, Head: head, Previous: previous, Bundle: true}, nil)
	window := builderproto.NewWindow(builderproto.WindowBytes)
	go func() {
		for frame := range b.frames {
			if credit, ok := frame.Message.(*builderproto.Credit); ok {
				window.Credit(credit.Stream, credit.Bytes)
			}
		}
	}()
	bundle := bytes.Repeat([]byte("x"), 1000)
	if _, _, err := builderproto.SendStream(context.Background(), b.conn, window, start.Ref, builderproto.FetchStream(1), bytes.NewReader(bundle), 1<<20); err != nil {
		t.Fatal(err)
	}
	if path := <-staging.bundles; !strings.HasPrefix(path, staging.dir+"/") {
		t.Fatalf("the bundle arrived at %s", path)
	}
	// Past the budget: the lease ends.
	for offset := int64(0); offset < 80<<10; offset += 16 << 10 {
		_ = b.conn.Send(&builderproto.Append{Ref: start.Ref, Kind: builderproto.AppendSessions, Name: "a.jsonl", Offset: offset, Size: 1 << 20}, make([]byte, 16<<10))
	}
	select {
	case err := <-done:
		if !errors.Is(err, builderproto.ErrBringBackFailed) {
			t.Fatalf("past the budget = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the lease went past its budget")
	}
}

func TestTooManyRefusedAppendsEndTheLease(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	staging := &stagingBringBack{dir: t.TempDir(), bundles: make(chan string, 1), refuse: builderproto.ErrMirrorRefusedOften}
	_, done := runOnFakeBuilder(t, h, b, staging, context.Background())
	start := b.next(t).Message.(*builderproto.Start)
	_ = b.conn.Send(&builderproto.Append{Ref: start.Ref, Kind: builderproto.AppendSessions, Name: "a.jsonl", Size: 1}, nil)
	select {
	case err := <-done:
		if !errors.Is(err, builderproto.ErrBringBackFailed) {
			t.Fatalf("too many refusals = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the lease went on")
	}
}

// noteRecovery sends a run's recovery note on a connection of its own, as abcp run does (PR 4).
func noteRecovery(t *testing.T, h *harness, recovery builderproto.Recovery) {
	t.Helper()
	client, err := NewClient(h.socket(), strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	client.NoteRecovery(context.Background(), recovery)
}

// PR 4: abcp run's recovery is a line of serve's, once per recovery, and only from the run's own owner; a reason that is
// not one of the three, or numbers that are not a recovery's, write nothing.
func TestARunsRecoveryIsLoggedOnceAndOnlyFromItsOwner(t *testing.T) {
	h := start(t, nil)
	note := builderproto.Recovery{RunID: "run-1", Reason: builderproto.RecoveryBuilderLost, Attempt: 2, Losses: 1, Limit: 2}
	noteRecovery(t, h, note)
	noteRecovery(t, h, note)
	moved := note
	moved.Reason, moved.Attempt, moved.Losses = builderproto.RecoveryDraining, 3, 1
	noteRecovery(t, h, moved)
	for _, bad := range []builderproto.Recovery{
		{RunID: "run-not-owned", Reason: builderproto.RecoveryBuilderLost, Attempt: 2, Losses: 1, Limit: 2},
		{RunID: "run-1", Reason: "a line of its own\nabcp builder registered", Attempt: 4, Losses: 1, Limit: 2},
		{RunID: "run-1", Reason: builderproto.RecoveryRestart, Attempt: 5, Losses: 3, Limit: 2},
	} {
		noteRecovery(t, h, bad)
	}
	// A reservation still works on the socket afterwards.
	if _, err := h.reserve("run-2"); noBuilderReason(err) != ReasonNoneRegistered {
		t.Fatalf("reserve after notes = %v", err)
	}
	log := h.log.String()
	if strings.Count(log, "abcp builder pool recovery starting run=run-1 reason=builder_lost attempt=2 losses=1 of 2\n") != 1 ||
		strings.Count(log, "abcp builder pool recovery starting run=run-1 reason=draining attempt=3 losses=1 of 2\n") != 1 ||
		strings.Count(log, "recovery starting") != 2 {
		t.Fatalf("log:\n%s", log)
	}
}

// PR 4: a run paused for a person gives its slot back with a release serve logs once; a builder's exit that says it
// moved (its machine going) is logged once as it is relayed; and a released slot is free before the run hears it, so
// a run that asks again at once is never told it holds a lease still.
func TestServeLogsAPausedRunsReleaseAndAMovedDispatchAndFreesTheSlotFirst(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	lease, done := runOnFakeBuilder(t, h, b, nil, context.Background())
	start := b.next(t).Message.(*builderproto.Start)
	// Its machine is going: it says so before it moves the dispatch.
	_ = b.conn.Send(&builderproto.Notice{Kind: "spot_interruption", ActionAt: "2026-11-30T12:02:00Z"}, nil)
	exit := emptyExit(start.Ref, start.CommandID)
	exit.Moved = "spot_interruption"
	_ = b.conn.Send(exit, nil)
	if err := <-done; !errors.Is(err, builderproto.ErrBuilderMoved) {
		t.Fatalf("a moved exit = %v", err)
	}
	released := make(chan error, 1)
	go func() { released <- lease.ReleaseBecause(context.Background(), builderproto.ReleasePaused) }()
	release, ok := b.next(t).Message.(*builderproto.Release)
	if !ok || release.Reason != builderproto.ReleasePaused {
		t.Fatalf("the release = %#v", release)
	}
	_ = b.conn.Send(&builderproto.Released{Ref: start.Ref, Removed: true}, nil)
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	// At once: no wait for serve to free it.
	if numbers := h.server.Capacity(); numbers.Running != 0 || numbers.Leased["run-1"] {
		t.Fatalf("the released slot is still held: %+v", numbers)
	}
	// The first builder drains: the run asks again at once, and another builder takes it.
	h.connect(goodHello("i-0123456789abcdef1"))
	again, err := h.reserve("run-1")
	if err != nil {
		t.Fatalf("a run asking again at once = %v", err)
	}
	again.Release(context.Background())
	log := h.log.String()
	if strings.Count(log, "abcp builder pool dispatch moved run=run-1 instance=i-0123456789abcdef0 slot=0 reason=spot_interruption\n") != 1 ||
		strings.Count(log, "abcp builder pool slot given back run=run-1 instance=i-0123456789abcdef0 slot=0 reason=paused\n") != 1 {
		t.Fatalf("log:\n%s", log)
	}
}

// PR 4: a run whose builder was lost is dispatched again on another builder, under a higher epoch; anything the lost
// builder's dispatch sends later, from it come back or from the new builder, is answered stale and reaches no run, and
// the stale tells the builder to remove that dispatch's folder.
func TestADispatchAgainAfterALostBuilderFencesTheOldOne(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = 500 * time.Millisecond })
	first, _ := h.connect(goodHello("i-0123456789abcdef0"))
	second, _ := h.connect(goodHello("i-0123456789abcdef1"))
	keep := func(b *fakeBuilder) chan struct{} {
		stop := make(chan struct{})
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for seq := uint64(1); ; seq++ {
				select {
				case <-stop:
					return
				case <-ticker.C:
					_ = b.conn.Send(&builderproto.Heartbeat{Seq: seq, Dispatches: []builderproto.DispatchState{}}, nil)
				}
			}
		}()
		return stop
	}
	stopSecond := keep(second)
	defer close(stopSecond)
	lease, err := h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	old := lease.Reserved()
	if old.InstanceID != "i-0123456789abcdef0" {
		t.Fatalf("the first lease = %+v", old)
	}
	go lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-1"}, nil)
	first.next(t)
	// The first builder goes silent: it is lost, and the run hears it.
	waitFor(t, func() bool { return !lease.(*clientLease).current() })
	if err := lease.(*clientLease).lostErr(); !errors.Is(err, builderproto.ErrBuilderLost) || errors.Is(err, builderproto.ErrRelayEnded) {
		t.Fatalf("the run's loss = %v", err)
	}
	lease.Release(context.Background())
	again, err := h.reserve("run-1")
	if err != nil {
		t.Fatal(err)
	}
	now := again.Reserved()
	if now.InstanceID != "i-0123456789abcdef1" || now.Epoch <= old.Epoch || now.DispatchID == old.DispatchID {
		t.Fatalf("the dispatch again = %+v after %+v", now, old)
	}
	// The lost builder comes back (a new session) and sends for its old dispatch; so does the new builder.
	back, _ := h.connect(goodHello("i-0123456789abcdef0"))
	for _, b := range []*fakeBuilder{back, second} {
		_ = b.conn.Send(&builderproto.Exit{Ref: old.Ref, CommandID: "c", Outcome: "succeeded"}, nil)
		if stale, ok := b.next(t).Message.(*builderproto.Stale); !ok || stale.Ref != old.Ref {
			t.Fatal("a frame of the lost dispatch was not answered stale")
		}
	}
	// The new lease hears only its own builder.
	go again.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-1"}, nil)
	if dispatch := second.next(t).Message.(*builderproto.Dispatch); dispatch.Ref != now.Ref {
		t.Fatalf("the new dispatch = %#v", dispatch)
	}
	if !again.(*clientLease).current() {
		t.Fatalf("the new lease was touched: %v", again.(*clientLease).lostErr())
	}
}

// PR 4: serve that stops tells each run's relay so (bye) and closes the relays before its builders, so a run hears serve
// is stopping (a planned restart, never a loss), never that its builder was lost. A relay that ends without that word
// (serve gone) is a relay ended (a restart, counted).
func TestARunHearsServeStopAndARelayEndApart(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	lease, done := runOnFakeBuilder(t, h, b, nil, context.Background())
	b.next(t)
	h.server.Close()
	err := <-done
	if !errors.Is(err, builderproto.ErrBuilderLost) || !errors.Is(err, builderproto.ErrServeStopping) || errors.Is(err, builderproto.ErrRelayEnded) {
		t.Fatalf("the run at serve's stop = %v", err)
	}
	lease.Release(context.Background())

	// serve gone without a word: its relays end as a crash ends them.
	h = start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ = h.connect(goodHello("i-0123456789abcdef0"))
	lease, done = runOnFakeBuilder(t, h, b, nil, context.Background())
	b.next(t)
	h.server.mu.Lock()
	for conn := range h.server.runs {
		conn.Close()
	}
	h.server.mu.Unlock()
	err = <-done
	if !errors.Is(err, builderproto.ErrBuilderLost) || !errors.Is(err, builderproto.ErrRelayEnded) || errors.Is(err, builderproto.ErrServeStopping) {
		t.Fatalf("the run at serve's end = %v", err)
	}
	lease.Release(context.Background())
}

// Review of PR 4, finding 8: a builder whose machine is not going (it sent no notice) cannot move a run. Its moved exit
// or its draining refusal is taken as a broken builder: never relayed as a move, the builder lost (leased nothing
// more), and each of its runs told so, a loss that counts.
func TestAMoveWithoutANoticeIsABuilderLostNotAMove(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	_, done := runOnFakeBuilder(t, h, b, nil, context.Background())
	start := b.next(t).Message.(*builderproto.Start)
	exit := emptyExit(start.Ref, start.CommandID)
	exit.Moved = "spot_interruption"
	_ = b.conn.Send(exit, nil)
	err := <-done
	if !errors.Is(err, builderproto.ErrBuilderLost) || errors.Is(err, builderproto.ErrBuilderMoved) {
		t.Fatalf("a moved exit without a notice = %v", err)
	}
	waitFor(t, func() bool { return len(h.server.Builders()) == 0 })
	if !strings.Contains(h.log.String(), `abcp builder closed instance=i-0123456789abcdef0 reason=protocol detail="a move without a notice of termination"`) ||
		!strings.Contains(h.log.String(), "abcp builder lost instance=i-0123456789abcdef0 reason=protocol") || strings.Contains(h.log.String(), "dispatch moved") {
		t.Fatalf("log:\n%s", h.log)
	}

	// A draining refusal at prepare from a builder that sent no notice: the run hears a loss, not a refusal.
	b, _ = h.connect(goodHello("i-0123456789abcdef1"))
	client, _ := NewClient(h.socket(), strings.Repeat("1", 64))
	lease, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-2", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
	if err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() {
		_, err := lease.Prepare(context.Background(), builderproto.Dispatch{RunID: "run-2"}, nil)
		prepared <- err
	}()
	dispatch := b.next(t).Message.(*builderproto.Dispatch)
	_ = b.conn.Send(&builderproto.Failed{Ref: dispatch.Ref, Stage: "prepare", Code: "draining"}, nil)
	if err := <-prepared; !errors.Is(err, builderproto.ErrBuilderLost) || errors.Is(err, builderproto.ErrBuilderBusy) {
		t.Fatalf("a draining refusal without a notice = %v", err)
	}
}

// fakeServeSocket answers one reservation on a socket of its own as serve does, then does what then says.
func fakeServeSocket(t *testing.T, then func(net.Conn)) *Client {
	t.Helper()
	socket := filepath.Join(shortTemp(t), "dispatch.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		if _, err := builderproto.ReadFrame(raw); err != nil {
			return
		}
		header, _ := builderproto.Encode(&builderproto.Reserved{Ref: builderproto.Ref{DispatchID: strings.Repeat("d", 32), Epoch: 1<<32 | 1},
			InstanceID: "i-0123456789abcdef0", LeaseWindowBytes: 2 << 20})
		builderproto.WriteFrame(raw, header, nil)
		then(raw)
	}()
	client, err := NewClient(socket, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// Review of PR 4, finding 6: only a relay that ends between frames, closed or reset, is serve gone (a restart); a frame
// that does not decode, or is cut or too large, is the relay broken, a loss.
func TestOnlyARelayThatEndsIsARestart(t *testing.T) {
	for name, then := range map[string]func(net.Conn){
		"closed": func(raw net.Conn) {},
		"a bad header": func(raw net.Conn) {
			builderproto.WriteFrame(raw, []byte(`{"type":"no_such_frame"}`), nil)
			time.Sleep(time.Second)
		},
		"a cut frame":   func(raw net.Conn) { raw.Write([]byte{0, 0, 0, 40, '{'}) },
		"a huge header": func(raw net.Conn) { raw.Write([]byte{0xff, 0xff, 0xff, 0xff}); time.Sleep(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			client := fakeServeSocket(t, then)
			lease, err := client.Reserve(context.Background(), builderproto.Reserve{RunID: "run-1", Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("2", 64)})
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return !lease.(*clientLease).current() })
			err = lease.(*clientLease).lostErr()
			if !errors.Is(err, builderproto.ErrBuilderLost) || errors.Is(err, builderproto.ErrRelayEnded) != (name == "closed") {
				t.Fatalf("the run's loss = %v", err)
			}
			lease.Release(context.Background())
		})
	}
}

// keptSink keeps what a command's sinks were given, by name.
type keptSink struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (k *keptSink) WriteBytes(name, kind string, data []byte) (ledger.EvidenceRef, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.data == nil {
		k.data = map[string][]byte{}
	}
	k.data[name] = append([]byte(nil), data...)
	return ledger.EvidenceRef{URI: "memory:" + name, Kind: kind, SHA256: "x"}, nil
}

func (k *keptSink) get(name string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return string(k.data[name])
}

func summaryOf(data string) builderproto.StreamSummary {
	return summary([]byte(data), false)
}

// PR 5: once the engine's command has ended, the run asks the same builder for its acceptance through serve's relay:
// accept goes to the builder, accept_prepared comes back, and each acceptance command goes through start, output and
// exit marked with its phase, its output written to its own sinks and checked against the exit's counts. The engine's
// head and output stay the engine's; a phase the builder never prepared, an exit naming a head and output that is not
// what the exit counts are refused.
func TestAnAcceptanceGoesThroughTheRelayInItsPhase(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	lease, done := runOnFakeBuilder(t, h, b, &waitingBringBack{started: make(chan struct{})}, context.Background())
	engine := b.next(t).Message.(*builderproto.Start)
	if engine.Phase != "" {
		t.Fatalf("the engine's start names a phase: %q", engine.Phase)
	}
	exit := emptyExit(engine.Ref, engine.CommandID)
	exit.Outcome, exit.ExitCode, exit.Head = "succeeded", 0, strings.Repeat("a", 40)
	_ = b.conn.Send(exit, nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("a", 40)
	sinks := &keptSink{}
	command := func(name string) supervisor.Command {
		return supervisor.Command{Argv: []string{"/usr/bin/bash", "-lc", "check"}, Cwd: "/b/.accept-k/checkout", Env: []string{"HOME=/b/.accept-k/home"}, Timeout: time.Minute,
			Stdout: supervisor.EvidenceSink{Writer: sinks, Name: name + "-stdout"}, Stderr: supervisor.EvidenceSink{Writer: sinks, Name: name + "-stderr"}}
	}
	if _, err := lease.RunPhase(context.Background(), builderproto.PhaseAccept, command("early")); err == nil {
		t.Fatal("a command of a phase the builder never prepared was started")
	}
	type accepted struct {
		prepared builderproto.AcceptPrepared
		err      error
	}
	accepting := make(chan accepted, 1)
	go func() {
		prepared, err := lease.Accept(context.Background(), builderproto.Accept{Phase: builderproto.PhaseAccept, Head: head})
		accepting <- accepted{prepared, err}
	}()
	accept, ok := b.next(t).Message.(*builderproto.Accept)
	if !ok || accept.Ref != engine.Ref || accept.Phase != builderproto.PhaseAccept || accept.Head != head {
		t.Fatalf("the accept the builder got = %#v", accept)
	}
	_ = b.conn.Send(&builderproto.AcceptPrepared{Ref: accept.Ref, Phase: builderproto.PhaseAccept, Checkout: "/b/.accept-k/checkout",
		Folders: map[string]string{"HOME": "/b/.accept-k/home"}, ArgvPrefix: []string{"/usr/bin/bwrap", "--chdir", "/b/.accept-k/checkout", "--"},
		Isolation: map[string]any{"kind": "bwrap-v1"}}, nil)
	got := <-accepting
	if got.err != nil || got.prepared.Checkout != "/b/.accept-k/checkout" || got.prepared.Folders["HOME"] != "/b/.accept-k/home" {
		t.Fatalf("accept = %+v %v", got.prepared, got.err)
	}
	run := func(name string) (chan supervisor.Result, chan error, *builderproto.Start) {
		results, errs := make(chan supervisor.Result, 1), make(chan error, 1)
		go func() {
			result, err := lease.RunPhase(context.Background(), builderproto.PhaseAccept, command(name))
			results <- result
			errs <- err
		}()
		frame := b.next(t)
		for {
			if _, credit := frame.Message.(*builderproto.Credit); !credit {
				break
			}
			frame = b.next(t)
		}
		start := frame.Message.(*builderproto.Start)
		if start.Phase != builderproto.PhaseAccept || start.Cwd != "/b/.accept-k/checkout" || start.Argv[0] != "/usr/bin/bash" {
			t.Fatalf("the acceptance's start = %v", start)
		}
		return results, errs, start
	}
	results, errs, start := run("first")
	_ = b.conn.Send(&builderproto.Started{Ref: start.Ref, CommandID: start.CommandID, Phase: start.Phase, PID: 7, PGID: 7, StartedAt: builderproto.FormatTime(time.Now())}, nil)
	_ = b.conn.Send(&builderproto.Output{Ref: start.Ref, CommandID: start.CommandID, Phase: start.Phase, Stream: "stdout"}, []byte("checked\n"))
	_ = b.conn.Send(&builderproto.Exit{Ref: start.Ref, CommandID: start.CommandID, Phase: start.Phase, Outcome: string(supervisor.OutcomeExited), ExitCode: 3,
		StartedAt: builderproto.FormatTime(time.Now()), EndedAt: builderproto.FormatTime(time.Now()), Stdout: summaryOf("checked\n"), Stderr: summaryOf("")}, nil)
	result, err := <-results, <-errs
	if err != nil || result.Outcome != supervisor.OutcomeExited || result.ExitCode != 3 || result.PID != 7 || sinks.get("first-stdout") != "checked\n" ||
		strings.Join(result.Argv, " ") != "/usr/bin/bwrap --chdir /b/.accept-k/checkout -- /usr/bin/bash -lc check" {
		t.Fatalf("an acceptance command = %+v %v %q", result, err, sinks.get("first-stdout"))
	}
	if lease.Head() != head {
		t.Fatalf("the acceptance changed the engine's head: %q", lease.Head())
	}
	if stdout, _ := lease.Output(); stdout.Bytes != 0 {
		t.Fatalf("the acceptance's output became the engine's: %+v", stdout)
	}
	// Output that is not what the exit counts fails the command, as the engine's does.
	results, errs, start = run("second")
	_ = b.conn.Send(&builderproto.Output{Ref: start.Ref, CommandID: start.CommandID, Phase: start.Phase, Stream: "stdout"}, []byte("half"))
	_ = b.conn.Send(&builderproto.Exit{Ref: start.Ref, CommandID: start.CommandID, Phase: start.Phase, Outcome: "succeeded",
		StartedAt: builderproto.FormatTime(time.Now()), EndedAt: builderproto.FormatTime(time.Now()), Stdout: summaryOf("half and more"), Stderr: summaryOf("")}, nil)
	if <-results; !errors.Is(<-errs, builderproto.ErrOutputIncomplete) {
		t.Fatal("an acceptance's output that is not what its exit counts was taken")
	}
	// An acceptance's exit names no head; one that does breaks the protocol.
	results, errs, start = run("third")
	_ = b.conn.Send(&builderproto.Exit{Ref: start.Ref, CommandID: start.CommandID, Phase: start.Phase, Outcome: "succeeded", Head: head,
		StartedAt: builderproto.FormatTime(time.Now()), EndedAt: builderproto.FormatTime(time.Now()), Stdout: summaryOf(""), Stderr: summaryOf("")}, nil)
	if <-results; !errors.Is(<-errs, builderproto.ErrFrame) {
		t.Fatal("an acceptance's exit naming a head was taken")
	}
}

// PR 5: a builder that refuses the acceptance (a head other than its own, a checkout or wall it could not make) answers
// failed, which the run takes as the acceptance not prepared there.
func TestAnAcceptanceTheBuilderRefusesIsNotPrepared(t *testing.T) {
	h := start(t, func(c *Config) { c.Timing.LostAfter = time.Minute })
	b, _ := h.connect(goodHello("i-0123456789abcdef0"))
	lease, done := runOnFakeBuilder(t, h, b, &waitingBringBack{started: make(chan struct{})}, context.Background())
	engine := b.next(t).Message.(*builderproto.Start)
	_ = b.conn.Send(emptyExit(engine.Ref, engine.CommandID), nil)
	<-done
	if _, err := lease.Accept(context.Background(), builderproto.Accept{Phase: "accept_twice", Head: strings.Repeat("a", 40)}); err == nil {
		t.Fatal("an accept of no acceptance phase was sent")
	}
	refused := make(chan error, 1)
	go func() {
		_, err := lease.Accept(context.Background(), builderproto.Accept{Phase: builderproto.PhaseAccept, Head: strings.Repeat("a", 40)})
		refused <- err
	}()
	accept := b.next(t).Message.(*builderproto.Accept)
	_ = b.conn.Send(&builderproto.Failed{Ref: accept.Ref, Stage: "accept", Code: "head", Words: "the candidate head is not this builder's"}, nil)
	if err := <-refused; !errors.Is(err, builderproto.ErrPrepareFailed) || !strings.Contains(err.Error(), "head") {
		t.Fatalf("a refused acceptance = %v", err)
	}
}

// PR 5: accept_on_builders loads only with dispatch (TestThePoolFileLoadsAndRefusesWhatItMustNot refuses it without),
// and the ready line says whether it is on.
func TestAPoolAcceptingOnBuildersLoadsOnlyWithDispatchAndSaysSo(t *testing.T) {
	accepting, _ := writePoolFile(t, func(f map[string]any) { f["dispatch"], f["accept_on_builders"] = true, true })
	if pool, err := Load(accepting, nil); err != nil || !pool.File.AcceptOnBuilders {
		t.Fatalf("accept_on_builders with dispatch: %+v %v", pool.File, err)
	}
	off, _ := writePoolFile(t, func(f map[string]any) { f["accept_on_builders"] = true })
	if _, err := Load(off, nil); err == nil || !strings.Contains(err.Error(), "accept_on_builders is only for a pool file with \"dispatch\": true") {
		t.Fatalf("accept_on_builders without dispatch: %v", err)
	}
	if h := start(t, func(c *Config) { c.Pool.File.AcceptOnBuilders = true }); !strings.Contains(h.log.String(), "accept_on_builders=true") {
		t.Fatalf("ready line:\n%s", h.log)
	}
	if plain := start(t, nil); !strings.Contains(plain.log.String(), "accept_on_builders=false") {
		t.Fatalf("ready line:\n%s", plain.log)
	}
}

package builderpool

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/enginelane"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/recovery"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/runtimecatalog"
	"github.com/pankajleh/autonomous-builder-control-plane/internal/serviceapi"
)

// No-builder reasons (§3.7).
const (
	ReasonOff            = "off"
	ReasonLane           = "lane"
	ReasonNoneRegistered = "none_registered"
	ReasonAllBusy        = "all_busy"
	ReasonNotOwner       = "not_owner"
	ReasonHeld           = "held"
	// ReasonOwnerUnread: the owner check could not read the runtime catalog this time (its lock busy past its timeout, a
	// record mid-write) or the caller's process: no answer about the run, so the run asks again, as for all_busy. Never
	// not_owner, which holds for the run's whole life: one busy read sent a waiting run local for good (2026-11-30).
	ReasonOwnerUnread = "owner_unread"
	// ReasonAccount and ReasonTask: the pool file limits dispatch to dispatch_accounts and dispatch_tasks, and names
	// neither the run's delegated actor nor its product task (ReasonTask when it limits by tasks and the run has one,
	// or limits by tasks only).
	ReasonAccount = "account"
	ReasonTask    = "task"
	// ReasonOpenModel: an open-model run whose provider and model the pool file's open_models does not name (PR 6).
	ReasonOpenModel = "open_model"
)

// OwnerCheckEvery is how long an owner check that passed holds for the same run, lease and caller process, whose
// identity (PID, start, boot) is read again at each ask instead (§3.7).
const OwnerCheckEvery = 30 * time.Second

type ownerProof struct {
	process recovery.ProcessIdentity
	at      time.Time
}

// ErrOwnerUnread wraps an owner check's error when what it reads (the runtime catalog, the caller's process) could not be
// read this time: reserve answers owner_unread, which the run asks again after, rather than not_owner.
var ErrOwnerUnread = errors.New("the run's owner could not be read")

var instancePattern = regexp.MustCompile(`^i-([0-9a-f]{8}|[0-9a-f]{17})$`)

// Timing is the pool's clock: monotonic timers only, never a clock compared across machines.
type Timing struct {
	Hello, Heartbeat, LostAfter, FactsEvery time.Duration
}

// DefaultTiming is §3.4 and §3.5's.
var DefaultTiming = Timing{Hello: 10 * time.Second, Heartbeat: 10 * time.Second, LostAfter: 30 * time.Second, FactsEvery: 10 * time.Minute}

// Config is one pool's serve side.
type Config struct {
	Pool Pool
	// Listener yields builders' connections, transport already applied; nil listens with TLS on the pool file's listen.
	Listener net.Listener
	// Root is <service root>/builders.
	Root string
	// Dispatch answers reservations; without it every one is no_builder off and no socket is opened.
	Dispatch bool
	// Facts computes serve's own facts, at start and every Timing.FactsEvery.
	Facts func(context.Context) (builderproto.Facts, error)
	// OwnerCheck proves the process pid holds run runID's active owner lease ownerLeaseID.
	OwnerCheck func(runID, ownerLeaseID string, pid int) error
	Log        io.Writer
	Timing     Timing
}

// Server is a running pool.
type Server struct {
	cfg        Config
	generation uint64
	listener   net.Listener
	socket     net.Listener
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	mu       sync.Mutex
	facts    builderproto.Facts
	builders map[string]*session
	order    uint64
	n        uint32
	leases   map[string]*lease
	byRun    map[string]*lease
	runs     map[*builderproto.Conn]bool
	// preferred are the runs whose builder preference was logged; asked, when each run last asked and was told no
	// builder slot is free now (none registered, all busy): what GET /v1/capacity's waiting_for_builder counts.
	preferred map[string]bool
	asked     map[string]time.Time
	// recoveries are the runs' recoveries logged (run/attempt), so each is logged once (PR 4).
	recoveries map[string]bool
	// owners are the owner checks that passed, by run, lease and caller PID, with the caller's process identity: a waiting
	// run asks every 250 ms, and each full check reads the whole runtime catalog under its lock, which five runs starting
	// at once contended for (2026-11-30). Within OwnerCheckEvery only the process's identity is read again (/proc, no
	// lock). unreadLogged is when each run's owner_unread was last logged, once a minute at most.
	owners       map[string]ownerProof
	unreadLogged map[string]time.Time
}

// AskedWithin is how recent a run's ask, answered no builder free, must be to count as waiting for a builder: a waiting
// run asks every 250 ms, so one that stopped asking (it took a slot, or was refused for good) is soon not counted.
const AskedWithin = 5 * time.Second

type session struct {
	hello    builderproto.Hello
	conn     *builderproto.Conn
	id       string
	order    uint64
	used     map[int]*lease
	draining bool
	// noticed says the builder said its machine is going (a terminating or spot_interruption notice, or a hello that
	// drains): only then is its moved exit, or its draining refusal, a move (PR 4).
	noticed    bool
	lost       bool
	lastMu     sync.Mutex
	lastSeen   time.Time
	registered time.Time
	// leaseSend orders tellLeases' reads and sends, so the last count the builder gets is never older than the
	// last change: a reserve's 1 can't overtake a later release's 0 on the way.
	leaseSend sync.Mutex
}

func (b *session) touch() {
	b.lastMu.Lock()
	b.lastSeen = time.Now()
	b.lastMu.Unlock()
}

func (b *session) silentFor() time.Duration {
	b.lastMu.Lock()
	defer b.lastMu.Unlock()
	return time.Since(b.lastSeen)
}

type lease struct {
	record  LeaseV1
	ref     builderproto.Ref
	builder *session
	run     *builderproto.Conn
	// provider and model are an open-model run's engine as it reserved (PR 6): its dispatch must name the same, and a
	// lane run's none.
	provider, model string
	// sent is each of the run's streams' bytes relayed to the builder and not yet credited back, owed their sum, and
	// declared the streams its dispatch names: a run past a stream's window, past what a lease may owe in all, or on a
	// stream its dispatch does not declare loses its own relay, never the builder's session (another slot's run shares
	// it).
	sent     map[string]int64
	owed     int64
	declared map[string]bool
}

// maxOwed is what one lease may owe its builder in all: half the builder's connection queue, shared by its slots, so
// every slot's run together never fills it.
func maxOwed(slots int) int64 {
	return int64(builderproto.DefaultMaxQueued / 2 / max(slots, 1))
}

// Capacity is the pool's numbers for GET /v1/capacity (PR 3): the builders registered, those draining, every
// registered builder's slots whatever dispatch's limit (Slots), the leases held (Running) and the free slots of the
// builders not draining (Free); OpenSlots, the slots of the builders not draining that any build may use (0 while
// dispatch is off or limited by dispatch_tasks or dispatch_accounts); and the runs holding a lease.
type Capacity struct {
	Registered, Draining, Slots, Running, Free, OpenSlots int
	Leased                                                map[string]bool
	// Asking are the runs that asked within AskedWithin and were told no builder slot is free.
	Asking map[string]bool
}

// Capacity answers the pool's numbers now.
func (s *Server) Capacity() Capacity {
	s.mu.Lock()
	defer s.mu.Unlock()
	open := s.cfg.Dispatch && len(s.cfg.Pool.File.DispatchTasks) == 0 && len(s.cfg.Pool.File.DispatchAccounts) == 0
	out := Capacity{Leased: map[string]bool{}}
	for _, b := range s.builders {
		if b.lost {
			continue
		}
		out.Registered++
		out.Slots += b.hello.Slots
		out.Running += len(b.used)
		if b.draining {
			out.Draining++
			continue
		}
		out.Free += b.hello.Slots - len(b.used)
		if open {
			out.OpenSlots += b.hello.Slots
		}
	}
	for run := range s.byRun {
		out.Leased[run] = true
	}
	out.Asking = map[string]bool{}
	for run, at := range s.asked {
		if time.Since(at) <= AskedWithin {
			out.Asking[run] = true
		}
	}
	return out
}

// Candidate is a run as serve's lists compare it: its engine lane, or its open-model provider and model (PR 6), and
// whom and what it is for.
type Candidate struct {
	Lane, Provider, Model, Account, Task string
}

// Dispatches reports whether a run could take a builder slot: dispatch is on, its lane is pooled (or its open model is
// one open_models names), and dispatch_tasks or dispatch_accounts names it, or neither names anything.
func (s *Server) Dispatches(candidate Candidate) bool {
	if !s.cfg.Dispatch {
		return false
	}
	return s.cfg.Pool.File.pooled(candidate.Lane, candidate.Provider, candidate.Model) &&
		s.cfg.Pool.File.dispatchRefused(candidate.Account, candidate.Task) == ""
}

// BuilderInfo is one registered builder, for tests and the capacity read (PR 3).
type BuilderInfo struct {
	InstanceID string
	SessionID  string
	Slots      int
	Used       int
}

// Start writes the next generation, clears the last start's leases, computes serve's facts, then listens.
func Start(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Root == "" || cfg.Facts == nil || cfg.Log == nil {
		return nil, errors.New("the builder pool needs its folder, its facts and a log")
	}
	if cfg.Dispatch && cfg.OwnerCheck == nil {
		return nil, errors.New("the builder pool's dispatch needs the owner check")
	}
	if cfg.Timing == (Timing{}) {
		cfg.Timing = DefaultTiming
	}
	if err := privateFolder(cfg.Root); err != nil {
		return nil, err
	}
	generation, err := nextGeneration(cfg.Root, time.Now())
	if err != nil {
		return nil, err
	}
	stale, err := setAsideLeases(cfg.Root)
	if err != nil {
		return nil, err
	}
	factsCtx, cancelFacts := context.WithTimeout(ctx, time.Minute)
	facts, err := cfg.Facts(factsCtx)
	cancelFacts()
	if err != nil {
		return nil, fmt.Errorf("serve's own facts: %w", err)
	}
	s := &Server{cfg: cfg, generation: generation, facts: facts, builders: map[string]*session{}, leases: map[string]*lease{}, byRun: map[string]*lease{}, runs: map[*builderproto.Conn]bool{},
		preferred: map[string]bool{}, asked: map[string]time.Time{}, recoveries: map[string]bool{},
		owners: map[string]ownerProof{}, unreadLogged: map[string]time.Time{}}
	s.ctx, s.cancel = context.WithCancel(ctx)
	if cfg.Dispatch {
		if s.socket, err = listenSocket(cfg.Root); err != nil {
			return nil, err
		}
	}
	if s.listener = cfg.Listener; s.listener == nil {
		if s.listener, err = listenTLS(cfg.Pool, s.logf); err != nil {
			if s.socket != nil {
				s.socket.Close()
			}
			return nil, err
		}
	}
	if stale > 0 {
		fmt.Fprintf(cfg.Log, "abcp builder pool stale_leases=%d kept in %s (generation %d fences them)\n", stale, filepath.Join(FolderName, previousLeasesName), generation-1)
	}
	identityWords := ""
	if cfg.Pool.Identity != nil {
		identityWords = " identity=" + cfg.Pool.Identity.Region
	}
	fmt.Fprintf(cfg.Log, "abcp builder pool ready=true listen=%s key_sha256=%s max_builders=%d dispatch=%t dispatch_accounts=%d dispatch_tasks=%d prefer_builder=%t accept_on_builders=%t open_models=%d generation=%d%s\n",
		s.listener.Addr(), cfg.Pool.KeySHA256, cfg.Pool.File.MaxBuilders, cfg.Dispatch, len(cfg.Pool.File.DispatchAccounts), len(cfg.Pool.File.DispatchTasks),
		cfg.Dispatch && cfg.Pool.File.PreferBuilder, cfg.Dispatch && cfg.Pool.File.AcceptOnBuilders, len(cfg.Pool.File.OpenModels), generation, identityWords)
	s.wg.Add(2)
	go s.acceptBuilders()
	go s.refreshFacts()
	if s.socket != nil {
		s.wg.Add(1)
		go s.acceptRuns()
	}
	return s, nil
}

func listenTLS(pool Pool, log func(string, ...any)) (net.Listener, error) {
	config, err := builderproto.ServerTLS(pool.Key)
	if err != nil {
		return nil, err
	}
	check, err := pool.PeerCheck()
	if err != nil {
		return nil, err
	}
	raw, err := net.Listen("tcp", pool.File.Listen)
	if err != nil {
		return nil, err
	}
	return builderproto.TLSListener(raw, config, check, pool.File.MaxBuilders+4, log), nil
}

func listenSocket(root string) (net.Listener, error) {
	path := filepath.Join(root, socketName)
	if len(path) > maxSocketPath {
		return nil, fmt.Errorf("the dispatch socket's path %s is longer than %d bytes", path, maxSocketPath)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s is there and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// Generation answers this start's generation.
func (s *Server) Generation() uint64 { return s.generation }

// Addr answers the builders' listener's address.
func (s *Server) Addr() net.Addr { return s.listener.Addr() }

// Builders answers the registered builders.
func (s *Server) Builders() []BuilderInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]BuilderInfo, 0, len(s.builders))
	for _, b := range s.builders {
		out = append(out, BuilderInfo{InstanceID: b.hello.InstanceID, SessionID: b.id, Slots: b.hello.Slots, Used: len(b.used)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstanceID < out[j].InstanceID })
	return out
}

// Close stops the listener and the socket and closes every connection.
func (s *Server) Close() error {
	s.cancel()
	err := s.listener.Close()
	if s.socket != nil {
		err = errors.Join(err, s.socket.Close())
	}
	// The runs' relays close first, each told serve is stopping (bye): a planned stop never costs a run a loss, and no
	// run hears its builder was lost (PR 4). Then the builders' connections close, which fences every dispatch they hold.
	s.mu.Lock()
	var runs, builders []*builderproto.Conn
	for conn := range s.runs {
		runs = append(runs, conn)
	}
	for _, b := range s.builders {
		builders = append(builders, b.conn)
	}
	s.mu.Unlock()
	var told sync.WaitGroup
	for _, conn := range runs {
		told.Add(1)
		go func(conn *builderproto.Conn) {
			defer told.Done()
			conn.CloseAfter(&builderproto.Bye{Reason: "stopping"}, 2*time.Second)
		}(conn)
	}
	told.Wait()
	for _, conn := range builders {
		conn.Close()
	}
	s.wg.Wait()
	if s.socket != nil {
		_ = os.Remove(filepath.Join(s.cfg.Root, socketName))
	}
	return err
}

func (s *Server) logf(format string, args ...any) { fmt.Fprintf(s.cfg.Log, format+"\n", args...) }

func (s *Server) refreshFacts() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.Timing.FactsEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
			facts, err := s.cfg.Facts(ctx)
			cancel()
			if err != nil {
				s.logf("abcp builder pool facts unchanged: recomputing them failed: %v", err)
				continue
			}
			s.mu.Lock()
			s.facts = facts
			s.mu.Unlock()
		}
	}
}

func (s *Server) acceptBuilders() {
	defer s.wg.Done()
	for {
		// A temporary error (out of file descriptors, an aborted connection) is retried with backoff and logged at most
		// once a minute; only the listener's close ends the loop.
		raw, err := builderproto.AcceptRetry(s.listener, s.ctx.Done(), s.logf, "builders'")
		if err != nil {
			if s.ctx.Err() == nil {
				s.logf("abcp builder pool listener ended: %v", err)
			}
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveBuilder(raw)
		}()
	}
}

// bounded cuts words to at most n bytes.
func bounded(words string, n int) string {
	if len(words) > n {
		return words[:n]
	}
	return words
}

func randomHex(bytes int) string {
	buffer := make([]byte, bytes)
	if _, err := rand.Read(buffer); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buffer)
}

// refuse answers a refusal on a connection no reader has yet, then closes it.
func refuse(raw net.Conn, code, detail string) {
	header, _ := builderproto.Encode(&builderproto.Refused{Code: code, Detail: detail})
	_ = raw.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = builderproto.WriteFrame(raw, header, nil)
	raw.Close()
}

func (s *Server) serveBuilder(raw net.Conn) {
	// The connection holds its pending slot until its hello is answered.
	defer builderproto.Settle(raw)
	peer := builderproto.PeerIP(raw.RemoteAddr())
	_ = raw.SetReadDeadline(time.Now().Add(s.cfg.Timing.Hello))
	frame, err := builderproto.ReadFirstFrame(raw)
	if err != nil {
		s.logf("abcp builder refused peer=%s reason=%s detail=%q", peer, builderproto.CodeProtocol, "no hello in time, or a frame that does not decode")
		refuse(raw, builderproto.CodeProtocol, "the first frame must be hello, within its time")
		return
	}
	_ = raw.SetReadDeadline(time.Time{})
	hello, ok := frame.Message.(*builderproto.Hello)
	if !ok {
		s.logf("abcp builder refused peer=%s reason=%s detail=%q", peer, builderproto.CodeProtocol, "the first frame is "+builderproto.TypeOf(frame.Message))
		refuse(raw, builderproto.CodeProtocol, "the first frame must be hello")
		return
	}
	instance := "-"
	if instancePattern.MatchString(hello.InstanceID) {
		instance = hello.InstanceID
	}
	var identity InstanceIdentity
	code, detail := s.checkHello(hello, peer, &identity)
	conn := builderproto.NewConn(raw)
	var b *session
	if code == "" {
		b, code, detail = s.register(hello, conn)
	}
	if code != "" {
		// The credential is never logged: only that it was refused; nor the identity document, only why it was.
		s.logf("abcp builder refused peer=%s instance=%s reason=%s detail=%q", peer, instance, code, detail)
		conn.CloseAfter(&builderproto.Refused{Code: code, Detail: detail}, 5*time.Second)
		return
	}
	_ = conn.Send(&builderproto.Welcome{
		SessionID: b.id, Generation: s.generation,
		HeartbeatSeconds: int(s.cfg.Timing.Heartbeat / time.Second), LostAfterSeconds: int(s.cfg.Timing.LostAfter / time.Second),
		MaxHeaderBytes: builderproto.MaxHeaderBytes, MaxBodyBytes: builderproto.MaxBodyBytes, WindowBytes: builderproto.WindowBytes,
	}, nil)
	s.tellLeases(b)
	identityWords := ""
	if s.cfg.Pool.Identity != nil {
		// The instance's own facts from its checked document, quoted: AWS's words, never a line of their own.
		identityWords = fmt.Sprintf(" pending_time=%q instance_type=%q availability_zone=%q image_id=%q",
			bounded(identity.PendingTime, 64), bounded(identity.InstanceType, 64), bounded(identity.AvailabilityZone, 64), bounded(identity.ImageID, 64))
	}
	if hello.OpenModels {
		identityWords += " open_models=true"
	}
	s.logf("abcp builder registered instance=%s slots=%d session=%s%s", hello.InstanceID, hello.Slots, b.id[:8], identityWords)
	// A builder that starts again after a notice of termination says so in its hello.
	s.startDraining(b, hello.Draining)
	if hello.Draining {
		s.mu.Lock()
		b.noticed = true
		s.mu.Unlock()
	}
	builderproto.Settle(raw)
	s.runSession(b)
}

// checkHello compares a hello with serve's own facts, field by field (§3.4), and answers the first refusal. With the
// pool file's identity block, identity is the instance's document once it checked (§14).
func (s *Server) checkHello(hello *builderproto.Hello, peer net.IP, identity *InstanceIdentity) (string, string) {
	if hello.Protocol != builderproto.Protocol {
		return builderproto.CodeVersion, "serve speaks " + builderproto.Protocol
	}
	if hello.Market != "spot" && hello.Market != "on-demand" || len(hello.BootID) != 36 {
		return builderproto.CodeProtocol, "market and boot_id are required"
	}
	credentialOK := 0
	for _, credential := range s.cfg.Pool.Credentials {
		credentialOK |= subtle.ConstantTimeCompare(credential, []byte(hello.Credential))
	}
	if credentialOK != 1 {
		return builderproto.CodeCredential, "the pool credential is not the pool's"
	}
	if !instancePattern.MatchString(hello.InstanceID) {
		return builderproto.CodeInstanceID, "an instance ID is i- and 8 or 17 hex digits"
	}
	if ip := net.ParseIP(hello.PrivateIP); ip == nil || peer == nil || !ip.Equal(peer) {
		return builderproto.CodeAddress, "private_ip is not the connection's address"
	}
	// The signed identity document proves the instance with the credential, before any of serve's facts is compared.
	if check := s.cfg.Pool.Identity; check != nil {
		document, code, detail := check.Check(hello)
		if code != "" {
			return code, detail
		}
		*identity = document
	}
	if hello.Slots < 1 || hello.Slots > s.cfg.Pool.File.SlotsPerBuilder {
		return builderproto.CodeSlots, fmt.Sprintf("slots must be between 1 and %d", s.cfg.Pool.File.SlotsPerBuilder)
	}
	s.mu.Lock()
	own := s.facts
	s.mu.Unlock()
	// The packer's manifest is read afresh: it changes whenever the packer runs. One that does not read, or that was
	// packed with another wall file or another abcp than serve runs, refuses every builder until the packer runs again.
	manifestFile := s.cfg.Pool.File.SyncManifestFile
	manifest, err := builderproto.ReadSyncManifest(manifestFile)
	if err != nil {
		return builderproto.CodeSyncUnavailable, "serve cannot read the packer's manifest " + manifestFile
	}
	if manifest.WallFileSHA256 != own.Wall.FileSHA256 {
		return builderproto.CodeSyncUnavailable, "the packer's manifest was packed with another wall file than serve's"
	}
	for _, file := range manifest.Files {
		if file.Role == "abcp" && file.SHA256 != own.AbcpSHA256 {
			return builderproto.CodeSyncUnavailable, "the packer's manifest packed another abcp than serve runs"
		}
	}
	if hello.Wall.FileSHA256 != own.Wall.FileSHA256 {
		return builderproto.CodeWallMismatch, "wall file sha256 " + own.Wall.FileSHA256
	}
	if hello.Wall.BwrapSHA256 != own.Wall.BwrapSHA256 || hello.Wall.BwrapVersion != own.Wall.BwrapVersion || !reflect.DeepEqual(normalLinks(hello.Wall.Links), normalLinks(own.Wall.Links)) {
		return builderproto.CodeBwrapMismatch, fmt.Sprintf("bwrap %s %q and %d system links", own.Wall.BwrapSHA256, own.Wall.BwrapVersion, len(own.Wall.Links))
	}
	if hello.AbcpSHA256 != own.AbcpSHA256 {
		return builderproto.CodeAbcpMismatch, "abcp sha256 " + own.AbcpSHA256
	}
	wanted := append([]builderproto.Binary{}, own.Ralphex...)
	for _, file := range manifest.Files {
		if file.Role == "ralphex" {
			// The builder has it at its target.
			wanted = append(wanted, builderproto.Binary{Path: file.Target, SHA256: file.SHA256})
		}
	}
	for _, want := range wanted {
		found := false
		for _, got := range hello.Ralphex {
			if got.Path == want.Path && got.SHA256 == want.SHA256 {
				found = true
			}
		}
		if !found {
			return builderproto.CodeRalphexMismatch, want.Path + " sha256 " + want.SHA256
		}
	}
	if diff := differentTool(hello.Tools, own.Tools); diff != "" {
		return builderproto.CodeToolsMismatch, diff
	}
	if hello.Wall.CanariesPresent != 0 {
		return builderproto.CodeCanaries, fmt.Sprintf("%d of the wall file's canaries exist on the builder", hello.Wall.CanariesPresent)
	}
	if hello.Wall.Probe != "passed" {
		return builderproto.CodeProbe, "the builder's wall probe did not pass"
	}
	if diff := differentSync(hello.Sync, manifest); diff != "" {
		return builderproto.CodeSyncMismatch, diff
	}
	return "", ""
}

func normalLinks(links [][2]string) [][2]string {
	if len(links) == 0 {
		return nil
	}
	return links
}

// differentTool answers the first of serve's tools the builder lacks, or the builder's count when it differs; empty
// when both hold the same tools. A tool may come in several versions (each Node folder, each Playwright browser, each
// pnpm store version), so the two are compared as sets of name and version, never by name alone.
func differentTool(got, want []builderproto.Tool) string {
	have := map[builderproto.Tool]int{}
	for _, tool := range got {
		have[tool]++
	}
	for _, tool := range want {
		if have[tool] == 0 {
			return tool.Name + " " + tool.Version
		}
		have[tool]--
	}
	if len(got) != len(want) {
		return fmt.Sprintf("%d tools, serve has %d", len(got), len(want))
	}
	return ""
}

// differentSync answers what differs between the manifest a builder extracted by and the packer's: the wall file it
// was packed with, a folder's fingerprint, a file's digest; empty when nothing does.
func differentSync(got, want builderproto.SyncFacts) string {
	if got.WallFileSHA256 != want.WallFileSHA256 {
		return "the builder's sync was packed with wall file " + got.WallFileSHA256
	}
	folders := map[string]string{}
	for _, folder := range got.Folders {
		folders[folder.Path] = folder.Fingerprint
	}
	for _, folder := range want.Folders {
		if fingerprint, ok := folders[folder.Path]; !ok || fingerprint != folder.Fingerprint {
			return folder.Path + " fingerprint " + folder.Fingerprint
		}
		delete(folders, folder.Path)
	}
	for path := range folders {
		return path + " is not in the packer's manifest"
	}
	files := map[string]string{}
	for _, file := range got.Files {
		files[file.Path] = file.SHA256
	}
	for _, file := range want.Files {
		if sum, ok := files[file.Path]; !ok || sum != file.SHA256 {
			return file.Path + " sha256 " + file.SHA256
		}
		delete(files, file.Path)
	}
	for path := range files {
		return path + " is not in the packer's manifest"
	}
	return ""
}

func (s *Server) register(hello *builderproto.Hello, conn *builderproto.Conn) (*session, string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.builders[hello.InstanceID]; ok {
		return nil, builderproto.CodeDuplicate, "this instance is connected already, until that session is lost"
	}
	if len(s.builders) >= s.cfg.Pool.File.MaxBuilders {
		return nil, builderproto.CodePoolFull, fmt.Sprintf("%d builders are connected", len(s.builders))
	}
	s.order++
	b := &session{hello: *hello, conn: conn, id: randomHex(16), order: s.order, used: map[int]*lease{}, lastSeen: time.Now(), registered: time.Now()}
	b.hello.Credential = ""
	s.builders[hello.InstanceID] = b
	return b, "", ""
}

func (s *Server) runSession(b *session) {
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(max(s.cfg.Timing.LostAfter/6, 10*time.Millisecond))
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-b.conn.Done():
				return
			case <-ticker.C:
				if b.silentFor() > s.cfg.Timing.LostAfter {
					s.lose(b, lostHeartbeat)
					return
				}
			}
		}
	}()
	for {
		frame, err := b.conn.Receive()
		if err != nil {
			s.lose(b, lostConnection)
			return
		}
		b.touch()
		switch message := frame.Message.(type) {
		case *builderproto.Heartbeat:
			// A builder that drains drains until it goes: its heartbeats can say so, never undo it.
			s.startDraining(b, message.Draining)
			_ = b.conn.Send(&builderproto.HeartbeatAck{Seq: message.Seq}, nil)
		case *builderproto.Notice:
			// serve drains the builder at once; the builder moves its running dispatches itself (PR 4), and each run goes on
			// elsewhere. Only the three kinds are logged, quoted, so a builder never writes a line of its own in serve's log.
			switch message.Kind {
			case "spot_interruption", "rebalance", "terminating":
				s.logf("abcp builder notice instance=%s kind=%q action_at=%q", b.hello.InstanceID, message.Kind, bounded(message.ActionAt, 64))
				// The machine is going: serve leases it nothing more from now, not from its next heartbeat.
				s.startDraining(b, message.Kind != "rebalance")
				if message.Kind != "rebalance" {
					s.mu.Lock()
					b.noticed = true
					s.mu.Unlock()
				}
			default:
				s.logf("abcp builder notice instance=%s refused: an unknown kind", b.hello.InstanceID)
			}
		case *builderproto.Bye:
			s.lose(b, lostBye)
			return
		case *builderproto.Credit, *builderproto.Prepared, *builderproto.Started, *builderproto.Output, *builderproto.Exit,
			*builderproto.Failed, *builderproto.Released, *builderproto.Stale,
			*builderproto.Fetch, *builderproto.Data, *builderproto.End, *builderproto.Append, *builderproto.AcceptPrepared:
			// What the builder brings back (PR 3) is relayed like its output: the run holds each stream to its credit, and
			// a run that stops reading overflows only its own connection's queue. An acceptance's accept_prepared (PR 5)
			// goes as prepared does.
			s.fromBuilder(b, frame)
		default:
			s.logf("abcp builder closed instance=%s reason=protocol detail=%q", b.hello.InstanceID, "a "+builderproto.TypeOf(frame.Message)+" frame from a builder")
			b.conn.Close()
			s.lose(b, lostConnection)
			return
		}
	}
}

// startDraining makes the builder draining when draining says so, and logs it once.
func (s *Server) startDraining(b *session, draining bool) {
	s.mu.Lock()
	started := draining && !b.draining
	b.draining = b.draining || draining
	s.mu.Unlock()
	if started {
		// Once, when the builder starts draining (its notice, its heartbeat or its hello): never at every heartbeat.
		s.logf("abcp builder draining instance=%s", b.hello.InstanceID)
	}
}

// Why a builder is lost, as serve's log says it: no frame within its lost-after time, its connection closed or broke the
// protocol, or it said bye (a clean stop: it drained, or was stopped).
const (
	lostHeartbeat  = "heartbeat"
	lostConnection = "connection"
	lostBye        = "bye"
	// lostProtocol: the builder said a dispatch moved with no notice of termination (PR 4).
	lostProtocol = "protocol"
)

// lose declares a builder lost: its dispatches get lost, and (PR 2) their leases are freed at once, since their runs
// fail. The log names why; a run's lost frame keeps the protocol's reasons, so a bye reaches it as connection.
func (s *Server) lose(b *session, reason string) {
	s.mu.Lock()
	if b.lost {
		s.mu.Unlock()
		return
	}
	b.lost = true
	draining := b.draining
	if s.builders[b.hello.InstanceID] == b {
		delete(s.builders, b.hello.InstanceID)
	}
	var lost []*lease
	for _, l := range b.used {
		lost = append(lost, l)
		delete(s.leases, l.ref.DispatchID)
		delete(s.byRun, l.record.RunID)
	}
	b.used = map[int]*lease{}
	s.mu.Unlock()
	b.conn.Close()
	for _, l := range lost {
		if err := removeLease(s.cfg.Root, l.record.RunID); err != nil {
			s.logf("abcp builder pool lease not removed run=%s: %v", l.record.RunID, err)
		}
		s.mu.Lock()
		run := l.run
		s.mu.Unlock()
		if run != nil {
			wire := reason
			if wire == lostBye || wire == lostProtocol {
				wire = lostConnection
			}
			_ = run.Send(&builderproto.Lost{Ref: l.ref, Reason: wire}, nil)
		}
	}
	s.logf("abcp builder lost instance=%s reason=%s after=%s dispatches=%d draining=%t", b.hello.InstanceID, reason, b.silentFor().Round(time.Second), len(lost), draining)
}

// fromBuilder relays a builder's dispatch frame to its run, only when its dispatch and epoch are a current lease's on
// this builder; anything else is answered stale and dropped.
func (s *Server) fromBuilder(b *session, frame builderproto.Frame) {
	message := frame.Message.(builderproto.DispatchMessage)
	ref := message.DispatchRef()
	s.mu.Lock()
	l := s.leases[ref.DispatchID]
	current := l != nil && l.ref.Epoch == ref.Epoch && l.builder == b
	var run *builderproto.Conn
	if current {
		run = l.run
	}
	s.mu.Unlock()
	if !current {
		if _, stale := message.(*builderproto.Stale); !stale {
			_ = b.conn.Send(&builderproto.Stale{Ref: ref}, nil)
		}
		return
	}
	if movesWithoutNotice(message) {
		s.mu.Lock()
		noticed := b.noticed
		s.mu.Unlock()
		if !noticed {
			// A builder whose machine is not going (it sent no notice) cannot move a run: its word alone would send the run
			// round the pool for ever, uncounted. It is taken as broken: lost, so it is leased nothing more, and each run
			// on it recovers as from a loss, which counts.
			s.logf("abcp builder closed instance=%s reason=protocol detail=%q", b.hello.InstanceID, "a move without a notice of termination")
			s.lose(b, lostProtocol)
			return
		}
	}
	if credit, ok := message.(*builderproto.Credit); ok {
		s.mu.Lock()
		if l.sent != nil {
			given := min(credit.Bytes, l.sent[credit.Stream])
			l.sent[credit.Stream] -= given
			l.owed -= given
		}
		s.mu.Unlock()
	}
	if exit, ok := message.(*builderproto.Exit); ok && exit.Moved != "" {
		// The builder stopped the command itself, its machine going, once its work came back (PR 4): logged once, as the
		// exit is relayed once.
		s.logf("abcp builder pool dispatch moved run=%s instance=%s slot=%d reason=%s", l.record.RunID, l.record.InstanceID, l.record.Slot, movedReason(exit.Moved))
	}
	// released frees the slot; so does stale from the lease's own builder: it no longer holds the dispatch (it refused
	// it, or dropped it after a bad frame), so nothing of it is left there. The slot is freed before the run hears it, so
	// a run that asks again at once (its dispatch moved, PR 4) is never told it holds a lease still.
	switch message.(type) {
	case *builderproto.Released, *builderproto.Stale:
		s.free(l)
	}
	if run != nil {
		_ = run.SendRaw(frame.Header, frame.Body)
	}
}

// movesWithoutNotice reports whether a builder's frame moves its dispatch: an exit that says moved, or a refusal as
// draining.
func movesWithoutNotice(message builderproto.Message) bool {
	switch message := message.(type) {
	case *builderproto.Exit:
		return message.Moved != ""
	case *builderproto.Failed:
		return message.Code == "draining"
	}
	return false
}

// movedReason is a moved exit's notice kind as serve logs it: one of the two kinds that move, never the builder's words.
func movedReason(kind string) string {
	if kind == "spot_interruption" || kind == "terminating" {
		return kind
	}
	return "unknown"
}

func (s *Server) free(l *lease) {
	s.mu.Lock()
	if s.leases[l.ref.DispatchID] != l {
		s.mu.Unlock()
		return
	}
	delete(s.leases, l.ref.DispatchID)
	delete(s.byRun, l.record.RunID)
	if l.builder.used[l.record.Slot] == l {
		delete(l.builder.used, l.record.Slot)
	}
	s.mu.Unlock()
	s.tellLeases(l.builder)
	if err := removeLease(s.cfg.Root, l.record.RunID); err != nil {
		s.logf("abcp builder pool lease not removed run=%s: %v", l.record.RunID, err)
	}
}

func (s *Server) acceptRuns() {
	defer s.wg.Done()
	for {
		raw, err := builderproto.AcceptRetry(s.socket, s.ctx.Done(), s.logf, "dispatch socket's")
		if err != nil {
			if s.ctx.Err() == nil {
				s.logf("abcp builder pool dispatch socket ended: %v", err)
			}
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveRun(raw)
		}()
	}
}

func (s *Server) serveRun(raw net.Conn) {
	uid, pid, credErr := peerCredentials(raw)
	if credErr != nil || uid != os.Getuid() {
		// Another user's process is answered without its frame being read.
		header, _ := builderproto.Encode(&builderproto.NoBuilder{Reason: ReasonNotOwner})
		_ = raw.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = builderproto.WriteFrame(raw, header, nil)
		raw.Close()
		return
	}
	_ = raw.SetReadDeadline(time.Now().Add(s.cfg.Timing.Hello))
	frame, err := builderproto.ReadFirstFrame(raw)
	if err != nil {
		raw.Close()
		return
	}
	_ = raw.SetReadDeadline(time.Time{})
	if recovery, ok := frame.Message.(*builderproto.Recovery); ok {
		s.noteRecovery(recovery, pid)
		raw.Close()
		return
	}
	reserve, ok := frame.Message.(*builderproto.Reserve)
	if !ok || runtimecatalog.ValidateIdentifier(reserve.RunID) != nil || !builderproto.ValidDigest(reserve.OwnerLeaseID) ||
		!validEngine(reserve) || !builderproto.ValidDigest(reserve.RepositoryIdentityDigest) ||
		reserve.Account != "" && serviceapi.ValidatePrincipalID(reserve.Account) != nil ||
		reserve.ProductTaskID != "" && serviceapi.ValidatePrincipalID(reserve.ProductTaskID) != nil {
		raw.Close()
		return
	}
	conn := builderproto.NewConn(raw)
	s.mu.Lock()
	s.runs[conn] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.runs, conn)
		s.mu.Unlock()
		conn.Close()
	}()
	reason, l := s.reserve(reserve, pid, conn)
	// Only an answered "this run may have one, and none is free" counts as waiting: an owner_unread that lasted (a
	// damaged record) would otherwise hold the scaling signal up while no builder could take the run (Stream B).
	if reason != ReasonOwnerUnread {
		s.noteAsked(reserve.RunID, l == nil && (reason == ReasonAllBusy || reason == ReasonNoneRegistered))
	}
	if l == nil {
		free := s.freeSlots()
		// A run waiting for a slot asks every 250 ms while every builder is busy or none is registered: those answers are
		// not logged, or the log would hold four lines a second for each waiting run; a run preferring a builder is told
		// so once.
		if reason != ReasonAllBusy && reason != ReasonNoneRegistered && reason != ReasonOwnerUnread {
			s.logf("abcp builder pool no_builder run=%s reason=%s free=%d", reserve.RunID, reason, free)
		} else if reserve.Prefer && s.firstPreference(reserve.RunID) {
			s.logf("abcp builder pool builder preferred: none free, local run=%s reason=%s", reserve.RunID, reason)
		}
		conn.CloseAfter(&builderproto.NoBuilder{Reason: reason, Free: free}, 5*time.Second)
		return
	}
	s.mu.Lock()
	facts := l.builder.hello.Wall
	abcp := l.builder.hello.AbcpSHA256
	slots := l.builder.hello.Slots
	s.mu.Unlock()
	_ = conn.Send(&builderproto.Reserved{Ref: l.ref, InstanceID: l.record.InstanceID, Slot: l.record.Slot, AbcpSHA256: abcp, Wall: facts,
		LeaseWindowBytes: maxOwed(slots), BringBackBudgetBytes: s.bringBackBudget()}, nil)
	s.logf("abcp builder pool reserved run=%s instance=%s slot=%d epoch=%d", l.record.RunID, l.record.InstanceID, l.record.Slot, l.ref.Epoch)
	if reserve.Prefer && s.firstPreference(reserve.RunID) {
		s.logf("abcp builder pool builder preferred: reserved run=%s instance=%s", l.record.RunID, l.record.InstanceID)
	}
	s.relayFromRun(l, conn)
}

// validEngine reports whether a reserve names its engine as one: an engine lane, or an open-model provider and model
// (PR 6) with no lane.
func validEngine(reserve *builderproto.Reserve) bool {
	if reserve.Provider == "" && reserve.Model == "" {
		return enginelane.ValidName(reserve.Lane)
	}
	return reserve.Lane == "" && openmodel.ValidProviderID(reserve.Provider) && openmodel.ValidModelName(reserve.Model)
}

// noteRecovery logs a run's recovery once (PR 4): its builder lost, moved off a draining builder, or its relay ended at
// a restart. abcp run has no log of its own, so the line is serve's. Only the run's own owner is heard, and only fixed
// words and numbers are written.
func (s *Server) noteRecovery(recovery *builderproto.Recovery, pid int) {
	switch recovery.Reason {
	case builderproto.RecoveryBuilderLost, builderproto.RecoveryDraining, builderproto.RecoveryRestart, builderproto.RecoveryStopping:
	default:
		return
	}
	if runtimecatalog.ValidateIdentifier(recovery.RunID) != nil || !builderproto.ValidDigest(recovery.OwnerLeaseID) || recovery.Attempt < 1 || recovery.Attempt > 64 ||
		recovery.Losses < 0 || recovery.Limit < 1 || recovery.Losses > recovery.Limit || s.cfg.OwnerCheck == nil ||
		s.cfg.OwnerCheck(recovery.RunID, recovery.OwnerLeaseID, pid) != nil {
		return
	}
	s.mu.Lock()
	key := fmt.Sprintf("%s/%d", recovery.RunID, recovery.Attempt)
	seen := s.recoveries[key]
	if !seen {
		if len(s.recoveries) >= maxPreferences {
			s.recoveries = map[string]bool{}
		}
		s.recoveries[key] = true
	}
	s.mu.Unlock()
	if !seen {
		s.logf("abcp builder pool recovery starting run=%s reason=%s attempt=%d losses=%d of %d", recovery.RunID, recovery.Reason, recovery.Attempt, recovery.Losses, recovery.Limit)
	}
}

// noteAsked records that a run asked now and was told no builder slot is free, or forgets it (it was reserved one, or
// refused for good: its lane, its task or actor, not its owner, a lease held).
// checkOwner is the owner check, held for OwnerCheckEvery once it passed for this run, lease and caller process.
func (s *Server) checkOwner(runID, ownerLeaseID string, pid int) error {
	key := fmt.Sprintf("%s/%s/%d", runID, ownerLeaseID, pid)
	s.mu.Lock()
	proof, seen := s.owners[key]
	s.mu.Unlock()
	if seen && time.Since(proof.at) < OwnerCheckEvery {
		if identity, err := recovery.CaptureProcessIdentity(pid); err == nil && identity == proof.process {
			return nil
		}
	}
	if err := s.cfg.OwnerCheck(runID, ownerLeaseID, pid); err != nil {
		s.mu.Lock()
		delete(s.owners, key)
		s.mu.Unlock()
		return err
	}
	identity, err := recovery.CaptureProcessIdentity(pid)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.owners) >= maxPreferences {
		for k, p := range s.owners {
			if time.Since(p.at) >= OwnerCheckEvery {
				delete(s.owners, k)
			}
		}
	}
	if err == nil && len(s.owners) < maxPreferences {
		s.owners[key] = ownerProof{process: identity, at: time.Now()}
	}
	return nil
}

// noteUnread logs a run's owner_unread with its error, once a minute at most while it lasts (a waiting run asks four
// times a second).
func (s *Server) noteUnread(runID string, err error) {
	s.mu.Lock()
	last, logged := s.unreadLogged[runID]
	if logged && time.Since(last) < time.Minute {
		s.mu.Unlock()
		return
	}
	if len(s.unreadLogged) >= maxPreferences {
		s.unreadLogged = map[string]time.Time{}
	}
	s.unreadLogged[runID] = time.Now()
	s.mu.Unlock()
	s.logf("abcp builder pool owner unread run=%s: %v", runID, err)
}

func (s *Server) noteAsked(runID string, waiting bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !waiting {
		delete(s.asked, runID)
		return
	}
	if len(s.asked) >= maxPreferences {
		for run, at := range s.asked {
			if time.Since(at) > AskedWithin {
				delete(s.asked, run)
			}
		}
	}
	if len(s.asked) < maxPreferences {
		s.asked[runID] = time.Now()
	}
}

// maxPreferences bounds the runs whose builder preference was logged.
const maxPreferences = 4096

// firstPreference reports whether a run preferring a builder is seen for the first time: its choice is logged once.
func (s *Server) firstPreference(runID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preferred[runID] {
		return false
	}
	if len(s.preferred) >= maxPreferences {
		s.preferred = map[string]bool{}
	}
	s.preferred[runID] = true
	return true
}

func (s *Server) freeSlots() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	free := 0
	for _, b := range s.builders {
		if !b.lost && !b.draining {
			free += b.hello.Slots - len(b.used)
		}
	}
	return free
}

// reserve picks the busiest builder that still has a free slot, oldest registration first (pack, don't spread), and
// writes its lease, with a new epoch, before reserved is answered.
func (s *Server) reserve(request *builderproto.Reserve, pid int, conn *builderproto.Conn) (string, *lease) {
	if !s.cfg.Dispatch {
		return ReasonOff, nil
	}
	openModel := request.Provider != ""
	if !s.cfg.Pool.File.pooled(request.Lane, request.Provider, request.Model) {
		if openModel {
			return ReasonOpenModel, nil
		}
		return ReasonLane, nil
	}
	if reason := s.cfg.Pool.File.dispatchRefused(request.Account, request.ProductTaskID); reason != "" {
		return reason, nil
	}
	if err := s.checkOwner(request.RunID, request.OwnerLeaseID, pid); err != nil {
		if errors.Is(err, ErrOwnerUnread) {
			s.noteUnread(request.RunID, err)
			return ReasonOwnerUnread, nil
		}
		return ReasonNotOwner, nil
	}
	s.mu.Lock()
	if _, held := s.byRun[request.RunID]; held {
		s.mu.Unlock()
		return ReasonHeld, nil
	}
	if len(s.builders) == 0 {
		s.mu.Unlock()
		return ReasonNoneRegistered, nil
	}
	var best *session
	for _, b := range s.builders {
		// An open-model run goes only to a builder that said it takes one (PR 6): one still on an older abcp would refuse
		// the dispatch. With none free, the run is told all_busy, as for a busy pool, and waits or goes local.
		if b.lost || b.draining || len(b.used) >= b.hello.Slots || openModel && !b.hello.OpenModels {
			continue
		}
		if best == nil || len(b.used) > len(best.used) || len(b.used) == len(best.used) && b.order < best.order {
			best = b
		}
	}
	if best == nil {
		s.mu.Unlock()
		return ReasonAllBusy, nil
	}
	slot := 0
	for best.used[slot] != nil {
		slot++
	}
	s.n++
	ref := builderproto.Ref{DispatchID: randomHex(16), Epoch: s.generation<<32 | uint64(s.n)}
	l := &lease{ref: ref, builder: best, run: conn, provider: request.Provider, model: request.Model, record: LeaseV1{
		RunID: request.RunID, OwnerLeaseID: request.OwnerLeaseID, InstanceID: best.hello.InstanceID, Slot: slot,
		DispatchID: ref.DispatchID, Epoch: ref.Epoch, State: leaseReserved, At: time.Now().UTC(),
	}}
	best.used[slot] = l
	s.byRun[request.RunID] = l
	s.mu.Unlock()
	writeErr := writeLease(s.cfg.Root, l.record)
	s.mu.Lock()
	if writeErr != nil || best.lost {
		if best.used[slot] == l {
			delete(best.used, slot)
		}
		delete(s.byRun, request.RunID)
		s.mu.Unlock()
		_ = removeLease(s.cfg.Root, request.RunID)
		if writeErr != nil {
			s.logf("abcp builder pool lease not written run=%s: %v", request.RunID, writeErr)
		}
		return ReasonAllBusy, nil
	}
	s.leases[ref.DispatchID] = l
	s.mu.Unlock()
	s.tellLeases(best)
	return "", l
}

// bringBackBudget is what one dispatch may bring back, the pool file's or the default.
func (s *Server) bringBackBudget() int64 {
	if budget := s.cfg.Pool.File.BringBackBudgetBytes; budget > 0 {
		return budget
	}
	return builderproto.DefaultBringBackBudgetBytes
}

// tellLeases tells a builder how many of its slots serve holds leases on: it counts a reserved slot as a dispatch in
// its state file at once, so scale-in never takes a builder about to get a build.
func (s *Server) tellLeases(b *session) {
	b.leaseSend.Lock()
	defer b.leaseSend.Unlock()
	s.mu.Lock()
	count := len(b.used)
	s.mu.Unlock()
	_ = b.conn.Send(&builderproto.Leases{Count: count}, nil)
}

var fromRun = map[string]bool{"dispatch": true, "data": true, "end": true, "credit": true, "start": true, "cancel": true, "release": true, "stale": true,
	"fetched": true, "move_ref": true, "attempt": true, "accept": true}

// relayFromRun relays the run's dispatch frames to its builder, only for the run's current lease; a frame for another
// dispatch or epoch is answered stale and dropped. A run whose socket closes has its command cancelled and its slot
// released by serve.
func (s *Server) relayFromRun(l *lease, conn *builderproto.Conn) {
	defer s.runGone(l)
	for {
		frame, err := conn.Receive()
		if err != nil {
			return
		}
		message, ok := frame.Message.(builderproto.DispatchMessage)
		if !ok || !fromRun[builderproto.TypeOf(frame.Message)] {
			return
		}
		ref := message.DispatchRef()
		if _, stale := message.(*builderproto.Stale); stale {
			// The run refused a frame serve relayed: serve relays only the lease's, so the two disagree; it is recorded.
			s.logf("abcp builder pool run=%s refused a relayed frame as stale epoch=%d", l.record.RunID, ref.Epoch)
			continue
		}
		s.mu.Lock()
		current := s.leases[l.ref.DispatchID] == l && ref == l.ref
		builder := l.builder
		s.mu.Unlock()
		if !current {
			_ = conn.Send(&builderproto.Stale{Ref: ref}, nil)
			continue
		}
		switch message := message.(type) {
		case *builderproto.Data:
			s.mu.Lock()
			declared := l.declared[message.Stream]
			if l.sent == nil {
				l.sent = map[string]int64{}
			}
			l.sent[message.Stream] += int64(len(frame.Body))
			l.owed += int64(len(frame.Body))
			over, total := l.sent[message.Stream] > builderproto.WindowBytes, l.owed > maxOwed(builder.hello.Slots)
			s.mu.Unlock()
			switch {
			case !declared:
				s.logf("abcp builder pool run=%s closed: data on an undeclared stream %q", l.record.RunID, bounded(message.Stream, 64))
				return
			case over:
				s.logf("abcp builder pool run=%s closed: its stream %q went past its credit", l.record.RunID, message.Stream)
				return
			case total:
				s.logf("abcp builder pool run=%s closed: its streams went past what a run may owe its builder", l.record.RunID)
				return
			}
		case *builderproto.Dispatch:
			if message.RunID != l.record.RunID || message.Slot != l.record.Slot {
				return
			}
			// An open-model run's dispatch names the engine it reserved with, and a lane run's none (PR 6).
			if open := message.OpenModel; (open == nil) != (l.provider == "") || open != nil && (open.Provider.ID != l.provider || open.Model != l.model) {
				s.logf("abcp builder pool run=%s closed: its dispatch names another engine than it reserved with", l.record.RunID)
				return
			}
			declared := map[string]bool{builderproto.StreamBundle: true}
			for _, file := range message.Files {
				declared[builderproto.FileStream(file.ID)] = true
			}
			for _, read := range message.ReadPaths {
				declared[builderproto.ReadStream(read.ID)] = true
			}
			s.mu.Lock()
			l.declared = declared
			s.mu.Unlock()
			s.setState(l, leaseDispatched)
		case *builderproto.Attempt:
			// R3's fresh attempt declares its own files' streams beside the dispatch's.
			s.mu.Lock()
			dispatched := l.record.State == leaseDispatched
			for _, file := range message.Files {
				if l.declared != nil {
					l.declared[builderproto.FileStream(file.ID)] = true
				}
			}
			s.mu.Unlock()
			if !dispatched {
				return
			}
		case *builderproto.Accept:
			// The run's acceptance on the same builder (PR 5): only once its dispatch reached the builder.
			s.mu.Lock()
			dispatched := l.record.State == leaseDispatched
			s.mu.Unlock()
			if !dispatched {
				return
			}
		case *builderproto.Release:
			s.mu.Lock()
			undispatched := l.record.State == leaseReserved
			s.mu.Unlock()
			if message.Reason == builderproto.ReleasePaused {
				// A run paused for a person gives its slot back once its branch and progress came back (PR 4).
				s.logf("abcp builder pool slot given back run=%s instance=%s slot=%d reason=paused", l.record.RunID, l.record.InstanceID, l.record.Slot)
			}
			if undispatched {
				// Nothing reached the builder: the slot is free at once.
				s.free(l)
				_ = conn.Send(&builderproto.Released{Ref: l.ref, Removed: true}, nil)
				continue
			}
			s.setState(l, leaseReleasing)
		}
		_ = builder.conn.SendRaw(frame.Header, frame.Body)
	}
}

func (s *Server) setState(l *lease, state string) {
	s.mu.Lock()
	if l.record.State == state || s.leases[l.ref.DispatchID] != l {
		s.mu.Unlock()
		return
	}
	l.record.State, l.record.At = state, time.Now().UTC()
	record := l.record
	s.mu.Unlock()
	if err := writeLease(s.cfg.Root, record); err != nil {
		s.logf("abcp builder pool lease not written run=%s: %v", record.RunID, err)
	}
}

// runGone is a run's socket closing: an unreleased lease's command is cancelled and its slot released.
func (s *Server) runGone(l *lease) {
	s.mu.Lock()
	l.run = nil
	current := s.leases[l.ref.DispatchID] == l
	releasing, undispatched := l.record.State == leaseReleasing, l.record.State == leaseReserved
	builder := l.builder
	s.mu.Unlock()
	if !current || releasing {
		return
	}
	if undispatched {
		s.free(l)
		return
	}
	_ = builder.conn.Send(&builderproto.Cancel{Ref: l.ref, Reason: "interrupted"}, nil)
	_ = builder.conn.Send(&builderproto.Release{Ref: l.ref}, nil)
	s.setState(l, leaseReleasing)
}

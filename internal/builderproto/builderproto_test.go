package builderproto

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/openmodel"
)

func everyMessage() []Message {
	ref := Ref{DispatchID: strings.Repeat("a", 32), Epoch: 3<<32 | 7}
	at := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	wall := WallFacts{FileSHA256: strings.Repeat("1", 64), BwrapSHA256: strings.Repeat("2", 64), BwrapVersion: "bubblewrap 0.9.0",
		Links: [][2]string{{"usr/bin", "/bin"}}, Probe: "passed"}
	return []Message{
		&Hello{Protocol: Protocol, InstanceID: "i-0123456789abcdef0", PrivateIP: "10.0.3.7", Market: "spot", Credential: "c", BootID: "b",
			AbcpSHA256: strings.Repeat("3", 64), Slots: 2, Wall: wall, Ralphex: []Binary{{Path: "/r", SHA256: strings.Repeat("4", 64)}},
			Tools: []Tool{{Name: "git", Version: "git version 2.43.0"}}, Sync: SyncFacts{WallFileSHA256: strings.Repeat("1", 64), Folders: []SyncFolder{{Path: "/l", Role: "library", Fingerprint: "f1"}}, Files: []SyncFile{{Path: "/r", Role: "ralphex", SHA256: strings.Repeat("4", 64)}}},
			IdentityDocument: "-----BEGIN PKCS7-----\nMIAGCSqGSIb3DQEHAqCAMIACAQEx\n-----END PKCS7-----\n"},
		&Welcome{SessionID: strings.Repeat("5", 32), Generation: 3, HeartbeatSeconds: 10, LostAfterSeconds: 30, MaxHeaderBytes: MaxHeaderBytes, MaxBodyBytes: MaxBodyBytes, WindowBytes: WindowBytes},
		&Refused{Code: "wall_mismatch", Detail: "wall file sha256"},
		&Heartbeat{Seq: 9, FreeSlots: 1, Dispatches: []DispatchState{{DispatchID: ref.DispatchID, Epoch: ref.Epoch, State: "running"}}, Load1: 0.5, MemAvailableBytes: 1, BuildsFreeBytes: 2},
		&HeartbeatAck{Seq: 9},
		&Drain{Reason: "scale-in"},
		&Leases{Count: 1},
		&Notice{Kind: "spot_interruption", ActionAt: "2026-11-29T10:02:00Z"},
		&Bye{Reason: "stopping"},
		&Reserve{RunID: "admission-1", OwnerLeaseID: strings.Repeat("6", 64), Lane: "codex-api", RepositoryIdentityDigest: strings.Repeat("7", 64)},
		&Reserved{Ref: ref, InstanceID: "i-0123456789abcdef0", Slot: 1, AbcpSHA256: strings.Repeat("3", 64), Wall: wall, LeaseWindowBytes: 2 << 20},
		&NoBuilder{Reason: "all_busy", Free: 0},
		&Recovery{RunID: "admission-1", OwnerLeaseID: strings.Repeat("6", 64), Reason: RecoveryBuilderLost, Attempt: 2, Losses: 1, Limit: 2},
		&Dispatch{Ref: ref, RunID: "admission-1", Slot: 1, RunFolder: "/b/admission-1",
			Repository: RepositorySpec{Branch: "main", RunBranch: "abcp/x", StartSHA: strings.Repeat("8", 40), HistorySHA256: strings.Repeat("9", 64), UserName: "n", UserEmail: "e",
				ResumeHead: strings.Repeat("d", 40), ResumeHistorySHA256: strings.Repeat("9", 64)},
			ReviewBase:     &ReviewBaseSpec{Branch: "abcp-review-base", At: strings.Repeat("8", 40)},
			Files:          []FileSpec{{ID: "plan", Role: RolePlan, Target: "/p/plan.md", Size: 3, SHA256: strings.Repeat("a", 64)}},
			Folders:        []FolderSpec{{Role: RoleSessions, Target: "/b/admission-1/engine-home/sessions"}},
			ReadPaths:      []ReadPathSpec{{ID: "r0", Target: "/v/x", App: "app"}},
			Ralphex:        Binary{Path: "/r", SHA256: strings.Repeat("4", 64)},
			WallFileSHA256: strings.Repeat("1", 64)},
		&Data{Ref: ref, Stream: StreamBundle, Offset: 0},
		&End{Ref: ref, Stream: StreamBundle, Bytes: 4, SHA256: strings.Repeat("b", 64)},
		&Credit{Ref: ref, Stream: StreamBundle, Bytes: 4},
		&Prepared{Ref: ref, ArgvPrefix: []string{"/usr/bin/bwrap", "--"}, Isolation: map[string]any{"kind": "bwrap-v1", "binds": float64(3)}},
		&Start{Ref: ref, CommandID: "c1", Phase: PhaseAccept, Argv: []string{"/r"}, Cwd: "/b/admission-1/repo", Env: []string{"A=b"}, TimeoutMS: 1, WaitDelayMS: 2, OutputLimitBytes: 3},
		&Started{Ref: ref, CommandID: "c1", Phase: PhaseAccept, PID: 10, PGID: 10, StartedAt: FormatTime(at)},
		&Output{Ref: ref, CommandID: "c1", Phase: PhaseAccept, Stream: "stdout", Offset: 0},
		&Exit{Ref: ref, CommandID: "c1", Phase: PhaseAcceptAgain, Outcome: "succeeded", ExitCode: 0, StartedAt: FormatTime(at), EndedAt: FormatTime(at.Add(time.Second)),
			Stdout: StreamSummary{Bytes: 1, SHA256: strings.Repeat("c", 64)}, Stderr: StreamSummary{Truncated: true}, Moved: "spot_interruption"},
		&Cancel{Ref: ref, CommandID: "c1", Reason: "cancelled"},
		&Failed{Ref: ref, Stage: "prepare", Code: "wall", Words: "the wall does not start"},
		&Release{Ref: ref, Reason: ReleasePaused},
		&Released{Ref: ref, Removed: true},
		&Lost{Ref: ref, Reason: "heartbeat"},
		&Stale{Ref: ref},
		&Fetch{Ref: ref, Seq: 1, Head: strings.Repeat("d", 40), Previous: strings.Repeat("8", 40), Bundle: true,
			Worktree: &WorktreeReport{State: WorktreePresent, Path: "/b/admission-1/repo/.ralphex/worktrees/abcp/x", Branch: "refs/heads/abcp/x",
				Head: strings.Repeat("d", 40), Clean: true, Listed: []string{"/b/admission-1/repo"}, BranchHead: strings.Repeat("d", 40)}},
		&Fetched{Ref: ref, Seq: 1, Head: strings.Repeat("d", 40)},
		&MoveRef{Ref: ref, Branch: "abcp-review-base", SHA: strings.Repeat("d", 40)},
		&Append{Ref: ref, Kind: AppendProgress, Name: "progress-plan.txt", Offset: 0, Size: 4, PrefixSHA256: strings.Repeat("e", 64)},
		&Attempt{Ref: ref, Attempt: 2, Files: []FileSpec{{ID: "a2-f0", Role: RolePlanCopy, Target: "/b/admission-1/repo/p/plan.md", Size: 3, SHA256: strings.Repeat("a", 64)}},
			Folders: []FolderSpec{{Role: RoleRalphexConfig, Target: "/tmp/abcp-ralphex-config-2"}}},
		&Accept{Ref: ref, Phase: PhaseAccept, Head: strings.Repeat("d", 40)},
		&AcceptPrepared{Ref: ref, Phase: PhaseAcceptAgain, Checkout: "/b/.accept-again-k/checkout",
			Folders:    map[string]string{"HOME": "/b/.accept-again-k/home", "TMPDIR": "/b/.accept-again-k/tmp"},
			ArgvPrefix: []string{"/usr/bin/bwrap", "--"}, Isolation: map[string]any{"kind": "bwrap-v1", "binds": float64(4)}},
	}
}

func TestEveryMessageGoesThroughAFrameAndBack(t *testing.T) {
	messages := everyMessage()
	if len(messages) != len(messageTypes) {
		t.Fatalf("%d messages tested, %d types", len(messages), len(messageTypes))
	}
	for _, message := range messages {
		header, err := Encode(message)
		if err != nil {
			t.Fatal(err)
		}
		var body []byte
		if carriesBody(TypeOf(message)) {
			body = []byte("chunk")
		}
		var buffer bytes.Buffer
		if err := WriteFrame(&buffer, header, body); err != nil {
			t.Fatal(err)
		}
		frame, err := ReadFrame(&buffer)
		if err != nil {
			t.Fatalf("%s: %v", TypeOf(message), err)
		}
		if !reflect.DeepEqual(frame.Message, message) || !bytes.Equal(frame.Body, body) || !bytes.Equal(frame.Header, header) {
			t.Fatalf("%s came back as %#v", TypeOf(message), frame.Message)
		}
	}
}

// A hello with the largest identity document serve takes (§14) still leaves a live hello's 5 KiB within MaxHelloBytes;
// without the document, hello names no identity_document at all.
func TestAHelloWithTheLargestIdentityDocumentFitsItsFrame(t *testing.T) {
	hello := everyMessage()[0].(*Hello)
	header, err := Encode(hello)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("A", 63) + "\n"
	hello.IdentityDocument = strings.Repeat(line, MaxIdentityDocumentBytes/len(line))
	withDocument, err := Encode(hello)
	if err != nil {
		t.Fatal(err)
	}
	if grown := len(withDocument) - len(header); grown+5<<10 > MaxHelloBytes {
		t.Fatalf("the document adds %d bytes to hello", grown)
	}
	hello.IdentityDocument = ""
	if without, _ := Encode(hello); strings.Contains(string(without), "identity_document") {
		t.Fatalf("a hello without a document: %s", without)
	}
}

// PR 5: the engine's frames carry no phase, so their headers are byte for byte what they were; an acceptance's carry
// theirs, and only the acceptance's two phases are acceptance phases.
func TestAnEnginesFramesNameNoPhaseAndAnAcceptancesNameTheirs(t *testing.T) {
	ref := Ref{DispatchID: strings.Repeat("a", 32), Epoch: 1}
	engine, err := Encode(&Start{Ref: ref, CommandID: "c1", Argv: []string{"/r"}, Cwd: "/b/r/repo", Env: []string{}})
	if err != nil || strings.Contains(string(engine), "phase") {
		t.Fatalf("an engine's start = %s %v", engine, err)
	}
	accept, err := Encode(&Exit{Ref: ref, CommandID: "c2", Phase: PhaseAcceptAgain, Outcome: "exited", ExitCode: 1})
	if err != nil || !strings.Contains(string(accept), `"phase":"accept_again"`) {
		t.Fatalf("an acceptance's exit = %s %v", accept, err)
	}
	for phase, want := range map[string]bool{PhaseAccept: true, PhaseAcceptAgain: true, "": false, "engine": false, "ACCEPT": false} {
		if AcceptancePhase(phase) != want {
			t.Errorf("AcceptancePhase(%q) = %t", phase, !want)
		}
	}
	// An accept frame carries no body, as every frame but data, output and append.
	header, _ := Encode(&Accept{Ref: ref, Phase: PhaseAccept, Head: strings.Repeat("d", 40)})
	if _, err := Decode(header, []byte("x")); err == nil {
		t.Fatal("an accept frame with a body was taken")
	}
	if _, err := Decode([]byte(`{"type":"accept_prepared","dispatch_id":"a","epoch":1,"phase":"accept","checkout":"/c","folders":{},"argv_prefix":[],"isolation":{},"key":"x"}`), nil); err == nil {
		t.Fatal("an accept_prepared frame with an unknown field was taken")
	}
}

func TestTheStartFrameNeverPrintsItsEnvironment(t *testing.T) {
	start := Start{Env: []string{"OPENAI_API_KEY=sk-never-shown"}}
	for _, text := range []string{start.String(), start.GoString()} {
		if strings.Contains(text, "sk-never-shown") {
			t.Fatalf("printed: %s", text)
		}
	}
}

func rawFrame(header string, body []byte) []byte {
	var buffer bytes.Buffer
	buffer.Write(binary.BigEndian.AppendUint32(nil, uint32(len(header))))
	buffer.WriteString(header)
	buffer.Write(binary.BigEndian.AppendUint32(nil, uint32(len(body))))
	buffer.Write(body)
	return buffer.Bytes()
}

func TestFramesThatBreakTheProtocolAreRefused(t *testing.T) {
	big := binary.BigEndian.AppendUint32(nil, MaxHeaderBytes+1)
	bigBody := binary.BigEndian.AppendUint32(append(binary.BigEndian.AppendUint32(nil, 27), []byte(`{"type":"bye","reason":"x"}`)...), MaxBodyBytes+1)
	cut := rawFrame(`{"type":"bye","reason":"x"}`, nil)
	cases := map[string][]byte{
		"an oversized header": big,
		"an oversized body":   bigBody,
		"an empty header":     rawFrame("", nil),
		"an unknown field":    rawFrame(`{"type":"bye","reason":"x","extra":1}`, nil),
		"a duplicate field":   rawFrame(`{"type":"bye","reason":"x","reason":"y"}`, nil),
		"an unknown type":     rawFrame(`{"type":"shell","reason":"x"}`, nil),
		"no type":             rawFrame(`{"reason":"x"}`, nil),
		"a case alias":        rawFrame(`{"type":"bye","Reason":"x"}`, nil),
		"not JSON":            rawFrame(`{"type":"bye"`, nil),
		"a cut frame":         cut[:len(cut)-3],
		"a body on a control": rawFrame(`{"type":"bye","reason":"x"}`, []byte("body")),
		"invalid UTF-8":       rawFrame("{\"type\":\"bye\",\"reason\":\"\xff\"}", nil),
	}
	for name, data := range cases {
		if _, err := ReadFrame(bytes.NewReader(data)); !errors.Is(err, ErrFrame) {
			t.Errorf("%s: %v, want ErrFrame", name, err)
		}
	}
	if _, err := ReadFrame(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Errorf("an ended connection: %v", err)
	}
	if err := WriteFrame(io.Discard, []byte(`{}`), make([]byte, MaxBodyBytes+1)); !errors.Is(err, ErrFrame) {
		t.Errorf("writing an oversized body: %v", err)
	}
}

func TestASenderStopsAtItsWindowUntilCredit(t *testing.T) {
	window := NewWindow(8)
	ctx := context.Background()
	if err := window.Acquire(ctx, "stdout", 8); err != nil {
		t.Fatal(err)
	}
	// Another stream has a window of its own.
	if err := window.Acquire(ctx, "stderr", 4); err != nil {
		t.Fatal(err)
	}
	acquired := make(chan error, 1)
	go func() { acquired <- window.Acquire(ctx, "stdout", 2) }()
	select {
	case err := <-acquired:
		t.Fatalf("the sender went past its window: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := window.Credit("stdout", 2); err != nil {
		t.Fatal(err)
	}
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
	if err := window.Credit("stdout", 9); !errors.Is(err, ErrFrame) {
		t.Fatalf("credit past what was taken: %v", err)
	}
	waiting, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := window.Acquire(waiting, "stdout", 4); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a full window: %v", err)
	}
	window.Close()
	if err := window.Acquire(ctx, "stdout", 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("a closed window: %v", err)
	}
}

// Stream B's review of PR 2: a lease's streams together stay within what serve lets the lease owe, so a run whose
// earlier streams are not credited back yet waits rather than going past serve's cap.
func TestALeaseWindowHoldsEveryStreamTogether(t *testing.T) {
	window := NewLeaseWindow(8, 10)
	ctx := context.Background()
	if err := window.Acquire(ctx, "file:f0", 8); err != nil {
		t.Fatal(err)
	}
	if err := window.Acquire(ctx, "file:f1", 2); err != nil {
		t.Fatal(err)
	}
	acquired := make(chan error, 1)
	go func() { acquired <- window.Acquire(ctx, "file:f2", 1) }()
	select {
	case err := <-acquired:
		t.Fatalf("a stream went past the lease's total: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := window.Credit("file:f0", 1); err != nil {
		t.Fatal(err)
	}
	if err := <-acquired; err != nil {
		t.Fatal(err)
	}
	if err := window.Acquire(ctx, "file:f3", 11); !errors.Is(err, ErrFrame) {
		t.Fatalf("a chunk larger than the lease's total: %v", err)
	}
}

func TestAStreamIsSentInChunksUnderItsWindowAndChecked(t *testing.T) {
	client, server := net.Pipe()
	sender, receiver := NewConn(client), NewConn(server)
	defer sender.Close()
	defer receiver.Close()
	window := NewWindow(WindowBytes)
	data := bytes.Repeat([]byte("0123456789"), 300_000) // 3 MB: three windows' worth
	ref := Ref{DispatchID: strings.Repeat("d", 32), Epoch: 1}
	sent := make(chan error, 1)
	go func() {
		_, _, err := SendStream(context.Background(), sender, window, ref, StreamBundle, bytes.NewReader(data), int64(len(data)))
		sent <- err
	}()
	stream := NewReceiver(StreamBundle, int64(len(data)))
	var got bytes.Buffer
	for !stream.Ended() {
		frame, err := receiver.Receive()
		if err != nil {
			t.Fatal(err)
		}
		switch message := frame.Message.(type) {
		case *Data:
			if len(frame.Body) > ChunkBytes {
				t.Fatalf("a chunk of %d bytes", len(frame.Body))
			}
			if err := stream.Take(message.Offset, frame.Body); err != nil {
				t.Fatal(err)
			}
			got.Write(frame.Body)
			if err := window.Credit(message.Stream, int64(len(frame.Body))); err != nil {
				t.Fatal(err)
			}
		case *End:
			if err := stream.End(message.Bytes, message.SHA256); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatal("the stream did not arrive whole")
	}
	short := NewReceiver(StreamBundle, 10)
	if err := short.Take(0, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := short.Take(5, []byte("x")); !errors.Is(err, ErrFrame) {
		t.Fatalf("a gap: %v", err)
	}
	if err := short.Take(3, bytes.Repeat([]byte("x"), 8)); !errors.Is(err, ErrFrame) {
		t.Fatalf("past the limit: %v", err)
	}
	if err := short.End(3, strings.Repeat("0", 64)); err == nil {
		t.Fatal("a different digest was accepted")
	}
}

func TestAPeerThatStopsReadingIsClosedNotWaitedFor(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	conn := NewConn(client)
	conn.maxQueued = 4096
	var err error
	for i := 0; i < 100 && err == nil; i++ {
		err = conn.Send(&Data{Ref: Ref{DispatchID: "x"}, Stream: "s"}, make([]byte, 1024))
	}
	if !errors.Is(err, ErrBackpressure) {
		t.Fatalf("a peer that never reads: %v", err)
	}
	<-conn.Done()
}

func FuzzReadFrame(f *testing.F) {
	for _, message := range everyMessage() {
		header, _ := Encode(message)
		f.Add(rawFrame(string(header), nil))
	}
	f.Add(rawFrame(`{"type":"data","dispatch_id":"x","epoch":1,"stream":"bundle","offset":0}`, []byte("abc")))
	f.Add([]byte{0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		frame, err := ReadFrame(bytes.NewReader(data))
		if err != nil {
			if !errors.Is(err, ErrFrame) && !errors.Is(err, io.EOF) {
				t.Fatalf("an error that is neither a refused frame nor the end: %v", err)
			}
			return
		}
		if len(frame.Header) > MaxHeaderBytes || len(frame.Body) > MaxBodyBytes {
			t.Fatal("a frame past its limits was read")
		}
		if len(frame.Body) > 0 && !carriesBody(TypeOf(frame.Message)) {
			t.Fatal("a control frame with a body was read")
		}
		if _, err := Encode(frame.Message); err != nil {
			t.Fatalf("a decoded message does not encode: %v", err)
		}
	})
}

func testKey(t *testing.T) (ed25519.PrivateKey, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseServerKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	pin, err := KeySHA256(parsed.Public())
	if err != nil {
		t.Fatal(err)
	}
	return parsed, pin
}

func serveTLS(t *testing.T, key ed25519.PrivateKey, allowed PeerCheck) string {
	t.Helper()
	config, err := ServerTLS(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := TLSListener(raw, config, allowed, 4, nil)
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				// Each connection is answered and closed at once: a peer holds at most two at a time.
				NewConn(conn).CloseAfter(&Bye{Reason: "hello"}, time.Second)
			}()
		}
	}()
	return raw.Addr().String()
}

func everyone(net.IP) bool { return true }

func TestABuilderConnectsOnlyToThePinnedKeyOverTLS13(t *testing.T) {
	key, pin := testKey(t)
	_, otherPin := testKey(t)
	address := serveTLS(t, key, everyone)
	dial := func(pins []string, edit func(*tls.Config)) error {
		config, err := ClientTLS(pins)
		if err != nil {
			return err
		}
		if edit != nil {
			edit(config)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := TLSDialer(address, config).Dial(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		_, err = ReadFrame(conn)
		return err
	}
	if err := dial([]string{pin}, nil); err != nil {
		t.Fatalf("the pinned key: %v", err)
	}
	if err := dial([]string{otherPin, pin}, nil); err != nil {
		t.Fatalf("two pins, the second the key: %v", err)
	}
	if err := dial([]string{pin, otherPin}, nil); err != nil {
		t.Fatalf("two pins, the first the key: %v", err)
	}
	if err := dial([]string{otherPin}, nil); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Fatalf("another key: %v", err)
	}
	if err := dial([]string{pin}, func(c *tls.Config) { c.NextProtos = []string{"h2"} }); err == nil {
		t.Fatal("another ALPN was accepted")
	}
	if err := dial([]string{pin}, func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12 }); err == nil {
		t.Fatal("TLS 1.2 was accepted")
	}
	if _, err := ClientTLS([]string{"ABC"}); err == nil {
		t.Fatal("a pin that is not a digest was accepted")
	}
}

func TestAPeerOutsideTheAllowedNetworksIsClosedBeforeTLS(t *testing.T) {
	key, pin := testKey(t)
	allowed, err := AllowedPeers([]string{"10.0.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	address := serveTLS(t, key, allowed)
	config, _ := ClientTLS([]string{pin})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if conn, err := TLSDialer(address, config).Dial(ctx); err == nil {
		conn.Close()
		t.Fatal("a peer outside allowed_peers finished a handshake")
	}
	if _, err := AllowedPeers([]string{"10.0.0.1/16"}); err == nil {
		t.Fatal("a CIDR not in its canonical form was accepted")
	}
}

type flakyListener struct {
	net.Listener
	fails int
}

func (f *flakyListener) Accept() (net.Conn, error) {
	if f.fails > 0 {
		f.fails--
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	}
	return f.Listener.Accept()
}

func TestTheTLSListenerKeepsAcceptingAfterATemporaryError(t *testing.T) {
	if !TemporaryAcceptError(syscall.EMFILE) || !TemporaryAcceptError(syscall.ECONNABORTED) || TemporaryAcceptError(net.ErrClosed) {
		t.Fatal("temporary accept errors")
	}
	key, pin := testKey(t)
	config, _ := ServerTLS(key)
	raw, _ := net.Listen("tcp", "127.0.0.1:0")
	var logged []string
	var mu sync.Mutex
	listener := TLSListener(&flakyListener{Listener: raw, fails: 2}, config, everyone, 4, func(format string, args ...any) {
		mu.Lock()
		logged = append(logged, fmt.Sprintf(format, args...))
		mu.Unlock()
	})
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			NewConn(conn).CloseAfter(&Bye{Reason: "hello"}, time.Second)
		}
	}()
	client, _ := ClientTLS([]string{pin})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := TLSDialer(raw.Addr().String(), client).Dial(ctx)
	if err != nil {
		t.Fatalf("the listener stopped after a temporary error: %v", err)
	}
	conn.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 1 {
		t.Fatalf("logged %q", logged)
	}
}

// From PR 3's review: Claude Code's project folders start with "-" (the working path, "/" and "." made "-"), so every
// Claude session log was refused and never reached the meter's folder.
func TestAnAppendsNameTakesClaudesProjectFoldersAndRefusesAnyOther(t *testing.T) {
	claude := "-home-devagent-local-integration-repo-c-abcp-runtime-builds-admission-0f8e2c1a-repo/0f8e2c1a-6b7d-4e3f-9a1b-2c3d4e5f6a7b.jsonl"
	for _, name := range []string{claude, "2026/11/29/rollout-2026-11-29T10-00-00-0f8e2c1a.jsonl", "_x/y.jsonl"} {
		if !ValidAppendName(AppendSessions, name) {
			t.Errorf("%q was refused", name)
		}
	}
	if !ValidAppendName(AppendProgress, "progress-plan.txt") || !ValidAppendName(AppendProgress, "-progress.txt") {
		t.Error("a progress file's plain name was refused")
	}
	for _, name := range []string{".", "..", "../x.jsonl", "a/../b.jsonl", "a/./b.jsonl", "a//b.jsonl", "/a.jsonl", "a/", "", ".hidden/x.jsonl",
		"a/b/c/d/e.jsonl", "a\x00b.jsonl", "a b.jsonl"} {
		if ValidAppendName(AppendSessions, name) {
			t.Errorf("%q was taken", name)
		}
	}
	if ValidAppendName(AppendProgress, "a/b.txt") || ValidAppendName("other", "a.txt") {
		t.Error("a progress file in a folder, or another kind, was taken")
	}
}

// openModelProvider is a provider's public settings as an open-model dispatch carries them (PR 6).
func openModelProvider(models int) openmodel.Provider {
	provider := openmodel.Provider{ID: "deepseek", BaseURL: "https://api.deepseek.com/v1", WireAPI: openmodel.WireResponses, Relay: true, RequestMaxRetries: 12}
	for index := range models {
		provider.Models = append(provider.Models, openmodel.Model{Name: fmt.Sprintf("deepseek-%02d", index), ID: fmt.Sprintf("deepseek-ai/DeepSeek-V4.1-Flash-%02d", index),
			Origin: "CN", ContextWindow: 131072, Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "high", MaxConcurrentBuilds: 32,
			Compat:       []string{openmodel.CompatDropNullReasoningContent, openmodel.CompatMessageBeforeCalls, openmodel.CompatOutputAfterCall},
			CodexCatalog: &openmodel.CodexCatalog{ApplyPatch: true, ToolOutputTokens: 20000}})
	}
	return provider
}

// PR 6: the open-model fields go through a frame and back strictly; a hello, a reserve and a dispatch without them
// name none of them, so a lane run's frames are byte for byte what they were; a provider's key file or Codex home, or
// any other field the wire does not know, never decodes; and the largest provider a manifest may name fits a header.
func TestTheOpenModelFieldsGoThroughAFrameAndBackStrictly(t *testing.T) {
	ref := Ref{DispatchID: strings.Repeat("a", 32), Epoch: 3<<32 | 7}
	provider := openModelProvider(1)
	hello := *everyMessage()[0].(*Hello)
	hello.OpenModels = true
	dispatch := *everyMessage()[13].(*Dispatch)
	dispatch.OpenModel = OpenModelOf(provider, "deepseek-00", strings.Repeat("a", 64), strings.Repeat("b", 64))
	messages := []Message{
		&hello,
		&Reserve{RunID: "admission-1", OwnerLeaseID: strings.Repeat("6", 64), RepositoryIdentityDigest: strings.Repeat("7", 64), Provider: "deepseek", Model: "deepseek-00"},
		&dispatch,
		&Prepared{Ref: ref, ArgvPrefix: []string{"/usr/bin/bwrap", "--"}, Isolation: map[string]any{"kind": "bwrap-v1"},
			OpenModel: &PreparedOpenModel{RelayAddress: "127.0.0.1:40123", ConfigSHA256: strings.Repeat("c", 64), CatalogSHA256: strings.Repeat("b", 64)}},
		&Append{Ref: ref, Kind: AppendRelay, Name: RelayLogName, Offset: 0, Size: 4, PrefixSHA256: strings.Repeat("e", 64)},
	}
	for _, message := range messages {
		header, err := Encode(message)
		if err != nil {
			t.Fatal(err)
		}
		var body []byte
		if carriesBody(TypeOf(message)) {
			body = []byte("line")
		}
		frame, err := Decode(header, body)
		if err != nil || !reflect.DeepEqual(frame, message) {
			t.Fatalf("%s came back as %#v: %v", TypeOf(message), frame, err)
		}
	}
	if got := dispatch.OpenModel.Provider.Provider(); got.KeyFile != "" || got.CodexHome != "" || got.ValidatePublic() != nil || got.RequestMaxRetries != 12 {
		t.Fatalf("the provider a builder is given: %+v", got)
	}
	// Without them, nothing of them is named.
	all := everyMessage()
	for _, message := range []Message{all[0].(*Hello), all[9].(*Reserve), all[13].(*Dispatch), all[17].(*Prepared)} {
		header, _ := Encode(message)
		for _, name := range []string{"open_model", "provider", `"model"`} {
			if strings.Contains(string(header), name) {
				t.Fatalf("a %s without an open model names %s: %s", TypeOf(message), name, header)
			}
		}
	}
	header, _ := Encode(&dispatch)
	for _, forged := range []string{`"key_file":"/home/devagent/.codex/deepseek-api-key",`, `"codex_home":"/x",`, `"preflight":true,`, `"fallback":null,`, `"api_key":"k",`} {
		if _, err := Decode(bytes.Replace(header, []byte(`"provider":{`), []byte(`"provider":{`+forged), 1), nil); err == nil {
			t.Errorf("a dispatch whose provider names %s decoded", forged)
		}
	}
	if _, err := Decode(bytes.Replace(header, []byte(`"origin":"CN"`), []byte(`"origin":"CN","secret":"x"`), 1), nil); err == nil {
		t.Error("a dispatch whose model names a field the wire does not know decoded")
	}
	if _, err := Decode(bytes.Replace(header, []byte(`"open_model":{`), []byte(`"open_model":{"key":"k",`), 1), nil); err == nil {
		t.Error("a dispatch whose open model names a key decoded")
	}
	// The largest provider a manifest may name (16 models, every fix and level) fits a dispatch's header.
	dispatch.OpenModel = OpenModelOf(openModelProvider(openmodel.MaxModels), "deepseek-00", strings.Repeat("a", 64), strings.Repeat("b", 64))
	if header, err := Encode(&dispatch); err != nil || len(header) > MaxHeaderBytes/4 {
		t.Fatalf("the largest open-model dispatch: %d bytes, %v", len(header), err)
	}
	if !ValidAppendName(AppendRelay, RelayLogName) || ValidAppendName(AppendRelay, "relay.log.1") || ValidAppendName(AppendRelay, "progress-plan.txt") || !PermanentNoBuilder["open_model"] {
		t.Fatal("the relay's append name, or open_model's no_builder")
	}
}

package builderpool

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pankajleh/autonomous-builder-control-plane/internal/builderproto"
)

// Stream B's review, finding 1: connections before hello were unlimited and cost memory before authentication.

// tlsHarness starts serve with its own TLS listener on loopback.
func tlsHarness(t *testing.T, edit func(*Config)) (*harness, *tls.Config) {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	free.Close()
	path, pin := writePoolFile(t, func(f map[string]any) { f["listen"], f["allowed_peers"] = address, []string{"127.0.0.0/8"} })
	pool, err := Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeManifest(t, pool.File.SyncManifestFile, testSync)
	config := newConfig(t, shortTemp(t))
	config.Pool = pool
	config.Pool.File.MaxBuilders = 1
	if edit != nil {
		edit(&config)
	}
	log := &syncBuffer{}
	config.Log = log
	server, err := Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	client, _ := builderproto.ClientTLS([]string{pin})
	return &harness{t: t, server: server, config: config, log: log, addr: server.Addr().String()}, client
}

// dialFrom handshakes from a loopback source address.
func dialFrom(t *testing.T, h *harness, client *tls.Config, source string) (net.Conn, error) {
	t.Helper()
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}, Timeout: 3 * time.Second}
	raw, err := dialer.Dial("tcp", h.addr)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, client)
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if err := conn.Handshake(); err != nil {
		raw.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func TestAPeerHoldsAtMostTwoConnections(t *testing.T) {
	h, client := tlsHarness(t, nil)
	var held []net.Conn
	for i := 0; i < 2; i++ {
		conn, err := dialFrom(t, h, client, "127.0.0.1")
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		held = append(held, conn)
	}
	defer func() {
		for _, conn := range held {
			conn.Close()
		}
	}()
	if conn, err := dialFrom(t, h, client, "127.0.0.1"); err == nil {
		conn.Close()
		t.Fatal("a third connection from one peer finished its handshake")
	}
}

func TestConnectionsWaitingForHelloHoldTheHandshakeSlotsAndNoMore(t *testing.T) {
	h, client := tlsHarness(t, func(c *Config) { c.Timing.Hello = 3 * time.Second })
	// max_builders + 4 = 5 connections may be before hello at once, from five peers; a sixth is closed before TLS.
	var held []net.Conn
	for i := 2; i <= 6; i++ {
		conn, err := dialFrom(t, h, client, "127.0.0."+string(rune('0'+i)))
		if err != nil {
			t.Fatalf("pending connection %d: %v", i, err)
		}
		held = append(held, conn)
	}
	if conn, err := dialFrom(t, h, client, "127.0.0.9"); err == nil {
		conn.Close()
		t.Fatal("a sixth connection waiting for hello was taken")
	}
	// One gives up: its slot is free again.
	held[0].Close()
	time.Sleep(100 * time.Millisecond)
	conn, err := dialFrom(t, h, client, "127.0.0.9")
	if err != nil {
		t.Fatalf("a freed slot was not taken: %v", err)
	}
	conn.Close()
	for _, conn := range held[1:] {
		conn.Close()
	}
}

func TestAHelloWithABodyOrALargeHeaderIsRefusedBeforeItIsRead(t *testing.T) {
	h, client := tlsHarness(t, func(c *Config) { c.Timing.Hello = 5 * time.Second })
	conn, err := dialFrom(t, h, client, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A hello header, then a body length of 1 MiB and no body: serve must not wait for (or allocate) the body.
	header, _ := builderproto.Encode(goodHello("i-0123456789abcdef0"))
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(header)))
	frame = append(frame, header...)
	frame = binary.BigEndian.AppendUint32(frame, builderproto.MaxBodyBytes)
	started := time.Now()
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	answer, err := builderproto.ReadFrame(conn)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	if refused, ok := answer.Message.(*builderproto.Refused); !ok || refused.Code != builderproto.CodeProtocol || time.Since(started) > time.Second {
		t.Fatalf("a hello with a body: %#v after %s", answer.Message, time.Since(started))
	}
	// A hello header past the hello cap is refused as protocol, whatever it says.
	big := goodHello("i-0123456789abcdef1")
	for i := 0; i < 400; i++ {
		big.Tools = append(big.Tools, builderproto.Tool{Name: "padding", Version: strings.Repeat("v", 40)})
	}
	second, err := dialFrom(t, h, client, "127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	header, _ = builderproto.Encode(big)
	if len(header) <= builderproto.MaxHelloBytes {
		t.Fatalf("the padded hello is only %d bytes", len(header))
	}
	builderproto.WriteFrame(second, header, nil)
	_ = second.SetReadDeadline(time.Now().Add(4 * time.Second))
	answer, err = builderproto.ReadFrame(second)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	if refused, ok := answer.Message.(*builderproto.Refused); !ok || refused.Code != builderproto.CodeProtocol {
		t.Fatalf("an oversized hello: %#v", answer.Message)
	}
}

// A live builder's hello (18 synced folders, the tools, Ralphex and abcp) is well inside the hello cap.
func TestALiveSizedHelloFitsTheHelloCap(t *testing.T) {
	hello := goodHello("i-0123456789abcdef0")
	hello.Sync.Folders = nil
	for i := 0; i < 18; i++ {
		hello.Sync.Folders = append(hello.Sync.Folders, builderproto.SyncFolder{Path: "/home/devagent/autobuild-vendor/a-folder-name-of-sorts-" + strings.Repeat("x", i),
			Role: "library", Fingerprint: strings.Repeat("f", 64)})
	}
	hello.Ralphex = []builderproto.Binary{{Path: "/home/devagent/ralphex-behavior-lab/tools/ralphex/.bin/ralphex-v1.7.0-abcp2", SHA256: strings.Repeat("d", 64)}}
	for i := 0; i < 12; i++ {
		hello.Tools = append(hello.Tools, builderproto.Tool{Name: "playwright", Version: "chromium_headless_shell-1187"})
	}
	header, _ := builderproto.Encode(hello)
	if len(header)*2 > builderproto.MaxHelloBytes {
		t.Fatalf("a live-sized hello is %d bytes, more than half the cap of %d", len(header), builderproto.MaxHelloBytes)
	}
}

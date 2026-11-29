package builderproto

// The transport (§3.2, §3.3) sits behind two small seams, a Listener that yields connections already checked and
// handshaken and a Dialer that answers one: TLS 1.3 with serve's pinned Ed25519 key here. Changing the transport
// changes this file only; the frames above it stay.

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"
)

// HandshakeTimeout bounds a TLS handshake.
const HandshakeTimeout = 10 * time.Second

// Dialer answers one connection to serve.
type Dialer interface {
	Dial(ctx context.Context) (net.Conn, error)
}

// DialerFunc is a Dialer.
type DialerFunc func(ctx context.Context) (net.Conn, error)

func (f DialerFunc) Dial(ctx context.Context) (net.Conn, error) { return f(ctx) }

// ParseServerKey reads serve's key: an Ed25519 private key in PKCS#8, PEM.
func ParseServerKey(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("the pool key is not a PKCS#8 PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("the pool key does not parse as PKCS#8")
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("the pool key is not an Ed25519 key")
	}
	return key, nil
}

// KeySHA256 answers the SHA-256 of a public key's SubjectPublicKeyInfo, the pin a builder is started with.
func KeySHA256(public crypto.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

// ServerTLS answers serve's TLS configuration: a self-signed certificate for key made in memory, TLS 1.3 only, ALPN
// Protocol only.
func ServerTLS(key ed25519.PrivateKey) (*tls.Config, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "abcp builder pool"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		NextProtos: []string{Protocol},
		VerifyConnection: func(state tls.ConnectionState) error {
			if state.NegotiatedProtocol != Protocol {
				return errors.New("the builder protocol's ALPN was not negotiated")
			}
			return nil
		},
	}, nil
}

// ClientTLS answers a builder's TLS configuration: TLS 1.3 only, ALPN Protocol only, and serve's key pinned. The
// certificate's names and dates are not read; its key must be one of pins exactly.
func ClientTLS(pins []string) (*tls.Config, error) {
	if len(pins) == 0 || len(pins) > 2 {
		return nil, errors.New("one or two server key pins are required")
	}
	for _, pin := range pins {
		if !lowerHex64(pin) {
			return nil, errors.New("a server key pin is 64 lowercase hex digits")
		}
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		NextProtos: []string{Protocol},
		// The pin replaces the chain: VerifyConnection below checks the key exactly.
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if state.NegotiatedProtocol != Protocol {
				return errors.New("the builder protocol's ALPN was not negotiated")
			}
			if len(state.PeerCertificates) == 0 {
				return errors.New("serve presented no certificate")
			}
			got, err := KeySHA256(state.PeerCertificates[0].PublicKey)
			if err != nil {
				return err
			}
			for _, pin := range pins {
				if subtle.ConstantTimeCompare([]byte(got), []byte(pin)) == 1 {
					return nil
				}
			}
			return fmt.Errorf("serve's key %s is not pinned", got)
		},
	}, nil
}

// TLSDialer dials address over TCP and handshakes with config.
func TLSDialer(address string, config *tls.Config) Dialer {
	return DialerFunc(func(ctx context.Context) (net.Conn, error) {
		var dialer net.Dialer
		raw, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, config)
		handshake, cancel := context.WithTimeout(ctx, HandshakeTimeout)
		defer cancel()
		if err := conn.HandshakeContext(handshake); err != nil {
			raw.Close()
			return nil, err
		}
		return conn, nil
	})
}

// PeerCheck reports whether a peer's address may connect at all.
type PeerCheck func(net.IP) bool

// AllowedPeers answers a PeerCheck for the CIDRs given.
func AllowedPeers(cidrs []string) (PeerCheck, error) {
	var networks []*net.IPNet
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil || network.String() != cidr {
			return nil, fmt.Errorf("allowed peer %q is not a CIDR in its canonical form", cidr)
		}
		networks = append(networks, network)
	}
	return func(ip net.IP) bool {
		for _, network := range networks {
			if network.Contains(ip) {
				return true
			}
		}
		return false
	}, nil
}

// PeerIP answers a connection's peer address, or nil.
func PeerIP(address net.Addr) net.IP {
	if tcp, ok := address.(*net.TCPAddr); ok {
		return tcp.IP
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// MaxConnectionsPerPeer bounds one peer address's connections at once: a builder's own, and its reconnect while serve
// has not yet seen the first one lost.
const MaxConnectionsPerPeer = 2

type tlsListener struct {
	inner   net.Listener
	config  *tls.Config
	allowed PeerCheck
	slots   chan struct{}
	ready   chan net.Conn
	done    chan struct{}
	err     chan error
	logf    func(string, ...any)

	mu    sync.Mutex
	peers map[string]int
}

// TLSListener wraps a TCP listener: a peer outside allowed, or with MaxConnectionsPerPeer connections already, is
// closed before TLS; at most pending connections are before their first frame at once (their handshake, HandshakeTimeout,
// then their wait for hello), each holding its slot until Settle or Close; and Accept answers only connections whose
// handshake finished. A temporary accept error (too many open files, an aborted connection) is retried with backoff and
// logged at most once a minute, through logf.
func TLSListener(inner net.Listener, config *tls.Config, allowed PeerCheck, pending int, logf func(string, ...any)) net.Listener {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	l := &tlsListener{inner: inner, config: config, allowed: allowed, slots: make(chan struct{}, pending),
		ready: make(chan net.Conn), done: make(chan struct{}), err: make(chan error, 1), logf: logf, peers: map[string]int{}}
	go l.loop()
	return l
}

// AcceptRetry accepts from listener, retrying a temporary error with backoff (5 ms doubling to 1 s) and logging it at
// most once a minute; any other error, or the listener closed, is answered.
func AcceptRetry(listener net.Listener, done <-chan struct{}, logf func(string, ...any), what string) (net.Conn, error) {
	delay, logged := 5*time.Millisecond, time.Time{}
	for {
		conn, err := listener.Accept()
		if err == nil || !TemporaryAcceptError(err) {
			return conn, err
		}
		if time.Since(logged) >= time.Minute {
			logf("abcp builder pool %s accept retried: %v", what, err)
			logged = time.Now()
		}
		select {
		case <-done:
			return nil, net.ErrClosed
		case <-time.After(delay):
		}
		delay = min(delay*2, time.Second)
	}
}

// TemporaryAcceptError reports whether an accept error passes: too many open files (the process's or the system's), or
// a connection aborted before it was accepted.
func TemporaryAcceptError(err error) bool {
	if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM) {
		return true
	}
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

func (l *tlsListener) loop() {
	for {
		raw, err := AcceptRetry(l.inner, l.done, l.logf, "builders'")
		if err != nil {
			l.err <- err
			return
		}
		ip := PeerIP(raw.RemoteAddr())
		if ip == nil || !l.allowed(ip) {
			raw.Close()
			continue
		}
		peer := ip.String()
		l.mu.Lock()
		if l.peers[peer] >= MaxConnectionsPerPeer {
			l.mu.Unlock()
			raw.Close()
			continue
		}
		l.peers[peer]++
		l.mu.Unlock()
		select {
		case l.slots <- struct{}{}:
		default:
			l.forget(peer)
			raw.Close()
			continue
		}
		conn := &pendingConn{Conn: tls.Server(raw, l.config), listener: l, peer: peer}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), HandshakeTimeout)
			defer cancel()
			if err := conn.Conn.(*tls.Conn).HandshakeContext(ctx); err != nil {
				conn.Close()
				return
			}
			select {
			case l.ready <- conn:
			case <-l.done:
				conn.Close()
			}
		}()
	}
}

func (l *tlsListener) forget(peer string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.peers[peer]--; l.peers[peer] <= 0 {
		delete(l.peers, peer)
	}
}

// pendingConn is a connection that holds its pending slot until it is settled (its first frame read and answered) and
// its peer's count until it closes.
type pendingConn struct {
	net.Conn
	listener *tlsListener
	peer     string
	settle   sync.Once
	close    sync.Once
}

func (c *pendingConn) Settle() {
	c.settle.Do(func() { <-c.listener.slots })
}

func (c *pendingConn) Close() error {
	c.Settle()
	err := c.Conn.Close()
	c.close.Do(func() { c.listener.forget(c.peer) })
	return err
}

// Settle gives back a connection's pending slot once its first frame is read and answered; a connection of another
// listener has none.
func Settle(conn net.Conn) {
	if pending, ok := conn.(interface{ Settle() }); ok {
		pending.Settle()
	}
}

func (l *tlsListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case err := <-l.err:
		l.err <- err
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *tlsListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return l.inner.Close()
}

func (l *tlsListener) Addr() net.Addr { return l.inner.Addr() }

func lowerHex64(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

// ValidDigest reports whether value is a SHA-256 in lowercase hex.
func ValidDigest(value string) bool { return lowerHex64(value) }

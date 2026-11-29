package builderproto

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// ErrClosed says the connection is closed.
var ErrClosed = errors.New("builder protocol connection closed")

// ErrBackpressure says a peer stopped reading: more was queued for it than any honest peer leaves, so the connection
// is closed rather than let it hold the sender.
var ErrBackpressure = errors.New("builder protocol peer stopped reading")

// DefaultMaxQueued bounds what a connection queues for its peer. Every stream is held to its credit window, so an
// honest peer never has this much waiting.
const DefaultMaxQueued = 32 << 20

type outbound struct {
	header, body []byte
}

// Conn is one framed connection. Writes are queued and written by the connection's own writer, so a sender is never
// held by a slow peer (a relay's reader keeps reading its other streams and heartbeats); one reader reads.
type Conn struct {
	rw io.ReadWriteCloser

	mu        sync.Mutex
	queue     []outbound
	queued    int
	maxQueued int
	closed    bool
	closing   bool
	err       error
	wake      chan struct{}
	done      chan struct{}
	written   chan struct{}
}

// NewConn starts a connection's writer.
func NewConn(rw io.ReadWriteCloser) *Conn {
	c := &Conn{rw: rw, maxQueued: DefaultMaxQueued, wake: make(chan struct{}, 1), done: make(chan struct{}), written: make(chan struct{})}
	go c.writer()
	return c
}

func (c *Conn) writer() {
	defer close(c.written)
	for {
		c.mu.Lock()
		for len(c.queue) == 0 && !c.closed && !c.closing {
			c.mu.Unlock()
			select {
			case <-c.wake:
			case <-c.done:
			}
			c.mu.Lock()
		}
		if c.closed || len(c.queue) == 0 {
			closing := c.closing && !c.closed
			c.mu.Unlock()
			if closing {
				c.Close()
			}
			return
		}
		next := c.queue[0]
		c.queue[0] = outbound{}
		c.queue = c.queue[1:]
		c.queued -= len(next.header) + len(next.body)
		c.mu.Unlock()
		if err := WriteFrame(c.rw, next.header, next.body); err != nil {
			c.closeWith(err)
			return
		}
	}
}

// Send queues one message and its body.
func (c *Conn) Send(message Message, body []byte) error {
	header, err := Encode(message)
	if err != nil {
		return err
	}
	return c.SendRaw(header, body)
}

// SendRaw queues a frame's header and body as they are: a relay forwards a frame it has read and checked.
func (c *Conn) SendRaw(header, body []byte) error {
	if len(header) == 0 || len(header) > MaxHeaderBytes || len(body) > MaxBodyBytes {
		return ErrFrame
	}
	c.mu.Lock()
	if c.closed || c.closing {
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = ErrClosed
		}
		return err
	}
	if c.queued+len(header)+len(body) > c.maxQueued {
		c.mu.Unlock()
		c.closeWith(ErrBackpressure)
		return ErrBackpressure
	}
	c.queue = append(c.queue, outbound{header: header, body: body})
	c.queued += len(header) + len(body)
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

// Receive reads the next frame. One goroutine reads.
func (c *Conn) Receive() (Frame, error) {
	frame, err := ReadFrame(c.rw)
	if err != nil {
		c.closeWith(err)
		return Frame{}, err
	}
	return frame, nil
}

// CloseAfter sends message, writes what is queued, then closes, within timeout.
func (c *Conn) CloseAfter(message Message, timeout time.Duration) {
	if message != nil {
		_ = c.Send(message, nil)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closing = true
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.written:
	case <-timer.C:
	}
	c.Close()
}

// Close closes the connection; the reader and the writer end.
func (c *Conn) Close() error {
	c.closeWith(ErrClosed)
	return nil
}

func (c *Conn) closeWith(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.err == nil {
		c.err = err
	}
	c.queue, c.queued = nil, 0
	c.mu.Unlock()
	close(c.done)
	_ = c.rw.Close()
}

// Done is closed once the connection is.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err answers why the connection closed.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Window holds each stream to its credit window: a sender takes credit for every chunk before it sends it and waits
// when there is none, and the receiver gives credit back as it consumes, so one slow stream never holds another or a
// heartbeat. A lease's window (NewLeaseWindow) also holds all its streams together to what serve lets one lease owe
// its builder, so a run whose earlier streams are not yet credited back never goes past serve's cap and loses its relay.
type Window struct {
	mu     sync.Mutex
	size   int64
	total  int64
	owed   int64
	used   map[string]int64
	notify chan struct{}
	closed bool
}

// NewWindow answers windows of size bytes per stream.
func NewWindow(size int64) *Window {
	return &Window{size: size, used: map[string]int64{}, notify: make(chan struct{})}
}

// NewLeaseWindow answers windows of size bytes per stream and of total bytes for every stream together.
func NewLeaseWindow(size, total int64) *Window {
	window := NewWindow(size)
	window.total = total
	return window
}

// Acquire waits until stream has n bytes of credit, and takes them.
func (w *Window) Acquire(ctx context.Context, stream string, n int64) error {
	if n > w.size || w.total > 0 && n > w.total {
		return ErrFrame
	}
	for {
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return ErrClosed
		}
		if w.used[stream]+n <= w.size && (w.total == 0 || w.owed+n <= w.total) {
			w.used[stream] += n
			w.owed += n
			w.mu.Unlock()
			return nil
		}
		notify := w.notify
		w.mu.Unlock()
		select {
		case <-notify:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// Credit gives n bytes back to stream. Credit past what was taken is refused.
func (w *Window) Credit(stream string, n int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n <= 0 || n > w.used[stream] {
		return ErrFrame
	}
	w.used[stream] -= n
	w.owed -= n
	if w.used[stream] == 0 {
		delete(w.used, stream)
	}
	close(w.notify)
	w.notify = make(chan struct{})
	return nil
}

// Close wakes every waiting sender with ErrClosed.
func (w *Window) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		close(w.notify)
	}
}

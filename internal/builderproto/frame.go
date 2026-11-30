// Package builderproto is the builder pool's protocol (docs/plans/builder-pool-protocol.md §3): length-prefixed frames,
// each a strict-JSON header and an optional binary body, carried over one TLS 1.3 connection from a builder to abcp
// serve and over a Unix socket from abcp run to abcp serve. The same codec serves both legs, so serve's relay forwards
// frames as they came.
package builderproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
)

const (
	// Protocol is the protocol's version, in hello, and the TLS connection's ALPN.
	Protocol = "abcp-builder/1"
	// MaxHeaderBytes bounds a frame's header, MaxBodyBytes its body.
	MaxHeaderBytes = 64 << 10
	MaxBodyBytes   = 1 << 20
	// MaxHelloBytes bounds the first frame of a connection, read before anyone is authenticated (hello, reserve); it
	// carries no body. A live builder's hello is about 5 KiB.
	MaxHelloBytes = 16 << 10
	// ChunkBytes bounds one data or output frame's body; WindowBytes is each stream's credit window.
	ChunkBytes  = 256 << 10
	WindowBytes = 1 << 20
)

// ErrFrame says a frame broke the protocol: a length past its limit, a cut frame, a header that does not decode, an
// unknown type or a body where none belongs. The connection is closed.
var ErrFrame = errors.New("builder protocol frame refused")

// Frame is one frame as read: its header's bytes (forwarded as they came), its body, and the decoded message.
type Frame struct {
	Header  []byte
	Body    []byte
	Message Message
}

// WriteFrame writes one frame: uint32 header length, header, uint32 body length, body.
func WriteFrame(w io.Writer, header, body []byte) error {
	if len(header) == 0 || len(header) > MaxHeaderBytes {
		return fmt.Errorf("%w: header of %d bytes", ErrFrame, len(header))
	}
	if len(body) > MaxBodyBytes {
		return fmt.Errorf("%w: body of %d bytes", ErrFrame, len(body))
	}
	buffer := make([]byte, 0, 8+len(header)+len(body))
	buffer = binary.BigEndian.AppendUint32(buffer, uint32(len(header)))
	buffer = append(buffer, header...)
	buffer = binary.BigEndian.AppendUint32(buffer, uint32(len(body)))
	buffer = append(buffer, body...)
	_, err := w.Write(buffer)
	return err
}

// ReadRaw reads one frame's header and body, refusing either past its limit before reading it. A connection that ends
// between frames answers io.EOF; one that ends inside a frame answers ErrFrame.
func ReadRaw(r io.Reader) (header, body []byte, err error) {
	return readRaw(r, MaxHeaderBytes, MaxBodyBytes)
}

// ReadFirstFrame reads a connection's first frame, before anyone is authenticated: a header of at most MaxHelloBytes
// and no body, both refused from their lengths before anything is allocated.
func ReadFirstFrame(r io.Reader) (Frame, error) {
	header, body, err := readRaw(r, MaxHelloBytes, 0)
	if err != nil {
		return Frame{}, err
	}
	message, err := Decode(header, body)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Header: header, Body: body, Message: message}, nil
}

func readRaw(r io.Reader, maxHeader, maxBody uint32) (header, body []byte, err error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, io.EOF
		}
		// Between frames: the connection's own end (closed, reset) is kept for ConnectionEnded.
		return nil, nil, fmt.Errorf("%w: cut frame: %w", ErrFrame, err)
	}
	headerLength := binary.BigEndian.Uint32(size[:])
	if headerLength == 0 || headerLength > maxHeader {
		return nil, nil, fmt.Errorf("%w: header of %d bytes", ErrFrame, headerLength)
	}
	header = make([]byte, headerLength)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, nil, fmt.Errorf("%w: cut frame: %v", ErrFrame, err)
	}
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, nil, fmt.Errorf("%w: cut frame: %v", ErrFrame, err)
	}
	bodyLength := binary.BigEndian.Uint32(size[:])
	if bodyLength > maxBody {
		return nil, nil, fmt.Errorf("%w: body of %d bytes", ErrFrame, bodyLength)
	}
	if bodyLength > 0 {
		body = make([]byte, bodyLength)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, nil, fmt.Errorf("%w: cut frame: %v", ErrFrame, err)
		}
	}
	return header, body, nil
}

// ReadFrame reads and decodes one frame.
func ReadFrame(r io.Reader) (Frame, error) {
	header, body, err := ReadRaw(r)
	if err != nil {
		return Frame{}, err
	}
	message, err := Decode(header, body)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Header: header, Body: body, Message: message}, nil
}

// ConnectionEnded reports whether a read ended because the connection did, between two frames: a clean end, or the
// connection closed or reset. A frame cut short, too large, or that does not decode did not end that way.
func ConnectionEnded(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

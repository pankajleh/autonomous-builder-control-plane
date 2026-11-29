package builderproto

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"regexp"
)

// Stream names: the base bundle, a file, one of the app's folders.
const StreamBundle = "bundle"

// FileStream and ReadStream name a dispatch's file and read path streams.
func FileStream(id string) string { return "file:" + id }
func ReadStream(id string) string { return "read:" + id }

var streamID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidID reports whether id can name a file or read path stream.
func ValidID(id string) bool { return streamID.MatchString(id) }

// SendStream sends r as stream in chunks of at most ChunkBytes, each under window's credit, then its end with the byte
// count and SHA-256. More than limit bytes are refused.
func SendStream(ctx context.Context, conn *Conn, window *Window, ref Ref, stream string, r io.Reader, limit int64) (int64, string, error) {
	digest := sha256.New()
	buffer := make([]byte, ChunkBytes)
	var offset int64
	for {
		n, readErr := io.ReadFull(r, buffer)
		if n > 0 {
			if offset+int64(n) > limit {
				return offset, "", fmt.Errorf("stream %s is larger than %d bytes", stream, limit)
			}
			if err := window.Acquire(ctx, stream, int64(n)); err != nil {
				return offset, "", err
			}
			chunk := append([]byte(nil), buffer[:n]...)
			digest.Write(chunk)
			if err := conn.Send(&Data{Ref: ref, Stream: stream, Offset: offset}, chunk); err != nil {
				return offset, "", err
			}
			offset += int64(n)
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
		if readErr != nil {
			return offset, "", readErr
		}
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	if err := conn.Send(&End{Ref: ref, Stream: stream, Bytes: offset, SHA256: sum}, nil); err != nil {
		return offset, "", err
	}
	return offset, sum, nil
}

// Receiver takes one stream's chunks in order, counting and hashing them, and checks its end.
type Receiver struct {
	Stream string
	Limit  int64
	bytes  int64
	digest hash.Hash
	ended  bool
}

// NewReceiver answers a receiver for stream of at most limit bytes.
func NewReceiver(stream string, limit int64) *Receiver {
	return &Receiver{Stream: stream, Limit: limit, digest: sha256.New()}
}

// Take accepts the chunk at offset: it must follow the last one, within the limit, before the end.
func (r *Receiver) Take(offset int64, chunk []byte) error {
	if r.ended {
		return fmt.Errorf("%w: data after the end of %s", ErrFrame, r.Stream)
	}
	if offset != r.bytes || len(chunk) == 0 || len(chunk) > ChunkBytes {
		return fmt.Errorf("%w: %s chunk at %d, expected %d", ErrFrame, r.Stream, offset, r.bytes)
	}
	if r.bytes+int64(len(chunk)) > r.Limit {
		return fmt.Errorf("%w: %s is larger than %d bytes", ErrFrame, r.Stream, r.Limit)
	}
	r.digest.Write(chunk)
	r.bytes += int64(len(chunk))
	return nil
}

// End checks the stream's end: its byte count and SHA-256 must be what arrived.
func (r *Receiver) End(bytes int64, sum string) error {
	if r.ended {
		return fmt.Errorf("%w: %s ended twice", ErrFrame, r.Stream)
	}
	r.ended = true
	if bytes != r.bytes || sum != hex.EncodeToString(r.digest.Sum(nil)) {
		return fmt.Errorf("%s: %d bytes arrived, its end says %d, or its SHA-256 differs", r.Stream, r.bytes, bytes)
	}
	return nil
}

// Ended reports whether the stream's end arrived; Bytes what arrived.
func (r *Receiver) Ended() bool  { return r.ended }
func (r *Receiver) Bytes() int64 { return r.bytes }

// SHA256 answers the SHA-256 of what arrived.
func (r *Receiver) SHA256() string { return hex.EncodeToString(r.digest.Sum(nil)) }

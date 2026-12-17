package protocol

import (
	"encoding/binary"
	"fmt"
	"io"
)

// MaxFrame is the hard upper bound on a single message body.
const MaxFrame = 1 << 20 // 1 MiB

// WriteFrame writes a length-prefixed body to w.
func WriteFrame(w io.Writer, body []byte) error {
	if len(body) > MaxFrame {
		return fmt.Errorf("frame too large: %d > %d", len(body), MaxFrame)
	}
	var hdr [4]byte
	//nolint:gosec // len(body) fits in uint32: bodies this large cannot be allocated on supported platforms
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if n, err := w.Write(hdr[:]); err != nil {
		return err
	} else if n != len(hdr) {
		return io.ErrShortWrite
	}
	if n, err := w.Write(body); err != nil {
		return err
	} else if n != len(body) {
		return io.ErrShortWrite
	}
	return nil
}

// ReadFrame reads one length-prefixed body from r. Bodies larger than maxBytes
// are rejected.
func ReadFrame(r io.Reader, maxBytes int) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if int64(n) > int64(maxBytes) {
		return nil, fmt.Errorf("frame too large: %d > %d", n, maxBytes)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

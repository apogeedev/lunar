package remote

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Preface opens each direction of a relay stream, before any frame. It names
// the framing, which never changes within a framing version; the protocol
// version inside the frames is negotiated by the handshake. Anything else on
// the stream, such as text a login shell prints, is malformed input.
const Preface = "lunar-relay-frames/1\n"

const prefacePrefix = "lunar-relay-frames/"

// Frame size limits, counting the body without its 4-byte length header.
const (
	// DefaultMaxFrame is the largest frame either side accepts unless both
	// advertise another limit.
	DefaultMaxFrame = 1 << 20
	// MaxFrameLimit is the largest limit that may be advertised.
	MaxFrameLimit = 16 << 20
	// MinFrameLimit is the smallest limit that may be advertised; every
	// handshake message fits in it.
	MinFrameLimit = 16 << 10
)

var (
	// ErrTransport is a failure of the byte stream: it closed, broke or
	// timed out. The outcome of a call in flight when it happened is unknown.
	ErrTransport = errors.New("relay transport failed")
	// ErrMalformed is input that breaks the protocol. The connection that
	// received it is closed.
	ErrMalformed = errors.New("malformed relay input")
	// ErrFrameTooLarge is a frame over the negotiated limit, refused before it
	// is read.
	ErrFrameTooLarge = fmt.Errorf("frame exceeds the size limit: %w", ErrMalformed)
)

// WritePreface writes the framing preface.
func WritePreface(w io.Writer) error {
	if _, err := io.WriteString(w, Preface); err != nil {
		return fmt.Errorf("%w: write preface: %v", ErrTransport, err)
	}
	return nil
}

// ReadPreface reads the peer's framing preface. Another framing version is
// reported as ErrUnsupportedVersion, anything else as ErrMalformed.
func ReadPreface(r io.Reader) error {
	buf := make([]byte, len(Preface))
	n, err := io.ReadFull(r, buf)
	got := string(buf[:n])
	switch {
	case err != nil && strings.HasPrefix(Preface, got):
		return fmt.Errorf("%w: read preface: %v", ErrTransport, err)
	case got == Preface:
		return nil
	case strings.HasPrefix(got, prefacePrefix):
		return &HandshakeError{Code: CodeUnsupportedVersion, Message: "the peer uses another framing"}
	}
	return fmt.Errorf("%w: the stream does not begin with the relay preface", ErrMalformed)
}

// FrameReader reads length-prefixed frames: a 4-byte big-endian body length,
// then the body. It never allocates for a frame over its limit.
type FrameReader struct {
	r   *bufio.Reader
	max int
}

// NewFrameReader reads frames of at most max bytes from r.
func NewFrameReader(r io.Reader, max int) *FrameReader {
	return &FrameReader{r: bufio.NewReader(r), max: max}
}

// SetMax changes the limit, as after a handshake.
func (f *FrameReader) SetMax(max int) { f.max = max }

// ReadPreface reads the preface through the reader's buffer.
func (f *FrameReader) ReadPreface() error { return ReadPreface(f.r) }

// Read returns the next frame's body. A stream that ends cleanly between
// frames returns io.EOF; one that ends inside a frame returns ErrTransport.
func (f *FrameReader) Read() ([]byte, error) {
	var head [4]byte
	n, err := io.ReadFull(f.r, head[:])
	if err != nil {
		if n == 0 && errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("%w: read frame header: %v", ErrTransport, err)
	}
	size := binary.BigEndian.Uint32(head[:])
	if size == 0 {
		return nil, fmt.Errorf("%w: empty frame", ErrMalformed)
	}
	if uint64(size) > uint64(f.max) {
		return nil, fmt.Errorf("%w: %d bytes, limit %d", ErrFrameTooLarge, size, f.max)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(f.r, body); err != nil {
		return nil, fmt.Errorf("%w: read frame body: %v", ErrTransport, err)
	}
	return body, nil
}

// FrameWriter writes length-prefixed frames. It is safe for concurrent use:
// each frame is written whole, in one Write.
type FrameWriter struct {
	mu  sync.Mutex
	w   io.Writer
	max int
}

// NewFrameWriter writes frames of at most max bytes to w.
func NewFrameWriter(w io.Writer, max int) *FrameWriter {
	return &FrameWriter{w: w, max: max}
}

// SetMax changes the limit, as after a handshake.
func (f *FrameWriter) SetMax(max int) {
	f.mu.Lock()
	f.max = max
	f.mu.Unlock()
}

// Write sends one frame. A body over the limit is refused with
// ErrFrameTooLarge and nothing is written.
func (f *FrameWriter) Write(body []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(body) == 0 {
		return fmt.Errorf("%w: empty frame", ErrMalformed)
	}
	if len(body) > f.max {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrFrameTooLarge, len(body), f.max)
	}
	buf := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body)))
	copy(buf[4:], body)
	if _, err := f.w.Write(buf); err != nil {
		return fmt.Errorf("%w: write frame: %v", ErrTransport, err)
	}
	return nil
}

package worker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"unicode/utf8"
)

// FrameReader reads, frames, and validates UTF-8 NDJSON Envelopes from an io.Reader.
// It enforces MaxFrameSize without unbounded buffering and tracks monotonic Seq.
type FrameReader struct {
	r       *bufio.Reader
	lastSeq uint64
}

// NewFrameReader creates a FrameReader reading from r.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{
		r: bufio.NewReaderSize(r, 64*1024),
	}
}

// ReadEnvelope reads the next NDJSON frame, validates UTF-8, JSON structure,
// protocol version, request ID, monotonic sequence, fencing, and payload.
// Returns io.EOF only when no bytes precede EOF.
func (fr *FrameReader) ReadEnvelope() (Envelope, error) {
	env, _, err := fr.ReadEnvelopeDecoded()
	return env, err
}

// ReadEnvelopeDecoded reads the next NDJSON frame and performs the same
// validation as ReadEnvelope, returning the already-decoded typed payload so
// callers do not decode the payload twice.
// Returns io.EOF only when no bytes precede EOF.
func (fr *FrameReader) ReadEnvelopeDecoded() (Envelope, any, error) {
	line, err := readBoundedLine(fr.r, MaxFrameSize)
	if err != nil {
		return Envelope{}, nil, err
	}
	if len(line) == 0 {
		return Envelope{}, nil, ErrEmptyFrame
	}
	if !utf8.Valid(line) {
		return Envelope{}, nil, fmt.Errorf("%w: invalid UTF-8", ErrMalformedMessage)
	}

	var env Envelope
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return Envelope{}, nil, fmt.Errorf("%w: %v", ErrMalformedMessage, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Envelope{}, nil, fmt.Errorf("%w: trailing JSON data in frame", ErrMalformedMessage)
	}

	if env.Version != ProtocolVersion {
		return Envelope{}, nil, fmt.Errorf("%w: got %d, want %d", ErrUnsupportedVersion, env.Version, ProtocolVersion)
	}
	if !env.Type.IsValid() {
		return Envelope{}, nil, fmt.Errorf("%w: %q", ErrUnknownMessageType, env.Type)
	}
	if strings.TrimSpace(env.RequestID) == "" {
		return Envelope{}, nil, ErrInvalidRequestID
	}
	if env.Seq == 0 {
		return Envelope{}, nil, fmt.Errorf("%w: seq must be > 0", ErrInvalidSequence)
	}
	if env.Fencing != nil {
		if err := env.Fencing.Validate(); err != nil {
			return Envelope{}, nil, err
		}
	} else if env.Type.RequiresFencing() {
		return Envelope{}, nil, fmt.Errorf("%w: %s requires fencing header", ErrInvalidFencing, env.Type)
	}
	payload, err := env.DecodePayload()
	if err != nil {
		return Envelope{}, nil, err
	}
	if env.Seq <= fr.lastSeq {
		return Envelope{}, nil, fmt.Errorf("%w: got %d, must be > %d", ErrInvalidSequence, env.Seq, fr.lastSeq)
	}
	fr.lastSeq = env.Seq
	return env, payload, nil
}

// readBoundedLine reads up to maxBytes before '\n'. If the line exceeds maxBytes,
// it returns ErrFrameTooLarge immediately without draining (suitable for
// fatal-close stdio streams).
// If EOF is reached after 0 bytes, it returns io.EOF.
// If EOF is reached after >=1 bytes without '\n', it returns ErrIncompleteFrame.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			total := len(buf) + len(frag)
			if total > maxBytes {
				// Allow a single trailing '\r' at maxBytes+1 so a MaxFrameSize
				// frame ending in "\r\n" split across buffer reads succeeds.
				if total == maxBytes+1 && frag[len(frag)-1] == '\r' {
					buf = append(buf, frag...)
					continue
				}
				return nil, fmt.Errorf("%w: > %d bytes", ErrFrameTooLarge, maxBytes)
			}
			buf = append(buf, frag...)
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(buf)+len(frag) > maxBytes {
					return nil, fmt.Errorf("%w: > %d bytes", ErrFrameTooLarge, maxBytes)
				}
				if len(buf) == 0 && len(frag) == 0 {
					return nil, io.EOF
				}
				return nil, ErrIncompleteFrame
			}
			return nil, err
		}

		// frag ends with '\n'. Strip '\n' and optional '\r'.
		frag = frag[:len(frag)-1]
		if len(buf) == 0 {
			if len(frag) > 0 && frag[len(frag)-1] == '\r' {
				frag = frag[:len(frag)-1]
			}
			if len(frag) > maxBytes {
				return nil, fmt.Errorf("%w: %d > %d bytes", ErrFrameTooLarge, len(frag), maxBytes)
			}
			// Copy out of bufio.Reader's internal slice so caller retains ownership.
			out := make([]byte, len(frag))
			copy(out, frag)
			return out, nil
		}

		if len(buf)+len(frag) > maxBytes {
			// Check if trailing '\r' pushed it by 1 byte before stripping.
			if len(frag) > 0 && frag[len(frag)-1] == '\r' && len(buf)+len(frag)-1 <= maxBytes {
				frag = frag[:len(frag)-1]
			} else if len(frag) == 0 && buf[len(buf)-1] == '\r' && len(buf)-1 <= maxBytes {
				buf = buf[:len(buf)-1]
			} else {
				return nil, fmt.Errorf("%w: > %d bytes", ErrFrameTooLarge, maxBytes)
			}
		} else if len(frag) > 0 && frag[len(frag)-1] == '\r' {
			frag = frag[:len(frag)-1]
		} else if len(frag) == 0 && len(buf) > 0 && buf[len(buf)-1] == '\r' {
			buf = buf[:len(buf)-1]
		}
		buf = append(buf, frag...)
		return buf, nil
	}
}

// FrameWriter serializes and writes validated UTF-8 NDJSON Envelopes to an io.Writer.
// It is safe for concurrent use and assigns monotonically increasing Seq if Seq == 0.
type FrameWriter struct {
	mu      sync.Mutex
	w       io.Writer
	lastSeq uint64
}

// NewFrameWriter creates a FrameWriter writing to w.
func NewFrameWriter(w io.Writer) *FrameWriter {
	return &FrameWriter{w: w}
}

// WriteEnvelope validates, serializes, bounds-checks, and writes env as a single
// UTF-8 NDJSON line. If env.Seq == 0, the next monotonic sequence number is assigned.
func (fw *FrameWriter) WriteEnvelope(env Envelope) (uint64, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if env.Version == 0 {
		env.Version = ProtocolVersion
	}
	if env.Seq == 0 {
		if fw.lastSeq == math.MaxUint64 {
			return 0, fmt.Errorf("%w: sequence number overflow", ErrInvalidSequence)
		}
		env.Seq = fw.lastSeq + 1
	} else if env.Seq <= fw.lastSeq {
		return 0, fmt.Errorf("%w: got %d, must be > %d", ErrInvalidSequence, env.Seq, fw.lastSeq)
	}

	if err := env.Validate(); err != nil {
		return 0, err
	}

	data, err := json.Marshal(env)
	if err != nil {
		return 0, fmt.Errorf("%w: marshal envelope: %v", ErrMalformedMessage, err)
	}
	if !utf8.Valid(data) {
		return 0, fmt.Errorf("%w: encoded frame is not valid UTF-8", ErrMalformedMessage)
	}
	if len(data) > MaxFrameSize {
		return 0, fmt.Errorf("%w: %d > %d bytes", ErrFrameTooLarge, len(data), MaxFrameSize)
	}

	frame := make([]byte, len(data)+1)
	copy(frame, data)
	frame[len(data)] = '\n'

	if err := writeAll(fw.w, frame); err != nil {
		return 0, err
	}
	fw.lastSeq = env.Seq
	return env.Seq, nil
}

// NextSeq returns the next sequence number that will be assigned.
func (fw *FrameWriter) NextSeq() uint64 {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	return fw.lastSeq + 1
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		data = data[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

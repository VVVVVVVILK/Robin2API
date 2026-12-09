package wire

import (
	"encoding/binary"
	"errors"
)

// FrameGRPC wraps a protobuf payload in a 5-byte uncompressed gRPC length-prefixed frame.
func FrameGRPC(payload []byte) ([]byte, error) {
	if len(payload) > MaxMessageBytes {
		return nil, errors.New("wire: gRPC frame payload exceeds 16 MiB")
	}
	out := make([]byte, 5+len(payload))
	out[0] = 0 // uncompressed
	binary.BigEndian.PutUint32(out[1:5], uint32(len(payload)))
	copy(out[5:], payload)
	return out, nil
}

// StreamFrameDecoder incrementally splits raw HTTP/2 DATA chunks into gRPC message frames.
type StreamFrameDecoder struct {
	maxBytes    int
	hdr         [5]byte
	hdrFilled   int
	expectLen   int
	readingBody bool
	bodyBuf     []byte
	bodyFilled  int
	closed      bool
}

// NewStreamFrameDecoder creates a bounded incremental gRPC frame reader.
func NewStreamFrameDecoder(maxBytes int) *StreamFrameDecoder {
	if maxBytes <= 0 || maxBytes > MaxMessageBytes {
		maxBytes = MaxMessageBytes
	}
	return &StreamFrameDecoder{maxBytes: maxBytes}
}

// Feed consumes an incoming byte slice and returns any complete gRPC message payloads.
func (d *StreamFrameDecoder) Feed(chunk []byte) ([][]byte, error) {
	if d.closed {
		return nil, errors.New("wire: frame decoder already closed")
	}
	var frames [][]byte
	off := 0
	for off < len(chunk) {
		if !d.readingBody {
			need := 5 - d.hdrFilled
			take := min(need, len(chunk)-off)
			copy(d.hdr[d.hdrFilled:], chunk[off:off+take])
			d.hdrFilled += take
			off += take
			if d.hdrFilled < 5 {
				continue
			}
			if d.hdr[0] != 0 {
				return nil, errors.New("wire: compressed gRPC frames are unsupported")
			}
			length := int(binary.BigEndian.Uint32(d.hdr[1:5]))
			if length > d.maxBytes {
				return nil, errors.New("wire: gRPC frame exceeds configured budget")
			}
			d.hdrFilled = 0
			if length == 0 {
				frames = append(frames, []byte{})
				continue
			}
			d.expectLen = length
			d.readingBody = true
			d.bodyBuf = make([]byte, length)
			d.bodyFilled = 0
			continue
		}
		need := d.expectLen - d.bodyFilled
		take := min(need, len(chunk)-off)
		copy(d.bodyBuf[d.bodyFilled:], chunk[off:off+take])
		d.bodyFilled += take
		off += take
		if d.bodyFilled == d.expectLen {
			frames = append(frames, d.bodyBuf)
			d.bodyBuf = nil
			d.bodyFilled = 0
			d.expectLen = 0
			d.readingBody = false
		}
	}
	return frames, nil
}

// Finish verifies that no partial header or body bytes remain at EOF.
func (d *StreamFrameDecoder) Finish() error {
	d.closed = true
	if d.hdrFilled > 0 || d.readingBody {
		return errors.New("wire: truncated gRPC frame at stream end")
	}
	return nil
}

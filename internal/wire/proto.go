package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// MaxMessageBytes bounds single protobuf payloads to 16 MiB.
	MaxMessageBytes = 16 * 1024 * 1024
	maxFields       = 100000
	maxGroupDepth   = 32
	maxFieldNum     = 0x1fffffff
)

// WireType represents a protobuf wire encoding tag.
type WireType uint8

const (
	WireVarint     WireType = 0
	WireFixed64    WireType = 1
	WireBytes      WireType = 2
	WireStartGroup WireType = 3
	WireEndGroup   WireType = 4
	WireFixed32    WireType = 5
)

// RawField holds a single decoded protobuf field with its original wire bytes.
type RawField struct {
	Number  uint32
	Wire    WireType
	Raw     []byte
	Payload []byte
}

// AppendVarint appends a base-128 unsigned varint to dst.
func AppendVarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

// EncodeVarint encodes an unsigned 64-bit integer as a protobuf varint.
func EncodeVarint(v uint64) []byte {
	var buf [10]byte
	n := binary.PutUvarint(buf[:], v)
	out := make([]byte, n)
	copy(out, buf[:n])
	return out
}

// DecodeVarint reads a protobuf varint starting at offset and returns value and next offset.
func DecodeVarint(data []byte, offset int) (uint64, int, error) {
	var val uint64
	for i := 0; i < 10; i++ {
		if offset+i >= len(data) {
			return 0, 0, errors.New("wire: truncated varint")
		}
		b := data[offset+i]
		if i == 9 && b > 1 {
			return 0, 0, errors.New("wire: varint overflows uint64")
		}
		val |= uint64(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return val, offset + i + 1, nil
		}
	}
	return 0, 0, errors.New("wire: invalid varint")
}

// FieldVarint encodes a varint protobuf field.
func FieldVarint(num uint32, val uint64) []byte {
	tag := (uint64(num) << 3) | uint64(WireVarint)
	out := make([]byte, 0, 20)
	out = AppendVarint(out, tag)
	out = AppendVarint(out, val)
	return out
}

// FieldBytes encodes a length-delimited protobuf field.
func FieldBytes(num uint32, payload []byte) []byte {
	tag := (uint64(num) << 3) | uint64(WireBytes)
	out := make([]byte, 0, 16+len(payload))
	out = AppendVarint(out, tag)
	out = AppendVarint(out, uint64(len(payload)))
	out = append(out, payload...)
	return out
}

// FieldString encodes a UTF-8 string as a length-delimited field.
func FieldString(num uint32, s string) []byte {
	return FieldBytes(num, []byte(s))
}

// Concat joins byte slices into a single contiguous buffer.
func Concat(parts ...[]byte) []byte {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	out := make([]byte, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// Parse decodes raw protobuf bytes into a flat slice of RawField entries.
// Unknown fields and legacy groups are preserved faithfully within safety bounds.
func Parse(data []byte) ([]RawField, error) {
	if len(data) > MaxMessageBytes {
		return nil, errors.New("wire: message exceeds 16 MiB budget")
	}
	count := 0
	var parseSeq func(start int, group uint32, inGroup bool, depth int) ([]RawField, int, int, error)
	parseSeq = func(start int, group uint32, inGroup bool, depth int) ([]RawField, int, int, error) {
		if depth > maxGroupDepth {
			return nil, 0, 0, errors.New("wire: group nesting depth exceeded")
		}
		var fields []RawField
		pos := start
		for pos < len(data) {
			count++
			if count > maxFields {
				return nil, 0, 0, errors.New("wire: field count exceeded")
			}
			begin := pos
			key, next, err := DecodeVarint(data, pos)
			if err != nil {
				return nil, 0, 0, err
			}
			pos = next
			num64 := key >> 3
			wt := WireType(key & 7)
			if num64 < 1 || num64 > maxFieldNum {
				return nil, 0, 0, fmt.Errorf("wire: invalid field number %d", num64)
			}
			num := uint32(num64)
			if wt == WireEndGroup {
				if !inGroup || num != group {
					return nil, 0, 0, errors.New("wire: unmatched end group")
				}
				return fields, pos, begin, nil
			}
			payloadStart := pos
			payloadEnd := 0
			switch wt {
			case WireVarint:
				_, end, err := DecodeVarint(data, pos)
				if err != nil {
					return nil, 0, 0, err
				}
				pos = end
				payloadEnd = pos
			case WireFixed64:
				pos += 8
				payloadEnd = pos
			case WireFixed32:
				pos += 4
				payloadEnd = pos
			case WireBytes:
				sz, end, err := DecodeVarint(data, pos)
				if err != nil {
					return nil, 0, 0, err
				}
				if sz > MaxMessageBytes {
					return nil, 0, 0, errors.New("wire: length-delimited field exceeds limit")
				}
				payloadStart = end
				pos = payloadStart + int(sz)
				payloadEnd = pos
			case WireStartGroup:
				_, end, contentEnd, err := parseSeq(pos, num, true, depth+1)
				if err != nil {
					return nil, 0, 0, err
				}
				payloadEnd = contentEnd
				pos = end
			default:
				return nil, 0, 0, fmt.Errorf("wire: unsupported wire type %d", wt)
			}
			if pos > len(data) {
				return nil, 0, 0, errors.New("wire: truncated field payload")
			}
			fields = append(fields, RawField{
				Number:  num,
				Wire:    wt,
				Raw:     data[begin:pos],
				Payload: data[payloadStart:payloadEnd],
			})
		}
		if inGroup {
			return nil, 0, 0, errors.New("wire: unterminated group")
		}
		return fields, pos, pos, nil
	}
	fields, _, _, err := parseSeq(0, 0, false, 0)
	return fields, err
}

// FindOne returns the single field matching num and expected wire type.
// Returns (nil, nil) if absent, or an error on duplicates or wire type mismatch.
func FindOne(fields []RawField, num uint32, wt WireType) (*RawField, error) {
	var matched *RawField
	for i := range fields {
		if fields[i].Number == num {
			if matched != nil {
				return nil, fmt.Errorf("wire: duplicate singular field %d", num)
			}
			if fields[i].Wire != wt {
				return nil, fmt.Errorf("wire: field %d has wire type %d, expected %d", num, fields[i].Wire, wt)
			}
			matched = &fields[i]
		}
	}
	return matched, nil
}

// FindAll returns all fields matching num.
func FindAll(fields []RawField, num uint32) []RawField {
	var out []RawField
	for _, f := range fields {
		if f.Number == num {
			out = append(out, f)
		}
	}
	return out
}

// ScalarUint64 decodes a single varint field payload.
func ScalarUint64(f *RawField) (uint64, error) {
	if f == nil {
		return 0, nil
	}
	if f.Wire != WireVarint {
		return 0, fmt.Errorf("wire: field %d is not varint", f.Number)
	}
	v, end, err := DecodeVarint(f.Payload, 0)
	if err != nil || end != len(f.Payload) {
		return 0, fmt.Errorf("wire: malformed scalar field %d", f.Number)
	}
	return v, nil
}

// Float32Value decodes a 32-bit little-endian IEEE 754 float payload.
func Float32Value(f *RawField) (float32, error) {
	if f == nil || f.Wire != WireFixed32 || len(f.Payload) != 4 {
		return 0, errors.New("wire: invalid fixed32 float")
	}
	bits := binary.LittleEndian.Uint32(f.Payload)
	val := math.Float32frombits(bits)
	if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
		return 0, errors.New("wire: non-finite float32")
	}
	return val, nil
}

// Float64Value decodes a 64-bit little-endian IEEE 754 double payload.
func Float64Value(f *RawField) (float64, error) {
	if f == nil || f.Wire != WireFixed64 || len(f.Payload) != 8 {
		return 0, errors.New("wire: invalid fixed64 double")
	}
	bits := binary.LittleEndian.Uint64(f.Payload)
	val := math.Float64frombits(bits)
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, errors.New("wire: non-finite float64")
	}
	return val, nil
}

// ReplaceBytesFields replaces all occurrences of length-delimited field num with values.
func ReplaceBytesFields(input []byte, num uint32, values [][]byte) ([]byte, error) {
	fields, err := Parse(input)
	if err != nil {
		return nil, err
	}
	repl := make([][]byte, 0, len(values))
	for _, v := range values {
		if len(v) > MaxMessageBytes {
			return nil, errors.New("wire: replacement exceeds limit")
		}
		repl = append(repl, FieldBytes(num, v))
	}
	var out [][]byte
	inserted := false
	for _, f := range fields {
		if f.Number == num {
			if f.Wire != WireBytes {
				return nil, fmt.Errorf("wire: field %d is not length-delimited", num)
			}
			if !inserted {
				out = append(out, repl...)
				inserted = true
			}
		} else {
			out = append(out, f.Raw)
		}
	}
	if !inserted {
		out = append(out, repl...)
	}
	res := Concat(out...)
	if len(res) > MaxMessageBytes {
		return nil, errors.New("wire: edited message exceeds 16 MiB")
	}
	return res, nil
}

// RemoveFields strips all fields whose numbers are listed in drop.
func RemoveFields(input []byte, drop ...uint32) ([]byte, error) {
	fields, err := Parse(input)
	if err != nil {
		return nil, err
	}
	skip := make(map[uint32]struct{}, len(drop))
	for _, n := range drop {
		skip[n] = struct{}{}
	}
	var out [][]byte
	for _, f := range fields {
		if _, ok := skip[f.Number]; !ok {
			out = append(out, f.Raw)
		}
	}
	return Concat(out...), nil
}

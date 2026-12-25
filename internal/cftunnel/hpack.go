package cftunnel

import (
	"errors"
	"fmt"
	"strings"
)

// hpackField represents a single decoded HTTP/2 header field.
type hpackField struct {
	Name  string
	Value string
}

// RFC 7541 Appendix A Static Table (1-indexed; index 0 is unused).
var hpackStaticTable = [...]hpackField{
	{},
	{":authority", ""},
	{":method", "GET"},
	{":method", "POST"},
	{":path", "/"},
	{":path", "/index.html"},
	{":scheme", "http"},
	{":scheme", "https"},
	{":status", "200"},
	{":status", "204"},
	{":status", "206"},
	{":status", "304"},
	{":status", "400"},
	{":status", "404"},
	{":status", "500"},
	{"accept-charset", ""},
	{"accept-encoding", "gzip, deflate"},
	{"accept-language", ""},
	{"accept-ranges", ""},
	{"accept", ""},
	{"access-control-allow-origin", ""},
	{"age", ""},
	{"allow", ""},
	{"authorization", ""},
	{"cache-control", ""},
	{"content-disposition", ""},
	{"content-encoding", ""},
	{"content-language", ""},
	{"content-length", ""},
	{"content-location", ""},
	{"content-range", ""},
	{"content-type", ""},
	{"cookie", ""},
	{"date", ""},
	{"etag", ""},
	{"expect", ""},
	{"expires", ""},
	{"from", ""},
	{"host", ""},
	{"if-match", ""},
	{"if-modified-since", ""},
	{"if-none-match", ""},
	{"if-range", ""},
	{"if-unmodified-since", ""},
	{"last-modified", ""},
	{"link", ""},
	{"location", ""},
	{"max-forwards", ""},
	{"proxy-authenticate", ""},
	{"proxy-authorization", ""},
	{"range", ""},
	{"referer", ""},
	{"refresh", ""},
	{"retry-after", ""},
	{"server", ""},
	{"set-cookie", ""},
	{"strict-transport-security", ""},
	{"transfer-encoding", ""},
	{"user-agent", ""},
	{"vary", ""},
	{"via", ""},
	{"www-authenticate", ""},
}

// RFC 7541 Appendix B Huffman codes (symbol 0..255).
var hpackHuffmanCodes = [256]uint32{
	0x1ff8, 0x7fffd8, 0xfffffe2, 0xfffffe3, 0xfffffe4, 0xfffffe5, 0xfffffe6, 0xfffffe7,
	0xfffffe8, 0xffffea, 0x3ffffffc, 0xfffffe9, 0xfffffea, 0x3ffffffd, 0xfffffeb, 0xfffffec,
	0xfffffed, 0xfffffee, 0xfffffef, 0xffffff0, 0xffffff1, 0xffffff2, 0x3ffffffe, 0xffffff3,
	0xffffff4, 0xffffff5, 0xffffff6, 0xffffff7, 0xffffff8, 0xffffff9, 0xffffffa, 0xffffffb,
	0x14, 0x3f8, 0x3f9, 0xffa, 0x1ff9, 0x15, 0xf8, 0x7fa,
	0x3fa, 0x3fb, 0xf9, 0x7fb, 0xfa, 0x16, 0x17, 0x18,
	0x0, 0x1, 0x2, 0x19, 0x1a, 0x1b, 0x1c, 0x1d,
	0x1e, 0x1f, 0x5c, 0xfb, 0x7ffc, 0x20, 0xffb, 0x3fc,
	0x1ffa, 0x21, 0x5d, 0x5e, 0x5f, 0x60, 0x61, 0x62,
	0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a,
	0x6b, 0x6c, 0x6d, 0x6e, 0x6f, 0x70, 0x71, 0x72,
	0xfc, 0x73, 0xfd, 0x1ffb, 0x7fff0, 0x1ffc, 0x3ffc, 0x22,
	0x7ffd, 0x3, 0x23, 0x4, 0x24, 0x5, 0x25, 0x26,
	0x27, 0x6, 0x74, 0x75, 0x28, 0x29, 0x2a, 0x7,
	0x2b, 0x76, 0x2c, 0x8, 0x9, 0x2d, 0x77, 0x78,
	0x79, 0x7a, 0x7b, 0x7ffe, 0x7fc, 0x3ffd, 0x1ffd, 0xffffffc,
	0xfffe6, 0x3fffd2, 0xfffe7, 0xfffe8, 0x3fffd3, 0x3fffd4, 0x3fffd5, 0x7fffd9,
	0x3fffd6, 0x7fffda, 0x7fffdb, 0x7fffdc, 0x7fffdd, 0x7fffde, 0xffffeb, 0x7fffdf,
	0xffffec, 0xffffed, 0x3fffd7, 0x7fffe0, 0xffffee, 0x7fffe1, 0x7fffe2, 0x7fffe3,
	0x7fffe4, 0x1fffdc, 0x3fffd8, 0x7fffe5, 0x3fffd9, 0x7fffe6, 0x7fffe7, 0xffffef,
	0x3fffda, 0x1fffdd, 0xfffe9, 0x3fffdb, 0x3fffdc, 0x7fffe8, 0x7fffe9, 0x1fffde,
	0x7fffea, 0x3fffdd, 0x3fffde, 0xfffff0, 0x1fffdf, 0x3fffdf, 0x7fffeb, 0x7fffec,
	0x1fffe0, 0x1fffe1, 0x3fffe0, 0x1fffe2, 0x7fffed, 0x3fffe1, 0x7fffee, 0x7fffef,
	0xfffea, 0x3fffe2, 0x3fffe3, 0x3fffe4, 0x7ffff0, 0x3fffe5, 0x3fffe6, 0x7ffff1,
	0x3ffffe0, 0x3ffffe1, 0xfffeb, 0x7fff1, 0x3fffe7, 0x7ffff2, 0x3fffe8, 0x1ffffec,
	0x3ffffe2, 0x3ffffe3, 0x3ffffe4, 0x7ffffde, 0x7ffffdf, 0x3ffffe5, 0xfffff1, 0x1ffffed,
	0x7fff2, 0x1fffe3, 0x3ffffe6, 0x7ffffe0, 0x7ffffe1, 0x3ffffe7, 0x7ffffe2, 0xfffff2,
	0x1fffe4, 0x1fffe5, 0x3ffffe8, 0x3ffffe9, 0xffffffd, 0x7ffffe3, 0x7ffffe4, 0x7ffffe5,
	0xfffec, 0xfffff3, 0xfffed, 0x1fffe6, 0x3fffe9, 0x1fffe7, 0x1fffe8, 0x7ffff3,
	0x3fffea, 0x3fffeb, 0x1ffffee, 0x1ffffef, 0xfffff4, 0xfffff5, 0x3ffffea, 0x7ffff4,
	0x3ffffeb, 0x7ffffe6, 0x3ffffec, 0x3ffffed, 0x7ffffe7, 0x7ffffe8, 0x7ffffe9, 0x7ffffea,
	0x7ffffeb, 0xffffffe, 0x7ffffec, 0x7ffffed, 0x7ffffee, 0x7ffffef, 0x7fffff0, 0x3ffffee,
}

var hpackHuffmanBitLen = [256]uint8{
	13, 23, 28, 28, 28, 28, 28, 28, 28, 24, 30, 28, 28, 30, 28, 28,
	28, 28, 28, 28, 28, 28, 30, 28, 28, 28, 28, 28, 28, 28, 28, 28,
	6, 10, 10, 12, 13, 6, 8, 11, 10, 10, 8, 11, 8, 6, 6, 6,
	5, 5, 5, 6, 6, 6, 6, 6, 6, 6, 7, 8, 15, 6, 12, 10,
	13, 6, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7,
	7, 7, 7, 7, 7, 7, 7, 7, 8, 7, 8, 13, 19, 13, 14, 6,
	15, 5, 6, 5, 6, 5, 6, 6, 6, 5, 7, 7, 6, 6, 6, 5,
	6, 7, 6, 5, 5, 6, 7, 7, 7, 7, 7, 15, 11, 14, 13, 28,
	20, 22, 20, 20, 22, 22, 22, 23, 22, 23, 23, 23, 23, 23, 24, 23,
	24, 24, 22, 23, 24, 23, 23, 23, 23, 21, 22, 23, 22, 23, 23, 24,
	22, 21, 20, 22, 22, 23, 23, 21, 23, 22, 22, 24, 21, 22, 23, 23,
	21, 21, 22, 21, 23, 22, 23, 23, 20, 22, 22, 22, 23, 22, 22, 23,
	26, 26, 20, 19, 22, 23, 22, 25, 26, 26, 26, 27, 27, 26, 24, 25,
	19, 21, 26, 27, 27, 26, 27, 24, 21, 21, 26, 26, 28, 27, 27, 27,
	20, 24, 20, 21, 22, 21, 21, 23, 22, 22, 25, 25, 24, 24, 26, 23,
	26, 27, 26, 26, 27, 27, 27, 27, 27, 28, 27, 27, 27, 27, 27, 26,
}

type huffNode struct {
	child [2]*huffNode
	sym   int16 // >= 0 for leaf symbol, -1 for internal
}

var huffRoot *huffNode

func init() {
	huffRoot = &huffNode{sym: -1}
	for sym := 0; sym < 256; sym++ {
		code := hpackHuffmanCodes[sym]
		bits := int(hpackHuffmanBitLen[sym])
		cur := huffRoot
		for i := bits - 1; i >= 0; i-- {
			bit := (code >> uint(i)) & 1
			if cur.child[bit] == nil {
				cur.child[bit] = &huffNode{sym: -1}
			}
			cur = cur.child[bit]
		}
		cur.sym = int16(sym)
	}
}

func hpackHuffmanDecode(src []byte) ([]byte, error) {
	out := make([]byte, 0, len(src)*2)
	cur := huffRoot
	remBits := 0
	remAllOnes := true
	for _, b := range src {
		for i := 7; i >= 0; i-- {
			bit := (b >> uint(i)) & 1
			if cur == huffRoot {
				remBits = 0
				remAllOnes = true
			}
			remBits++
			if bit == 0 {
				remAllOnes = false
			}
			next := cur.child[bit]
			if next == nil {
				return nil, errors.New("hpack: invalid Huffman code")
			}
			if next.sym >= 0 {
				out = append(out, byte(next.sym))
				cur = huffRoot
				remBits = 0
				remAllOnes = true
			} else {
				cur = next
			}
		}
	}
	if cur != huffRoot {
		if remBits > 7 || !remAllOnes {
			return nil, errors.New("hpack: invalid Huffman padding")
		}
	}
	return out, nil
}

// hpackDecoder implements RFC 7541 HPACK header block decoding with dynamic table support.
type hpackDecoder struct {
	dyn     []hpackField // newest at index 0
	dynSize int
	maxSize int
	hardMax int
}

func newHPACKDecoder(maxDynamicTableSize int) *hpackDecoder {
	if maxDynamicTableSize <= 0 {
		maxDynamicTableSize = 4096
	}
	return &hpackDecoder{
		maxSize: maxDynamicTableSize,
		hardMax: maxDynamicTableSize,
	}
}

func (d *hpackDecoder) setMaxSize(sz int) error {
	if sz < 0 || sz > d.hardMax {
		return fmt.Errorf("hpack: dynamic table size update %d exceeds limit %d", sz, d.hardMax)
	}
	d.maxSize = sz
	d.evict()
	return nil
}

func hpackEntrySize(f hpackField) int {
	return len(f.Name) + len(f.Value) + 32
}

func (d *hpackDecoder) addDynamic(f hpackField) {
	sz := hpackEntrySize(f)
	if sz > d.maxSize {
		d.dyn = d.dyn[:0]
		d.dynSize = 0
		return
	}
	d.dyn = append(d.dyn, hpackField{})
	copy(d.dyn[1:], d.dyn[:len(d.dyn)-1])
	d.dyn[0] = f
	d.dynSize += sz
	d.evict()
}

func (d *hpackDecoder) evict() {
	for d.dynSize > d.maxSize && len(d.dyn) > 0 {
		last := d.dyn[len(d.dyn)-1]
		d.dynSize -= hpackEntrySize(last)
		d.dyn = d.dyn[:len(d.dyn)-1]
	}
}

func (d *hpackDecoder) lookup(idx int) (hpackField, error) {
	if idx <= 0 {
		return hpackField{}, errors.New("hpack: invalid index 0")
	}
	if idx < len(hpackStaticTable) {
		return hpackStaticTable[idx], nil
	}
	dynIdx := idx - len(hpackStaticTable)
	if dynIdx >= len(d.dyn) {
		return hpackField{}, fmt.Errorf("hpack: index %d out of range", idx)
	}
	return d.dyn[dynIdx], nil
}

func readHPACKInt(buf []byte, prefixBits uint) (val int, rest []byte, err error) {
	if len(buf) == 0 {
		return 0, nil, errors.New("hpack: truncated integer")
	}
	mask := byte((1 << prefixBits) - 1)
	v := int(buf[0] & mask)
	buf = buf[1:]
	if v < int(mask) {
		return v, buf, nil
	}
	var m uint
	for {
		if len(buf) == 0 {
			return 0, nil, errors.New("hpack: truncated varint")
		}
		b := buf[0]
		buf = buf[1:]
		if m > 28 {
			return 0, nil, errors.New("hpack: integer overflow")
		}
		v += int(b&0x7f) << m
		if (b & 0x80) == 0 {
			return v, buf, nil
		}
		m += 7
	}
}

func readHPACKString(buf []byte) (string, []byte, error) {
	if len(buf) == 0 {
		return "", nil, errors.New("hpack: truncated string")
	}
	huff := (buf[0] & 0x80) != 0
	length, rest, err := readHPACKInt(buf, 7)
	if err != nil {
		return "", nil, err
	}
	if length < 0 || length > len(rest) {
		return "", nil, errors.New("hpack: string length exceeds buffer")
	}
	raw := rest[:length]
	rest = rest[length:]
	if !huff {
		return string(raw), rest, nil
	}
	dec, err := hpackHuffmanDecode(raw)
	if err != nil {
		return "", nil, err
	}
	return string(dec), rest, nil
}

// Decode decodes a complete HTTP/2 header block fragment into header fields.
func (d *hpackDecoder) Decode(block []byte) ([]hpackField, error) {
	var fields []hpackField
	buf := block
	for len(buf) > 0 {
		b := buf[0]
		switch {
		case (b & 0x80) != 0: // Indexed Header Field
			idx, rest, err := readHPACKInt(buf, 7)
			if err != nil {
				return nil, err
			}
			f, err := d.lookup(idx)
			if err != nil {
				return nil, err
			}
			fields = append(fields, f)
			buf = rest

		case (b & 0xc0) == 0x40: // Literal Header Field with Incremental Indexing
			f, rest, err := d.readLiteral(buf, 6)
			if err != nil {
				return nil, err
			}
			d.addDynamic(f)
			fields = append(fields, f)
			buf = rest

		case (b & 0xe0) == 0x20: // Dynamic Table Size Update
			sz, rest, err := readHPACKInt(buf, 5)
			if err != nil {
				return nil, err
			}
			if err := d.setMaxSize(sz); err != nil {
				return nil, err
			}
			buf = rest

		default: // Literal without Indexing (0000xxxx) or Never Indexed (0001xxxx)
			f, rest, err := d.readLiteral(buf, 4)
			if err != nil {
				return nil, err
			}
			fields = append(fields, f)
			buf = rest
		}
	}
	return fields, nil
}

func (d *hpackDecoder) readLiteral(buf []byte, prefixBits uint) (hpackField, []byte, error) {
	idx, rest, err := readHPACKInt(buf, prefixBits)
	if err != nil {
		return hpackField{}, nil, err
	}
	var name string
	if idx > 0 {
		f, err := d.lookup(idx)
		if err != nil {
			return hpackField{}, nil, err
		}
		name = f.Name
	} else {
		name, rest, err = readHPACKString(rest)
		if err != nil {
			return hpackField{}, nil, err
		}
	}
	val, rest, err := readHPACKString(rest)
	if err != nil {
		return hpackField{}, nil, err
	}
	return hpackField{Name: name, Value: val}, rest, nil
}

// appendHPACKInt appends an RFC 7541 integer with prefixBits and high-bit pattern firstMask.
func appendHPACKInt(dst []byte, firstMask byte, prefixBits uint, v int) []byte {
	maxPrefix := (1 << prefixBits) - 1
	if v < maxPrefix {
		return append(dst, firstMask|byte(v))
	}
	dst = append(dst, firstMask|byte(maxPrefix))
	v -= maxPrefix
	for v >= 128 {
		dst = append(dst, byte((v&0x7f)|0x80))
		v >>= 7
	}
	return append(dst, byte(v))
}

func appendHPACKString(dst []byte, s string) []byte {
	dst = appendHPACKInt(dst, 0x00, 7, len(s))
	return append(dst, s...)
}

// EncodeHPACKHeaders encodes headers into an RFC 7541 header block using static indices
// and literal-without-indexing representations (stateless, zero dynamic-table drift).
func EncodeHPACKHeaders(fields []hpackField) []byte {
	out := make([]byte, 0, 128)
	for _, f := range fields {
		name := strings.ToLower(f.Name)
		val := f.Value
		// Exact static match (common :status codes)
		exactIdx := 0
		nameIdx := 0
		for i := 1; i < len(hpackStaticTable); i++ {
			st := hpackStaticTable[i]
			if st.Name == name {
				if nameIdx == 0 {
					nameIdx = i
				}
				if st.Value == val {
					exactIdx = i
					break
				}
			}
		}
		if exactIdx > 0 {
			out = appendHPACKInt(out, 0x80, 7, exactIdx)
			continue
		}
		if nameIdx > 0 {
			out = appendHPACKInt(out, 0x00, 4, nameIdx)
			out = appendHPACKString(out, val)
		} else {
			out = append(out, 0x00)
			out = appendHPACKString(out, name)
			out = appendHPACKString(out, val)
		}
	}
	return out
}

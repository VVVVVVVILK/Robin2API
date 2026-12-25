package cftunnel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
)

// Cloudflare Tunnel RegistrationServer Cap'n Proto interface & method identifiers.
const (
	registrationServerInterfaceID uint64 = 0xf71695ec7fe85497
	methodRegisterConnection      uint16 = 0
	methodUnregisterConnection    uint16 = 1
	methodUpdateLocalConfig       uint16 = 2

	// Cap'n Proto rpc.capnp Message union tags.
	rpcMsgUnimplemented uint16 = 0
	rpcMsgAbort         uint16 = 1
	rpcMsgCall          uint16 = 2
	rpcMsgReturn        uint16 = 3
	rpcMsgFinish        uint16 = 4
	rpcMsgBootstrap     uint16 = 8

	maxCapnpFrameBytes = 4 << 20 // 4 MiB safety ceiling
)

// ConnectionDetails represents a successful RegistrationServer.registerConnection result.
type ConnectionDetails struct {
	UUID                    [16]byte
	UUIDStr                 string
	LocationName            string
	TunnelIsRemotelyManaged bool
}

// ConnectionError represents an edge-returned ConnectionError union variant.
type ConnectionError struct {
	Cause       string
	RetryAfter  int64 // nanoseconds
	ShouldRetry bool
}

func (e *ConnectionError) Error() string {
	return fmt.Sprintf("cloudflare edge rejected registration: %s (shouldRetry=%v)", e.Cause, e.ShouldRetry)
}

// RPCReturn is a decoded Cap'n Proto RPC Return/Abort message.
type RPCReturn struct {
	MsgType   uint16
	AnswerID  uint32
	Exception string
	Details   *ConnectionDetails
	ConnErr   *ConnectionError
}

// segBuilder constructs a single-segment Cap'n Proto message in 8-byte words.
type segBuilder struct {
	words []uint64
}

func newSegBuilder() *segBuilder {
	// Word 0 is always reserved for the root struct pointer.
	return &segBuilder{words: make([]uint64, 1, 64)}
}

func (b *segBuilder) allocWords(n int) int {
	off := len(b.words)
	for i := 0; i < n; i++ {
		b.words = append(b.words, 0)
	}
	return off
}

func (b *segBuilder) setStructPtr(ptrWord, targetWord int, dataWords, ptrCount uint16) {
	rel := int64(targetWord - (ptrWord + 1))
	lo := (uint32(rel) << 2) | 0 // kind 0 = struct pointer
	hi := uint32(dataWords) | (uint32(ptrCount) << 16)
	b.words[ptrWord] = uint64(lo) | (uint64(hi) << 32)
}

func (b *segBuilder) setListPtr(ptrWord, targetWord int, elemSize uint32, elemCount uint32) {
	rel := int64(targetWord - (ptrWord + 1))
	lo := (uint32(rel) << 2) | 1 // kind 1 = list pointer
	hi := (elemSize & 0x7) | (elemCount << 3)
	b.words[ptrWord] = uint64(lo) | (uint64(hi) << 32)
}

func (b *segBuilder) setUint8(structWord, byteOff int, v uint8) {
	w := structWord + byteOff/8
	shift := uint((byteOff % 8) * 8)
	b.words[w] = (b.words[w] &^ (uint64(0xff) << shift)) | (uint64(v) << shift)
}

func (b *segBuilder) setUint16(structWord, byteOff int, v uint16) {
	w := structWord + byteOff/8
	shift := uint((byteOff % 8) * 8)
	b.words[w] = (b.words[w] &^ (uint64(0xffff) << shift)) | (uint64(v) << shift)
}

func (b *segBuilder) setUint32(structWord, byteOff int, v uint32) {
	w := structWord + byteOff/8
	shift := uint((byteOff % 8) * 8)
	b.words[w] = (b.words[w] &^ (uint64(0xffffffff) << shift)) | (uint64(v) << shift)
}

func (b *segBuilder) setUint64(structWord, byteOff int, v uint64) {
	w := structWord + byteOff/8
	b.words[w] = v
}

func (b *segBuilder) setBit(structWord, bitOff int, v bool) {
	w := structWord + bitOff/64
	shift := uint(bitOff % 64)
	if v {
		b.words[w] |= uint64(1) << shift
	} else {
		b.words[w] &^= uint64(1) << shift
	}
}

// writeBytesAt writes raw bytes starting at wordIdx into the word slice in little-endian layout.
func (b *segBuilder) writeBytesAt(wordIdx int, data []byte) {
	for i, c := range data {
		w := wordIdx + i/8
		shift := uint((i % 8) * 8)
		b.words[w] |= uint64(c) << shift
	}
}

// EncodeStreamFrame serializes the single-segment message with standard Cap'n Proto stream framing.
func (b *segBuilder) EncodeStreamFrame() []byte {
	out := make([]byte, 8+len(b.words)*8)
	binary.LittleEndian.PutUint32(out[0:4], 0)                    // segmentCount - 1 = 0
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(b.words))) // segment 0 word count
	for i, w := range b.words {
		binary.LittleEndian.PutUint64(out[8+i*8:16+i*8], w)
	}
	return out
}

// Override setData to use writeBytesAt directly without unsafe.
func (b *segBuilder) putData(ptrWord int, data []byte) {
	if len(data) == 0 {
		target := len(b.words)
		b.setListPtr(ptrWord, target, 2, 0)
		return
	}
	nWords := (len(data) + 7) / 8
	target := b.allocWords(nWords)
	b.writeBytesAt(target, data)
	b.setListPtr(ptrWord, target, 2, uint32(len(data)))
}

func (b *segBuilder) putText(ptrWord int, s string) {
	buf := make([]byte, len(s)+1)
	copy(buf, s)
	b.putData(ptrWord, buf)
}

func (b *segBuilder) putTextList(ptrWord int, items []string) {
	if len(items) == 0 {
		target := len(b.words)
		b.setListPtr(ptrWord, target, 6, 0)
		return
	}
	target := b.allocWords(len(items))
	b.setListPtr(ptrWord, target, 6, uint32(len(items)))
	for i, item := range items {
		b.putText(target+i, item)
	}
}

// EncodeBootstrap builds a Cap'n Proto RPC Message.Bootstrap(questionID).
func EncodeBootstrap(questionID uint32) []byte {
	b := newSegBuilder()
	// Root Message: DataSize=8 (1 word), PointerCount=1
	msgW := b.allocWords(2)
	b.setStructPtr(0, msgW, 1, 1)
	b.setUint16(msgW, 0, rpcMsgBootstrap)

	// Bootstrap: DataSize=8 (1 word), PointerCount=1
	bootW := b.allocWords(2)
	b.setStructPtr(msgW+1, bootW, 1, 1)
	b.setUint32(bootW, 0, questionID)
	return b.EncodeStreamFrame()
}

// EncodeFinish builds a Cap'n Proto RPC Message.Finish(questionID, releaseResultCaps).
func EncodeFinish(questionID uint32, releaseResultCaps bool) []byte {
	b := newSegBuilder()
	msgW := b.allocWords(2)
	b.setStructPtr(0, msgW, 1, 1)
	b.setUint16(msgW, 0, rpcMsgFinish)

	// Finish: DataSize=8 (1 word), PointerCount=0
	// Bit 32 = !releaseResultCaps (default true in rpc.capnp).
	finW := b.allocWords(1)
	b.setStructPtr(msgW+1, finW, 1, 0)
	b.setUint32(finW, 0, questionID)
	b.setBit(finW, 32, !releaseResultCaps)
	return b.EncodeStreamFrame()
}

// buildRPCCall allocates Message.Call targeting promisedAnswer(bootstrapQID) and returns
// the pointer word for Call.params.content so callers can attach method-specific params.
func buildRPCCall(questionID, bootstrapQID uint32, interfaceID uint64, methodID uint16) (*segBuilder, int) {
	b := newSegBuilder()
	// Root Message: DataSize=8 (1 word), PointerCount=1
	msgW := b.allocWords(2)
	b.setStructPtr(0, msgW, 1, 1)
	b.setUint16(msgW, 0, rpcMsgCall)

	// Call: DataSize=24 (3 words), PointerCount=3
	// Data: questionId@0(u32), methodId@4(u16), sendResultsTo.which@6(u16=0 caller), interfaceId@8(u64)
	// Ptrs: target@0, params@1, sendResultsTo.thirdParty@2
	callW := b.allocWords(6)
	b.setStructPtr(msgW+1, callW, 3, 3)
	b.setUint32(callW, 0, questionID)
	b.setUint16(callW, 4, methodID)
	b.setUint16(callW, 6, 0) // caller
	b.setUint64(callW, 8, interfaceID)

	// MessageTarget: DataSize=8 (1 word), PointerCount=1
	// Which@4(u16) = 1 (promisedAnswer), Ptr0 = PromisedAnswer
	targetW := b.allocWords(2)
	b.setStructPtr(callW+3, targetW, 1, 1)
	b.setUint16(targetW, 4, 1) // promisedAnswer

	// PromisedAnswer: DataSize=8 (1 word), PointerCount=1
	// questionId@0(u32), transform@Ptr0 = empty list
	paW := b.allocWords(2)
	b.setStructPtr(targetW+1, paW, 1, 1)
	b.setUint32(paW, 0, bootstrapQID)

	// Payload: DataSize=0, PointerCount=2 (content@Ptr0, capTable@Ptr1)
	payloadW := b.allocWords(2)
	b.setStructPtr(callW+4, payloadW, 0, 2)
	return b, payloadW // payloadW + 0 is content pointer word
}

// EncodeRegisterConnection encodes RegistrationServer.registerConnection RPC Call.
func EncodeRegisterConnection(
	questionID, bootstrapQID uint32,
	creds Credentials,
	clientID [16]byte,
	connIndex uint8,
	version, arch string,
	features []string,
	numPreviousAttempts uint8,
) []byte {
	b, contentPtrWord := buildRPCCall(questionID, bootstrapQID, registrationServerInterfaceID, methodRegisterConnection)

	// RegistrationServer_registerConnection_Params: DataSize=8 (1 word), PointerCount=3
	// Data[0]=connIndex(u8); Ptr0=auth(TunnelAuth), Ptr1=tunnelId(Data), Ptr2=options(ConnectionOptions)
	paramsW := b.allocWords(4)
	b.setStructPtr(contentPtrWord, paramsW, 1, 3)
	b.setUint8(paramsW, 0, connIndex)

	// TunnelAuth: DataSize=0, PointerCount=2 (accountTag@Ptr0, tunnelSecret@Ptr1)
	authW := b.allocWords(2)
	b.setStructPtr(paramsW+1, authW, 0, 2)
	b.putText(authW+0, creds.AccountTag)
	b.putData(authW+1, creds.TunnelSecret)

	// tunnelId: 16-byte raw UUID
	b.putData(paramsW+2, creds.TunnelID[:])

	// ConnectionOptions: DataSize=8 (1 word), PointerCount=2
	// Data: replaceExisting@bit0, compressionQuality@byte1(u8), numPreviousAttempts@byte2(u8)
	// Ptr0=client(ClientInfo), Ptr1=originLocalIp(Data)
	optsW := b.allocWords(3)
	b.setStructPtr(paramsW+3, optsW, 1, 2)
	b.setBit(optsW, 0, false)
	b.setUint8(optsW, 1, 0)
	b.setUint8(optsW, 2, numPreviousAttempts)

	// ClientInfo: DataSize=0, PointerCount=4 (clientId@0, features@1, version@2, arch@3)
	ciW := b.allocWords(4)
	b.setStructPtr(optsW+1, ciW, 0, 4)
	b.putData(ciW+0, clientID[:])
	b.putTextList(ciW+1, features)
	b.putText(ciW+2, version)
	b.putText(ciW+3, arch)

	// originLocalIp: IPv4 127.0.0.1
	b.putData(optsW+2, net.IPv4(127, 0, 0, 1).To4())

	return b.EncodeStreamFrame()
}

// EncodeUpdateLocalConfig encodes RegistrationServer.updateLocalConfiguration RPC Call.
func EncodeUpdateLocalConfig(questionID, bootstrapQID uint32, configJSON []byte) []byte {
	b, contentPtrWord := buildRPCCall(questionID, bootstrapQID, registrationServerInterfaceID, methodUpdateLocalConfig)
	// Params: DataSize=0, PointerCount=1 (config@Ptr0 :Data)
	paramsW := b.allocWords(1)
	b.setStructPtr(contentPtrWord, paramsW, 0, 1)
	b.putData(paramsW+0, configJSON)
	return b.EncodeStreamFrame()
}

// EncodeUnregisterConnection encodes RegistrationServer.unregisterConnection RPC Call.
func EncodeUnregisterConnection(questionID, bootstrapQID uint32) []byte {
	b, contentPtrWord := buildRPCCall(questionID, bootstrapQID, registrationServerInterfaceID, methodUnregisterConnection)
	// Empty struct params (DataSize=0, PointerCount=0)
	paramsW := b.allocWords(0)
	b.setStructPtr(contentPtrWord, paramsW, 0, 0)
	return b.EncodeStreamFrame()
}

// ReadCapnpFrame reads a single uncompressed Cap'n Proto stream-framed message from r.
func ReadCapnpFrame(r io.Reader) ([][]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	segCount := uint64(binary.LittleEndian.Uint32(hdr[:])) + 1
	if segCount == 0 || segCount > 64 {
		return nil, fmt.Errorf("cftunnel/capnp: invalid segment count %d", segCount)
	}
	lengths := make([]uint32, segCount)
	lenWords := segCount
	if segCount%2 == 0 {
		// Stream framing pads the header to an even number of 32-bit words (a full 64-bit word).
		lenWords++
	}
	lenBuf := make([]byte, lenWords*4)
	if _, err := io.ReadFull(r, lenBuf); err != nil {
		return nil, err
	}
	var totalBytes uint64
	for i := uint64(0); i < segCount; i++ {
		lengths[i] = binary.LittleEndian.Uint32(lenBuf[i*4 : (i+1)*4])
		totalBytes += uint64(lengths[i]) * 8
		if totalBytes > maxCapnpFrameBytes {
			return nil, fmt.Errorf("cftunnel/capnp: message exceeds max size (%d bytes)", totalBytes)
		}
	}
	segs := make([][]byte, segCount)
	for i := uint64(0); i < segCount; i++ {
		seg := make([]byte, uint64(lengths[i])*8)
		if _, err := io.ReadFull(r, seg); err != nil {
			return nil, err
		}
		segs[i] = seg
	}
	return segs, nil
}

type capnpStruct struct {
	segs      [][]byte
	segIdx    int
	wordOff   int
	dataWords int
	ptrCount  int
}

func readWord(segs [][]byte, segIdx, wordOff int) (uint64, bool) {
	if segIdx < 0 || segIdx >= len(segs) {
		return 0, false
	}
	byteOff := wordOff * 8
	if byteOff < 0 || byteOff+8 > len(segs[segIdx]) {
		return 0, false
	}
	return binary.LittleEndian.Uint64(segs[segIdx][byteOff : byteOff+8]), true
}

func derefPtr(segs [][]byte, segIdx, ptrWord int) (tSeg, tWord int, ptr uint64, ok bool) {
	w, valid := readWord(segs, segIdx, ptrWord)
	if !valid || w == 0 {
		return 0, 0, 0, false
	}
	kind := w & 3
	if kind == 2 { // Far pointer
		doubleFar := ((w >> 2) & 1) == 1
		landingWord := int((w >> 3) & 0x1fffffff)
		targetSeg := int(w >> 32)
		if !doubleFar {
			lw, valid := readWord(segs, targetSeg, landingWord)
			if !valid {
				return 0, 0, 0, false
			}
			return targetSeg, landingWord, lw, true
		}
		// Double-far pointer: landing pad word 0 is far ptr to actual content, word 1 is tag.
		pad0, ok0 := readWord(segs, targetSeg, landingWord)
		pad1, ok1 := readWord(segs, targetSeg, landingWord+1)
		if !ok0 || !ok1 || (pad0&3) != 2 {
			return 0, 0, 0, false
		}
		contentSeg := int(pad0 >> 32)
		contentWord := int((pad0 >> 3) & 0x1fffffff)
		// Construct synthetic pointer pointing directly at contentWord using tag in pad1.
		// Offset 0 from (contentWord - 1) means target is contentWord.
		synth := (pad1 & 0xffffffff00000003) // offset = 0
		return contentSeg, contentWord - 1, synth, true
	}
	return segIdx, ptrWord, w, true
}

func readStructPtr(segs [][]byte, segIdx, ptrWord int) (capnpStruct, bool) {
	sIdx, pWord, w, ok := derefPtr(segs, segIdx, ptrWord)
	if !ok || (w&3) != 0 {
		return capnpStruct{}, false
	}
	// Signed 30-bit word offset in bits [2..31].
	rawOff := int32(uint32(w)) >> 2
	targetWord := pWord + 1 + int(rawOff)
	dataWords := int(uint16(w >> 32))
	ptrCount := int(uint16(w >> 48))
	if targetWord < 0 || sIdx < 0 || sIdx >= len(segs) || (targetWord+dataWords+ptrCount)*8 > len(segs[sIdx]) {
		return capnpStruct{}, false
	}
	return capnpStruct{
		segs:      segs,
		segIdx:    sIdx,
		wordOff:   targetWord,
		dataWords: dataWords,
		ptrCount:  ptrCount,
	}, true
}

func readBytesPtr(segs [][]byte, segIdx, ptrWord int) ([]byte, bool) {
	sIdx, pWord, w, ok := derefPtr(segs, segIdx, ptrWord)
	if !ok || (w&3) != 1 {
		return nil, false
	}
	rawOff := int32(uint32(w)) >> 2
	targetWord := pWord + 1 + int(rawOff)
	elemSize := (w >> 32) & 0x7
	elemCount := int(w >> 35)
	if elemSize != 2 { // List(UInt8)
		return nil, false
	}
	byteStart := targetWord * 8
	byteEnd := byteStart + elemCount
	if sIdx < 0 || sIdx >= len(segs) || byteStart < 0 || byteEnd > len(segs[sIdx]) {
		return nil, false
	}
	out := make([]byte, elemCount)
	copy(out, segs[sIdx][byteStart:byteEnd])
	return out, true
}

func (s capnpStruct) uint16(byteOff int) uint16 {
	if byteOff+2 > s.dataWords*8 {
		return 0
	}
	b := s.segs[s.segIdx][s.wordOff*8+byteOff : s.wordOff*8+byteOff+2]
	return binary.LittleEndian.Uint16(b)
}

func (s capnpStruct) uint32(byteOff int) uint32 {
	if byteOff+4 > s.dataWords*8 {
		return 0
	}
	b := s.segs[s.segIdx][s.wordOff*8+byteOff : s.wordOff*8+byteOff+4]
	return binary.LittleEndian.Uint32(b)
}

func (s capnpStruct) uint64(byteOff int) uint64 {
	if byteOff+8 > s.dataWords*8 {
		return 0
	}
	b := s.segs[s.segIdx][s.wordOff*8+byteOff : s.wordOff*8+byteOff+8]
	return binary.LittleEndian.Uint64(b)
}

func (s capnpStruct) bit(bitOff int) bool {
	byteOff := bitOff / 8
	if byteOff >= s.dataWords*8 {
		return false
	}
	b := s.segs[s.segIdx][s.wordOff*8+byteOff]
	return (b & (1 << uint(bitOff%8))) != 0
}

func (s capnpStruct) ptrWord(idx int) (int, bool) {
	if idx < 0 || idx >= s.ptrCount {
		return 0, false
	}
	return s.wordOff + s.dataWords + idx, true
}

func (s capnpStruct) structField(idx int) (capnpStruct, bool) {
	pw, ok := s.ptrWord(idx)
	if !ok {
		return capnpStruct{}, false
	}
	return readStructPtr(s.segs, s.segIdx, pw)
}

func (s capnpStruct) dataField(idx int) ([]byte, bool) {
	pw, ok := s.ptrWord(idx)
	if !ok {
		return nil, false
	}
	return readBytesPtr(s.segs, s.segIdx, pw)
}

func (s capnpStruct) textField(idx int) string {
	raw, ok := s.dataField(idx)
	if !ok || len(raw) == 0 {
		return ""
	}
	if raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	return string(raw)
}

// DecodeRPCReturn decodes an incoming Cap'n Proto RPC frame and extracts Return / Abort / ConnectionResponse.
func DecodeRPCReturn(segs [][]byte) (*RPCReturn, error) {
	root, ok := readStructPtr(segs, 0, 0)
	if !ok {
		return nil, errors.New("cftunnel/capnp: invalid root Message struct")
	}
	which := root.uint16(0)
	res := &RPCReturn{MsgType: which}

	switch which {
	case rpcMsgAbort:
		if ex, ok := root.structField(0); ok {
			res.Exception = ex.textField(0)
		}
		if res.Exception == "" {
			res.Exception = "remote aborted RPC connection"
		}
		return res, nil

	case rpcMsgReturn:
		ret, ok := root.structField(0)
		if !ok {
			return nil, errors.New("cftunnel/capnp: missing Return struct")
		}
		res.AnswerID = ret.uint32(0)
		retWhich := ret.uint16(6)
		switch retWhich {
		case 1: // exception
			if ex, ok := ret.structField(0); ok {
				res.Exception = ex.textField(0)
			}
			if res.Exception == "" {
				res.Exception = "remote RPC exception"
			}
		case 2: // canceled
			res.Exception = "remote RPC canceled"
		case 0: // results (Payload)
			payload, ok := ret.structField(0)
			if !ok {
				return res, nil
			}
			// RegistrationServer_registerConnection_Results: Ptr0 = ConnectionResponse
			callRes, ok := payload.structField(0)
			if !ok {
				return res, nil
			}
			connResp, ok := callRes.structField(0)
			if !ok {
				return res, nil
			}
			// ConnectionResponse: union discriminant at Uint16(0): 0 = error, 1 = connectionDetails
			switch connResp.uint16(0) {
			case 0:
				if ce, ok := connResp.structField(0); ok {
					res.ConnErr = &ConnectionError{
						Cause:       ce.textField(0),
						RetryAfter:  int64(ce.uint64(0)),
						ShouldRetry: ce.bit(64),
					}
				}
			case 1:
				if cd, ok := connResp.structField(0); ok {
					det := &ConnectionDetails{
						LocationName:            cd.textField(1),
						TunnelIsRemotelyManaged: cd.bit(0),
					}
					if rawUUID, ok := cd.dataField(0); ok && len(rawUUID) == 16 {
						copy(det.UUID[:], rawUUID)
						det.UUIDStr = FormatUUID(det.UUID)
					}
					res.Details = det
				}
			}
		}
		return res, nil

	default:
		return res, nil
	}
}

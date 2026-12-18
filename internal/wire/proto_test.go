package wire

import (
	"bytes"
	"testing"
)

func TestProtobufVarintAndFields(t *testing.T) {
	msg := Concat(
		FieldVarint(1, 150),
		FieldString(2, "robin-hello"),
		FieldBytes(3, FieldVarint(1, 42)),
	)
	fields, err := Parse(msg)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(fields))
	}
	f1, err := FindOne(fields, 1, WireVarint)
	if err != nil || f1 == nil {
		t.Fatalf("FindOne(1) failed: %v", err)
	}
	v, err := ScalarUint64(f1)
	if err != nil || v != 150 {
		t.Fatalf("expected 150, got %d (err=%v)", v, err)
	}
	f2, err := FindOne(fields, 2, WireBytes)
	if err != nil || string(f2.Payload) != "robin-hello" {
		t.Fatalf("unexpected field 2: %q (err=%v)", string(f2.Payload), err)
	}

	// ReplaceBytesFields and RemoveFields
	replaced, err := ReplaceBytesFields(msg, 2, [][]byte{[]byte("updated")})
	if err != nil {
		t.Fatalf("ReplaceBytesFields: %v", err)
	}
	rf, _ := Parse(replaced)
	f2New, _ := FindOne(rf, 2, WireBytes)
	if string(f2New.Payload) != "updated" {
		t.Fatalf("expected updated, got %q", string(f2New.Payload))
	}

	stripped, err := RemoveFields(replaced, 1, 3)
	if err != nil {
		t.Fatalf("RemoveFields: %v", err)
	}
	sf, _ := Parse(stripped)
	if len(sf) != 1 || sf[0].Number != 2 {
		t.Fatalf("expected only field 2 remaining, got %+v", sf)
	}
}

func TestStreamFrameDecoderChunked(t *testing.T) {
	p1 := []byte("frame-one-payload")
	p2 := []byte("frame-two-longer-payload-123456")
	f1, err := FrameGRPC(p1)
	if err != nil {
		t.Fatalf("FrameGRPC p1: %v", err)
	}
	f2, err := FrameGRPC(p2)
	if err != nil {
		t.Fatalf("FrameGRPC p2: %v", err)
	}
	wireBytes := Concat(f1, f2)
	dec := NewStreamFrameDecoder(1024)
	var got [][]byte
	for i := 0; i < len(wireBytes); i += 3 {
		end := min(i+3, len(wireBytes))
		frames, err := dec.Feed(wireBytes[i:end])
		if err != nil {
			t.Fatalf("Feed err: %v", err)
		}
		got = append(got, frames...)
	}
	if err := dec.Finish(); err != nil {
		t.Fatalf("Finish err: %v", err)
	}
	if len(got) != 2 || !bytes.Equal(got[0], p1) || !bytes.Equal(got[1], p2) {
		t.Fatalf("decoded frames mismatch: %q", got)
	}
}

func TestBuildTurnWireAndDecodeResponse(t *testing.T) {
	mode := uint64(3)
	think := uint64(2)
	turnBytes, err := BuildTurnWire(TurnOptions{
		UserText:      "ping",
		SystemText:    "sys",
		ModeCategory:  &mode,
		ThinkingLevel: &think,
		TemporaryChat: false,
		Images: []ImageBlobRef{
			{BlobID: "blob_abc123", MimeType: "image/png"},
		},
	})
	if err != nil {
		t.Fatalf("BuildTurnWire failed: %v", err)
	}
	dec := NewStreamFrameDecoder(MaxMessageBytes)
	frames, err := dec.Feed(turnBytes)
	if err != nil || len(frames) != 3 {
		t.Fatalf("expected 3 gRPC frames, got %d (err=%v)", len(frames), err)
	}

	// 验证普通请求不编码 field 31 (TemporaryChat)，避免上游强锁 mode 6。
	outerFields, err := Parse(frames[0])
	if err != nil {
		t.Fatalf("Parse frame0: %v", err)
	}
	f1000, _ := FindOne(outerFields, 1000, WireBytes)
	initFields, _ := Parse(f1000.Payload)
	f1001, _ := FindOne(initFields, 1001, WireBytes)
	wrap1001, _ := Parse(f1001.Payload)
	tplField, _ := FindOne(wrap1001, 1, WireBytes)
	tplFields, _ := Parse(tplField.Payload)
	if f31, _ := FindOne(tplFields, 31, WireVarint); f31 != nil {
		t.Fatalf("normal turn wire must omit field 31 (TemporaryChat), got %+v", f31)
	}

	// 构造模拟响应帧（1003 生成内容 + 1014 会话游标）
	modelResp := Concat(
		FieldString(1, "resp-1"),
		FieldBytes(2, FieldString(1, "Hello from Robin")),
	)
	clientResp := Concat(
		FieldBytes(1, modelResp),
		FieldBytes(2, Concat(FieldString(1, "conv-xyz"), FieldString(2, "req-1"))),
		FieldVarint(9, 1),
		FieldString(30, "Gemini Neon"),
		FieldVarint(41, 3),
		FieldVarint(42, 2),
	)
	contInner := Concat(FieldString(1, "conv-xyz"), FieldBytes(2, []byte("opaque-tok")))
	respFrame := Concat(
		FieldBytes(1003, FieldBytes(1, clientResp)),
		FieldBytes(1014, FieldBytes(1, contInner)),
	)

	gf, err := DecodeGenerateFrame(respFrame)
	if err != nil || gf == nil {
		t.Fatalf("DecodeGenerateFrame failed: %v", err)
	}
	if gf.Text != "Hello from Robin" || !gf.Completed || gf.ConversationID != "conv-xyz" {
		t.Fatalf("unexpected decoded frame: %+v", gf)
	}
	if gf.ResolvedModeCategory == nil || *gf.ResolvedModeCategory != 3 {
		t.Fatalf("expected mode 3, got %v", gf.ResolvedModeCategory)
	}

	ch, err := DecodeContinuationFrame(respFrame)
	if err != nil || ch == nil {
		t.Fatalf("DecodeContinuationFrame failed: %v", err)
	}
	if ch.ConversationID != "conv-xyz" || string(ch.SessionContinuationToken) != "opaque-tok" {
		t.Fatalf("unexpected continuation: %+v", ch)
	}
}

func TestNativeToolCodecRoundTrip(t *testing.T) {
	argsBytes, err := EncodeJSONStruct(map[string]any{
		"city":  "Tokyo",
		"limit": 3,
		"fast":  true,
	})
	if err != nil {
		t.Fatalf("EncodeJSONStruct: %v", err)
	}
	callEntry := Concat(
		FieldString(1, "get_weather"),
		FieldString(2, "fn_1"),
		FieldBytes(3, argsBytes),
	)
	opReq := Concat(
		FieldBytes(1, FieldBytes(1, []byte("op-bin-1"))),
		FieldBytes(3, FieldBytes(1082, FieldBytes(1, callEntry))),
	)
	opFrame := FieldBytes(1, opReq)

	op, err := DecodeNativeToolOperation(opFrame)
	if err != nil || op.Ended || len(op.Calls) != 1 {
		t.Fatalf("DecodeNativeToolOperation failed: %+v, err=%v", op, err)
	}
	if op.Calls[0].Name != "get_weather" || op.Calls[0].FunctionID != "fn_1" {
		t.Fatalf("unexpected call: %+v", op.Calls[0])
	}

	resWire, err := EncodeNativeToolResults(op, []string{"22C sunny"}, 2)
	if err != nil || len(resWire) == 0 {
		t.Fatalf("EncodeNativeToolResults failed: %v", err)
	}
	endWire := EncodeNativeToolResultsEnd(3)
	if len(endWire) == 0 {
		t.Fatal("EncodeNativeToolResultsEnd returned empty")
	}
}

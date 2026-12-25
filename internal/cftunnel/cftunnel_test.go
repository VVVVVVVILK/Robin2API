package cftunnel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/logging"
	"github.com/vilk/robin2api/internal/proxy"
)

func makeTestToken(t *testing.T, acc, tid string, secret []byte) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"a": acc,
		"t": tid,
		"s": base64.StdEncoding.EncodeToString(secret),
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestParseAndRedactToken(t *testing.T) {
	tid := "11223344-5566-4777-8888-99aabbccddee"
	secret := []byte("super-secret-tunnel-key-32bytes!")
	tok := makeTestToken(t, "acc-tag-001", tid, secret)

	cases := []string{
		tok,
		strings.TrimRight(tok, "="),
		"cloudflared service install " + tok,
		"cloudflared.exe service install \"" + tok + "\"",
		"cloudflared tunnel run --token " + tok,
		"cloudflared tunnel run --token=" + tok,
	}
	for _, tc := range cases {
		creds, err := ParseToken(tc)
		if err != nil {
			t.Fatalf("ParseToken(%q) unexpected err: %v", tc, err)
		}
		if creds.AccountTag != "acc-tag-001" || creds.TunnelIDStr != tid || !bytes.Equal(creds.TunnelSecret, secret) {
			t.Fatalf("unexpected creds: %+v", creds)
		}
	}

	masked := RedactToken("cloudflared service install " + tok)
	if masked == "" || strings.Contains(masked, string(secret)) || len(masked) >= len(tok) {
		t.Fatalf("RedactToken failed: %q", masked)
	}

	if _, err := ParseToken("not-valid-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}
	badUUID := makeTestToken(t, "acc", "bad-uuid", secret)
	if _, err := ParseToken(badUUID); err == nil {
		t.Fatal("expected error for invalid UUID")
	}
	noAcc := makeTestToken(t, "", tid, secret)
	if _, err := ParseToken(noAcc); err == nil {
		t.Fatal("expected error for missing account tag")
	}
}

func TestProvisionQuickTunnel(t *testing.T) {
	tid := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	secret := []byte("quick-secret-bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"result": map[string]any{
				"id":          tid,
				"name":        "test-quick",
				"hostname":    "brave-fox-1234.trycloudflare.com",
				"account_tag": "quick-acc",
				"secret":      base64.StdEncoding.EncodeToString(secret),
			},
		})
	}))
	defer srv.Close()

	creds, err := ProvisionQuickTunnel(context.Background(), srv.Client(), srv.URL, "Robin2API-Test/1.4.0")
	if err != nil {
		t.Fatalf("ProvisionQuickTunnel error: %v", err)
	}
	if creds.Hostname != "brave-fox-1234.trycloudflare.com" || creds.TunnelIDStr != tid || !bytes.Equal(creds.TunnelSecret, secret) {
		t.Fatalf("unexpected quick creds: %+v", creds)
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"errors":  []map[string]any{{"code": 1001, "message": "rate limited"}},
		})
	}))
	defer errSrv.Close()
	if _, err := ProvisionQuickTunnel(context.Background(), errSrv.Client(), errSrv.URL, ""); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("expected rate limited error, got: %v", err)
	}
}

func TestHPACKDecodeAndEncode(t *testing.T) {
	// 1. Round-trip encode/decode
	in := []hpackField{
		{Name: ":status", Value: "200"},
		{Name: "content-type", Value: "text/event-stream"},
		{Name: "cf-cloudflared-response-meta", Value: metaSourceOrigin},
		{Name: "x-custom-header", Value: "robin-value-123"},
	}
	enc := EncodeHPACKHeaders(in)
	dec := newHPACKDecoder(4096)
	out, err := dec.Decode(enc)
	if err != nil {
		t.Fatalf("Decode error: %v", err)
	}
	if len(out) != len(in) {
		t.Fatalf("len mismatch: got %d want %d", len(out), len(in))
	}
	for i := range in {
		if out[i] != in[i] {
			t.Fatalf("field %d mismatch: got %+v want %+v", i, out[i], in[i])
		}
	}

	// 2. RFC 7541 C.4.1 Huffman-encoded request block:
	// :method: GET (0x82), :scheme: http (0x86), :path: / (0x84),
	// :authority: www.example.com (0x41 0x8c 0xf1e3c2e5f23a6ba0ab90f4ff)
	rfcBlock := []byte{
		0x82, 0x86, 0x84,
		0x41, 0x8c, 0xf1, 0xe3, 0xc2, 0xe5, 0xf2, 0x3a, 0x6b, 0xa0, 0xab, 0x90, 0xf4, 0xff,
	}
	dec2 := newHPACKDecoder(4096)
	fields, err := dec2.Decode(rfcBlock)
	if err != nil {
		t.Fatalf("RFC C.4.1 decode error: %v", err)
	}
	if len(fields) != 4 || fields[3].Name != ":authority" || fields[3].Value != "www.example.com" {
		t.Fatalf("unexpected RFC C.4.1 decoded fields: %+v", fields)
	}

	// Second request referencing dynamic table index 62 (:authority: www.example.com)
	// plus dynamic table size update to 64 bytes.
	block2 := []byte{0xbe} // indexed 62 (0x80 | 62)
	fields2, err := dec2.Decode(block2)
	if err != nil || len(fields2) != 1 || fields2[0].Value != "www.example.com" {
		t.Fatalf("dynamic table lookup failed: fields=%+v err=%v", fields2, err)
	}
}

func TestCapnpEncodeAndDecode(t *testing.T) {
	tid, _ := ParseUUID("11223344-5566-4777-8888-99aabbccddee")
	cid := NewRandomUUID()
	creds := Credentials{
		AccountTag:   "tag-xyz",
		TunnelID:     tid,
		TunnelIDStr:  FormatUUID(tid),
		TunnelSecret: []byte("secret-bytes-123"),
	}

	// Verify Bootstrap & RegisterConnection frames are structurally valid Cap'n Proto messages.
	bootFrame := EncodeBootstrap(0)
	segs, err := ReadCapnpFrame(bytes.NewReader(bootFrame))
	if err != nil {
		t.Fatalf("ReadCapnpFrame(bootstrap) err: %v", err)
	}
	root, ok := readStructPtr(segs, 0, 0)
	if !ok || root.uint16(0) != rpcMsgBootstrap {
		t.Fatalf("invalid bootstrap root: ok=%v which=%d", ok, root.uint16(0))
	}

	regFrame := EncodeRegisterConnection(1, 0, creds, cid, 0, "robin2api-1.4.0", "linux_amd64", []string{"serialized_headers"}, 0)
	segs, err = ReadCapnpFrame(bytes.NewReader(regFrame))
	if err != nil {
		t.Fatalf("ReadCapnpFrame(register) err: %v", err)
	}
	root, ok = readStructPtr(segs, 0, 0)
	if !ok || root.uint16(0) != rpcMsgCall {
		t.Fatalf("invalid register root: ok=%v which=%d", ok, root.uint16(0))
	}
	callSt, ok := root.structField(0)
	if !ok || callSt.uint64(8) != registrationServerInterfaceID || callSt.uint16(4) != methodRegisterConnection {
		t.Fatalf("unexpected call header: ok=%v iface=%x method=%d", ok, callSt.uint64(8), callSt.uint16(4))
	}
	payloadSt, ok := callSt.structField(1)
	if !ok {
		t.Fatal("missing call payload")
	}
	paramsSt, ok := payloadSt.structField(0)
	if !ok {
		t.Fatal("missing register params")
	}
	authSt, ok := paramsSt.structField(0)
	if !ok || authSt.textField(0) != "tag-xyz" {
		t.Fatalf("unexpected auth: ok=%v tag=%q", ok, authSt.textField(0))
	}
	gotSec, _ := authSt.dataField(1)
	if !bytes.Equal(gotSec, creds.TunnelSecret) {
		t.Fatalf("secret mismatch: got %q", gotSec)
	}
	gotTID, _ := paramsSt.dataField(1)
	if !bytes.Equal(gotTID, tid[:]) {
		t.Fatalf("tunnelId mismatch")
	}

	// Build a simulated edge Return(answerId=1) with ConnectionDetails{locationName="nrt01"}.
	respFrame := buildMockRegisterReturnFrame(1, "nrt01", true, "")
	rSegs, err := ReadCapnpFrame(bytes.NewReader(respFrame))
	if err != nil {
		t.Fatalf("ReadCapnpFrame(return) err: %v", err)
	}
	ret, err := DecodeRPCReturn(rSegs)
	if err != nil {
		t.Fatalf("DecodeRPCReturn err: %v", err)
	}
	if ret.AnswerID != 1 || ret.Details == nil || ret.Details.LocationName != "nrt01" || !ret.Details.TunnelIsRemotelyManaged {
		t.Fatalf("unexpected decoded return: %+v", ret)
	}

	// Build a simulated edge ConnectionError return.
	errFrame := buildMockRegisterReturnFrame(1, "", false, "invalid credentials")
	eSegs, _ := ReadCapnpFrame(bytes.NewReader(errFrame))
	eret, err := DecodeRPCReturn(eSegs)
	if err != nil || eret.ConnErr == nil || eret.ConnErr.Cause != "invalid credentials" {
		t.Fatalf("unexpected decoded error return: %+v err=%v", eret, err)
	}
}

func buildMockRegisterReturnFrame(answerID uint32, location string, remoteManaged bool, errCause string) []byte {
	b := newSegBuilder()
	msgW := b.allocWords(2)
	b.setStructPtr(0, msgW, 1, 1)
	b.setUint16(msgW, 0, rpcMsgReturn)

	// Return: DataSize=16 (2 words), PointerCount=1
	retW := b.allocWords(3)
	b.setStructPtr(msgW+1, retW, 2, 1)
	b.setUint32(retW, 0, answerID)
	b.setUint16(retW, 6, 0) // results

	// Payload: DataSize=0, PointerCount=2
	payW := b.allocWords(2)
	b.setStructPtr(retW+2, payW, 0, 2)

	// Results wrapper: DataSize=0, PointerCount=1
	resW := b.allocWords(1)
	b.setStructPtr(payW+0, resW, 0, 1)

	// ConnectionResponse: DataSize=8 (1 word), PointerCount=1
	crW := b.allocWords(2)
	b.setStructPtr(resW+0, crW, 1, 1)

	if errCause != "" {
		b.setUint16(crW, 0, 0) // error variant
		ceW := b.allocWords(3) // DataSize=16, PtrCount=1
		b.setStructPtr(crW+1, ceW, 2, 1)
		b.setUint64(ceW, 0, uint64(time.Second))
		b.setBit(ceW, 64, false)
		b.putText(ceW+2, errCause)
	} else {
		b.setUint16(crW, 0, 1) // connectionDetails variant
		cdW := b.allocWords(3) // DataSize=8, PtrCount=2
		b.setStructPtr(crW+1, cdW, 1, 2)
		b.setBit(cdW, 0, remoteManaged)
		uid := NewRandomUUID()
		b.putData(cdW+1, uid[:])
		b.putText(cdW+2, location)
	}
	return b.EncodeStreamFrame()
}

// writeTestH2Frame writes an HTTP/2 frame to w.
func writeTestH2Frame(w io.Writer, ftype, flags uint8, streamID uint32, payload []byte) error {
	var hdr [9]byte
	n := len(payload)
	hdr[0] = byte(n >> 16)
	hdr[1] = byte(n >> 8)
	hdr[2] = byte(n)
	hdr[3] = ftype
	hdr[4] = flags
	binary.BigEndian.PutUint32(hdr[5:9], streamID&0x7fffffff)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

type rawH2Frame struct {
	ftype    uint8
	flags    uint8
	streamID uint32
	payload  []byte
}

func readTestH2Frame(r io.Reader) (rawH2Frame, error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return rawH2Frame{}, err
	}
	length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
	f := rawH2Frame{
		ftype:    hdr[3],
		flags:    hdr[4],
		streamID: binary.BigEndian.Uint32(hdr[5:9]) & 0x7fffffff,
	}
	if length > 0 {
		f.payload = make([]byte, length)
		if _, err := io.ReadFull(r, f.payload); err != nil {
			return rawH2Frame{}, err
		}
	}
	return f, nil
}

func TestSimulatedEdgeSSEAndAdminIsolation(t *testing.T) {
	sseRelease := make(chan struct{})
	allowAdmin := false

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: chunk1\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-sseRelease
		_, _ = fmt.Fprint(w, "data: chunk2\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("admin-ui-secret-page"))
	})

	wrapped := WrapHandler(mux, func() bool { return allowAdmin })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock edge: %v", err)
	}
	defer ln.Close()
	edgeConnCh := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			edgeConnCh <- c
		}
	}()

	baseGoroutines := runtime.NumGoroutine()
	tid, _ := ParseUUID("11223344-5566-4777-8888-99aabbccddee")
	tok := makeTestToken(t, "acc-1", FormatUUID(tid), []byte("secret-xyz"))

	mgr := NewManager(ManagerOptions{
		Handler: wrapped,
		Version: "1.4.0",
		EdgeDiscovery: func(ctx context.Context) []string {
			return []string{ln.Addr().String()}
		},
		EdgeDialer: func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
		},
	})

	if err := mgr.Start(Config{Mode: ModeNamed, Token: tok, AllowAdmin: false}); err != nil {
		t.Fatalf("Start error: %v", err)
	}
	defer mgr.Shutdown()

	var edgeConn net.Conn
	select {
	case edgeConn = <-edgeConnCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tunnel to connect to mock edge")
	}
	defer edgeConn.Close()

	// Simulated Cloudflare Edge (HTTP/2 client side):
	edgeBR := bufio.NewReader(edgeConn)
	// 1. Send H2 client preface + empty SETTINGS
	if _, err := edgeConn.Write([]byte(h2ClientPreface)); err != nil {
		t.Fatalf("write preface: %v", err)
	}
	_ = writeTestH2Frame(edgeConn, frameSettings, 0, 0, nil)

	// Open control-stream (stream 1)
	ctrlHdrs := EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "GET"},
		{Name: ":path", Value: "/"},
		{Name: hdrInternalUpgrade, Value: upgradeControlStream},
	})
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders, 1, ctrlHdrs)

	// Read frames from origin until we receive Bootstrap + RegisterConnection on stream 1.
	hdec := newHPACKDecoder(4096)
	var ctrlBuf bytes.Buffer
	gotRegister := false
	for !gotRegister {
		f, err := readTestH2Frame(edgeBR)
		if err != nil {
			t.Fatalf("read edge frame: %v", err)
		}
		if f.ftype == frameSettings && (f.flags&flagAck) == 0 {
			_ = writeTestH2Frame(edgeConn, frameSettings, flagAck, 0, nil)
		}
		if f.streamID == 1 && f.ftype == frameData {
			ctrlBuf.Write(f.payload)
			for ctrlBuf.Len() >= 8 {
				snap := bytes.NewReader(ctrlBuf.Bytes())
				segs, err := ReadCapnpFrame(snap)
				if err != nil {
					break
				}
				consumed := ctrlBuf.Len() - snap.Len()
				ctrlBuf.Next(consumed)
				root, ok := readStructPtr(segs, 0, 0)
				if ok && root.uint16(0) == rpcMsgCall {
					gotRegister = true
				}
			}
		}
	}

	// Edge replies RegisterConnection success (location = sin01, remotelyManaged = true)
	retFrame := buildMockRegisterReturnFrame(1, "sin01", true, "")
	_ = writeTestH2Frame(edgeConn, frameData, 0, 1, retFrame)

	// Edge sends update-configuration on stream 3 with a Named Tunnel hostname
	cfgHdrs := EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "POST"},
		{Name: ":path", Value: "/"},
		{Name: hdrInternalUpgrade, Value: upgradeConfigUpdate},
	})
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders, 3, cfgHdrs)
	_ = writeTestH2Frame(edgeConn, frameData, flagEndStream, 3, []byte(`{"version":1,"config":{"ingress":[{"hostname":"api.example.com","service":"http://127.0.0.1:8787"}]}}`))

	// Helper to send an HTTP/2 request from simulated edge and collect headers + chunks.
	readStreamResponse := func(targetStream uint32, stopAfterFirstChunk bool) (status string, respHdrs http.Header, body string) {
		respHdrs = make(http.Header)
		var out bytes.Buffer
		for {
			f, err := readTestH2Frame(edgeBR)
			if err != nil {
				t.Fatalf("read frame for stream %d: %v", targetStream, err)
			}
			if f.streamID != targetStream {
				continue
			}
			switch f.ftype {
			case frameHeaders:
				fields, err := hdec.Decode(f.payload)
				if err != nil {
					t.Fatalf("decode response headers: %v", err)
				}
				for _, hf := range fields {
					if hf.Name == ":status" {
						status = hf.Value
					}
					if hf.Name == hdrResponseUser {
						pairs, err := DeserializeOriginHeaders(hf.Value)
						if err != nil {
							t.Fatalf("deserialize headers: %v", err)
						}
						for _, kv := range pairs {
							respHdrs.Add(kv[0], kv[1])
						}
					}
				}
				if (f.flags & flagEndStream) != 0 {
					return status, respHdrs, out.String()
				}
			case frameData:
				out.Write(f.payload)
				if stopAfterFirstChunk && out.Len() > 0 {
					return status, respHdrs, out.String()
				}
				if (f.flags & flagEndStream) != 0 {
					return status, respHdrs, out.String()
				}
			}
		}
	}

	// Read stream 3 update-configuration ACK cleanly.
	cfgCode, _, cfgBody := readStreamResponse(3, false)
	if cfgCode != "200" || !strings.Contains(cfgBody, `"latestAppliedVersion":1`) {
		t.Fatalf("config update ACK failed: code=%s body=%q", cfgCode, cfgBody)
	}

	// Wait briefly until Manager reports connected & hostname discovered.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.Status()
		if st.State == "connected" && st.EdgeLocation == "sin01" && st.PublicURL == "https://api.example.com" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := mgr.Status()
	if st.State != "connected" || st.EdgeLocation != "sin01" || st.PublicURL != "https://api.example.com" {
		t.Fatalf("unexpected tunnel status: %+v", st)
	}

	// 2. Test /healthz allowed (200)
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders|flagEndStream, 5, EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "GET"},
		{Name: ":path", Value: "/healthz"},
		{Name: ":authority", Value: "api.example.com"},
	}))
	code, _, body := readStreamResponse(5, false)
	if code != "200" || !strings.Contains(body, `"status":"ok"`) {
		t.Fatalf("/healthz expected 200 ok, got %s %q", code, body)
	}

	// 3. Test Admin Console blocked by default (403) including path traversal /v1/../api/console/overview
	for i, blockedPath := range []string{"/", "/api/console/overview", "/api/admin/usage", "/v1/../api/console/overview"} {
		sid := uint32(7 + i*2)
		_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders|flagEndStream, sid, EncodeHPACKHeaders([]hpackField{
			{Name: ":method", Value: "GET"},
			{Name: ":path", Value: blockedPath},
			{Name: ":authority", Value: "api.example.com"},
		}))
		code, _, body := readStreamResponse(sid, false)
		if code != "403" || !strings.Contains(body, "ROBIN_TUNNEL_ADMIN_FORBIDDEN") {
			t.Fatalf("path %q expected 403 ROBIN_TUNNEL_ADMIN_FORBIDDEN, got %s %q", blockedPath, code, body)
		}
	}

	// 4. Test real-time SSE streaming (chunk1 MUST arrive BEFORE sseRelease is closed!)
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders|flagEndStream, 21, EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "POST"},
		{Name: ":path", Value: "/v1/chat/completions"},
		{Name: ":authority", Value: "api.example.com"},
	}))
	code, rh, chunk1 := readStreamResponse(21, true)
	if code != "200" || rh.Get("Content-Type") != "text/event-stream" || !strings.Contains(chunk1, "data: chunk1") {
		t.Fatalf("SSE chunk1 failed: code=%s ct=%q chunk1=%q", code, rh.Get("Content-Type"), chunk1)
	}
	close(sseRelease)
	_, _, chunk2 := readStreamResponse(21, false)
	if !strings.Contains(chunk2, "data: chunk2") {
		t.Fatalf("SSE chunk2 failed: %q", chunk2)
	}

	// 5. Test AllowAdmin opt-in
	allowAdmin = true
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders|flagEndStream, 23, EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "GET"},
		{Name: ":path", Value: "/"},
		{Name: ":authority", Value: "api.example.com"},
	}))
	code, _, body = readStreamResponse(23, false)
	if code != "200" || body != "admin-ui-secret-page" {
		t.Fatalf("AllowAdmin=true expected 200, got %s %q", code, body)
	}

	// 6. Graceful shutdown & goroutine leak check
	go func() {
		// Drain shutdown frames on edge side so net.Pipe writes don't block.
		_, _ = io.Copy(io.Discard, edgeBR)
	}()
	mgr.Shutdown()
	_ = edgeConn.Close()
	if st := mgr.Status(); st.Running || st.State != "stopped" {
		t.Fatalf("expected stopped after Shutdown, got %+v", st)
	}

	// Wait briefly for goroutines to wind down.
	time.Sleep(150 * time.Millisecond)
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+4 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

// TestLiveQuickTunnelE2E performs an opt-in real Cloudflare Quick Tunnel round-trip test
// (only runs when ROBIN_LIVE_CFTUNNEL=1 is set).
func TestLiveQuickTunnelE2E(t *testing.T) {
	if os.Getenv("ROBIN_LIVE_CFTUNNEL") != "1" {
		t.Skip("set ROBIN_LIVE_CFTUNNEL=1 to run live Cloudflare Quick Tunnel test")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"robin2api","live_tunnel":true}`))
	})
	mux.HandleFunc("/v1/sse-probe", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 1; i <= 2; i++ {
			_, _ = fmt.Fprintf(w, "data: live-chunk-%d\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("should-never-be-exposed"))
	})

	dialer := proxy.NewDialer("")
	defer dialer.CloseAll()
	logger := logging.New("info", 200)
	logger.SetOutput(os.Stdout)

	mgr := NewManager(ManagerOptions{
		Dialer:  dialer,
		Handler: WrapHandler(mux, func() bool { return false }),
		Logger:  logger,
		Version: "1.4.0",
	})
	defer mgr.Shutdown()

	if err := mgr.Start(Config{Mode: ModeQuick, AllowAdmin: false}); err != nil {
		t.Fatalf("Start quick tunnel: %v", err)
	}

	// Wait for edge connection (up to 35s).
	var st Status
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		st = mgr.Status()
		if st.State == "connected" && st.PublicURL != "" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if st.State != "connected" || st.PublicURL == "" {
		t.Fatalf("tunnel failed to connect in time: %+v", st)
	}
	t.Logf("LIVE CONNECTED: url=%s colo=%s edge=%s", st.PublicURL, st.EdgeLocation, st.EdgeAddr)

	// DNS propagation for brand-new trycloudflare.com subdomains can take a few seconds.
	httpCli := dialer.NewHTTPClient(15*time.Second, nil)
	var healthBody string
	var healthCode int
	var lastErr error
	for attempt := 0; attempt < 12; attempt++ {
		if attempt > 0 {
			time.Sleep(2 * time.Second)
		}
		resp, err := httpCli.Get(st.PublicURL + "/healthz")
		if err != nil {
			lastErr = err
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		healthCode = resp.StatusCode
		healthBody = string(b)
		if healthCode == http.StatusOK && strings.Contains(healthBody, `"live_tunnel":true`) {
			lastErr = nil
			break
		}
		lastErr = fmt.Errorf("HTTP %d: %s", healthCode, healthBody)
	}
	if lastErr != nil {
		t.Fatalf("public /healthz probe failed: %v", lastErr)
	}
	t.Logf("LIVE /healthz OK: HTTP %d %s", healthCode, strings.TrimSpace(healthBody))

	// Verify real SSE streaming through Cloudflare edge.
	sseResp, err := httpCli.Get(st.PublicURL + "/v1/sse-probe")
	if err != nil {
		t.Fatalf("public /v1/sse-probe failed: %v", err)
	}
	sseBytes, _ := io.ReadAll(io.LimitReader(sseResp.Body, 4096))
	_ = sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.Contains(string(sseBytes), "live-chunk-1") || !strings.Contains(string(sseBytes), "live-chunk-2") {
		t.Fatalf("public SSE probe unexpected: HTTP %d %q", sseResp.StatusCode, string(sseBytes))
	}
	t.Logf("LIVE /v1/sse-probe OK: HTTP %d ct=%s", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))

	// Verify public admin console is blocked with 403.
	adminResp, err := httpCli.Get(st.PublicURL + "/")
	if err != nil {
		t.Fatalf("public / probe failed: %v", err)
	}
	adminBytes, _ := io.ReadAll(io.LimitReader(adminResp.Body, 4096))
	_ = adminResp.Body.Close()
	if adminResp.StatusCode != http.StatusForbidden || !strings.Contains(string(adminBytes), "ROBIN_TUNNEL_ADMIN_FORBIDDEN") {
		t.Fatalf("public / expected 403 ROBIN_TUNNEL_ADMIN_FORBIDDEN, got HTTP %d %q", adminResp.StatusCode, string(adminBytes))
	}
	t.Logf("LIVE / admin isolation OK: HTTP %d %s", adminResp.StatusCode, strings.TrimSpace(string(adminBytes)))
}

type recordCaptureConn struct {
	net.Conn
	writes [][]byte
}

func (r *recordCaptureConn) Write(p []byte) (int, error) {
	cp := make([]byte, len(p))
	copy(cp, p)
	r.writes = append(r.writes, cp)
	return len(p), nil
}

func TestClientHelloSplitConn(t *testing.T) {
	capConn := &recordCaptureConn{}
	wrapped := newClientHelloSplitConn(capConn)

	payload := bytes.Repeat([]byte("A"), 120)
	helloRec := make([]byte, 5+len(payload))
	helloRec[0] = 0x16
	helloRec[1] = 0x03
	helloRec[2] = 0x01
	binary.BigEndian.PutUint16(helloRec[3:5], uint16(len(payload)))
	copy(helloRec[5:], payload)

	n, err := wrapped.Write(helloRec)
	if err != nil || n != len(helloRec) {
		t.Fatalf("Write hello failed: n=%d err=%v", n, err)
	}
	if len(capConn.writes) != 2 {
		t.Fatalf("expected 2 split TLS records, got %d", len(capConn.writes))
	}
	r1, r2 := capConn.writes[0], capConn.writes[1]
	if r1[0] != 0x16 || binary.BigEndian.Uint16(r1[3:5]) != 5 || len(r1) != 10 {
		t.Fatalf("unexpected first split record: len=%d hdr=%x", len(r1), r1[:5])
	}
	if r2[0] != 0x16 || int(binary.BigEndian.Uint16(r2[3:5])) != len(payload)-5 || len(r2) != 5+len(payload)-5 {
		t.Fatalf("unexpected second split record: len=%d hdr=%x", len(r2), r2[:5])
	}
	reassembled := append(append([]byte(nil), r1[5:]...), r2[5:]...)
	if !bytes.Equal(reassembled, payload) {
		t.Fatal("reassembled ClientHello payload mismatch")
	}

	// Subsequent writes must pass through untouched.
	next := []byte{0x17, 0x03, 0x03, 0x00, 0x04, 't', 'e', 's', 't'}
	n2, err := wrapped.Write(next)
	if err != nil || n2 != len(next) || len(capConn.writes) != 3 || !bytes.Equal(capConn.writes[2], next) {
		t.Fatalf("subsequent write not passed through cleanly")
	}
}

func TestUnreadRequestBodyReturnsConnWindowAndNoHeaderDup(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/echo-headers", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"auth_count": len(r.Header.Values("Authorization")),
			"auth_val":   r.Header.Get("Authorization"),
			"ct_count":   len(r.Header.Values("Content-Type")),
			"ct_val":     r.Header.Get("Content-Type"),
			"host":       r.Host,
		})
	})
	mux.HandleFunc("/api/console/overview", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	wrapped := WrapHandler(mux, func() bool { return false })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	edgeConnCh := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			edgeConnCh <- c
		}
	}()

	tid, _ := ParseUUID("11223344-5566-4777-8888-99aabbccddee")
	tok := makeTestToken(t, "acc-2", FormatUUID(tid), []byte("secret-win"))
	mgr := NewManager(ManagerOptions{
		Handler:       wrapped,
		Version:       "1.4.0",
		EdgeDiscovery: func(ctx context.Context) []string { return []string{ln.Addr().String()} },
		EdgeDialer: func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
		},
	})
	if err := mgr.Start(Config{Mode: ModeNamed, Token: tok}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Shutdown()

	edgeConn := <-edgeConnCh
	defer edgeConn.Close()
	edgeBR := bufio.NewReader(edgeConn)
	hdec := newHPACKDecoder(4096)

	// Preface + SETTINGS + open control stream (1)
	_, _ = edgeConn.Write([]byte(h2ClientPreface))
	_ = writeTestH2Frame(edgeConn, frameSettings, 0, 0, nil)
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders, 1, EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "GET"},
		{Name: ":path", Value: "/"},
		{Name: hdrInternalUpgrade, Value: upgradeControlStream},
	}))

	// Complete registration handshake on stream 1.
	var ctrlBuf bytes.Buffer
	for {
		f, err := readTestH2Frame(edgeBR)
		if err != nil {
			t.Fatalf("handshake read: %v", err)
		}
		if f.ftype == frameSettings && (f.flags&flagAck) == 0 {
			_ = writeTestH2Frame(edgeConn, frameSettings, flagAck, 0, nil)
		}
		if f.streamID == 1 && f.ftype == frameData {
			ctrlBuf.Write(f.payload)
			snap := bytes.NewReader(ctrlBuf.Bytes())
			for {
				segs, err := ReadCapnpFrame(snap)
				if err != nil {
					break
				}
				root, ok := readStructPtr(segs, 0, 0)
				if ok && root.uint16(0) == rpcMsgCall {
					goto registered
				}
			}
		}
	}
registered:
	_ = writeTestH2Frame(edgeConn, frameData, 0, 1, buildMockRegisterReturnFrame(1, "nrt01", true, ""))

	var connWindowReturned int64
	readUntilEnd := func(targetStream uint32) (string, string) {
		var status string
		var body bytes.Buffer
		for {
			f, err := readTestH2Frame(edgeBR)
			if err != nil {
				t.Fatalf("read frame stream %d: %v", targetStream, err)
			}
			if f.ftype == frameWindowUpdate && f.streamID == 0 && len(f.payload) == 4 {
				connWindowReturned += int64(binary.BigEndian.Uint32(f.payload) & 0x7fffffff)
			}
			if f.streamID != targetStream {
				continue
			}
			if f.ftype == frameHeaders {
				fields, _ := hdec.Decode(f.payload)
				for _, hf := range fields {
					if hf.Name == ":status" {
						status = hf.Value
					}
				}
				if (f.flags & flagEndStream) != 0 {
					return status, body.String()
				}
			} else if f.ftype == frameData {
				body.Write(f.payload)
				if (f.flags & flagEndStream) != 0 {
					return status, body.String()
				}
			}
		}
	}

	// Part A: Send 6 large (512 KiB each = 3 MiB) POST bodies to 403-blocked admin route
	// where the handler never reads r.Body, and verify stream-0 WINDOW_UPDATE credits are returned.
	const chunkSize = 16384
	const chunksPerReq = 32 // 512 KiB per request
	const reqCount = 6      // 3 MiB total unread payload
	zeroChunk := make([]byte, chunkSize)
	for i := 0; i < reqCount; i++ {
		sid := uint32(3 + i*2)
		_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders, sid, EncodeHPACKHeaders([]hpackField{
			{Name: ":method", Value: "POST"},
			{Name: ":path", Value: "/api/console/overview"},
			{Name: ":authority", Value: "api.example.com"},
		}))
		for c := 0; c < chunksPerReq; c++ {
			var fl uint8
			if c == chunksPerReq-1 {
				fl = flagEndStream
			}
			_ = writeTestH2Frame(edgeConn, frameData, fl, sid, zeroChunk)
		}
		code, _ := readUntilEnd(sid)
		if code != "403" {
			t.Fatalf("blocked request %d expected 403, got %s", i, code)
		}
	}

	// Part B: Verify cf-cloudflared-request-headers does NOT duplicate outer Authorization/Content-Type.
	serialized := SerializeOriginHeaders(http.Header{
		"Authorization": []string{"Bearer vk-test-token"},
		"Content-Type":  []string{"application/json"},
	})
	const hdrStream uint32 = 31
	_ = writeTestH2Frame(edgeConn, frameHeaders, flagEndHeaders|flagEndStream, hdrStream, EncodeHPACKHeaders([]hpackField{
		{Name: ":method", Value: "POST"},
		{Name: ":path", Value: "/v1/echo-headers"},
		{Name: ":authority", Value: "api.example.com"},
		{Name: "authorization", Value: "Bearer vk-test-token"},
		{Name: "content-type", Value: "application/json"},
		{Name: hdrRequestUser, Value: serialized},
	}))
	code, respBody := readUntilEnd(hdrStream)
	if code != "200" {
		t.Fatalf("echo-headers expected 200, got %s %s", code, respBody)
	}
	var echo struct {
		AuthCount int    `json:"auth_count"`
		AuthVal   string `json:"auth_val"`
		CTCount   int    `json:"ct_count"`
		CTVal     string `json:"ct_val"`
		Host      string `json:"host"`
	}
	if err := json.Unmarshal([]byte(respBody), &echo); err != nil {
		t.Fatalf("decode echo JSON: %v (%s)", err, respBody)
	}
	if echo.AuthCount != 1 || echo.AuthVal != "Bearer vk-test-token" {
		t.Fatalf("duplicate or wrong Authorization header: %+v", echo)
	}
	if echo.CTCount != 1 || echo.CTVal != "application/json" {
		t.Fatalf("duplicate or wrong Content-Type header: %+v", echo)
	}
	if echo.Host != "api.example.com" {
		t.Fatalf("expected Host=api.example.com, got %q", echo.Host)
	}

	// Verify connection-level WINDOW_UPDATE credits returned at least the 3 MiB of unread bodies.
	expectedMin := int64(reqCount * chunksPerReq * chunkSize)
	if connWindowReturned < expectedMin {
		t.Fatalf("connection-level window leaked: returned=%d want>=%d", connWindowReturned, expectedMin)
	}

	go func() { _, _ = io.Copy(io.Discard, edgeBR) }()
	mgr.Shutdown()
}

package cftunnel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cloudflare Tunnel HTTP/2 protocol constants.
const (
	h2ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

	// HTTP/2 frame types (RFC 7540 Section 6).
	frameData         uint8 = 0x0
	frameHeaders      uint8 = 0x1
	framePriority     uint8 = 0x2
	frameRSTStream    uint8 = 0x3
	frameSettings     uint8 = 0x4
	framePushPromise  uint8 = 0x5
	framePing         uint8 = 0x6
	frameGoAway       uint8 = 0x7
	frameWindowUpdate uint8 = 0x8
	frameContinuation uint8 = 0x9

	// HTTP/2 frame flags.
	flagEndStream  uint8 = 0x1
	flagAck        uint8 = 0x1
	flagEndHeaders uint8 = 0x4
	flagPadded     uint8 = 0x8
	flagPriority   uint8 = 0x20

	// HTTP/2 setting identifiers.
	settingHeaderTableSize      uint16 = 0x1
	settingEnablePush           uint16 = 0x2
	settingMaxConcurrentStreams uint16 = 0x3
	settingInitialWindowSize    uint16 = 0x4
	settingMaxFrameSize         uint16 = 0x5

	defaultInitialWindow  int64 = 65535
	localStreamRecvWindow int64 = 1 << 20 // 1 MiB
	localConnRecvWindow   int64 = 4 << 20 // 4 MiB
	defaultMaxFrameSize         = 16384

	// Cloudflare internal tunnel upgrade & header serialization names.
	hdrInternalUpgrade   = "cf-cloudflared-proxy-connection-upgrade"
	hdrRequestUser       = "cf-cloudflared-request-headers"
	hdrResponseUser      = "cf-cloudflared-response-headers"
	hdrResponseMeta      = "cf-cloudflared-response-meta"
	upgradeControlStream = "control-stream"
	upgradeConfigUpdate  = "update-configuration"
	metaSourceOrigin     = `{"src":"origin"}`
	metaSourceTunnel     = `{"src":"cloudflared"}`
)

// SerializeOriginHeaders encodes HTTP response headers into Cloudflare's RawStdEncoding base64 format:
// "base64(name):base64(value);..."
func SerializeOriginHeaders(h http.Header) string {
	var b strings.Builder
	for name, vals := range h {
		lower := strings.ToLower(name)
		if isControlHeader(lower) {
			continue
		}
		for _, v := range vals {
			if b.Len() > 0 {
				b.WriteByte(';')
			}
			b.WriteString(base64.RawStdEncoding.EncodeToString([]byte(name)))
			b.WriteByte(':')
			b.WriteString(base64.RawStdEncoding.EncodeToString([]byte(v)))
		}
	}
	return b.String()
}

// DeserializeOriginHeaders decodes Cloudflare's serialized header string back into key/value pairs.
func DeserializeOriginHeaders(raw string) ([][2]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ";")
	out := make([][2]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		kEnc, vEnc, ok := strings.Cut(p, ":")
		if !ok {
			return nil, errors.New("cftunnel: malformed serialized header pair")
		}
		kBytes, err := base64.RawStdEncoding.DecodeString(kEnc)
		if err != nil {
			return nil, fmt.Errorf("cftunnel: decode header name: %w", err)
		}
		vBytes, err := base64.RawStdEncoding.DecodeString(vEnc)
		if err != nil {
			return nil, fmt.Errorf("cftunnel: decode header value: %w", err)
		}
		out = append(out, [2]string{string(kBytes), string(vBytes)})
	}
	return out, nil
}

func isControlHeader(lower string) bool {
	return strings.HasPrefix(lower, ":") ||
		strings.HasPrefix(lower, "cf-int-") ||
		strings.HasPrefix(lower, "cf-cloudflared-") ||
		strings.HasPrefix(lower, "cf-proxy-")
}

// streamBody is a non-blocking, condition-variable backed reader for incoming HTTP/2 DATA frames.
type streamBody struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     bytes.Buffer
	eof     bool
	err     error
	unacked int
	onDrain func(n int)
}

func newStreamBody(onDrain func(n int)) *streamBody {
	sb := &streamBody{onDrain: onDrain}
	sb.cond = sync.NewCond(&sb.mu)
	return sb
}

func (sb *streamBody) push(data []byte, endStream bool) {
	sb.mu.Lock()
	if len(data) > 0 && sb.err == nil && !sb.eof {
		_, _ = sb.buf.Write(data)
	}
	if endStream {
		sb.eof = true
	}
	sb.cond.Broadcast()
	sb.mu.Unlock()
}

func (sb *streamBody) fail(err error) {
	sb.mu.Lock()
	if sb.err == nil {
		sb.err = err
	}
	sb.eof = true
	sb.cond.Broadcast()
	sb.mu.Unlock()
}

func (sb *streamBody) Read(p []byte) (int, error) {
	sb.mu.Lock()
	for sb.buf.Len() == 0 && !sb.eof && sb.err == nil {
		sb.cond.Wait()
	}
	if sb.buf.Len() > 0 {
		n, _ := sb.buf.Read(p)
		sb.unacked += n
		drain := 0
		if sb.unacked >= 16384 || (sb.eof && sb.unacked > 0) {
			drain = sb.unacked
			sb.unacked = 0
		}
		sb.mu.Unlock()
		if drain > 0 && sb.onDrain != nil {
			sb.onDrain(drain)
		}
		return n, nil
	}
	err := sb.err
	sb.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return 0, io.EOF
}

func (sb *streamBody) Close() error {
	sb.fail(io.EOF)
	return nil
}

// drainUnread atomically clears any unread buffered bytes and unacknowledged read bytes,
// marking the body closed so the caller can return connection-level flow-control credit.
func (sb *streamBody) drainUnread() int {
	sb.mu.Lock()
	unread := sb.buf.Len() + sb.unacked
	sb.buf.Reset()
	sb.unacked = 0
	sb.eof = true
	sb.cond.Broadcast()
	sb.mu.Unlock()
	return unread
}

type h2Stream struct {
	id      uint32
	ctx     context.Context
	cancel  context.CancelFunc
	body    *streamBody
	sendWin int64
	closed  bool
}

type h2ServerCallbacks struct {
	creds         Credentials
	clientID      [16]byte
	connIndex     uint8
	attemptNum    uint8
	version       string
	handler       http.Handler
	localOrigin   string
	onConnected   func(details *ConnectionDetails)
	onHostname    func(host string)
	onLog         func(level, format string, args ...any)
	keepaliveTick time.Duration
}

// h2EdgeConn serves Cloudflare's reverse HTTP/2 protocol over an outbound TLS connection to the edge.
type h2EdgeConn struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer
	cb   h2ServerCallbacks

	writeMu sync.Mutex

	flowMu       sync.Mutex
	flowCond     *sync.Cond
	connSendWin  int64
	peerInitWin  int64
	peerMaxFrame int
	connClosed   bool
	streams      map[uint32]*h2Stream

	hpackDec *hpackDecoder

	pingMu    sync.Mutex
	pingAckCh chan [8]byte

	wg        sync.WaitGroup
	ctrlErrMu sync.Mutex
	ctrlErr   error
	closeOnce sync.Once
}

func newH2EdgeConn(conn net.Conn, cb h2ServerCallbacks) *h2EdgeConn {
	if cb.keepaliveTick <= 0 {
		cb.keepaliveTick = 25 * time.Second
	}
	if cb.version == "" {
		cb.version = "robin2api-1.4.0"
	}
	c := &h2EdgeConn{
		conn:         conn,
		br:           bufio.NewReaderSize(conn, 32*1024),
		bw:           bufio.NewWriterSize(conn, 32*1024),
		cb:           cb,
		connSendWin:  defaultInitialWindow,
		peerInitWin:  defaultInitialWindow,
		peerMaxFrame: defaultMaxFrameSize,
		streams:      make(map[uint32]*h2Stream),
		hpackDec:     newHPACKDecoder(4096),
		pingAckCh:    make(chan [8]byte, 4),
	}
	c.flowCond = sync.NewCond(&c.flowMu)
	return c
}

func (c *h2EdgeConn) setCtrlErr(err error) {
	if err == nil {
		return
	}
	c.ctrlErrMu.Lock()
	if c.ctrlErr == nil {
		c.ctrlErr = err
	}
	c.ctrlErrMu.Unlock()
}

func (c *h2EdgeConn) getCtrlErr() error {
	c.ctrlErrMu.Lock()
	defer c.ctrlErrMu.Unlock()
	return c.ctrlErr
}

func (c *h2EdgeConn) closeConn() {
	c.closeOnce.Do(func() {
		c.flowMu.Lock()
		c.connClosed = true
		for _, st := range c.streams {
			st.closed = true
			st.cancel()
			st.body.fail(io.EOF)
		}
		c.flowCond.Broadcast()
		c.flowMu.Unlock()
		_ = c.conn.Close()
	})
}

func (c *h2EdgeConn) writeRawFrame(ftype, flags uint8, streamID uint32, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	var hdr [9]byte
	n := len(payload)
	hdr[0] = byte(n >> 16)
	hdr[1] = byte(n >> 8)
	hdr[2] = byte(n)
	hdr[3] = ftype
	hdr[4] = flags
	binary.BigEndian.PutUint32(hdr[5:9], streamID&0x7fffffff)
	if _, err := c.bw.Write(hdr[:]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.bw.Write(payload); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

func (c *h2EdgeConn) sendServerPreface() error {
	// SETTINGS: MAX_CONCURRENT_STREAMS=65535, INITIAL_WINDOW_SIZE=1MiB, MAX_FRAME_SIZE=16384
	var payload [18]byte
	binary.BigEndian.PutUint16(payload[0:2], settingMaxConcurrentStreams)
	binary.BigEndian.PutUint32(payload[2:6], 65535)
	binary.BigEndian.PutUint16(payload[6:8], settingInitialWindowSize)
	binary.BigEndian.PutUint32(payload[8:12], uint32(localStreamRecvWindow))
	binary.BigEndian.PutUint16(payload[12:14], settingMaxFrameSize)
	binary.BigEndian.PutUint32(payload[14:18], defaultMaxFrameSize)
	if err := c.writeRawFrame(frameSettings, 0, 0, payload[:]); err != nil {
		return err
	}
	// Expand connection receive window to localConnRecvWindow.
	delta := uint32(localConnRecvWindow - defaultInitialWindow)
	return c.sendWindowUpdate(0, delta)
}

func (c *h2EdgeConn) sendWindowUpdate(streamID uint32, inc uint32) error {
	if inc == 0 {
		return nil
	}
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], inc&0x7fffffff)
	return c.writeRawFrame(frameWindowUpdate, 0, streamID, payload[:])
}

func (c *h2EdgeConn) sendHeaders(streamID uint32, fields []hpackField, endStream bool) error {
	block := EncodeHPACKHeaders(fields)
	c.flowMu.Lock()
	maxFrame := c.peerMaxFrame
	c.flowMu.Unlock()
	if maxFrame <= 0 {
		maxFrame = defaultMaxFrameSize
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	first := true
	for len(block) > 0 || first {
		chunk := block
		if len(chunk) > maxFrame {
			chunk = block[:maxFrame]
			block = block[maxFrame:]
		} else {
			block = nil
		}
		ftype := frameHeaders
		var flags uint8
		if !first {
			ftype = frameContinuation
		} else if endStream {
			flags |= flagEndStream
		}
		if len(block) == 0 {
			flags |= flagEndHeaders
		}
		var hdr [9]byte
		n := len(chunk)
		hdr[0] = byte(n >> 16)
		hdr[1] = byte(n >> 8)
		hdr[2] = byte(n)
		hdr[3] = ftype
		hdr[4] = flags
		binary.BigEndian.PutUint32(hdr[5:9], streamID&0x7fffffff)
		if _, err := c.bw.Write(hdr[:]); err != nil {
			return err
		}
		if n > 0 {
			if _, err := c.bw.Write(chunk); err != nil {
				return err
			}
		}
		first = false
	}
	return c.bw.Flush()
}

func (c *h2EdgeConn) sendData(streamID uint32, data []byte, endStream bool) error {
	if len(data) == 0 {
		if endStream {
			return c.writeRawFrame(frameData, flagEndStream, streamID, nil)
		}
		return nil
	}
	for len(data) > 0 {
		c.flowMu.Lock()
		for {
			st := c.streams[streamID]
			if c.connClosed || st == nil || st.closed {
				c.flowMu.Unlock()
				return io.ErrClosedPipe
			}
			if c.connSendWin > 0 && st.sendWin > 0 {
				break
			}
			c.flowCond.Wait()
		}
		st := c.streams[streamID]
		avail := c.connSendWin
		if st.sendWin < avail {
			avail = st.sendWin
		}
		chunkLen := len(data)
		if int64(chunkLen) > avail {
			chunkLen = int(avail)
		}
		if chunkLen > c.peerMaxFrame {
			chunkLen = c.peerMaxFrame
		}
		c.connSendWin -= int64(chunkLen)
		st.sendWin -= int64(chunkLen)
		c.flowMu.Unlock()

		chunk := data[:chunkLen]
		data = data[chunkLen:]
		var flags uint8
		if endStream && len(data) == 0 {
			flags = flagEndStream
		}
		if err := c.writeRawFrame(frameData, flags, streamID, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (c *h2EdgeConn) sendGoAway(lastStreamID uint32, errCode uint32) {
	var payload [8]byte
	binary.BigEndian.PutUint32(payload[0:4], lastStreamID&0x7fffffff)
	binary.BigEndian.PutUint32(payload[4:8], errCode)
	_ = c.writeRawFrame(frameGoAway, 0, 0, payload[:])
}

func (c *h2EdgeConn) removeStream(streamID uint32) {
	var unread int
	var connClosed bool
	c.flowMu.Lock()
	connClosed = c.connClosed
	if st, ok := c.streams[streamID]; ok {
		st.closed = true
		st.cancel()
		unread = st.body.drainUnread()
		delete(c.streams, streamID)
		c.flowCond.Broadcast()
	}
	c.flowMu.Unlock()
	if unread > 0 && !connClosed {
		_ = c.sendWindowUpdate(0, uint32(unread))
	}
}

// Serve runs the HTTP/2 server frame loop on the edge connection until ctx is canceled or edge disconnects.
func (c *h2EdgeConn) Serve(ctx context.Context) error {
	serveCtx, serveCancel := context.WithCancel(ctx)
	defer func() {
		serveCancel()
		c.closeConn()
		c.wg.Wait()
	}()

	// Verify 24-byte HTTP/2 client preface from Cloudflare edge first, then send server SETTINGS.
	_ = c.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	preface := make([]byte, len(h2ClientPreface))
	if _, err := io.ReadFull(c.br, preface); err != nil {
		return fmt.Errorf("cftunnel/h2: read client preface: %w", err)
	}
	_ = c.conn.SetReadDeadline(time.Time{})
	if string(preface) != h2ClientPreface {
		return fmt.Errorf("cftunnel/h2: invalid HTTP/2 client preface")
	}

	if err := c.sendServerPreface(); err != nil {
		return fmt.Errorf("cftunnel/h2: send server preface: %w", err)
	}

	// Close connection promptly on context cancellation (allow brief window for UnregisterConnection).
	readDone := make(chan struct{})
	defer close(readDone)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		select {
		case <-readDone:
			return
		case <-serveCtx.Done():
		}
		select {
		case <-readDone:
			return
		case <-time.After(1200 * time.Millisecond):
		}
		c.sendGoAway(0, 0)
		c.closeConn()
	}()

	// Keepalive PING loop to detect silent TCP drops.
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.runPingLoop(serveCtx)
	}()

	var hdr [9]byte
	for {
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			if ctrlErr := c.getCtrlErr(); ctrlErr != nil {
				return ctrlErr
			}
			if serveCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("cftunnel/h2: read frame header: %w", err)
		}
		length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		ftype := hdr[3]
		flags := hdr[4]
		streamID := binary.BigEndian.Uint32(hdr[5:9]) & 0x7fffffff

		if length > 1<<20 { // 1 MiB guard
			return fmt.Errorf("cftunnel/h2: oversized frame %d bytes", length)
		}
		var payload []byte
		if length > 0 {
			payload = make([]byte, length)
			if _, err := io.ReadFull(c.br, payload); err != nil {
				if ctrlErr := c.getCtrlErr(); ctrlErr != nil {
					return ctrlErr
				}
				if serveCtx.Err() != nil {
					return nil
				}
				return fmt.Errorf("cftunnel/h2: read frame payload: %w", err)
			}
		}

		switch ftype {
		case frameSettings:
			if (flags & flagAck) != 0 {
				continue
			}
			c.applyPeerSettings(payload)
			if err := c.writeRawFrame(frameSettings, flagAck, 0, nil); err != nil {
				return err
			}

		case framePing:
			if len(payload) != 8 {
				continue
			}
			if (flags & flagAck) != 0 {
				var ack [8]byte
				copy(ack[:], payload)
				select {
				case c.pingAckCh <- ack:
				default:
				}
			} else {
				_ = c.writeRawFrame(framePing, flagAck, 0, payload)
			}

		case frameWindowUpdate:
			if len(payload) != 4 {
				continue
			}
			inc := int64(binary.BigEndian.Uint32(payload) & 0x7fffffff)
			if inc <= 0 {
				continue
			}
			c.flowMu.Lock()
			if streamID == 0 {
				c.connSendWin += inc
			} else if st, ok := c.streams[streamID]; ok {
				st.sendWin += inc
			}
			c.flowCond.Broadcast()
			c.flowMu.Unlock()

		case frameHeaders:
			endStream := (flags & flagEndStream) != 0
			hblock, err := c.readCompleteHeaderBlock(streamID, flags, payload)
			if err != nil {
				return fmt.Errorf("cftunnel/h2: header block: %w", err)
			}
			fields, err := c.hpackDec.Decode(hblock)
			if err != nil {
				return fmt.Errorf("cftunnel/h2: hpack decode: %w", err)
			}
			c.dispatchStream(serveCtx, streamID, fields, endStream)

		case frameData:
			data := payload
			if (flags & flagPadded) != 0 {
				if len(data) == 0 {
					return errors.New("cftunnel/h2: invalid padded DATA frame")
				}
				padLen := int(data[0])
				data = data[1:]
				if padLen > len(data) {
					return errors.New("cftunnel/h2: DATA pad exceeds payload")
				}
				data = data[:len(data)-padLen]
			}
			endStream := (flags & flagEndStream) != 0
			padCredit := len(payload) - len(data)
			c.flowMu.Lock()
			st := c.streams[streamID]
			c.flowMu.Unlock()
			if st != nil {
				if padCredit > 0 {
					_ = c.sendWindowUpdate(0, uint32(padCredit))
					_ = c.sendWindowUpdate(streamID, uint32(padCredit))
				}
				st.body.push(data, endStream)
			} else if len(payload) > 0 {
				// Return connection-level window credit for data on already-closed stream.
				_ = c.sendWindowUpdate(0, uint32(len(payload)))
			}

		case frameRSTStream:
			c.removeStream(streamID)

		case frameGoAway:
			if ctrlErr := c.getCtrlErr(); ctrlErr != nil {
				return ctrlErr
			}
			return errors.New("cftunnel/h2: edge sent GOAWAY")

		case framePriority:
			// Safe to ignore.
		}
	}
}

func (c *h2EdgeConn) runPingLoop(ctx context.Context) {
	ticker := time.NewTicker(c.cb.keepaliveTick)
	defer ticker.Stop()
	var seq uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			seq++
			var data [8]byte
			binary.BigEndian.PutUint64(data[:], seq)
			if err := c.writeRawFrame(framePing, 0, 0, data[:]); err != nil {
				c.closeConn()
				return
			}
			timer := time.NewTimer(15 * time.Second)
			acked := false
			for !acked {
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
					c.log("warn", "Cloudflare 边缘节点心跳超时，准备重连")
					c.closeConn()
					return
				case got := <-c.pingAckCh:
					if got == data {
						acked = true
					}
				}
			}
			timer.Stop()
		}
	}
}

func (c *h2EdgeConn) applyPeerSettings(payload []byte) {
	c.flowMu.Lock()
	defer c.flowMu.Unlock()
	for i := 0; i+6 <= len(payload); i += 6 {
		id := binary.BigEndian.Uint16(payload[i : i+2])
		val := binary.BigEndian.Uint32(payload[i+2 : i+6])
		switch id {
		case settingInitialWindowSize:
			newWin := int64(val)
			delta := newWin - c.peerInitWin
			c.peerInitWin = newWin
			for _, st := range c.streams {
				st.sendWin += delta
			}
			c.flowCond.Broadcast()
		case settingMaxFrameSize:
			if val >= defaultMaxFrameSize && val <= (1<<24)-1 {
				c.peerMaxFrame = int(val)
			}
		}
	}
}

func (c *h2EdgeConn) readCompleteHeaderBlock(streamID uint32, flags uint8, payload []byte) ([]byte, error) {
	frag := payload
	if (flags & flagPadded) != 0 {
		if len(frag) == 0 {
			return nil, errors.New("invalid padded HEADERS frame")
		}
		padLen := int(frag[0])
		frag = frag[1:]
		if padLen > len(frag) {
			return nil, errors.New("HEADERS pad exceeds payload")
		}
		frag = frag[:len(frag)-padLen]
	}
	if (flags & flagPriority) != 0 {
		if len(frag) < 5 {
			return nil, errors.New("truncated HEADERS priority")
		}
		frag = frag[5:]
	}
	var buf bytes.Buffer
	_, _ = buf.Write(frag)
	hasEndHeaders := (flags & flagEndHeaders) != 0
	for !hasEndHeaders {
		var hdr [9]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		ftype := hdr[3]
		cflags := hdr[4]
		cid := binary.BigEndian.Uint32(hdr[5:9]) & 0x7fffffff
		if ftype != frameContinuation || cid != streamID {
			return nil, fmt.Errorf("expected CONTINUATION on stream %d, got type=%d stream=%d", streamID, ftype, cid)
		}
		if length > 1<<20 {
			return nil, errors.New("oversized CONTINUATION frame")
		}
		if length > 0 {
			part := make([]byte, length)
			if _, err := io.ReadFull(c.br, part); err != nil {
				return nil, err
			}
			_, _ = buf.Write(part)
		}
		hasEndHeaders = (cflags & flagEndHeaders) != 0
	}
	return buf.Bytes(), nil
}

func (c *h2EdgeConn) dispatchStream(parentCtx context.Context, streamID uint32, fields []hpackField, endStream bool) {
	stCtx, stCancel := context.WithCancel(parentCtx)
	st := &h2Stream{
		id:     streamID,
		ctx:    stCtx,
		cancel: stCancel,
	}
	st.body = newStreamBody(func(n int) {
		_ = c.sendWindowUpdate(0, uint32(n))
		_ = c.sendWindowUpdate(streamID, uint32(n))
	})
	if endStream {
		st.body.push(nil, true)
	}

	c.flowMu.Lock()
	if c.connClosed {
		c.flowMu.Unlock()
		stCancel()
		return
	}
	st.sendWin = c.peerInitWin
	c.streams[streamID] = st
	c.flowMu.Unlock()

	upgrade := ""
	for _, f := range fields {
		if strings.EqualFold(f.Name, hdrInternalUpgrade) {
			upgrade = strings.ToLower(strings.TrimSpace(f.Value))
			break
		}
	}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer c.removeStream(streamID)
		switch upgrade {
		case upgradeControlStream:
			if err := c.handleControlStream(st); err != nil {
				c.setCtrlErr(err)
				c.closeConn()
			}
		case upgradeConfigUpdate:
			c.handleConfigUpdateStream(st)
		default:
			c.handleHTTPStream(st, fields)
		}
	}()
}

// handleControlStream runs Cap'n Proto Bootstrap + RegisterConnection over the edge control stream.
func (c *h2EdgeConn) handleControlStream(st *h2Stream) error {
	// Send HTTP/2 200 OK headers to open bidirectional DATA streaming on the control stream.
	if err := c.sendHeaders(st.id, []hpackField{
		{Name: ":status", Value: "200"},
	}, false); err != nil {
		return fmt.Errorf("control stream headers: %w", err)
	}

	const (
		qBootstrap    uint32 = 0
		qRegister     uint32 = 1
		qUpdateConfig uint32 = 2
		qUnregister   uint32 = 3
	)

	// 1. Send Bootstrap(0) + pipelined RegisterConnection(1) targeting PromisedAnswer(0).
	if err := c.sendData(st.id, EncodeBootstrap(qBootstrap), false); err != nil {
		return fmt.Errorf("send capnp bootstrap: %w", err)
	}
	arch := runtime.GOOS + "_" + runtime.GOARCH
	features := []string{"serialized_headers", "allow_remote_config"}
	regMsg := EncodeRegisterConnection(
		qRegister, qBootstrap,
		c.cb.creds, c.cb.clientID, c.cb.connIndex,
		c.cb.version, arch, features, c.cb.attemptNum,
	)
	if err := c.sendData(st.id, regMsg, false); err != nil {
		return fmt.Errorf("send capnp registerConnection: %w", err)
	}

	// 2. Read incoming Cap'n Proto frames until we get Return for qRegister.
	type frameResult struct {
		ret *RPCReturn
		err error
	}
	readCh := make(chan frameResult, 8)
	go func() {
		defer close(readCh)
		for {
			segs, err := ReadCapnpFrame(st.body)
			if err != nil {
				readCh <- frameResult{err: err}
				return
			}
			ret, err := DecodeRPCReturn(segs)
			readCh <- frameResult{ret: ret, err: err}
		}
	}()

	regTimer := time.NewTimer(20 * time.Second)
	var details *ConnectionDetails
	for details == nil {
		select {
		case <-st.ctx.Done():
			regTimer.Stop()
			return st.ctx.Err()
		case <-regTimer.C:
			return errors.New("cftunnel: RegisterConnection timed out after 20s")
		case fr, ok := <-readCh:
			if !ok {
				regTimer.Stop()
				return errors.New("cftunnel: control stream closed before registration completed")
			}
			if fr.err != nil {
				regTimer.Stop()
				return fmt.Errorf("cftunnel: read registration response: %w", fr.err)
			}
			r := fr.ret
			if r.MsgType == rpcMsgAbort {
				regTimer.Stop()
				return fmt.Errorf("cftunnel: edge aborted RPC: %s", r.Exception)
			}
			if r.MsgType != rpcMsgReturn {
				continue
			}
			if r.AnswerID == qBootstrap {
				if r.Exception != "" {
					regTimer.Stop()
					return fmt.Errorf("cftunnel: bootstrap failed: %s", r.Exception)
				}
				continue
			}
			if r.AnswerID == qRegister {
				_ = c.sendData(st.id, EncodeFinish(qRegister, false), false)
				if r.Exception != "" {
					regTimer.Stop()
					return fmt.Errorf("cftunnel: registerConnection exception: %s", r.Exception)
				}
				if r.ConnErr != nil {
					regTimer.Stop()
					return r.ConnErr
				}
				if r.Details == nil {
					regTimer.Stop()
					return errors.New("cftunnel: registerConnection returned empty details")
				}
				details = r.Details
			}
		}
	}
	regTimer.Stop()

	if c.cb.onConnected != nil {
		c.cb.onConnected(details)
	}

	// For non-remotely-managed tunnels (e.g. Quick Tunnel), publish minimal local ingress metadata.
	if c.cb.connIndex == 0 && !details.TunnelIsRemotelyManaged {
		origin := c.cb.localOrigin
		if origin == "" {
			origin = "http://127.0.0.1:8787"
		}
		cfgJSON, _ := json.Marshal(map[string]any{
			"ingress": []map[string]any{
				{"service": origin},
			},
		})
		_ = c.sendData(st.id, EncodeUpdateLocalConfig(qUpdateConfig, qBootstrap, cfgJSON), false)
	}

	// 3. Wait for graceful shutdown or edge control stream termination.
	for {
		select {
		case <-st.ctx.Done():
			_ = c.sendData(st.id, EncodeUnregisterConnection(qUnregister, qBootstrap), false)
			_ = c.sendData(st.id, EncodeFinish(qBootstrap, true), true)
			return nil
		case fr, ok := <-readCh:
			if !ok {
				return errors.New("cftunnel: control stream closed by edge")
			}
			if fr.err != nil {
				if st.ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("cftunnel: control stream read error: %w", fr.err)
			}
			if fr.ret != nil && fr.ret.MsgType == rpcMsgAbort {
				return fmt.Errorf("cftunnel: edge aborted control stream: %s", fr.ret.Exception)
			}
			if fr.ret != nil && fr.ret.MsgType == rpcMsgReturn && fr.ret.AnswerID == qUpdateConfig {
				_ = c.sendData(st.id, EncodeFinish(qUpdateConfig, false), false)
			}
		}
	}
}

func (c *h2EdgeConn) handleConfigUpdateStream(st *h2Stream) {
	bodyBytes, _ := io.ReadAll(io.LimitReader(st.body, 512*1024))
	var upd struct {
		Version int32           `json:"version"`
		Config  json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(bodyBytes, &upd)

	// Extract first configured public hostname from Named Tunnel remote ingress config (for UI display).
	if len(upd.Config) > 0 && c.cb.onHostname != nil {
		var cfgObj struct {
			Ingress []struct {
				Hostname string `json:"hostname"`
			} `json:"ingress"`
		}
		if json.Unmarshal(upd.Config, &cfgObj) == nil {
			for _, rule := range cfgObj.Ingress {
				if h := strings.TrimSpace(rule.Hostname); h != "" {
					c.cb.onHostname(h)
					break
				}
			}
		}
	}

	respJSON, _ := json.Marshal(map[string]any{
		"latestAppliedVersion": upd.Version,
	})
	_ = c.sendHeaders(st.id, []hpackField{
		{Name: ":status", Value: "200"},
		{Name: "content-type", Value: "application/json"},
	}, false)
	_ = c.sendData(st.id, respJSON, true)
}

func (c *h2EdgeConn) handleHTTPStream(st *h2Stream, fields []hpackField) {
	method := http.MethodGet
	rawPath := "/"
	authority := "localhost"
	scheme := "https"
	reqHdr := make(http.Header)
	var serializedReqHdr string

	for _, f := range fields {
		lname := strings.ToLower(f.Name)
		switch lname {
		case ":method":
			if f.Value != "" {
				method = f.Value
			}
		case ":path":
			if f.Value != "" {
				rawPath = f.Value
			}
		case ":authority":
			if f.Value != "" {
				authority = f.Value
			}
		case ":scheme":
			if f.Value != "" {
				scheme = f.Value
			}
		case hdrRequestUser:
			serializedReqHdr = f.Value
		default:
			if !isControlHeader(lname) {
				reqHdr.Add(f.Name, f.Value)
			}
		}
	}

	outerCFIP := strings.TrimSpace(reqHdr.Get("Cf-Connecting-Ip"))
	if serializedReqHdr != "" {
		if pairs, err := DeserializeOriginHeaders(serializedReqHdr); err == nil {
			// Replace outer H2 headers with the exact deserialized user headers to avoid duplicating
			// Authorization / Content-Type / etc. when Cloudflare sends both.
			deserHdr := make(http.Header, len(pairs))
			for _, kv := range pairs {
				deserHdr.Add(kv[0], kv[1])
			}
			if deserHdr.Get("Host") == "" && authority != "" {
				// Keep :authority available as req.Host (without duplicating Host header if absent).
			} else if h := strings.TrimSpace(deserHdr.Get("Host")); h != "" {
				authority = h
			}
			reqHdr = deserHdr
		}
	}

	u, err := url.ParseRequestURI(rawPath)
	if err != nil {
		u = &url.URL{Path: rawPath}
	}
	u.Scheme = scheme
	u.Host = authority

	remoteIP := strings.TrimSpace(reqHdr.Get("Cf-Connecting-Ip"))
	if remoteIP == "" {
		remoteIP = outerCFIP
	}
	if remoteIP == "" {
		remoteIP = "198.51.100.1"
	}
	remoteAddr := net.JoinHostPort(remoteIP, "0")

	req := (&http.Request{
		Method:     method,
		URL:        u,
		Proto:      "HTTP/2.0",
		ProtoMajor: 2,
		ProtoMinor: 0,
		Header:     reqHdr,
		Body:       st.body,
		Host:       authority,
		RequestURI: rawPath,
		RemoteAddr: remoteAddr,
	}).WithContext(st.ctx)
	req = WithTunnelRequest(req)

	if clStr := strings.TrimSpace(reqHdr.Get("Content-Length")); clStr != "" {
		if cl, err := strconv.ParseInt(clStr, 10, 64); err == nil && cl >= 0 {
			req.ContentLength = cl
		}
	}

	rw := &h2ResponseWriter{
		conn:     c,
		streamID: st.id,
		header:   make(http.Header),
	}

	defer func() {
		if rec := recover(); rec != nil {
			c.log("error", "隧道转发请求发生异常: %v", rec)
			if !rw.wroteHeader {
				_ = c.sendHeaders(st.id, []hpackField{
					{Name: ":status", Value: "502"},
					{Name: hdrResponseMeta, Value: metaSourceTunnel},
				}, true)
				return
			}
		}
		rw.finish()
	}()

	if c.cb.handler != nil {
		c.cb.handler.ServeHTTP(rw, req)
	} else {
		http.NotFound(rw, req)
	}
}

// h2ResponseWriter implements http.ResponseWriter and http.Flusher with immediate zero-buffer H2 DATA writes.
type h2ResponseWriter struct {
	conn        *h2EdgeConn
	streamID    uint32
	header      http.Header
	wroteHeader bool
	finished    bool
}

func (w *h2ResponseWriter) Header() http.Header {
	return w.header
}

func (w *h2ResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if statusCode == http.StatusSwitchingProtocols {
		statusCode = http.StatusOK
	}
	h2Fields := []hpackField{
		{Name: ":status", Value: strconv.Itoa(statusCode)},
		{Name: hdrResponseMeta, Value: metaSourceOrigin},
	}
	if cl := w.header.Get("Content-Length"); cl != "" {
		h2Fields = append(h2Fields, hpackField{Name: "content-length", Value: cl})
	}
	serialized := SerializeOriginHeaders(w.header)
	h2Fields = append(h2Fields, hpackField{Name: hdrResponseUser, Value: serialized})
	_ = w.conn.sendHeaders(w.streamID, h2Fields, false)
}

func (w *h2ResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.header.Get("Content-Type") == "" && len(p) > 0 {
			w.header.Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.conn.sendData(w.streamID, p, false); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush satisfies http.Flusher; each Write already flushes immediately to the underlying H2 connection.
func (w *h2ResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
}

func (w *h2ResponseWriter) finish() {
	if w.finished {
		return
	}
	w.finished = true
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	_ = w.conn.sendData(w.streamID, nil, true)
}

func (c *h2EdgeConn) log(level, format string, args ...any) {
	if c.cb.onLog != nil {
		c.cb.onLog(level, format, args...)
	}
}

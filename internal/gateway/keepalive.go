package gateway

import (
	"io"
	"net/http"
	"sync"
	"time"
)

var (
	// keepaliveStartDelay is the silence threshold before flushing 200 keepalive headers.
	// Fast 4xx/5xx failures finish well before this window and preserve their real HTTP status.
	keepaliveStartDelay = 15 * time.Second
	// keepaliveInterval is the cadence of subsequent keepalive heartbeats while waiting on upstream.
	keepaliveInterval = 10 * time.Second
)

// nonstreamKeepaliveWriter wraps an http.ResponseWriter for non-streaming JSON endpoints.
// If upstream generation exceeds keepaliveStartDelay, it commits HTTP 200 with
// Content-Type: application/json and flushes RFC 8259 leading "\n" bytes every keepaliveInterval
// so reverse proxies (such as Cloudflare Tunnel ~100s zero-byte limit) never time out with 524.
type nonstreamKeepaliveWriter struct {
	w         http.ResponseWriter
	flusher   http.Flusher
	mu        sync.Mutex
	timer     *time.Timer
	committed bool
	stopped   bool
}

func newNonstreamKeepalive(w http.ResponseWriter) (*nonstreamKeepaliveWriter, func()) {
	flusher, _ := w.(http.Flusher)
	kw := &nonstreamKeepaliveWriter{
		w:       w,
		flusher: flusher,
	}
	if keepaliveStartDelay > 0 {
		kw.mu.Lock()
		kw.timer = time.AfterFunc(keepaliveStartDelay, kw.beat)
		kw.mu.Unlock()
	}
	return kw, kw.Stop
}

func (kw *nonstreamKeepaliveWriter) beat() {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	if kw.stopped {
		return
	}
	if !kw.committed {
		h := kw.w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Cache-Control", "no-cache, no-store, no-transform")
		h.Set("X-Accel-Buffering", "no")
		h.Set("X-Robin-Keepalive", "1")
		kw.w.WriteHeader(http.StatusOK)
		kw.committed = true
	}
	if _, err := io.WriteString(kw.w, "\n"); err != nil {
		kw.stopped = true
		return
	}
	if kw.flusher != nil {
		kw.flusher.Flush()
	}
	if kw.timer != nil && keepaliveInterval > 0 {
		kw.timer.Reset(keepaliveInterval)
	}
}

func (kw *nonstreamKeepaliveWriter) Stop() {
	kw.mu.Lock()
	kw.stopped = true
	if kw.timer != nil {
		kw.timer.Stop()
	}
	kw.mu.Unlock()
}

func (kw *nonstreamKeepaliveWriter) Committed() bool {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	return kw.committed
}

func (kw *nonstreamKeepaliveWriter) Header() http.Header {
	kw.Stop()
	return kw.w.Header()
}

func (kw *nonstreamKeepaliveWriter) WriteHeader(status int) {
	kw.mu.Lock()
	kw.stopped = true
	if kw.timer != nil {
		kw.timer.Stop()
	}
	already := kw.committed
	kw.mu.Unlock()
	if !already {
		kw.w.WriteHeader(status)
	}
}

func (kw *nonstreamKeepaliveWriter) Write(p []byte) (int, error) {
	kw.Stop()
	return kw.w.Write(p)
}

func (kw *nonstreamKeepaliveWriter) Unwrap() http.ResponseWriter {
	return kw.w
}

// streamKeepalive synchronizes SSE writes with periodic keepalive frames while upstream
// is thinking or buffering tool_call blocks (where no visible text deltas arrive yet).
type streamKeepalive struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	heartbeat  string
	mu         sync.Mutex
	timer      *time.Timer
	headersOut bool
	flushedKA  bool
	stopped    bool
}

func newStreamKeepalive(w http.ResponseWriter, heartbeat string) *streamKeepalive {
	flusher, _ := w.(http.Flusher)
	sk := &streamKeepalive{
		w:         w,
		flusher:   flusher,
		heartbeat: heartbeat,
	}
	if keepaliveStartDelay > 0 && heartbeat != "" {
		sk.mu.Lock()
		sk.timer = time.AfterFunc(keepaliveStartDelay, sk.beat)
		sk.mu.Unlock()
	}
	return sk
}

func (sk *streamKeepalive) openHeadersLocked(keepalive bool) {
	if sk.headersOut {
		return
	}
	h := sk.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-store, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	if keepalive {
		h.Set("X-Robin-Keepalive", "1")
	}
	sk.w.WriteHeader(http.StatusOK)
	sk.headersOut = true
}

func (sk *streamKeepalive) beat() {
	sk.mu.Lock()
	defer sk.mu.Unlock()
	if sk.stopped {
		return
	}
	if !sk.headersOut {
		sk.openHeadersLocked(true)
		sk.flushedKA = true
	}
	if _, err := io.WriteString(sk.w, sk.heartbeat); err != nil {
		sk.stopped = true
		return
	}
	if sk.flusher != nil {
		sk.flusher.Flush()
	}
	if sk.timer != nil && keepaliveInterval > 0 {
		sk.timer.Reset(keepaliveInterval)
	}
}

// WriteChunk ensures SSE headers are written, writes data safely under the keepalive lock,
// flushes, and pushes back the next heartbeat.
func (sk *streamKeepalive) WriteChunk(p []byte) error {
	sk.mu.Lock()
	defer sk.mu.Unlock()
	sk.openHeadersLocked(false)
	_, err := sk.w.Write(p)
	if err == nil && sk.flusher != nil {
		sk.flusher.Flush()
	}
	if !sk.stopped && sk.timer != nil && keepaliveInterval > 0 {
		sk.timer.Reset(keepaliveInterval)
	}
	return err
}

// HeadersSent reports whether HTTP 200 SSE headers have already been written (by data or keepalive).
func (sk *streamKeepalive) HeadersSent() bool {
	sk.mu.Lock()
	defer sk.mu.Unlock()
	return sk.headersOut
}

// KeepaliveFlushed reports whether a keepalive heartbeat committed the SSE headers early.
func (sk *streamKeepalive) KeepaliveFlushed() bool {
	sk.mu.Lock()
	defer sk.mu.Unlock()
	return sk.flushedKA
}

// Stop halts any pending keepalive timer.
func (sk *streamKeepalive) Stop() {
	sk.mu.Lock()
	sk.stopped = true
	if sk.timer != nil {
		sk.timer.Stop()
	}
	sk.mu.Unlock()
}

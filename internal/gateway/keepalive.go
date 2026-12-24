package gateway

import (
	"io"
	"net/http"
	"sync"
	"time"
)

var (
	// keepaliveStartDelay is the silence threshold before flushing SSE keepalive headers.
	// Non-streaming responses never use this timer and retain their final HTTP status.
	keepaliveStartDelay = 15 * time.Second
	// keepaliveInterval is the cadence of subsequent keepalive heartbeats while waiting on upstream.
	keepaliveInterval = 10 * time.Second
)

// nonstreamKeepaliveWriter preserves the existing handler interface without committing
// a response while upstream is still running. Non-streaming callers receive the final
// HTTP status; clients that need heartbeats should explicitly use SSE streaming.
type nonstreamKeepaliveWriter struct {
	w http.ResponseWriter
}

func newNonstreamKeepalive(w http.ResponseWriter) (*nonstreamKeepaliveWriter, func()) {
	kw := &nonstreamKeepaliveWriter{w: w}
	return kw, kw.Stop
}

func (kw *nonstreamKeepaliveWriter) Stop() {}

func (kw *nonstreamKeepaliveWriter) Committed() bool {
	return false
}

func (kw *nonstreamKeepaliveWriter) Header() http.Header {
	return kw.w.Header()
}

func (kw *nonstreamKeepaliveWriter) WriteHeader(status int) {
	kw.w.WriteHeader(status)
}

func (kw *nonstreamKeepaliveWriter) Write(p []byte) (int, error) {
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

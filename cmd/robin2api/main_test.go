package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/gateway"
)

func TestProbeHealthzSuccessAndFailure(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok","service":"robin2api","version":"1.2.4"}`))
	}))
	defer okSrv.Close()

	if err := probeHealthz(context.Background(), okSrv.URL+"/healthz?strict=1", 2*time.Second); err != nil {
		t.Fatalf("probeHealthz ok server failed: %v", err)
	}

	degradedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"degraded","service":"robin2api"}`))
	}))
	defer degradedSrv.Close()

	if err := probeHealthz(context.Background(), degradedSrv.URL+"/healthz?strict=1", 2*time.Second); err == nil {
		t.Fatal("expected error on 503 degraded response")
	}

	badStatusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"degraded","service":"robin2api"}`))
	}))
	defer badStatusSrv.Close()

	if err := probeHealthz(context.Background(), badStatusSrv.URL+"/healthz", 2*time.Second); err == nil {
		t.Fatal("expected error when status != ok")
	}
}

func TestFormatVersionLineIncludesBuildMetadata(t *testing.T) {
	prevCommit, prevTime := gateway.BuildCommit, gateway.BuildTime
	defer func() {
		gateway.BuildCommit = prevCommit
		gateway.BuildTime = prevTime
	}()

	gateway.BuildCommit = "abc1234"
	gateway.BuildTime = "2026-12-24T16:00:00Z"
	line := formatVersionLine()
	if !strings.Contains(line, "v"+gateway.Version) || !strings.Contains(line, "commit=abc1234") || !strings.Contains(line, "built=2026-12-24T16:00:00Z") {
		t.Fatalf("unexpected version line: %q", line)
	}
}

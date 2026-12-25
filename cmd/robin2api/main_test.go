package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProbeHealthzSuccessAndDegraded(t *testing.T) {
	// 即便环境中存在不可达代理，healthcheck 仍直连本机回环。
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"1.3.0"}`))
	}))
	defer okSrv.Close()
	if err := probeHealthz(context.Background(), okSrv.URL+"/healthz?strict=1", 2*time.Second); err != nil {
		t.Fatalf("expected healthy probe to succeed, got %v", err)
	}

	degSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"degraded","ready_accounts":0}`))
	}))
	defer degSrv.Close()
	err := probeHealthz(context.Background(), degSrv.URL+"/healthz?strict=1", 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected 503 failure on degraded healthz, got %v", err)
	}
}

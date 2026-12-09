package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIsGatewayAlive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	if !isGatewayAlive(srv.URL) {
		t.Fatal("expected live gateway healthz to return true")
	}
	if isGatewayAlive("http://127.0.0.1:1") {
		t.Fatal("expected closed port to return false")
	}
}

func TestRunLoginOfflinePrintsAuthURLAndCancelsCleanly(t *testing.T) {
	// 指定不可达端口以确保稳定进入离线登录分支，并注入测试用 OAuth Client ID。
	t.Setenv("ROBIN_PORT", "1")
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-cli-client.apps.googleusercontent.com")
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()

	var out bytes.Buffer
	err := RunLogin(ctx, []string{"--data-dir", t.TempDir()}, strings.NewReader(""), &out)
	if err == nil {
		t.Fatal("expected cancellation error when stdin has no callback")
	}
	printed := out.String()
	if !strings.Contains(printed, "https://accounts.google.com/o/oauth2/auth") {
		t.Fatalf("expected Google OAuth URL in CLI output, got:\n%s", printed)
	}
	if !strings.Contains(printed, "code_challenge=") {
		t.Fatalf("expected PKCE code_challenge in CLI output, got:\n%s", printed)
	}
}

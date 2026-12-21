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

func TestRunLiveLoginAcceptsConsoleSessionCookie(t *testing.T) {
	const testPass = "cli-test-pass"
	const testCSRF = "csrf-token-123"
	const cookieName = "robin2api_console_sid"
	const cookieVal = "sid-test-value"

	loggedOut := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/console/auth/login":
			http.SetCookie(w, &http.Cookie{
				Name:     cookieName,
				Value:    cookieVal,
				Path:     "/",
				HttpOnly: true,
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"authenticated":true,"csrf_token":"` + testCSRF + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/console/accounts/oauth/begin":
			c, err := r.Cookie(cookieName)
			if err != nil || c.Value != cookieVal || r.Header.Get("X-CSRF-Token") != testCSRF {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"flow_id":"flow_1","authorization_url":"https://accounts.google.com/o/oauth2/auth","redirect_uri":"http://127.0.0.1:8080"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/console/accounts/oauth/flow_1/callback":
			c, err := r.Cookie(cookieName)
			if err != nil || c.Value != cookieVal || r.Header.Get("X-CSRF-Token") != testCSRF {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"completed","account":{"id":"acc_1","email":"demo@example.test"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/console/auth/logout":
			loggedOut = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("ROBIN_ADMIN_PASSWORD", testPass)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var out bytes.Buffer
	err := RunLogin(ctx, []string{"--url", srv.URL}, strings.NewReader("http://127.0.0.1:8080/?state=s&code=c\n"), &out)
	if err != nil {
		t.Fatalf("RunLogin live mode failed: %v\noutput:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "demo@example.test") {
		t.Fatalf("expected signed-in email in output, got:\n%s", out.String())
	}
	if !loggedOut {
		t.Fatal("expected live login flow to call logout on exit")
	}
}

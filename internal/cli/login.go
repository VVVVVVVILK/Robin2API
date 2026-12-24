package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

// RunLogin 执行 `robin2api login` 交互式登录流程。
// 若检测到本地或目标网关正在运行，则通过管理接口在线接入；否则直接离线写入本地存储。
func RunLogin(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stdout)
	acceptTerms := fs.Bool("accept-terms", true, "Automatically accept Google Gemini main terms after login")
	gatewayURL := fs.String("url", "", "Target running gateway origin (e.g. http://127.0.0.1:8787)")
	dataDir := fs.String("data-dir", envOrDefault("ROBIN_DATA_DIR", "./data"), "State directory for offline mode")
	proxyURL := fs.String("proxy", envOrDefault("ROBIN_PROXY", ""), "Optional outbound proxy URL")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	targetOrigin := strings.TrimRight(strings.TrimSpace(*gatewayURL), "/")
	if targetOrigin == "" {
		host := envOrDefault("ROBIN_HOST", "127.0.0.1")
		port := envOrDefault("ROBIN_PORT", "8787")
		if host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		targetOrigin = fmt.Sprintf("http://%s:%s", host, port)
	}

	// Probe whether a live gateway is listening on targetOrigin.
	if isGatewayAlive(targetOrigin) {
		fmt.Fprintf(stdout, "[robin2api] Detected running gateway at %s (live mode)\n", targetOrigin)
		return runLiveLogin(ctx, targetOrigin, *acceptTerms, stdin, stdout)
	}
	if strings.TrimSpace(*gatewayURL) != "" {
		return fmt.Errorf("gateway at %s is not reachable", targetOrigin)
	}

	fmt.Fprintf(stdout, "[robin2api] No live gateway detected; starting offline Google OAuth PKCE flow...\n")
	return runOfflineLogin(ctx, *dataDir, *proxyURL, *acceptTerms, stdin, stdout)
}

func isGatewayAlive(origin string) bool {
	c := &http.Client{Timeout: 1200 * time.Millisecond}
	resp, err := c.Get(origin + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func runOfflineLogin(ctx context.Context, dataDir, proxyURL string, acceptTerms bool, stdin io.Reader, stdout io.Writer) error {
	st, err := store.Open(dataDir, os.Getenv("ROBIN_ADMIN_PASSWORD"))
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	cfg := st.Settings()
	if proxyURL == "" {
		proxyURL = cfg.OutboundProxy
	}
	dialer := proxy.NewDialer(proxyURL)
	defer dialer.CloseAll()
	httpClient := dialer.NewHTTPClient(15*time.Second, nil)

	flow, err := oauth.StartManualFlow(ctx, oauth.Config{
		ClientID:     cfg.OAuthClientID,
		ClientSecret: cfg.OAuthClientSecret,
		ForceConsent: true,
		Timeout:      15 * time.Minute,
		HTTPClient:   httpClient,
	})
	if err != nil {
		return err
	}
	defer flow.Close("ROBIN_CLI_ABORTED")

	fmt.Fprintf(stdout, "\nStep 1: Open this Google OAuth URL in your browser:\n\n  %s\n\n", flow.AuthorizationURL)
	fmt.Fprintf(stdout, "Step 2: After signing in, copy the final browser address bar URL (%s/?state=...&code=...) and paste it below:\n> ", flow.RedirectURI)

	lineCh := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(stdin)
		for sc.Scan() {
			lineCh <- strings.TrimSpace(sc.Text())
		}
		close(lineCh)
	}()

	doneCh := make(chan struct {
		toks *oauth.TokenSet
		err  error
	}, 1)
	go func() {
		toks, err := flow.Wait(ctx)
		doneCh <- struct {
			toks *oauth.TokenSet
			err  error
		}{toks, err}
	}()

	var tokens *oauth.TokenSet
loop:
	for {
		select {
		case res := <-doneCh:
			if res.err != nil {
				return res.err
			}
			tokens = res.toks
			break loop
		case line, ok := <-lineCh:
			if !ok {
				// 标准输入已关闭，继续等待授权流程结束或上下文取消。
				lineCh = nil
				continue
			}
			if line == "" {
				continue
			}
			toks, err := flow.CompleteCallbackURL(line)
			if err != nil {
				fmt.Fprintf(stdout, "[robin2api] Callback error: %v\nPlease paste a valid redirect URL:\n> ", err)
				continue
			}
			tokens = toks
			break loop
		case <-ctx.Done():
			return errors.New("login cancelled")
		}
	}

	ident, err := oauth.FetchAccountIdentity(ctx, oauth.Config{HTTPClient: httpClient}, tokens.AccessToken)
	if err != nil {
		return fmt.Errorf("fetch Google identity: %w", err)
	}
	rpc := &oauth.RobinRPCClient{HTTPClient: httpClient}
	var terms oauth.TermsInfo
	if acceptTerms {
		terms, _ = rpc.AcceptMainTerms(ctx, tokens.AccessToken, "en")
	}
	sub, _ := rpc.FetchSubscription(ctx, tokens.AccessToken)
	quota, _ := rpc.FetchUsageInfo(ctx, tokens.AccessToken)

	saved, err := st.UpsertAccount(&store.AccountRecord{
		Email:        ident.Email,
		Subject:      ident.Subject,
		Label:        ident.Name,
		Enabled:      true,
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		ExpiresAt:    tokens.ExpiresAt,
		Subscription: sub,
		Terms:        terms,
		Quota:        quota,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\n[robin2api] Signed in successfully!\n  Account: %s (%s)\n  Tier:    %s\n  Terms:   %s\n",
		saved.Email, saved.ID, saved.Subscription.Tier, saved.Terms.Status)
	return nil
}

func runLiveLogin(ctx context.Context, origin string, acceptTerms bool, stdin io.Reader, stdout io.Writer) error {
	sc := bufio.NewScanner(stdin)
	pass := strings.TrimSpace(os.Getenv("ROBIN_ADMIN_PASSWORD"))
	if pass == "" {
		fmt.Fprint(stdout, "Gateway admin password: ")
		if !sc.Scan() {
			return errors.New("admin password required")
		}
		pass = strings.TrimSpace(sc.Text())
	}

	client := &http.Client{Timeout: 15 * time.Second}
	loginBody, _ := json.Marshal(map[string]string{"password": pass})
	resp, err := client.Post(origin+"/api/console/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("admin authentication failed (HTTP %d)", resp.StatusCode)
	}
	var loginRes struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loginRes)
	var sessionCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "robin2api_console_sid" || c.Name == "robin_admin_session" {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || loginRes.CSRFToken == "" {
		return errors.New("gateway did not return admin session cookie")
	}

	doAdmin := func(method, path string, payload any) (int, []byte, error) {
		var bodyReader io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			bodyReader = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, origin+path, bodyReader)
		if err != nil {
			return 0, nil, err
		}
		req.AddCookie(sessionCookie)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if method != http.MethodGet {
			req.Header.Set("X-CSRF-Token", loginRes.CSRFToken)
		}
		r, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer r.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		return r.StatusCode, raw, nil
	}
	defer func() {
		_, _, _ = doAdmin(http.MethodPost, "/api/console/auth/logout", nil)
	}()

	stCode, raw, err := doAdmin(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{
		"accept_terms": acceptTerms,
	})
	if err != nil || stCode != http.StatusOK {
		return fmt.Errorf("failed to start OAuth flow (HTTP %d): %s", stCode, string(raw))
	}
	var startRes struct {
		FlowID           string `json:"flow_id"`
		AuthorizationURL string `json:"authorization_url"`
		RedirectURI      string `json:"redirect_uri"`
	}
	_ = json.Unmarshal(raw, &startRes)

	fmt.Fprintf(stdout, "\nOpen this Google OAuth URL in your browser:\n\n  %s\n\n", startRes.AuthorizationURL)
	fmt.Fprintf(stdout, "Waiting for loopback callback on %s or paste redirect URL below:\n> ", startRes.RedirectURI)

	lineCh := make(chan string, 4)
	go func() {
		for sc.Scan() {
			lineCh <- strings.TrimSpace(sc.Text())
		}
		close(lineCh)
	}()

	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_, _, _ = doAdmin(http.MethodDelete, "/api/console/accounts/oauth/"+startRes.FlowID, nil)
			return errors.New("login cancelled")
		case <-ticker.C:
			code, body, err := doAdmin(http.MethodGet, "/api/console/accounts/oauth/"+startRes.FlowID, nil)
			if err != nil || code != http.StatusOK {
				continue
			}
			var poll struct {
				Status    string `json:"status"`
				ErrorCode string `json:"error_code"`
				Account   *struct {
					ID    string `json:"id"`
					Email string `json:"email"`
				} `json:"account"`
			}
			_ = json.Unmarshal(body, &poll)
			if poll.Status == "completed" {
				email := ""
				if poll.Account != nil {
					email = poll.Account.Email
				}
				fmt.Fprintf(stdout, "\n[robin2api] Live gateway sign-in completed: %s\n", email)
				return nil
			}
			if poll.Status == "failed" {
				return fmt.Errorf("OAuth failed: %s", poll.ErrorCode)
			}
		case line, ok := <-lineCh:
			if !ok {
				lineCh = nil
				continue
			}
			if line == "" {
				continue
			}
			code, body, err := doAdmin(http.MethodPost, "/api/console/accounts/oauth/"+startRes.FlowID+"/callback", map[string]string{
				"callback_url": line,
			})
			if err != nil {
				fmt.Fprintf(stdout, "[robin2api] Submit failed: %v\n> ", err)
				continue
			}
			if code == http.StatusOK || code == http.StatusAccepted {
				var cbRes struct {
					Status  string `json:"status"`
					Account *struct {
						Email string `json:"email"`
					} `json:"account"`
				}
				_ = json.Unmarshal(body, &cbRes)
				if cbRes.Status == "completed" {
					email := ""
					if cbRes.Account != nil {
						email = cbRes.Account.Email
					}
					fmt.Fprintf(stdout, "\n[robin2api] Manual callback sign-in completed: %s\n", email)
					return nil
				}
				continue
			}
			fmt.Fprintf(stdout, "[robin2api] Callback rejected (HTTP %d): %s\nTry pasting again:\n> ", code, string(body))
		}
	}
}

func envOrDefault(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

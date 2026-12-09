package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	DefaultClientID        = "839509190550-l232s7lupkp6f57818eshd7u4sl4920h.apps.googleusercontent.com"
	DefaultClientSecret    = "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"
	GoogleAuthEndpoint     = "https://accounts.google.com/o/oauth2/auth"
	GoogleNativeTokenURL   = "https://www.googleapis.com/oauth2/v4/token"
	GoogleStdTokenURL      = "https://oauth2.googleapis.com/token"
	GoogleUserInfoEndpoint = "https://www.googleapis.com/oauth2/v3/userinfo"
)

type oauthFileConfig struct {
	OAuthClientID     string `json:"oauth_client_id"`
	OAuthClientSecret string `json:"oauth_client_secret"`
	ClientID          string `json:"client_id"`
	ClientSecret      string `json:"client_secret"`
}

// loadOAuthFromConfigFile 尝试从配置文件读取 OAuth 客户端凭据。
func loadOAuthFromConfigFile() (string, string) {
	candidates := []string{}
	if custom := strings.TrimSpace(os.Getenv("ROBIN_CONFIG_FILE")); custom != "" {
		candidates = append(candidates, custom)
	}
	if dataDir := strings.TrimSpace(os.Getenv("ROBIN_DATA_DIR")); dataDir != "" {
		candidates = append(candidates, strings.TrimRight(dataDir, `/\`)+string(os.PathSeparator)+"config.json")
	}
	candidates = append(candidates, "config.json", "data"+string(os.PathSeparator)+"config.json")

	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var fc oauthFileConfig
		if json.Unmarshal(raw, &fc) != nil {
			continue
		}
		cid := strings.TrimSpace(fc.OAuthClientID)
		if cid == "" {
			cid = strings.TrimSpace(fc.ClientID)
		}
		csec := strings.TrimSpace(fc.OAuthClientSecret)
		if csec == "" {
			csec = strings.TrimSpace(fc.ClientSecret)
		}
		if cid != "" || csec != "" {
			return cid, csec
		}
	}
	return "", ""
}

// ResolveOAuthClient 按优先级解析 OAuth 凭据：显式参数 > 环境变量 > config.json > 内置默认值。
func ResolveOAuthClient(cfg *Config) {
	if cfg == nil {
		return
	}
	if strings.TrimSpace(cfg.ClientID) == "" {
		if envID := strings.TrimSpace(os.Getenv("ROBIN_OAUTH_CLIENT_ID")); envID != "" {
			cfg.ClientID = envID
		}
	}
	if strings.TrimSpace(cfg.ClientSecret) == "" {
		if envSec := strings.TrimSpace(os.Getenv("ROBIN_OAUTH_CLIENT_SECRET")); envSec != "" {
			cfg.ClientSecret = envSec
		}
	}
	if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
		fileID, fileSec := loadOAuthFromConfigFile()
		if strings.TrimSpace(cfg.ClientID) == "" && fileID != "" {
			cfg.ClientID = fileID
		}
		if strings.TrimSpace(cfg.ClientSecret) == "" && fileSec != "" {
			cfg.ClientSecret = fileSec
		}
	}
	if strings.TrimSpace(cfg.ClientID) == "" {
		cfg.ClientID = DefaultClientID
	}
	if strings.TrimSpace(cfg.ClientSecret) == "" && strings.TrimSpace(cfg.ClientID) == DefaultClientID {
		cfg.ClientSecret = DefaultClientSecret
	}
}

// DefaultScopes 为 Google 上游接口所需的 OAuth 权限范围。
var DefaultScopes = []string{
	"openid",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/assistant",
	"https://www.googleapis.com/auth/client_channel",
	"https://www.googleapis.com/auth/gemini",
	"https://www.googleapis.com/auth/calendar",
	"https://www.googleapis.com/auth/drive",
	"https://www.googleapis.com/auth/photos.image.readonly",
	"https://www.googleapis.com/auth/photospicker.mediaitems.readonly",
	"https://www.googleapis.com/auth/oauth_integrations",
	"https://www.googleapis.com/auth/experimentsandconfigs",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/supportcontent",
	"https://www.googleapis.com/auth/mobile_user_preferences",
	"https://www.googleapis.com/auth/notifications",
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/aicode",
}

// FlowError 表示标准化的 OAuth 流程错误。
type FlowError struct {
	Code    string
	Message string
	Status  int
}

func (e *FlowError) Error() string {
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

func flowErr(code, msg string, status int) *FlowError {
	return &FlowError{Code: code, Message: msg, Status: status}
}

// TokenSet 保存 Google OAuth 令牌交换或刷新结果。
type TokenSet struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	ExpiresInSeconds int64  `json:"expires_in_seconds"`
	ExpiresAt        int64  `json:"expires_at_ms"`
	Scope            string `json:"scope,omitempty"`
}

// AccountIdentity 保存已校验的 Google 账号身份信息。
type AccountIdentity struct {
	Email   string `json:"email"`
	Subject string `json:"subject"`
	Name    string `json:"name,omitempty"`
}

// Config 定义 PKCE OAuth 授权流程参数。
type Config struct {
	ClientID       string
	ClientSecret   string
	Scopes         []string
	RedirectHost   string
	Port           int
	NativeLoopback bool
	ForceConsent   bool
	Timeout        time.Duration
	TokenURL       string       // 测试用令牌端点覆盖
	UserInfoURL    string       // 测试用身份端点覆盖
	HTTPClient     *http.Client // 支持代理的 HTTP 客户端
}

// LoopbackFlow 管理手动粘贴回调模式的 PKCE OAuth 授权会话。
type LoopbackFlow struct {
	AuthorizationURL string
	RedirectURI      string
	State            string

	cfg      Config
	verifier string
	ctx      context.Context
	cancel   context.CancelFunc

	mu       sync.Mutex
	used     bool
	finished bool
	result   *TokenSet
	err      error
	doneCh   chan struct{}
}

func randomBase64URL(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// StartManualFlow 创建纯手动粘贴回调的 PKCE OAuth 会话（不监听本地端口）。
func StartManualFlow(parentCtx context.Context, cfg Config) (*LoopbackFlow, error) {
	cfg.NativeLoopback = true
	if cfg.Port <= 0 {
		cfg.Port = 18765
	}
	return StartLoopbackFlow(parentCtx, cfg)
}

// StartLoopbackFlow 初始化 PKCE 会话并生成授权链接，授权后通过 CompleteCallbackURL 完成换取。
func StartLoopbackFlow(parentCtx context.Context, cfg Config) (*LoopbackFlow, error) {
	ResolveOAuthClient(&cfg)
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, flowErr("ROBIN_OAUTH_CLIENT_REQUIRED", "未配置 Google OAuth Client ID，请设置 ROBIN_OAUTH_CLIENT_ID 或在 config.json 中填写 oauth_client_id", http.StatusBadRequest)
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = DefaultScopes
	}
	if cfg.RedirectHost == "" {
		cfg.RedirectHost = "127.0.0.1"
	}
	if cfg.Port <= 0 {
		cfg.Port = 18765
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}

	verifier, err := randomBase64URL(32)
	if err != nil {
		return nil, err
	}
	state, err := randomBase64URL(32)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	redirectURI := fmt.Sprintf("http://%s:%d/oauth/callback", cfg.RedirectHost, cfg.Port)
	if cfg.NativeLoopback {
		redirectURI = fmt.Sprintf("http://%s:%d", cfg.RedirectHost, cfg.Port)
	}

	q := url.Values{}
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(cfg.Scopes, " "))
	q.Set("access_type", "offline")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if cfg.ForceConsent {
		q.Set("prompt", "consent")
	}
	authURL := GoogleAuthEndpoint + "?" + q.Encode()

	ctx, cancel := context.WithTimeout(parentCtx, cfg.Timeout)
	flow := &LoopbackFlow{
		AuthorizationURL: authURL,
		RedirectURI:      redirectURI,
		State:            state,
		cfg:              cfg,
		verifier:         verifier,
		ctx:              ctx,
		cancel:           cancel,
		doneCh:           make(chan struct{}),
	}

	go func() {
		<-ctx.Done()
		flow.Close("ROBIN_OAUTH_EXPIRED")
	}()

	return flow, nil
}

// CompleteCallbackURL 解析用户粘贴的回调链接或查询串并完成令牌交换。
func (f *LoopbackFlow) CompleteCallbackURL(rawInput string) (*TokenSet, error) {
	raw := strings.TrimSpace(rawInput)
	if raw == "" || len(raw) > 4096 {
		return nil, flowErr("ROBIN_CALLBACK_INVALID", "回调链接为空或过长", http.StatusBadRequest)
	}
	var parsed *url.URL
	var err error
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		parsed, err = url.Parse(raw)
	} else {
		qStr := raw
		if idx := strings.IndexByte(raw, '?'); idx >= 0 {
			qStr = raw[idx+1:]
		}
		parsed, err = url.Parse("http://127.0.0.1/?" + strings.TrimPrefix(qStr, "?"))
	}
	if err != nil {
		return nil, flowErr("ROBIN_CALLBACK_INVALID", "回调链接格式无效", http.StatusBadRequest)
	}
	return f.completeFromQuery(parsed.Query())
}

func (f *LoopbackFlow) completeFromQuery(q url.Values) (*TokenSet, error) {
	f.mu.Lock()
	if f.used {
		f.mu.Unlock()
		return nil, flowErr("ROBIN_OAUTH_SESSION_CONSUMED", "授权会话已完成或已关闭", http.StatusConflict)
	}
	if !constantTimeEqual(q.Get("state"), f.State) {
		f.mu.Unlock()
		return nil, flowErr("ROBIN_OAUTH_STATE_MISMATCH", "state 参数与当前授权会话不匹配", http.StatusBadRequest)
	}
	if q.Has("error") {
		f.used = true
		err := flowErr("ROBIN_OAUTH_USER_DENIED", "用户取消了 Google 授权", http.StatusBadRequest)
		f.finishLocked(nil, err)
		f.mu.Unlock()
		return nil, err
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		f.mu.Unlock()
		return nil, flowErr("ROBIN_CALLBACK_INVALID", "回调链接缺少 code 参数", http.StatusBadRequest)
	}
	f.used = true
	f.mu.Unlock()

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", f.cfg.ClientID)
	form.Set("redirect_uri", f.RedirectURI)
	form.Set("code", code)
	form.Set("code_verifier", f.verifier)
	if f.cfg.ClientSecret != "" {
		form.Set("client_secret", f.cfg.ClientSecret)
	}

	tokens, err := exchangeToken(f.ctx, f.cfg, form)
	f.mu.Lock()
	f.finishLocked(tokens, err)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return tokens, nil
}

// Wait 阻塞等待授权会话完成、超时或取消。
func (f *LoopbackFlow) Wait(ctx context.Context) (*TokenSet, error) {
	select {
	case <-f.doneCh:
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.result, f.err
	case <-ctx.Done():
		f.Close("ROBIN_OAUTH_CANCELLED")
		return nil, flowErr("ROBIN_OAUTH_CANCELLED", "授权流程已取消", 499)
	}
}

// Close 关闭未完成的授权会话并释放上下文。
func (f *LoopbackFlow) Close(code string) {
	if code == "" {
		code = "ROBIN_OAUTH_SESSION_CLOSED"
	}
	f.mu.Lock()
	if !f.finished {
		f.used = true
		f.finishLocked(nil, flowErr(code, "授权流程已关闭", http.StatusRequestTimeout))
	}
	f.mu.Unlock()
}

func (f *LoopbackFlow) finishLocked(tokens *TokenSet, err error) {
	if f.finished {
		return
	}
	f.finished = true
	f.result = tokens
	f.err = err
	close(f.doneCh)
	f.cancel()
}

// RefreshAccessToken 使用 refresh_token 刷新 Google 访问令牌。
func RefreshAccessToken(ctx context.Context, cfg Config, refreshToken string) (*TokenSet, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, flowErr("ROBIN_AUTH_EXPIRED", "缺少 refresh_token", http.StatusUnauthorized)
	}
	ResolveOAuthClient(&cfg)
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, flowErr("ROBIN_OAUTH_CLIENT_REQUIRED", "未配置 Google OAuth Client ID，请设置 ROBIN_OAUTH_CLIENT_ID 或在 config.json 中填写 oauth_client_id", http.StatusBadRequest)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", cfg.ClientID)
	form.Set("refresh_token", refreshToken)
	if cfg.ClientSecret != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}
	return exchangeToken(ctx, cfg, form)
}

func exchangeToken(ctx context.Context, cfg Config, form url.Values) (*TokenSet, error) {
	endpoint := cfg.TokenURL
	if endpoint == "" {
		if cfg.NativeLoopback {
			endpoint = GoogleNativeTokenURL
		} else {
			endpoint = GoogleStdTokenURL
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, flowErr("ROBIN_OAUTH_EXCHANGE_FAIL", err.Error(), http.StatusBadGateway)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, flowErr("ROBIN_OAUTH_EXCHANGE_FAIL", fmt.Sprintf("无法连接 Google 令牌接口（请检查代理或网络）：%v", err), http.StatusBadGateway)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, flowErr("ROBIN_OAUTH_EXCHANGE_FAIL", "读取令牌响应失败", http.StatusBadGateway)
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, flowErr("ROBIN_OAUTH_EXCHANGE_FAIL", fmt.Sprintf("令牌响应 JSON 无效 (HTTP %d)", resp.StatusCode), http.StatusBadGateway)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || payload.AccessToken == "" {
		code := "ROBIN_OAUTH_DENIED"
		switch payload.Error {
		case "invalid_grant", "invalid_client", "unauthorized_client", "invalid_scope", "access_denied":
			code = payload.Error
		}
		return nil, flowErr(code, fmt.Sprintf("OAuth 令牌交换被拒绝 (HTTP %d)", resp.StatusCode), http.StatusBadRequest)
	}
	expSec := payload.ExpiresIn
	if expSec <= 0 {
		expSec = 3600
	}
	return &TokenSet{
		AccessToken:      payload.AccessToken,
		RefreshToken:     payload.RefreshToken,
		ExpiresInSeconds: expSec,
		ExpiresAt:        time.Now().Add(time.Duration(expSec) * time.Second).UnixMilli(),
		Scope:            payload.Scope,
	}, nil
}

var (
	validEmailRE = regexp.MustCompile(`^[^\s@\x00-\x1f\x7f]+@[^\s@\x00-\x1f\x7f]+\.[^\s@\x00-\x1f\x7f]+$`)
	validSubRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
)

// FetchAccountIdentity 查询并校验 Google 账号的邮箱与主体 ID。
func FetchAccountIdentity(ctx context.Context, cfg Config, accessToken string) (*AccountIdentity, error) {
	if accessToken == "" || strings.ContainsAny(accessToken, "\r\n") {
		return nil, flowErr("ROBIN_IDENTITY_FETCH_FAIL", "缺少访问令牌", http.StatusBadGateway)
	}
	endpoint := cfg.UserInfoURL
	if endpoint == "" {
		endpoint = GoogleUserInfoEndpoint
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, flowErr("ROBIN_IDENTITY_FETCH_FAIL", err.Error(), http.StatusBadGateway)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := client.Do(req)
	if err != nil {
		return nil, flowErr("ROBIN_IDENTITY_FETCH_FAIL", "用户信息请求失败", http.StatusBadGateway)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, flowErr("ROBIN_IDENTITY_FETCH_FAIL", fmt.Sprintf("userinfo HTTP %d", resp.StatusCode), http.StatusBadGateway)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if err != nil {
		return nil, flowErr("ROBIN_IDENTITY_FETCH_FAIL", "读取用户信息失败", http.StatusBadGateway)
	}
	var data struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Sub           string `json:"sub"`
		Name          string `json:"name"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, flowErr("ROBIN_IDENTITY_FETCH_FAIL", "解析用户信息失败", http.StatusBadGateway)
	}
	if !data.EmailVerified || len(data.Email) > 254 || !validEmailRE.MatchString(data.Email) || !validSubRE.MatchString(data.Sub) {
		return nil, flowErr("ROBIN_EMAIL_UNVERIFIED", "Google 账号需要已验证的邮箱", http.StatusBadGateway)
	}
	return &AccountIdentity{
		Email:   data.Email,
		Subject: data.Sub,
		Name:    data.Name,
	}, nil
}

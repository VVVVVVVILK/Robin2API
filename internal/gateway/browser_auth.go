package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/vilk/robin2api/internal/browserid"
	"github.com/vilk/robin2api/internal/camoufoxnative"
	"github.com/vilk/robin2api/internal/egress"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
)

// 在服务器上的浏览器里完成 Google 授权。这个浏览器使用为该账号选定的指纹（可以就是 AIStudio2API 为同一个
// 谷歌账号保存的那一份）和这个账号的出口，所以 Google 在授权这一步看到的设备和网络与之后使用的相同。
// 管理页面的远程窗口显示它的画面并转发操作；页面跳回回调地址后自动完成，不用再复制粘贴地址。
// 原来的「生成授权链接 + 粘贴回调地址」方式保留不变。
const (
	browserStageStarting  = "starting"  // 浏览器正在启动
	browserStageWaiting   = "waiting"   // 授权页已打开，等操作者在远程窗口里登录并同意
	browserStageFinishing = "finishing" // 已跳回回调地址，正在换取凭据
	browserStageDone      = "done"
	browserStageFailed    = "failed"

	browserOpenTimeout = 90 * time.Second // 启动浏览器并建立会话
	browserWaitTimeout = 15 * time.Minute // 等操作者完成登录与同意，与授权会话本身的期限一致
	browserFinishWait  = 40 * time.Second // 换取凭据并入池
	browserDoneLinger  = 6 * time.Second  // 完成后让远程窗口停留片刻显示结果

	browserSessionCheck = 10 * time.Second // 远程窗口连接期间复查管理台登录是否仍然有效
	browserExpiryMargin = 5 * time.Second  // 等待登录的期限比授权会话自身的期限提前结束的量
)

// browserRun 记录一次进行中的服务器浏览器授权
type browserRun struct {
	view *camoufoxnative.LiveView
	done chan struct{} // 关闭时通知浏览器会话立即结束
	once sync.Once

	mu      sync.Mutex
	stage   string
	message string
}

func newBrowserRun() *browserRun {
	run := &browserRun{view: camoufoxnative.NewLiveView(), done: make(chan struct{})}
	run.view.SetStatus(browserStageStarting, "")
	return run
}

// stop 结束这次授权的浏览器会话；重复调用没有效果
func (run *browserRun) stop() {
	run.once.Do(func() { close(run.done) })
}

func (run *browserRun) stopped() bool {
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}

func (run *browserRun) setStage(stage, message string) {
	run.mu.Lock()
	run.stage, run.message = stage, message
	run.mu.Unlock()
	// The window shows the failure reason next to the picture; other stages carry their progress text.
	run.view.SetStatus(stage, map[bool]string{true: message}[stage == browserStageFailed])
}

func (run *browserRun) snapshot() (string, string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.stage, run.message
}

// browserStatus 说明服务器浏览器能不能用于授权
type browserStatus struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

// consoleError 是管理台接口直接返回给页面的错误
type consoleError struct {
	Status  int
	Code    string
	Message string
}

func (e *consoleError) Error() string { return e.Message }

func consoleErr(status int, code, message string) error {
	return &consoleError{Status: status, Code: code, Message: message}
}

// writeConsoleError 按管理台的格式写出错误；不是管理台错误时交给原有的错误处理
func (s *Server) writeConsoleError(w http.ResponseWriter, err error) {
	var ce *consoleError
	if errors.As(err, &ce) {
		writeJSON(w, ce.Status, map[string]any{"error": map[string]any{"code": ce.Code, "message": ce.Message}})
		return
	}
	writeTurnError(w, err)
}

// browserAvailability 报告服务器浏览器是否已配置且可以执行
func (s *Server) browserAvailability() browserStatus {
	path := strings.TrimSpace(s.CamoufoxPath)
	if path == "" {
		return browserStatus{Reason: "服务器上还没有配置用于授权的浏览器"}
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || (runtime.GOOS != "windows" && info.Mode()&0o111 == 0) {
		s.logWarn("OAuth", "服务器浏览器不可用: %s", path)
		return browserStatus{Reason: "服务器上的浏览器程序不可用"}
	}
	return browserStatus{Ready: true}
}

// resolveAccountProxy 规范化表单里的账号代理地址。给已有账号重新授权时，表单显示的是打码后的地址，把它原样
// 送回或留空都表示这个账号继续用它原来的出口（打码的文字既不能拿去连接，也不能存回账号）。
func (s *Server) resolveAccountProxy(proxyText, targetID string) (string, error) {
	accountProxy, err := proxy.NormalizeURL(proxyText)
	if err != nil {
		return "", consoleErr(http.StatusBadRequest, "ROBIN_ACCOUNT_PROXY_INVALID", "账号代理地址无效："+err.Error())
	}
	targetID = strings.TrimSpace(targetID)
	if targetID != "" && accountProxy != "" {
		if existing, ok := s.Engine.Store.GetAccount(targetID); ok && accountProxy == proxy.MaskURL(existing.Proxy) {
			accountProxy = existing.Proxy
		}
	}
	return accountProxy, nil
}

// accountExit 返回这次授权使用的出口：resolveAccountProxy 的结果；给已有账号重新授权而它为空时，取这个账号自己保存的
// 代理。服务器上的浏览器必须从账号以后访问 Google 的同一个网络登录，不能因为表单留空就落到全局出口上。
func (s *Server) accountExit(accountProxy, targetID string) string {
	if accountProxy == "" && targetID != "" {
		if existing, ok := s.Engine.Store.GetAccount(targetID); ok {
			accountProxy = strings.TrimSpace(existing.Proxy)
		}
	}
	return accountProxy
}

// sessionAlive 报告管理台登录 cookie 此刻是否仍然有效（退出登录或过期后为否）
func (s *Server) sessionAlive(cookie *http.Cookie) bool {
	if cookie == nil || cookie.Value == "" {
		return false
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	sess, ok := s.sessions[cookie.Value]
	return ok && time.Now().Before(sess.ExpiresAt)
}

// runningBrowserFlow 描述正在进行的服务器浏览器授权：管理页面刷新后据此重新接上它的窗口；没有时返回 nil
func (s *Server) runningBrowserFlow() map[string]any {
	s.browserMu.Lock()
	flowID := s.browserBusy
	s.browserMu.Unlock()
	if flowID == "" || flowID == "starting" {
		return nil
	}
	s.flowMu.Lock()
	mf := s.flows[flowID]
	s.flowMu.Unlock()
	if mf == nil {
		return nil
	}
	mf.mu.Lock()
	run := mf.browser
	mf.mu.Unlock()
	stage, message := browserStageStarting, ""
	if run != nil {
		stage, message = run.snapshot()
	}
	if stage == "" {
		stage = browserStageStarting
	}
	return map[string]any{"flow_id": flowID, "status": stage, "message": message}
}

// probeAccountProxy 在开始授权之前确认账号代理能连到 Google，错误在此时报告，而不是等到授权之后
func (s *Server) probeAccountProxy(ctx context.Context, accountProxy string) error {
	if accountProxy == "" {
		return nil
	}
	client, _, err := s.Engine.EgressFor(accountProxy)
	if err != nil {
		return err
	}
	probeURL := s.ProxyTestURL
	if probeURL == "" {
		probeURL = "https://www.googleapis.com/generate_204"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	probeReq, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
	var probeResp *http.Response
	if probeReq != nil {
		probeResp, err = client.Do(probeReq)
	}
	if probeResp != nil {
		_ = probeResp.Body.Close()
	}
	if err != nil {
		s.logWarn("Accounts", "账号代理不通 (%s): %v", proxy.MaskURL(accountProxy), err)
		return consoleErr(http.StatusBadRequest, "ROBIN_ACCOUNT_PROXY_UNREACHABLE", "账号代理连不上 Google，请先检查代理地址："+err.Error())
	}
	return nil
}

// handleFingerprints 列出可以选用的指纹，并说明服务器浏览器是否可用
func (s *Server) handleFingerprints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	ais := s.fingerprints.listAIS()
	if ais == nil {
		ais = []aisFingerprint{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"browser": s.browserAvailability(), "ais": ais, "running": s.runningBrowserFlow(), "web": s.runningWebLogin()})
}

// handleOAuthBrowserBegin 为一个账号启动服务器浏览器授权：浏览器使用选定的指纹和该账号的出口
func (s *Server) handleOAuthBrowserBegin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if status := s.browserAvailability(); !status.Ready {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": "ROBIN_BROWSER_UNAVAILABLE", "message": status.Reason}})
		return
	}
	var body struct {
		TargetAccountID string            `json:"target_account_id"`
		AcceptTerms     bool              `json:"accept_terms"`
		Proxy           string            `json:"proxy"`
		Fingerprint     fingerprintSource `json:"fingerprint"`
		// ReuseLogin 说明是否把 AIStudio2API 里同一个账号的登录状态带进服务器浏览器；不填时带上
		ReuseLogin *bool `json:"reuse_login"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8192+1))
	if err != nil || len(raw) > 8192 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_OVERFLOW"}})
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_CALLBACK_INVALID", "message": "请求 JSON 格式错误"}})
		return
	}
	targetID := strings.TrimSpace(body.TargetAccountID)
	source := fingerprintSource{Source: strings.TrimSpace(body.Fingerprint.Source), Name: strings.TrimSpace(body.Fingerprint.Name)}
	switch source.Source {
	case "", "new":
		source.Source = "new"
	case "ais":
		if source.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_REQUIRED", "message": "请选择要使用的 AIStudio2API 指纹"}})
			return
		}
	case "account":
		if targetID == "" {
			source.Source = "new"
			break
		}
		if !s.fingerprints.hasAccount(targetID) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_MISSING", "message": "这个账号还没有保存过指纹，请选择其他指纹来源"}})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_INVALID", "message": "未知的指纹来源"}})
		return
	}
	// The fingerprint is checked before an authorisation link is created, so a wrong choice costs nothing.
	if !s.fingerprints.usable(source, targetID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_MISSING", "message": "选定的指纹不可用，请刷新页面后重新选择"}})
		return
	}

	// 同一时间只运行一个授权浏览器：它占用几百 MB 内存，远程窗口也只有一个。
	s.browserMu.Lock()
	if s.browserBusy != "" {
		s.browserMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "ROBIN_BROWSER_BUSY", "message": "已有一个服务器浏览器窗口正在运行，请先完成或关闭它"}})
		return
	}
	s.browserBusy = "starting"
	s.browserMu.Unlock()
	release := func() {
		s.browserMu.Lock()
		s.browserBusy = ""
		s.browserMu.Unlock()
	}
	accountProxy, err := s.resolveAccountProxy(body.Proxy, targetID)
	if err != nil {
		release()
		s.writeConsoleError(w, err)
		return
	}
	accountProxy = s.accountExit(accountProxy, targetID)
	if err := s.probeAccountProxy(r.Context(), accountProxy); err != nil {
		release()
		s.writeConsoleError(w, err)
		return
	}
	oauthClient, _, err := s.Engine.EgressFor(accountProxy)
	if err != nil {
		release()
		writeTurnError(w, err)
		return
	}
	flow, err := s.startManagedFlow(oauthClient, targetID != "")
	if err != nil {
		release()
		s.writeOAuthStartError(w, err)
		return
	}
	mf := s.registerFlow(flow, targetID, body.AcceptTerms, accountProxy)
	if err := s.fingerprints.prepare(mf.ID, source, targetID); err != nil {
		s.fingerprints.removeWork(mf.ID)
		s.dropFlow(mf)
		release()
		s.logWarn("OAuth", "准备指纹失败 (flow=%s, source=%s): %v", mf.ID, source.Source, err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_MISSING", "message": "选定的指纹不可用，请刷新页面后重新选择"}})
		return
	}
	// With a fingerprint from AIStudio2API the login state AIStudio2API keeps for the same account can be loaded
	// into the server browser: Google then already knows the account and usually only asks for consent. Without it
	// (or when the operator unticked it) the window shows the normal sign-in page.
	loginReused := false
	if source.Source == "ais" && (body.ReuseLogin == nil || *body.ReuseLogin) {
		loaded, err := s.fingerprints.prepareLogin(mf.ID, source.Name)
		if err != nil {
			s.logWarn("OAuth", "准备 AIStudio2API 的登录状态失败，这次授权照常登录 (flow=%s): %v", mf.ID, err)
		}
		loginReused = loaded
		mf.mu.Lock()
		mf.LoginReused = loaded
		mf.mu.Unlock()
	}

	run := newBrowserRun()
	mf.mu.Lock()
	mf.Mode, mf.browser = "browser", run
	mf.mu.Unlock()
	// The browser leaves through the account's exit; an account without its own exit uses the global one.
	browserProxy := accountProxy
	if browserProxy == "" {
		browserProxy = strings.TrimSpace(s.Engine.Store.Settings().OutboundProxy)
	}
	s.browserMu.Lock()
	s.browserBusy = mf.ID
	s.browserMu.Unlock()
	go s.runBrowserAuth(mf, source, browserProxy, release)

	s.logInfo("OAuth", "已在服务器浏览器中开始 Google 授权 (flow=%s, fingerprint=%s, exit=%s, login_state=%t)", mf.ID, sourceLabel(source), proxy.MaskURL(browserProxy), loginReused)
	writeJSON(w, http.StatusOK, map[string]any{"flow_id": mf.ID, "status": browserStageStarting, "login_reused": loginReused})
}

func sourceLabel(source fingerprintSource) string {
	if source.Name != "" {
		return source.Source + ":" + source.Name
	}
	return source.Source
}

// lookupExitEnvironment 经出口查询出口所在地的语言与时区；测试时换成不联网的实现
var lookupExitEnvironment = egress.Environment

// openAuthorisationBrowser 启动授权用的服务器浏览器；测试时换成不启动浏览器的实现，用来核对交给它的参数
var openAuthorisationBrowser = browserid.Open

// fingerprintEnvironment 返回生成一套新指纹时使用的语言与时区：按浏览器出口所在地取值，与 AIStudio2API
// 添加账号时的做法相同（界面语言、字体和时区都与出口对得上）。沿用已有指纹（AIStudio2API 的，或这个账号
// 上一次的）时返回空值，指纹文件里保存的取值原样使用。查询出口失败时也返回空值：指纹取默认的 en-US 与
// UTC，并记一条日志。
func (s *Server) fingerprintEnvironment(ctx context.Context, source fingerprintSource, browserProxy string) (string, string) {
	if source.Source != "new" {
		return "", ""
	}
	exit, err := lookupExitEnvironment(ctx, browserProxy, "", "")
	if err != nil {
		s.logWarn("OAuth", "查询出口位置失败，新指纹的语言与时区使用默认值 (exit=%s): %v", proxy.MaskURL(browserProxy), err)
		return "", ""
	}
	s.logInfo("OAuth", "新指纹的语言与时区按出口位置填写 (exit=%s, locale=%s, timezone=%s)", proxy.MaskURL(browserProxy), exit.Locale, exit.Timezone)
	return exit.Locale, exit.Timezone
}

// runBrowserAuth 在服务器浏览器里打开授权链接，等到页面跳回回调地址后完成授权并保存这次使用的指纹
func (s *Server) runBrowserAuth(mf *managedOAuthFlow, source fingerprintSource, browserProxy string, release func()) {
	run := mf.browser
	defer release()
	stage := func(name, message string) {
		run.setStage(name, message)
		s.logInfo("OAuth", "服务器浏览器授权 (flow=%s): %s %s", mf.ID, name, message)
	}
	fail := func(code string, err error) {
		s.logWarn("OAuth", "服务器浏览器授权没有完成 (flow=%s, code=%s): %v", mf.ID, code, err)
		mf.mu.Lock()
		mf.Status, mf.ErrorCode, mf.ErrorMsg = "failed", code, err.Error()
		mf.mu.Unlock()
		stage(browserStageFailed, friendlyBrowserError(code, err))
	}

	openCtx, cancelOpen := context.WithCancel(context.Background())
	defer cancelOpen()
	openTimer := time.AfterFunc(browserOpenTimeout, cancelOpen)
	defer openTimer.Stop()
	// Closing the window while the browser is still starting ends the start at once.
	go func() {
		select {
		case <-run.done:
			cancelOpen()
		case <-openCtx.Done():
		}
	}()
	locale, timezone := s.fingerprintEnvironment(openCtx, source, browserProxy)
	mf.mu.Lock()
	loginReused := mf.LoginReused
	mf.mu.Unlock()
	session, err := openAuthorisationBrowser(openCtx, browserid.Options{
		ExecutablePath:   s.CamoufoxPath,
		AccountDir:       s.fingerprints.workDir(mf.ID),
		Locale:           locale,
		Timezone:         timezone,
		Proxy:            browserProxy,
		View:             run.view,
		Timeout:          browserOpenTimeout,
		LoadStorageState: loginReused,
	})
	cancelOpen()
	// Whatever happens from here on, the working copy of the fingerprint is not needed any more: an
	// authorisation that succeeds has saved its fingerprint for the account first.
	defer s.fingerprints.removeWork(mf.ID)
	if err != nil {
		if !run.stopped() {
			fail("ROBIN_BROWSER_START_FAIL", err)
		}
		return
	}
	defer session.Close()
	// The window may have been closed while the browser was still starting: the session is ended at once.
	if run.stopped() {
		_ = session.Close()
		return
	}
	// Closing the window (or shutting the service down) ends the session at once, whatever it is waiting for.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-run.done:
			_ = session.Close()
		case <-stop:
		}
	}()

	stage(browserStageWaiting, "")
	if err := session.Navigate(context.Background(), mf.Flow.AuthorizationURL); err != nil {
		if !run.stopped() {
			fail("ROBIN_BROWSER_NAVIGATE_FAIL", err)
		}
		return
	}
	// The authorisation session itself expires 15 minutes after it was created; the wait for the login ends a
	// little earlier, so a login completed at the last moment is still exchanged in time.
	remaining := browserWaitTimeout - time.Since(mf.CreatedAt) - browserExpiryMargin
	if remaining <= 0 {
		fail("ROBIN_OAUTH_EXPIRED", errors.New("授权超时，请重新开始"))
		return
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), remaining)
	address, err := session.WaitForURLMatch(waitCtx, browserid.IsCallback(mf.Flow.RedirectURI), 0)
	cancelWait()
	if err != nil {
		if run.stopped() {
			return
		}
		if errors.Is(err, browserid.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			fail("ROBIN_OAUTH_EXPIRED", errors.New("授权超时，请重新开始"))
			return
		}
		// The page or the browser itself went away (the window's page was closed, the browser crashed or the
		// account reached a Google page the browser refuses to keep driving).
		fail("ROBIN_BROWSER_CLOSED", err)
		return
	}
	stage(browserStageFinishing, "正在换取凭据…")
	toks, err := mf.Flow.CompleteCallbackURL(address)
	if err != nil {
		code := "ROBIN_OAUTH_EXCHANGE_FAIL"
		var fe *oauth.FlowError
		if errors.As(err, &fe) {
			code = fe.Code
		}
		fail(code, err)
		return
	}
	finCtx, cancelFin := context.WithTimeout(context.Background(), browserFinishWait)
	saved, code, finErr := s.finalizeOAuthTokens(finCtx, mf, toks)
	cancelFin()
	if finErr != nil {
		fail(code, finErr)
		return
	}
	// From now on this account keeps the fingerprint it was just authorised with.
	if err := s.fingerprints.promote(mf.ID, saved.ID, source); err != nil {
		s.logWarn("OAuth", "保存账号指纹失败 (account=%s): %v", saved.ID, err)
	}
	mf.mu.Lock()
	mf.Status, mf.Account = "completed", saved
	mf.mu.Unlock()
	stage(browserStageDone, "")
	noticeCtx, cancelNotice := context.WithTimeout(context.Background(), 15*time.Second)
	_ = session.Navigate(noticeCtx, browserNoticePage("授权成功", "这个 Google 账号已经加入 Robin，可以关闭这个窗口。"))
	cancelNotice()
	select {
	case <-run.done:
	case <-time.After(browserDoneLinger):
	}
	_ = session.Close()
}

// friendlyBrowserError 把技术性的失败原因换成操作者能据此行动的一句话
func friendlyBrowserError(code string, err error) string {
	switch code {
	case "ROBIN_BROWSER_START_FAIL":
		return "服务器上的浏览器没能启动：" + err.Error()
	case "ROBIN_BROWSER_NAVIGATE_FAIL":
		return "没能经这个账号的出口打开 Google 授权页，请检查出口后重试：" + err.Error()
	case "ROBIN_BROWSER_CLOSED":
		return "授权页面在完成之前被关闭或停止了响应，请重新开始：" + err.Error()
	}
	return err.Error()
}

// browserNoticePage 返回授权结束后显示在远程窗口里的说明页
func browserNoticePage(title, body string) string {
	page := "<!doctype html><html><head><meta charset=\"utf-8\"><title>" + html.EscapeString(title) + "</title></head>" +
		"<body style=\"font-family:system-ui,sans-serif;padding:48px;color:#202124;background:#fff\">" +
		"<h2 style=\"font-weight:500\">" + html.EscapeString(title) + "</h2><p>" + html.EscapeString(body) + "</p></body></html>"
	return "data:text/html;charset=utf-8," + url.PathEscape(page)
}

// handleOAuthBrowserFlow 查询或取消一次服务器浏览器授权；id 之后带 "view" 时把连接接到远程窗口
func (s *Server) handleOAuthBrowserFlow(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/console/accounts/oauth/browser/"), "/")
	parts := strings.Split(rest, "/")
	// The remote window is a WebSocket opened with the console session's cookie: only this site's own pages may open it.
	if len(parts) == 2 && parts[1] == "view" && !sameOriginRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN", "message": "远程窗口只允许从管理页面打开"}})
		return
	}
	s.flowMu.Lock()
	var mf *managedOAuthFlow
	if len(parts) > 0 && parts[0] != "" {
		mf = s.flows[parts[0]]
	}
	s.flowMu.Unlock()
	var run *browserRun
	if mf != nil {
		mf.mu.Lock()
		run = mf.browser
		mf.mu.Unlock()
	}
	if run == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_OAUTH_EXPIRED", "message": "授权会话不存在或已过期，请重新开始"}})
		return
	}

	if len(parts) == 2 && parts[1] == "view" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
			return
		}
		s.serveBrowserView(w, r, mf, run)
		return
	}
	if len(parts) != 1 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_OAUTH_NOT_FOUND"}})
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		mf.mu.Lock()
		account, errorCode, errorMsg, loginReused := mf.Account, mf.ErrorCode, mf.ErrorMsg, mf.LoginReused
		mf.mu.Unlock()
		stage, message := run.snapshot()
		if stage == "" {
			stage = browserStageStarting
		}
		payload := map[string]any{"flow_id": mf.ID, "status": stage, "message": message, "account": nil, "error": nil, "login_reused": loginReused}
		if account != nil {
			view := *account
			view.HasFingerprint = s.fingerprints.hasAccount(view.ID)
			payload["account"] = view
		}
		if stage == browserStageFailed {
			payload["error"] = map[string]any{"code": errorCode, "message": errorMsg}
		}
		writeJSON(w, http.StatusOK, payload)
	case http.MethodDelete:
		// Closing the window cancels an authorisation that has not finished yet.
		mf.mu.Lock()
		finished := mf.Status == "completed"
		mf.mu.Unlock()
		run.stop()
		if !finished {
			mf.Flow.Close("ROBIN_OAUTH_CANCELLED")
			s.dropFlow(mf)
			s.logInfo("OAuth", "服务器浏览器授权已取消 (flow=%s)", mf.ID)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
	}
}

// serveBrowserView 把一个同源的 WebSocket 连接到授权浏览器的远程窗口。窗口随打开它的管理台登录一起结束：
// 退出登录或登录过期后连接被关闭，没有人看着的授权也随之取消。
func (s *Server) serveBrowserView(w http.ResponseWriter, r *http.Request, mf *managedOAuthFlow, run *browserRun) {
	if !sameOriginRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN", "message": "远程窗口只允许从管理页面打开"}})
		return
	}
	connection, err := browserViewUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	if !s.serveLiveView(r, connection, run.view) {
		return
	}
	mf.mu.Lock()
	finished := mf.Status == "completed"
	mf.mu.Unlock()
	run.stop()
	if !finished {
		mf.Flow.Close("ROBIN_OAUTH_CANCELLED")
		s.dropFlow(mf)
		s.logInfo("OAuth", "管理台登录已结束，服务器浏览器授权随之取消 (flow=%s)", mf.ID)
	}
}

// serveLiveView 在 connection 上传送远程窗口的画面与输入，直到连接关闭；管理台登录在传送期间结束时由这里
// 关闭连接并返回 true。
func (s *Server) serveLiveView(r *http.Request, connection *websocket.Conn, view *camoufoxnative.LiveView) bool {
	cookie, _ := r.Cookie(adminCookieName)
	served := make(chan struct{})
	endedBySession := make(chan struct{})
	// Set only when this connection is closed here because its console session is gone.
	var closedForSession atomic.Bool
	go func() {
		defer close(endedBySession)
		ticker := time.NewTicker(browserSessionCheck)
		defer ticker.Stop()
		for {
			select {
			case <-served:
				return
			case <-ticker.C:
				if !s.sessionAlive(cookie) {
					closedForSession.Store(true)
					_ = connection.Close()
					return
				}
			}
		}
	}()
	_ = view.Serve(r.Context(), connection)
	close(served)
	<-endedBySession
	// Only a window that was closed here, because the console session that opened it ended, takes the
	// authorisation with it. One that another connection of a signed-in console replaced, or that the page
	// navigated away from, leaves the authorisation running for the window that is still open.
	return closedForSession.Load()
}

// sameOriginRequest 报告请求是否由本站页面发起：WebSocket 握手带着登录 cookie，别的网站发起的连接一律不接
func sameOriginRequest(r *http.Request) bool {
	parsed, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && strings.EqualFold(parsed.Host, r.Host)
}

var browserViewUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 64 * 1024,
	CheckOrigin:     func(r *http.Request) bool { return sameOriginRequest(r) },
}

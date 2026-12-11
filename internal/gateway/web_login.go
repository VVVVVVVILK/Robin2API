package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/browserid"
	"github.com/vilk/robin2api/internal/camoufoxnative"
	"github.com/vilk/robin2api/internal/proxy"
)

// 在服务器上的浏览器里打开一个网址，例如用 Google 账号注册 X。这个浏览器使用选定的指纹（AIStudio2API 为同一个
// 谷歌账号保存的那一份，或这个账号上一次授权时的那一份）、选定的出口，并且可以带上 AIStudio2API 里同一个账号的
// 登录状态，所以网站和 Google 在这一步看到的设备、网络与 AIStudio2API 里相同。
// 操作者在远程窗口里手动完成注册或登录后点「保存登录状态」：服务器把这个网站的 Cookie 和网页本地存储存到
// <数据目录>/weblogins/<网站>/<账号>/storage-state.json（仅 robin2api 服务用户可读；只存这个网站的 Cookie，
// 带进来的 Google 登录状态不另存一份）。直接关闭窗口则什么都不保存，工作目录连同登录状态的副本一起删除。
// 同一时间仍然只运行一个服务器浏览器：这里与 Google 授权共用同一个名额。
const (
	webStageStarting = "starting" // 浏览器正在启动
	webStageOpen     = "open"     // 页面已打开，等操作者完成注册或登录后保存
	webStageSaving   = "saving"   // 正在导出并保存登录状态
	webStageDone     = "done"
	webStageFailed   = "failed"

	webOpenTimeout = 90 * time.Second // 启动浏览器并建立会话
	webWaitTimeout = 20 * time.Minute // 窗口最多开这么久，到时没有保存就关闭
	webFinishWait  = 40 * time.Second // 导出并保存登录状态
	webDoneLinger  = 6 * time.Second  // 保存完成后让远程窗口停留片刻显示结果
	webAliveCheck  = 5 * time.Second  // 等待期间检查浏览器是否还在的间隔

	webURLMaxBytes    = 2048
	webLoginMaxBody   = 8192
	webStateMaxBytes  = 16 << 20
	webLoginDirName   = "weblogins"
	webSourceFileName = "source.json"
	webBusyPrefix     = "web:"
)

// webSiteNamePattern 限定网站主机名在保存路径中的写法：小写字母、数字、点和连字符
var webSiteNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// webLoginRun 记录一次进行中的「在服务器浏览器里打开网址」
type webLoginRun struct {
	id          string
	url         string
	view        *camoufoxnative.LiveView
	done        chan struct{} // 关闭时通知浏览器会话立即结束
	save        chan struct{} // 操作者点了「保存登录状态」
	once        sync.Once
	loginReused bool

	mu        sync.Mutex
	stage     string
	message   string
	errorCode string
	savedTo   string
	cookies   int
}

func newWebLoginRun(id, target string, loginReused bool) *webLoginRun {
	run := &webLoginRun{
		id: id, url: target, loginReused: loginReused,
		view: camoufoxnative.NewLiveView(), done: make(chan struct{}), save: make(chan struct{}, 1),
	}
	run.view.SetStatus(webStageStarting, "")
	return run
}

// stop 结束这次打开的浏览器会话；重复调用没有效果
func (run *webLoginRun) stop() {
	run.once.Do(func() { close(run.done) })
}

func (run *webLoginRun) stopped() bool {
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}

// setStage 更新进度；与授权不同，这里的说明文字（例如「没有保存成」的原因）始终显示在窗口里
func (run *webLoginRun) setStage(stage, message string) {
	run.mu.Lock()
	run.stage, run.message = stage, message
	run.mu.Unlock()
	run.view.SetStatus(stage, message)
}

func (run *webLoginRun) finish(savedTo string, cookies int) {
	run.mu.Lock()
	run.savedTo, run.cookies = savedTo, cookies
	run.mu.Unlock()
}

func (run *webLoginRun) fail(code, message string) {
	run.mu.Lock()
	run.errorCode = code
	run.mu.Unlock()
	run.setStage(webStageFailed, message)
}

func (run *webLoginRun) snapshot() (stage, message, savedTo, errorCode string, cookies int) {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.stage == "" {
		stage = webStageStarting
	} else {
		stage = run.stage
	}
	return stage, run.message, run.savedTo, run.errorCode, run.cookies
}

// requestSave 记下操作者点了「保存登录状态」；这次打开已经结束（完成、失败或窗口已关闭）时返回 false
func (run *webLoginRun) requestSave() bool {
	stage, _, _, _, _ := run.snapshot()
	if stage == webStageDone || stage == webStageFailed || run.stopped() {
		return false
	}
	select {
	case run.save <- struct{}{}:
	default:
	}
	return true
}

// webLoginBrowser 是打开网址时用到的浏览器会话；测试时换成不启动浏览器的实现
type webLoginBrowser interface {
	Navigate(ctx context.Context, rawURL string) error
	CurrentURL(ctx context.Context) (string, error)
	Evaluate(ctx context.Context, expression string) (any, error)
	Close() error
	ExportStorageStateJSON(ctx context.Context) ([]byte, string, error)
}

// openWebLoginBrowser 启动这次使用的服务器浏览器
var openWebLoginBrowser = func(ctx context.Context, options browserid.Options) (webLoginBrowser, error) {
	return browserid.Open(ctx, options)
}

// exportLoginState 读出浏览器此刻的 Cookie 与当前页面的 localStorage
var exportLoginState = func(ctx context.Context, session webLoginBrowser) ([]byte, string, error) {
	return session.ExportStorageStateJSON(ctx)
}

// webLoginTarget 规范化要打开的网址：只接受带主机名的 http(s) 地址
func webLoginTarget(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("请填写要在服务器浏览器里打开的网址")
	}
	if len(raw) > webURLMaxBytes {
		return "", errors.New("网址太长")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil {
		return "", errors.New("网址需要以 http:// 或 https:// 开头，并且带有主机名")
	}
	return parsed.String(), nil
}

// webLoginLabel 返回登录状态按哪个账号保存：AIStudio2API 的账号名，或这里的账号 ID
func webLoginLabel(source fingerprintSource, targetID string) string {
	if source.Source == "ais" {
		return source.Name
	}
	return "account-" + targetID
}

// runningWebLogin 描述正在进行的一次打开（已完成的不算）：管理页面刷新后据此重新接上它的窗口；没有时返回 nil
func (s *Server) runningWebLogin() map[string]any {
	s.webMu.Lock()
	run := s.web
	s.webMu.Unlock()
	if run == nil {
		return nil
	}
	stage, message, savedTo, _, cookies := run.snapshot()
	if stage == webStageDone || stage == webStageFailed {
		return nil
	}
	return map[string]any{"id": run.id, "status": stage, "message": message, "url": run.url, "saved_to": savedTo, "cookies": cookies}
}

// stopWebLogin 在服务停机时结束正在进行的打开；没有保存的登录状态随之丢弃
func (s *Server) stopWebLogin() {
	s.webMu.Lock()
	run := s.web
	s.webMu.Unlock()
	if run != nil {
		run.stop()
	}
}

// handleWebLoginBegin 用选定的指纹、出口和登录状态在服务器浏览器里打开一个网址
func (s *Server) handleWebLoginBegin(w http.ResponseWriter, r *http.Request) {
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
		URL string `json:"url"`
		// TargetAccountID 在指纹来源为 "account" 时给出：使用这个账号上一次授权时的指纹和它自己的出口
		TargetAccountID string            `json:"target_account_id"`
		Proxy           string            `json:"proxy"`
		Fingerprint     fingerprintSource `json:"fingerprint"`
		// ReuseLogin 说明是否把 AIStudio2API 里同一个账号的登录状态带进服务器浏览器；不填时带上
		ReuseLogin *bool `json:"reuse_login"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, webLoginMaxBody+1))
	if err != nil || len(raw) > webLoginMaxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_OVERFLOW"}})
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_WEBLOGIN_REQUEST_INVALID", "message": "请求 JSON 格式错误"}})
		return
	}
	target, err := webLoginTarget(body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_WEBLOGIN_URL_INVALID", "message": err.Error()}})
		return
	}
	targetID := strings.TrimSpace(body.TargetAccountID)
	source := fingerprintSource{Source: strings.TrimSpace(body.Fingerprint.Source), Name: strings.TrimSpace(body.Fingerprint.Name)}
	// 这里只沿用已有的指纹：新建一套与 AIStudio2API 无关的指纹去注册，就失去了「两边同一个设备和网络」的意义。
	switch source.Source {
	case "ais":
		if source.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_REQUIRED", "message": "请选择要使用的 AIStudio2API 指纹"}})
			return
		}
	case "account":
		if targetID == "" || !s.fingerprints.hasAccount(targetID) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_MISSING", "message": "这个账号还没有保存过指纹，请选择 AIStudio2API 里同一个 Google 账号的指纹"}})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_WEBLOGIN_FINGERPRINT_REQUIRED", "message": "请选择 AIStudio2API 里这个 Google 账号的指纹（或这个账号上一次授权时的指纹），这样打开网站时用的浏览器设备和出口才与那边一致"}})
		return
	}
	if !s.fingerprints.usable(source, targetID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_MISSING", "message": "选定的指纹不可用，请刷新页面后重新选择"}})
		return
	}

	// 同一时间只运行一个服务器浏览器：它占用几百 MB 内存，远程窗口也只有一个。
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
	id := randHex(16)
	if err := s.fingerprints.prepare(id, source, targetID); err != nil {
		s.fingerprints.removeWork(id)
		release()
		s.logWarn("WebLogin", "准备指纹失败 (web=%s, source=%s): %v", id, sourceLabel(source), err)
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_FINGERPRINT_MISSING", "message": "选定的指纹不可用，请刷新页面后重新选择"}})
		return
	}
	// 沿用 AIStudio2API 里同一个账号的登录状态时，Google 在注册页上已经认得这个账号，不用再输密码。
	loginReused := false
	if source.Source == "ais" && (body.ReuseLogin == nil || *body.ReuseLogin) {
		loaded, err := s.fingerprints.prepareLogin(id, source.Name)
		if err != nil {
			s.logWarn("WebLogin", "准备 AIStudio2API 的登录状态失败，这次打开不带登录状态 (web=%s): %v", id, err)
		}
		loginReused = loaded
	}
	// The browser leaves through the chosen exit; none chosen means the global one.
	browserProxy := accountProxy
	if browserProxy == "" {
		browserProxy = strings.TrimSpace(s.Engine.Store.Settings().OutboundProxy)
	}
	run := newWebLoginRun(id, target, loginReused)
	s.webMu.Lock()
	s.web = run
	s.webMu.Unlock()
	s.browserMu.Lock()
	s.browserBusy = webBusyPrefix + id
	s.browserMu.Unlock()
	go s.runWebLogin(run, source, webLoginLabel(source, targetID), browserProxy, release)

	s.logInfo("WebLogin", "已在服务器浏览器中开始打开网址 (web=%s, url=%s, fingerprint=%s, exit=%s, login_state=%t)", id, target, sourceLabel(source), proxy.MaskURL(browserProxy), loginReused)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": webStageStarting, "url": target, "login_reused": loginReused})
}

// runWebLogin 在服务器浏览器里打开网址，等到操作者保存登录状态、关闭窗口或超时
func (s *Server) runWebLogin(run *webLoginRun, source fingerprintSource, label, browserProxy string, release func()) {
	defer release()
	stage := func(name, message string) {
		run.setStage(name, message)
		s.logInfo("WebLogin", "服务器浏览器打开网址 (web=%s): %s %s", run.id, name, message)
	}
	fail := func(code string, err error) {
		s.logWarn("WebLogin", "服务器浏览器打开网址没有完成 (web=%s, code=%s): %v", run.id, code, err)
		run.fail(code, friendlyWebLoginError(code, err))
	}

	openCtx, cancelOpen := context.WithCancel(context.Background())
	defer cancelOpen()
	openTimer := time.AfterFunc(webOpenTimeout, cancelOpen)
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
	session, err := openWebLoginBrowser(openCtx, browserid.Options{
		ExecutablePath:   s.CamoufoxPath,
		AccountDir:       s.fingerprints.workDir(run.id),
		Locale:           locale,
		Timezone:         timezone,
		Proxy:            browserProxy,
		View:             run.view,
		Timeout:          webOpenTimeout,
		LoadStorageState: run.loginReused,
	})
	cancelOpen()
	// From here on the working copy of the fingerprint and of the login state is not needed any more.
	defer s.fingerprints.removeWork(run.id)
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

	stage(webStageOpen, "")
	if err := session.Navigate(context.Background(), run.url); err != nil {
		if !run.stopped() {
			fail("ROBIN_BROWSER_NAVIGATE_FAIL", err)
		}
		return
	}
	timer := time.NewTimer(webWaitTimeout)
	defer timer.Stop()
	alive := time.NewTicker(webAliveCheck)
	defer alive.Stop()
	for {
		select {
		case <-run.done:
			// 关闭窗口：什么都不保存。
			return
		case <-timer.C:
			const reason = "打开的时间太久，窗口已经关闭；需要保存登录状态请重新打开，完成后及时点「保存登录状态」"
			s.logWarn("WebLogin", "服务器浏览器打开网址超时，没有保存 (web=%s)", run.id)
			run.fail("ROBIN_WEBLOGIN_TIMEOUT", reason)
			return
		case <-alive.C:
			// 页面被关掉或浏览器自己退出时，等待到此为止；只在操作者保存或关闭窗口时才结束的等待会一直占着名额。
			checkCtx, cancelCheck := context.WithTimeout(context.Background(), 10*time.Second)
			_, err := session.CurrentURL(checkCtx)
			cancelCheck()
			if err != nil && !run.stopped() {
				fail("ROBIN_BROWSER_CLOSED", err)
				return
			}
		case <-run.save:
			run.setStage(webStageSaving, "正在保存登录状态…")
			savedTo, cookies, err := s.saveWebLogin(run, session, source, label, browserProxy)
			if err != nil {
				s.logWarn("WebLogin", "保存登录状态没有成功 (web=%s): %v", run.id, err)
				// 窗口保持打开：在窗口里登录之后，再点一次「保存登录状态」即可。
				run.setStage(webStageOpen, "没有保存成："+friendlySaveError(err))
				continue
			}
			run.finish(savedTo, cookies)
			stage(webStageDone, "登录状态已保存："+savedTo)
			noticeCtx, cancelNotice := context.WithTimeout(context.Background(), 15*time.Second)
			_ = session.Navigate(noticeCtx, browserNoticePage("登录状态已保存", "这个网站的登录状态已经保存在服务器上，可以关闭这个窗口。"))
			cancelNotice()
			select {
			case <-run.done:
			case <-time.After(webDoneLinger):
			}
			_ = session.Close()
			return
		}
	}
}

// friendlyWebLoginError 把技术性的失败原因换成操作者能据此行动的一句话
func friendlyWebLoginError(code string, err error) string {
	switch code {
	case "ROBIN_BROWSER_START_FAIL":
		return "服务器上的浏览器没能启动：" + err.Error()
	case "ROBIN_BROWSER_NAVIGATE_FAIL":
		return "没能经这个出口打开网页，请检查出口后重试：" + err.Error()
	case "ROBIN_BROWSER_CLOSED":
		return "页面在保存之前被关闭或停止了响应，请重新打开：" + err.Error()
	}
	return err.Error()
}

// friendlySaveError 说明保存登录状态为什么没有成功
func friendlySaveError(err error) string {
	var saveErr *webSaveError
	if errors.As(err, &saveErr) {
		return saveErr.reason
	}
	return "读取浏览器里的登录状态没有成功，请稍后再点一次「保存登录状态」（" + err.Error() + "）"
}

// webSaveError 是保存登录状态时由这里的判断得出的错误；reason 是给操作者看的一句话
type webSaveError struct {
	reason string
}

func (e *webSaveError) Error() string { return e.reason }

// saveWebLogin 导出浏览器里的 Cookie 与 localStorage，只留下当前这个网站的，存进数据目录。
// 返回相对数据目录的保存路径与保存的 Cookie 数量。
func (s *Server) saveWebLogin(run *webLoginRun, session webLoginBrowser, source fingerprintSource, label, browserProxy string) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), webFinishWait)
	defer cancel()
	data, pageURL, err := exportLoginState(ctx, session)
	if err != nil {
		return "", 0, fmt.Errorf("读取浏览器里的登录状态: %w", err)
	}
	if len(data) == 0 || len(data) > webStateMaxBytes {
		return "", 0, fmt.Errorf("导出的登录状态大小不对（%d 字节）", len(data))
	}
	parsed, err := url.Parse(pageURL)
	if err != nil || parsed.Hostname() == "" {
		return "", 0, errors.New("读不到当前页面的地址")
	}
	kept, cookies, err := filterLoginState(data, parsed.Hostname())
	if err != nil {
		return "", 0, err
	}
	site, err := webSiteName(parsed.Hostname())
	if err != nil {
		return "", 0, err
	}
	if !validFingerprintName(label) {
		return "", 0, errors.New("账号名不能用作保存登录状态的目录名")
	}
	directory := filepath.Join(s.Engine.Store.DataDir(), webLoginDirName, site, label)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", 0, fmt.Errorf("创建保存登录状态的目录: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(directory, loginStateFileName), kept); err != nil {
		return "", 0, fmt.Errorf("写入登录状态: %w", err)
	}
	// 旁边的说明文件只记这个登录状态是哪个账号、经哪个出口保存的（出口地址打码），方便以后核对。
	note := map[string]string{
		"account":     label,
		"fingerprint": sourceLabel(source),
		"proxy":       proxy.MaskURL(browserProxy),
		"page":        parsed.Scheme + "://" + parsed.Host + parsed.Path,
		"saved_at":    time.Now().UTC().Format(time.RFC3339),
	}
	encoded, _ := json.Marshal(note)
	if err := writeFileAtomic(filepath.Join(directory, webSourceFileName), append(encoded, '\n')); err != nil {
		s.logWarn("WebLogin", "保存登录状态的说明文件失败 (web=%s): %v", run.id, err)
	}
	s.logInfo("WebLogin", "已保存网站登录状态 (web=%s, site=%s, cookies=%d, file=%s)", run.id, site, cookies, filepath.Join(webLoginDirName, site, label, loginStateFileName))
	return filepath.ToSlash(filepath.Join(webLoginDirName, site, label, loginStateFileName)), cookies, nil
}

// webSiteName 返回网站主机名在保存路径里的写法
func webSiteName(host string) (string, error) {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if len(host) == 0 || len(host) > 253 || !webSiteNamePattern.MatchString(host) {
		return "", fmt.Errorf("这个网站的主机名（%s）不适合用作保存登录状态的目录名", host)
	}
	return host, nil
}

// secondLevelSuffix 列出常见的二级公共后缀：它们下面还有一层由网站自己使用的名字（例如 x.co.uk）
var secondLevelSuffix = map[string]bool{"co": true, "com": true, "org": true, "net": true, "gov": true, "edu": true, "ac": true}

// siteRoot 返回主机名里属于这个网站的那一段：IP 原样返回，其余取最后两级，二级公共后缀之下取最后三级
func siteRoot(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if net.ParseIP(host) != nil {
		return host
	}
	labels := strings.Split(host, ".")
	if len(labels) <= 2 {
		return host
	}
	if secondLevelSuffix[labels[len(labels)-2]] {
		return strings.Join(labels[len(labels)-3:], ".")
	}
	return strings.Join(labels[len(labels)-2:], ".")
}

// cookieBelongs 报告 Cookie 的 domain（可以带前导点）是否属于 host 所在的网站
func cookieBelongs(domain, root string) bool {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(domain), "."), "."))
	return domain != "" && root != "" && (domain == root || strings.HasSuffix(domain, "."+root))
}

// filterLoginState 从浏览器导出的登录状态里只留下 host 这个网站的 Cookie 与 localStorage，返回同样格式的
// JSON 与留下的 Cookie 数量。带进来的 Google 登录状态属于别的网站，不跟着另存一份。
func filterLoginState(data []byte, host string) ([]byte, int, error) {
	var state struct {
		Cookies []json.RawMessage `json:"cookies"`
		Origins []json.RawMessage `json:"origins"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, 0, &webSaveError{reason: "浏览器导出的登录状态不是预期的格式，请再点一次「保存登录状态」"}
	}
	root := siteRoot(host)
	cookies := make([]json.RawMessage, 0, len(state.Cookies))
	for _, raw := range state.Cookies {
		var cookie struct {
			Domain string `json:"domain"`
		}
		if json.Unmarshal(raw, &cookie) == nil && cookieBelongs(cookie.Domain, root) {
			cookies = append(cookies, raw)
		}
	}
	if len(cookies) == 0 {
		return nil, 0, &webSaveError{reason: "这个网站还没有留下登录信息（没有 Cookie）。请先在窗口里完成注册或登录，再点一次「保存登录状态」"}
	}
	origins := make([]json.RawMessage, 0, len(state.Origins))
	for _, raw := range state.Origins {
		var origin struct {
			Origin string `json:"origin"`
		}
		if json.Unmarshal(raw, &origin) != nil {
			continue
		}
		parsed, err := url.Parse(origin.Origin)
		if err == nil && cookieBelongs(parsed.Hostname(), root) {
			origins = append(origins, raw)
		}
	}
	kept, err := json.Marshal(struct {
		Cookies []json.RawMessage `json:"cookies"`
		Origins []json.RawMessage `json:"origins"`
	}{Cookies: cookies, Origins: origins})
	if err != nil {
		return nil, 0, err
	}
	return kept, len(cookies), nil
}

// handleWebLogin 查询或关闭一次打开；id 之后带 "save" 时保存登录状态，带 "view" 时把连接接到远程窗口
func (s *Server) handleWebLogin(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/console/weblogin/"), "/")
	parts := strings.Split(rest, "/")
	s.webMu.Lock()
	run := s.web
	s.webMu.Unlock()
	if run == nil || len(parts) == 0 || parts[0] != run.id {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_WEBLOGIN_NOT_FOUND", "message": "这个窗口不存在或已经结束，请重新打开"}})
		return
	}
	if len(parts) == 2 && parts[1] == "view" {
		// The remote window is a WebSocket opened with the console session's cookie: only this site's own pages may open it.
		if !sameOriginRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN", "message": "远程窗口只允许从管理页面打开"}})
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
			return
		}
		s.serveWebLoginView(w, r, run)
		return
	}
	if len(parts) == 2 && parts[1] == "save" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
			return
		}
		if !run.requestSave() {
			writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "ROBIN_WEBLOGIN_FINISHED", "message": "这次打开已经结束，请重新打开后再保存"}})
			return
		}
		stage, _, _, _, _ := run.snapshot()
		writeJSON(w, http.StatusAccepted, map[string]any{"id": run.id, "status": stage})
		return
	}
	if len(parts) != 1 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_WEBLOGIN_NOT_FOUND"}})
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		stage, message, savedTo, errorCode, cookies := run.snapshot()
		payload := map[string]any{
			"id": run.id, "status": stage, "message": message, "url": run.url,
			"login_reused": run.loginReused, "saved_to": savedTo, "cookies": cookies, "error": nil,
		}
		if stage == webStageFailed {
			payload["error"] = map[string]any{"code": errorCode, "message": message}
		}
		writeJSON(w, http.StatusOK, payload)
	case http.MethodDelete:
		// Closing the window ends this opening; a login state that was not saved is not kept.
		run.stop()
		s.webMu.Lock()
		if s.web == run {
			s.web = nil
		}
		s.webMu.Unlock()
		s.logInfo("WebLogin", "服务器浏览器窗口已关闭 (web=%s)", run.id)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
	}
}

// serveWebLoginView 把一个同源的 WebSocket 连接到远程窗口。窗口随打开它的管理台登录一起结束：退出登录或登录
// 过期后连接被关闭，没有人看着的窗口也随之关闭，什么都不保存。
func (s *Server) serveWebLoginView(w http.ResponseWriter, r *http.Request, run *webLoginRun) {
	connection, err := browserViewUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	if !s.serveLiveView(r, connection, run.view) {
		return
	}
	run.stop()
	s.logInfo("WebLogin", "管理台登录已结束，服务器浏览器窗口随之关闭，没有保存登录状态 (web=%s)", run.id)
}

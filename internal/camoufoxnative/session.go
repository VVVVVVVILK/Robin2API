package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ErrSessionNoDisplay 表示本机没有图形界面，未传入 LiveView 时浏览器无法以可见窗口启动
var ErrSessionNoDisplay = errors.New("当前环境没有图形界面，请传入 LiveView 让浏览器以无头方式运行")

// ErrSessionClosed 表示会话已经关闭，不能再驾驭浏览器
var ErrSessionClosed = errors.New("浏览器会话已关闭")

// AccountFingerprintFile 为账户目录中固定指纹文件的文件名
const AccountFingerprintFile = "camoufox-fingerprint.json"

// SessionOptions 定义一次由调用方自行驾驭的带指纹浏览器会话：浏览器按登录流程启动，但不执行 AI Studio 登录、Drive 授权与认证状态导出
type SessionOptions struct {
	ExecutablePath string
	// Directory 为账户目录：其中已有 camoufox-fingerprint.json 时按它启动，没有时生成并保存到该目录
	Directory   string
	Locale      string
	Timezone    string
	Proxy       string
	ProxyBypass string
	// Timeout 为启动浏览器、连接 BiDi 与建立会话的最长等待，不大于 0 时只受 ctx 约束
	Timeout time.Duration
	Log     io.Writer
	// View 不为空时浏览器以无头方式运行，画面与输入经它传递
	View *LiveView
	// StorageStateJSON 为可选的 Playwright storage state，浏览器在打开第一个页面前载入其中的 Cookie 与 localStorage
	StorageStateJSON []byte
}

// Session 是一个由调用方自行驾驭的隔离 Camoufox 浏览器会话，就绪时停在空白页
type Session struct {
	login *loginSession
	// cancel 结束会话自己的 ctx，LiveView 的截图与输入转发协程在其中运行，关闭会话时才结束
	cancel context.CancelFunc
}

// sessionURLPollInterval 为等待页面地址满足条件时两次检查的间隔
const sessionURLPollInterval = 100 * time.Millisecond

// LoadAccountFingerprint 返回账户的固定 Camoufox 指纹配置，账户目录中没有指纹文件时生成并保存；与登录流程启动浏览器时读取指纹的是同一个函数
func LoadAccountFingerprint(directory string, locale string, timezone string) (map[string]any, error) {
	return loadAccountCamoufoxConfig(filepath.Join(directory, "storage-state.json"), camoufoxFirefoxMajor, locale, timezone)
}

// OpenSession 以登录流程的启动方式启动带账户指纹的 Camoufox 并建立 WebDriver BiDi 会话，供调用方自行导航与读取页面；ctx 与 Timeout 只约束启动阶段，会话启动后由 Close 回收
func OpenSession(ctx context.Context, options SessionOptions) (*Session, error) {
	if options.View == nil && !HasDisplay() {
		return nil, ErrSessionNoDisplay
	}
	var state storageState
	if len(options.StorageStateJSON) > 0 {
		if err := json.Unmarshal(options.StorageStateJSON, &state); err != nil {
			return nil, fmt.Errorf("解析 storage state: %w", err)
		}
	}
	// 会话的 ctx 不跟随调用方传入的 ctx 结束：调用方常用一个较短的 ctx 完成启动，而授权要等人操作，可能持续很久
	sessionCtx, cancel := context.WithCancel(context.Background())
	options.View.setStatus(liveViewStarting)
	type started struct {
		login *loginSession
		err   error
	}
	done := make(chan started, 1)
	go func() {
		login, err := startLoginSession(sessionCtx, LoginOptions{
			ExecutablePath: options.ExecutablePath,
			Directory:      options.Directory,
			Locale:         options.Locale,
			Timezone:       options.Timezone,
			Proxy:          options.Proxy,
			ProxyBypass:    options.ProxyBypass,
			Timeout:        options.Timeout,
			Log:            options.Log,
			View:           options.View,
		}, state, "about:blank")
		done <- started{login: login, err: err}
	}()
	// abort 结束会话的 ctx 并等启动协程关闭浏览器、清理 profile 后再返回
	abort := func() {
		cancel()
		<-done
	}
	var timeout <-chan time.Time
	if options.Timeout > 0 {
		timer := time.NewTimer(options.Timeout)
		defer timer.Stop()
		timeout = timer.C
	}
	var result started
	select {
	case result = <-done:
	case <-timeout:
		abort()
		return nil, fmt.Errorf("启动 Camoufox 超时: %s", options.Timeout)
	case <-ctx.Done():
		abort()
		return nil, ctx.Err()
	}
	if result.err != nil {
		cancel()
		if exited := loginBrowserExit(result.err); exited != nil {
			return nil, exited
		}
		return nil, result.err
	}
	options.View.setStatus(liveViewWaiting)
	return &Session{login: result.login, cancel: cancel}, nil
}

// Navigate 在会话的页面打开 rawURL 并等到文档可交互。页面随即跳转而打断本次导航时不算错误；rawURL 自身加载失败（如代理不通）时返回错误，页面已被带到别的地址后加载失败（如授权服务把浏览器重定向到无人监听的回调地址）时不算错误，此时用 CurrentURL 或 WaitForURL 读取地址栏
func (session *Session) Navigate(ctx context.Context, rawURL string) error {
	target, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("导航地址无效: %w", err)
	}
	login, err := session.active()
	if err != nil {
		return err
	}
	if _, err := login.client.command(ctx, "browsingContext.navigate", map[string]any{
		"context": login.contextID,
		"url":     rawURL,
		"wait":    "interactive",
	}); err != nil && !commandErrorContains(err, "NS_ERROR_ABORT") {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if current, currentErr := session.CurrentURL(ctx); currentErr == nil && !sameAddress(current, target) {
			return nil
		}
		return fmt.Errorf("导航 %s: %w", rawURL, err)
	}
	return nil
}

// sameAddress 判断页面当前地址是否就是导航的目标地址，比较时忽略片段
func sameAddress(current string, target *url.URL) bool {
	address, err := url.Parse(current)
	return err == nil && address.Scheme == target.Scheme && address.Host == target.Host && address.Path == target.Path && address.RawQuery == target.RawQuery
}

// CurrentURL 返回会话页面的地址栏地址：取页面脚本的 location.href，页面脚本不可用或停在网络错误页时取浏览器为该页面记录的地址
func (session *Session) CurrentURL(ctx context.Context) (string, error) {
	addresses, err := session.addresses(ctx)
	if err != nil {
		return "", err
	}
	return addresses[0], nil
}

// sessionReadFailures 为等待页面地址时连续读到不可重试错误的次数上限，达到后不再等到超时
const sessionReadFailures = 50

// WaitForURL 等到会话页面的地址满足 match 并返回该地址，timeout 不大于 0 时只受 ctx 约束；每次检查依次核对页面脚本的地址与浏览器为该页面记录的地址。超时时错误包含 context.DeadlineExceeded；浏览器退出或页面被关闭时立即返回，其余读取错误连续出现 sessionReadFailures 次时也提前返回
func (session *Session) WaitForURL(ctx context.Context, match func(*url.URL) bool, timeout time.Duration) (string, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	current := ""
	failures := 0
	for {
		addresses, err := session.addresses(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("等待页面跳转超时，当前地址 %q: %w", current, ctx.Err())
			}
			var stop bool
			failures, stop = readFailure(err, failures)
			if stop {
				return "", fmt.Errorf("读取页面地址: %w", err)
			}
		} else {
			failures = 0
		}
		for _, address := range addresses {
			parsed, parseErr := url.Parse(address)
			if parseErr != nil {
				continue
			}
			current = address
			if match(parsed) {
				return address, nil
			}
		}
		if err := waitContext(ctx, sessionURLPollInterval); err != nil {
			return "", fmt.Errorf("等待页面跳转超时，当前地址 %q: %w", current, err)
		}
	}
}

// readFailure 在等待页面地址时读到 err 后返回新的连续出错次数与是否停止等待：浏览器退出、页面被关闭或会话已关闭时停止，页面跳转期间可重试的错误清零连续次数，其余错误累计到 sessionReadFailures 次后停止
func readFailure(err error, failures int) (int, bool) {
	if loginBrowserExit(err) != nil || errors.Is(err, ErrSessionClosed) {
		return failures, true
	}
	if retryablePageEvaluation(err) {
		return 0, false
	}
	failures++
	return failures, failures >= sessionReadFailures
}

// Evaluate 在会话页面的主世界执行表达式并返回结果的 Go 值：字符串、数值、布尔、nil，以及由它们组成的数组与普通对象，页面中的其他对象返回 nil
func (session *Session) Evaluate(ctx context.Context, expression string) (any, error) {
	login, err := session.active()
	if err != nil {
		return nil, err
	}
	remote, err := login.client.evaluate(ctx, login.contextID, expression)
	if err != nil {
		return nil, err
	}
	return remoteValue(remote), nil
}

// Close 结束 BiDi 会话、关闭浏览器并清理隔离 profile，重复调用没有效果
func (session *Session) Close() error {
	if session == nil {
		return nil
	}
	if session.cancel != nil {
		session.cancel()
		session.cancel = nil
	}
	if session.login == nil {
		return nil
	}
	login := session.login
	session.login = nil
	return login.Close()
}

// active 返回会话底层的登录 session，会话已关闭时返回 ErrSessionClosed
func (session *Session) active() (*loginSession, error) {
	if session == nil || session.login == nil {
		return nil, ErrSessionClosed
	}
	return session.login, nil
}

// addresses 返回会话页面的候选地址，按可信程度排列：页面脚本的地址在前，浏览器为该页面记录的地址在后，两者都没有时把两处读取的错误合并返回
func (session *Session) addresses(ctx context.Context) ([]string, error) {
	login, err := session.active()
	if err != nil {
		return nil, err
	}
	var addresses []string
	document, documentErr := login.client.evaluateString(ctx, login.contextID, "location.href")
	if documentErr == nil {
		if target, ok := errorPageTarget(document); ok {
			document = target
		}
		if document != "" {
			addresses = append(addresses, document)
		}
	}
	contextAddress, contextErr := login.contextURL(ctx)
	if contextErr == nil && contextAddress != "" && !slices.Contains(addresses, contextAddress) {
		addresses = append(addresses, contextAddress)
	}
	if len(addresses) != 0 {
		return addresses, nil
	}
	err = errors.Join(documentErr, contextErr)
	if err == nil {
		err = errors.New("Camoufox BiDi 未返回页面地址")
	}
	return nil, err
}

// contextURL 返回浏览器为会话的顶层页面记录的地址
func (session *loginSession) contextURL(ctx context.Context) (string, error) {
	tree, err := session.client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0})
	if err != nil {
		return "", err
	}
	contexts, _ := tree["contexts"].([]any)
	for _, item := range contexts {
		value, _ := item.(map[string]any)
		if value["context"] == session.contextID {
			address, _ := value["url"].(string)
			return address, nil
		}
	}
	return "", errors.New("Camoufox BiDi 未返回会话页面")
}

// errorPageTarget 在 address 为 Firefox 网络错误页时返回其中记录的加载失败的目标地址
func errorPageTarget(address string) (string, bool) {
	query, found := strings.CutPrefix(address, "about:neterror?")
	if !found {
		return "", false
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", false
	}
	// 新版 Firefox 以 u 记录目标地址，旧版为 uri
	for _, key := range []string{"u", "uri"} {
		if target := strings.TrimSpace(values.Get(key)); target != "" {
			return target, true
		}
	}
	return "", false
}

// remoteValue 把 WebDriver BiDi 的 RemoteValue 换成 Go 值：字符串、数值与布尔原样返回，数组换成切片，普通对象换成以属性名为键的映射，页面中的其他对象与 undefined 返回 nil
func remoteValue(remote map[string]any) any {
	kind, _ := remote["type"].(string)
	switch kind {
	case "string", "number", "bigint", "boolean":
		return remote["value"]
	case "object", "array":
		if _, ok := remote["handle"]; ok {
			return nil
		}
		if kind == "object" {
			return remoteObject(remote["value"])
		}
		items, _ := remote["value"].([]any)
		result := make([]any, len(items))
		for index, item := range items {
			result[index] = remoteItem(item)
		}
		return result
	}
	return nil
}

// remoteObject 把 RemoteValue 中以属性名与值成对列出的普通对象换成映射
func remoteObject(value any) map[string]any {
	pairs, _ := value.([]any)
	result := make(map[string]any, len(pairs))
	for _, pair := range pairs {
		entry, _ := pair.([]any)
		if len(entry) != 2 {
			continue
		}
		name, ok := entry[0].(string)
		if !ok {
			name = fmt.Sprint(entry[0])
		}
		result[name] = remoteItem(entry[1])
	}
	return result
}

// remoteItem 换算数组元素或对象属性值，不是 RemoteValue 的分项原样返回
func remoteItem(item any) any {
	if remote, ok := item.(map[string]any); ok {
		if _, ok := remote["type"].(string); ok {
			return remoteValue(remote)
		}
	}
	return item
}

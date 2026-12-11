// Package browserid 给上层提供“一次带固定浏览器身份的会话”：用某个账号的指纹文件与代理启动 Camoufox，打开授权链接，等到页面跳回回调地址后读出地址栏里的内容，期间可经 LiveView 在管理页面中远程操作这个浏览器。
//
// 本包只做参数校验、语言与时区的取值选择和回调地址匹配；启动浏览器、WebDriver BiDi 与 LiveView 都在 internal/camoufoxnative 中实现。
package browserid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/camoufoxnative"
)

// ErrInvalidOptions 表示会话参数不完整或不可用，此时还没有启动浏览器
var ErrInvalidOptions = errors.New("浏览器会话参数无效")

// ErrTimeout 表示等待页面跳转到指定地址超时
var ErrTimeout = errors.New("等待页面跳转超时")

// ErrClosed 表示会话已经关闭，取自 camoufoxnative.ErrSessionClosed
var ErrClosed = camoufoxnative.ErrSessionClosed

// DefaultTimeout 为 Options.Timeout 留空时启动浏览器与建立会话的最长等待
const DefaultTimeout = 60 * time.Second

// StorageStateFile 为账号目录中 Playwright storage state 的文件名，与 AIStudio2API 的账号目录约定一致
const StorageStateFile = "storage-state.json"

// Options 定义一次带指纹的浏览器会话
type Options struct {
	// ExecutablePath 为 Camoufox 可执行文件的路径
	ExecutablePath string
	// AccountDir 为账号目录，须已存在：其中已有 camoufox-fingerprint.json 时浏览器按它启动，没有时生成一份并保存到该目录
	AccountDir string
	// Locale 与 Timezone 为浏览器界面语言与 IANA 时区，决定指纹中的语言、时区、字体与语音；留空时沿用指纹文件中保存的取值，没有指纹文件时为 en-US 与 UTC
	Locale   string
	Timezone string
	// Proxy 为浏览器出口代理，支持 http、https、socks4 与 socks5，带账号密码的代理经本机 SOCKS5 中转；留空时直连
	Proxy string
	// ProxyBypass 为不经过代理的主机，写法同 Firefox 的 network.proxy.no_proxies_on
	ProxyBypass string
	// View 不为空时浏览器以无头方式运行，画面与输入经它传递给管理页面
	View *camoufoxnative.LiveView
	// LoadStorageState 为 true 时载入账号目录中的 storage-state.json，让浏览器带上该账号已有的登录态；文件不存在时跳过
	LoadStorageState bool
	// Timeout 为启动浏览器与建立会话的最长等待，留空时为 DefaultTimeout
	Timeout time.Duration
	Log     io.Writer
}

// Session 是一次已经启动的带指纹浏览器会话
type Session struct {
	mu      sync.Mutex
	session *camoufoxnative.Session
}

// FingerprintPath 返回账号目录中固定指纹文件的路径
func FingerprintPath(accountDir string) string {
	return filepath.Join(accountDir, camoufoxnative.AccountFingerprintFile)
}

// EnsureFingerprint 返回账号的固定指纹配置，账号目录中没有指纹文件时生成并保存到该目录；locale 与 timezone 的取值规则同 Options
func EnsureFingerprint(accountDir string, locale string, timezone string) (map[string]any, error) {
	locale, timezone = resolveLocale(accountDir, locale, timezone)
	return camoufoxnative.LoadAccountFingerprint(accountDir, locale, timezone)
}

// Open 启动带账号固定指纹的 Camoufox 并建立 WebDriver BiDi 会话，会话就绪时停在空白页；ctx 与 Timeout 只约束启动阶段，启动后用 Close 回收浏览器
func Open(ctx context.Context, options Options) (*Session, error) {
	if err := options.validate(); err != nil {
		return nil, err
	}
	locale, timezone := resolveLocale(options.AccountDir, options.Locale, options.Timezone)
	sessionOptions := camoufoxnative.SessionOptions{
		ExecutablePath: options.ExecutablePath,
		Directory:      options.AccountDir,
		Locale:         locale,
		Timezone:       timezone,
		Proxy:          options.Proxy,
		ProxyBypass:    options.ProxyBypass,
		Timeout:        options.Timeout,
		Log:            options.Log,
		View:           options.View,
	}
	if sessionOptions.Timeout <= 0 {
		sessionOptions.Timeout = DefaultTimeout
	}
	if options.LoadStorageState {
		state, err := os.ReadFile(filepath.Join(options.AccountDir, StorageStateFile))
		switch {
		case err == nil:
			sessionOptions.StorageStateJSON = state
		case errors.Is(err, os.ErrNotExist):
		default:
			return nil, fmt.Errorf("读取账号登录状态: %w", err)
		}
	}
	session, err := camoufoxnative.OpenSession(ctx, sessionOptions)
	if err != nil {
		return nil, err
	}
	return &Session{session: session}, nil
}

// validate 核对启动浏览器之前就能确定的参数
func (options Options) validate() error {
	if strings.TrimSpace(options.ExecutablePath) == "" {
		return fmt.Errorf("%w: 缺少 Camoufox 可执行文件路径", ErrInvalidOptions)
	}
	if strings.TrimSpace(options.AccountDir) == "" {
		return fmt.Errorf("%w: 缺少账号目录", ErrInvalidOptions)
	}
	info, err := os.Stat(options.AccountDir)
	if err != nil {
		return fmt.Errorf("%w: 账号目录不可用: %w", ErrInvalidOptions, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: 账号目录不是目录", ErrInvalidOptions)
	}
	return nil
}

// resolveLocale 返回生成或读取指纹时使用的语言与时区：调用方给出的取值优先，留空的取值沿用账号目录指纹文件中保存的，文件不可读时为空串，由 camoufoxnative 取默认值 en-US 与 UTC
func resolveLocale(accountDir string, locale string, timezone string) (string, string) {
	if strings.TrimSpace(locale) != "" && strings.TrimSpace(timezone) != "" {
		return locale, timezone
	}
	savedLocale, savedTimezone, err := readFingerprintLocale(accountDir)
	if err != nil {
		return locale, timezone
	}
	if strings.TrimSpace(locale) == "" {
		locale = savedLocale
	}
	if strings.TrimSpace(timezone) == "" {
		timezone = savedTimezone
	}
	return locale, timezone
}

// readFingerprintLocale 读取账号指纹文件中保存的语言与时区
func readFingerprintLocale(accountDir string) (string, string, error) {
	data, err := os.ReadFile(FingerprintPath(accountDir))
	if err != nil {
		return "", "", err
	}
	var saved struct {
		Locale   string `json:"locale"`
		Timezone string `json:"timezone"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return "", "", fmt.Errorf("解析账号 Camoufox 指纹: %w", err)
	}
	return saved.Locale, saved.Timezone, nil
}

// Navigate 在会话的页面打开 rawURL 并等到文档可交互。页面随即跳转而打断本次导航时不算错误；rawURL 自身加载失败（如代理不通）时返回错误，页面已被带到别的地址后加载失败（如授权服务把浏览器重定向到无人监听的回调地址）时不算错误，此时用 WaitForURL 读取地址栏
func (session *Session) Navigate(ctx context.Context, rawURL string) error {
	return session.browser().Navigate(ctx, rawURL)
}

// CurrentURL 返回会话页面的地址栏地址
func (session *Session) CurrentURL(ctx context.Context) (string, error) {
	return session.browser().CurrentURL(ctx)
}

// WaitForURL 等到会话页面的地址以 prefix 开头并返回该地址，timeout 不大于 0 时只受 ctx 约束；超时时返回包含 ErrTimeout 的错误
func (session *Session) WaitForURL(ctx context.Context, prefix string, timeout time.Duration) (string, error) {
	return session.WaitForURLMatch(ctx, HasPrefix(prefix), timeout)
}

// WaitForURLMatch 等到 match 认可会话页面的地址并返回该地址，timeout 不大于 0 时只受 ctx 约束；超时时返回包含 ErrTimeout 的错误
func (session *Session) WaitForURLMatch(ctx context.Context, match func(*url.URL) bool, timeout time.Duration) (string, error) {
	address, err := session.browser().WaitForURL(ctx, match, timeout)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		return "", fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return address, err
}

// Evaluate 在会话页面的主世界执行表达式并返回结果的 Go 值：字符串、数值、布尔、nil，以及由它们组成的数组与普通对象，页面中的其他对象返回 nil
func (session *Session) Evaluate(ctx context.Context, expression string) (any, error) {
	return session.browser().Evaluate(ctx, expression)
}

// Close 结束 BiDi 会话、关闭浏览器并清理隔离 profile；可以同时从两处调用（例如操作者关掉窗口的同时授权自己结束了），
// 浏览器只会被关闭一次，之后的调用没有效果
func (session *Session) Close() error {
	if session == nil {
		return nil
	}
	session.mu.Lock()
	browser := session.session
	session.session = nil
	session.mu.Unlock()
	if browser == nil {
		return nil
	}
	return browser.Close()
}

// browser 返回底层的浏览器会话，会话已关闭时返回 nil，对 nil 的任何操作都返回 ErrClosed
func (session *Session) browser() *camoufoxnative.Session {
	if session == nil {
		return nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.session
}

// HasPrefix 返回判断页面地址是否以 prefix 开头的判断函数，prefix 为空时任何地址都满足
func HasPrefix(prefix string) func(*url.URL) bool {
	return func(address *url.URL) bool {
		return strings.HasPrefix(address.String(), prefix)
	}
}

// IsCallback 返回判断页面地址是否为授权服务跳回 redirectURI 的回调地址的判断函数：协议、主机、端口与路径同 redirectURI（有无末尾斜杠视为相同），且查询串带 code 或 error
func IsCallback(redirectURI string) func(*url.URL) bool {
	base, err := url.Parse(redirectURI)
	return func(address *url.URL) bool {
		if err != nil {
			return false
		}
		query := address.Query()
		return address.Scheme == base.Scheme && address.Host == base.Host && samePath(address.Path, base.Path) && (query.Has("code") || query.Has("error"))
	}
}

// samePath 判断两个地址路径是否相同，空路径与 / 视为相同
func samePath(left string, right string) bool {
	return strings.TrimSuffix(left, "/") == strings.TrimSuffix(right, "/")
}

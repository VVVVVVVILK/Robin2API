package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestErrorPageTarget 断言网络错误页地址能还原出加载失败的目标地址，其他地址不处理
func TestErrorPageTarget(t *testing.T) {
	const target = "http://127.0.0.1:18765/?state=s&code=a%2Bb"
	cases := map[string]string{
		"about:neterror?e=connectionFailure&u=http%3A%2F%2F127.0.0.1%3A18765%2F%3Fstate%3Ds%26code%3Da%252Bb":   target,
		"about:neterror?e=connectionFailure&uri=http%3A%2F%2F127.0.0.1%3A18765%2F%3Fstate%3Ds%26code%3Da%252Bb": target,
	}
	for address, expected := range cases {
		got, ok := errorPageTarget(address)
		if !ok || got != expected {
			t.Fatalf("errorPageTarget(%s) = %q %v，期望 %q", address, got, ok, expected)
		}
	}
	for _, address := range []string{"", "about:blank", "https://aistudio.google.com/", "about:neterror?e=x", "about:neterror?e=x&u="} {
		if got, ok := errorPageTarget(address); ok {
			t.Fatalf("errorPageTarget(%q) = %q，不应识别出目标地址", address, got)
		}
	}
}

// TestRemoteValue 断言 BiDi 的 RemoteValue 换算：基本类型原样返回，数组与普通对象递归换算，页面对象与 undefined 为 nil
func TestRemoteValue(t *testing.T) {
	remote := func(kind string, value any) map[string]any {
		item := map[string]any{"type": kind}
		if value != nil {
			item["value"] = value
		}
		return item
	}
	encoded := remote("object", []any{
		[]any{"text", remote("string", "x")},
		[]any{"count", remote("number", 2.0)},
		[]any{"flag", remote("boolean", true)},
		[]any{"nothing", remote("null", nil)},
		[]any{"missing", remote("undefined", nil)},
		[]any{"list", remote("array", []any{remote("string", "a"), remote("object", []any{[]any{"nested", remote("number", 1.0)}})})},
		[]any{"body", map[string]any{"type": "node", "sharedId": "1", "value": map[string]any{}}},
		[]any{2.0, remote("string", "numeric key")},
	})
	want := map[string]any{
		"text":    "x",
		"count":   2.0,
		"flag":    true,
		"nothing": nil,
		"missing": nil,
		"list":    []any{"a", map[string]any{"nested": 1.0}},
		"body":    nil,
		"2":       "numeric key",
	}
	if got := remoteValue(encoded); !reflect.DeepEqual(got, want) {
		t.Fatalf("remoteValue = %#v，期望 %#v", got, want)
	}
	if got := remoteValue(remote("array", []any{remote("number", 1.0), remote("boolean", false)})); !reflect.DeepEqual(got, []any{1.0, false}) {
		t.Fatalf("数组换算 = %#v", got)
	}
	if got := remoteValue(map[string]any{"type": "object", "handle": "h"}); got != nil {
		t.Fatalf("带句柄的页面对象应为 nil，得到 %#v", got)
	}
	for _, item := range []map[string]any{remote("null", nil), remote("undefined", nil), map[string]any{"type": "symbol"}, map[string]any{"type": "date", "value": "2026-01-01T00:00:00Z"}} {
		if got := remoteValue(item); got != nil {
			t.Fatalf("remoteValue(%v) = %#v，期望 nil", item, got)
		}
	}
}

// TestLiveViewServePushesStatusAndReplacesViewer 断言登录窗口连接上先收到登录阶段及其错误，浏览器接入前发来的输入被丢弃，后连接的窗口替换先前的窗口并收到当前状态
func TestLiveViewServePushesStatusAndReplacesViewer(t *testing.T) {
	view := NewLiveView()
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = view.Serve(r.Context(), connection)
	}))
	defer server.Close()
	address := "ws" + strings.TrimPrefix(server.URL, "http")
	dial := func() *websocket.Conn {
		connection, _, err := websocket.DefaultDialer.Dial(address, nil)
		if err != nil {
			t.Fatalf("连接登录窗口: %v", err)
		}
		return connection
	}
	read := func(connection *websocket.Conn) map[string]any {
		var message map[string]any
		if err := connection.ReadJSON(&message); err != nil {
			t.Fatalf("读取登录窗口消息: %v", err)
		}
		return message
	}
	first := dial()
	defer first.Close()
	view.setStatus(liveViewStarting)
	if message := read(first); !reflect.DeepEqual(message, map[string]any{"type": "status", "status": "starting"}) {
		t.Fatalf("首条消息 = %#v", message)
	}
	view.setStatusWithError(liveViewChecking, "boom")
	want := map[string]any{"type": "status", "status": "checking", "error": "boom"}
	if message := read(first); !reflect.DeepEqual(message, want) {
		t.Fatalf("状态消息 = %#v，期望 %#v", message, want)
	}
	// 浏览器尚未接入：输入与对话框选择只入队或被忽略，不产生回复
	for _, input := range []map[string]any{
		{"type": "pointer", "action": "move", "x": 1.5, "y": 2.5, "context": "c"},
		{"type": "wheel", "x": 1, "y": 2, "dx": 0, "dy": 120},
		{"type": "key", "action": "down", "key": "Enter"},
		{"type": "text", "text": "hello"},
		{"type": "dialog", "accept": true, "text": "answer"},
	} {
		if err := first.WriteJSON(input); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var unexpected map[string]any
	if err := first.ReadJSON(&unexpected); err == nil {
		t.Fatalf("浏览器接入前不应推送消息，收到 %#v", unexpected)
	}
	view.mu.Lock()
	pending := len(view.inputs)
	view.mu.Unlock()
	if pending != 4 {
		t.Fatalf("待转发的输入 = %d，期望 4 条（对话框选择不入队）", pending)
	}

	// 后连接的窗口替换先前的窗口
	second := dial()
	defer second.Close()
	if err := first.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var replaced map[string]any
	if err := first.ReadJSON(&replaced); err == nil {
		t.Fatalf("先前的窗口应被关闭，却收到 %#v", replaced)
	}
	if message := read(second); !reflect.DeepEqual(message, want) {
		t.Fatalf("新窗口的首条消息 = %#v，期望当前状态 %#v", message, want)
	}
}

// TestSessionWithoutBrowserReportsClosed 断言未启动或已关闭的 Session 对各项操作返回 ErrSessionClosed
func TestSessionWithoutBrowserReportsClosed(t *testing.T) {
	var session *Session
	if err := session.Close(); err != nil {
		t.Fatalf("关闭空会话: %v", err)
	}
	if err := session.Navigate(context.Background(), "https://example.com/"); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Navigate err = %v，期望 ErrSessionClosed", err)
	}
	if _, err := session.CurrentURL(context.Background()); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("CurrentURL err = %v，期望 ErrSessionClosed", err)
	}
	if _, err := session.WaitForURL(context.Background(), func(*url.URL) bool { return true }, time.Second); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("WaitForURL err = %v，期望 ErrSessionClosed", err)
	}
	if _, err := session.Evaluate(context.Background(), "1"); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Evaluate err = %v，期望 ErrSessionClosed", err)
	}
}

// TestReadFailure 断言等待页面地址时的出错处理：页面跳转期间的可重试错误不累计，浏览器退出、页面被关闭与会话已关闭立即停止，其余错误累计到上限后停止
func TestReadFailure(t *testing.T) {
	navigating := &bidiCommandError{method: "script.evaluate", code: "no such frame"}
	if failures, stop := readFailure(navigating, 40); stop || failures != 0 {
		t.Fatalf("可重试错误: failures=%d stop=%v，期望 0 false", failures, stop)
	}
	stopped := map[string]error{
		"页面被关闭":    &bidiCommandError{method: "browsingContext.getTree", code: "unknown error", message: "Browsing context got discarded"},
		"浏览器退出":    &browserExited{code: "1"},
		"合并的错误":    errors.Join(navigating, fmt.Errorf("BiDi: %w", &browserExited{code: "0", clean: true})),
		"会话已关闭":    fmt.Errorf("x: %w", ErrSessionClosed),
		"连续出错达到上限": errors.New("denied"),
	}
	for name, err := range stopped {
		failures := 0
		if name == "连续出错达到上限" {
			failures = sessionReadFailures - 1
		}
		if got, stop := readFailure(err, failures); !stop {
			t.Fatalf("%s: 应停止等待，failures=%d", name, got)
		}
	}
	for count := 1; count < sessionReadFailures; count++ {
		if failures, stop := readFailure(errors.New("denied"), count-1); stop || failures != count {
			t.Fatalf("第 %d 次出错: failures=%d stop=%v，期望 %d false", count, failures, stop, count)
		}
	}
}

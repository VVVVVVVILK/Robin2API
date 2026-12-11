package browserid_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/vilk/robin2api/internal/browserid"
	"github.com/vilk/robin2api/internal/camoufoxnative"
)

// TestOpenEndToEnd 用真实的 Camoufox 走一遍完整流程：启动、导航、执行表达式、等到跳回回调地址、登录窗口收到画面、关闭。默认跳过，设置 ROBIN_TEST_CAMOUFOX_EXE 为 Camoufox 可执行文件路径后运行
func TestOpenEndToEnd(t *testing.T) {
	executable := os.Getenv("ROBIN_TEST_CAMOUFOX_EXE")
	if executable == "" {
		t.Skip("未设置 ROBIN_TEST_CAMOUFOX_EXE")
	}
	// 回调端口上没有服务，模拟授权服务把浏览器重定向到无人监听的回调地址
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d", port)
	callback := redirectURI + "/?state=state-1&code=code-1"
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, "<!doctype html><title>start page</title><p>ready</p>")
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, callback, http.StatusFound)
	})
	pages := httptest.NewServer(mux)
	defer pages.Close()

	// 管理页面的远程画面窗口
	view := camoufoxnative.NewLiveView()
	upgrader := websocket.Upgrader{}
	viewServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = view.Serve(r.Context(), connection)
	}))
	defer viewServer.Close()
	viewer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(viewServer.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	var mutex sync.Mutex
	frames := 0
	go func() {
		for {
			kind, _, err := viewer.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				mutex.Lock()
				frames++
				mutex.Unlock()
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	accountDir := t.TempDir()
	session, err := browserid.Open(ctx, browserid.Options{
		ExecutablePath: executable,
		AccountDir:     accountDir,
		View:           view,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer session.Close()
	if _, err := os.Stat(filepath.Join(accountDir, "camoufox-fingerprint.json")); err != nil {
		t.Fatalf("账号目录中没有保存生成的指纹: %v", err)
	}
	if err := session.Navigate(ctx, pages.URL+"/start"); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	if title, err := session.Evaluate(ctx, "document.title"); err != nil || title != "start page" {
		t.Fatalf("Evaluate = %v, err = %v", title, err)
	}
	if _, err := session.WaitForURL(ctx, "https://never.invalid/", 500*time.Millisecond); !errors.Is(err, browserid.ErrTimeout) {
		t.Fatalf("等不到指定地址时 err = %v，期望 ErrTimeout", err)
	}
	if err := session.Navigate(ctx, pages.URL+"/redirect"); err != nil {
		t.Logf("Navigate /redirect: %v", err)
	}
	address, err := session.WaitForURLMatch(ctx, browserid.IsCallback(redirectURI), 30*time.Second)
	if err != nil {
		t.Fatalf("WaitForURLMatch: %v", err)
	}
	if address != callback {
		t.Fatalf("回调地址 = %q，期望 %q", address, callback)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mutex.Lock()
		count := frames
		mutex.Unlock()
		if count > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if frames == 0 {
		t.Fatalf("登录窗口没有收到画面")
	}
}

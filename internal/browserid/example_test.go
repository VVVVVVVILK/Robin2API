package browserid_test

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/websocket"

	"github.com/vilk/robin2api/internal/browserid"
	"github.com/vilk/robin2api/internal/camoufoxnative"
	"github.com/vilk/robin2api/internal/oauth"
)

// Example_openAuthorization 用某个账号的固定指纹与代理启动浏览器完成一次 Google OAuth 授权：打开授权链接，等人远程操作直到页面跳回回调地址，从地址栏取出回调链接交给 PKCE 流程换取令牌。
// 管理页面的远程画面窗口连接 GET /oauth/view 的 WebSocket，把鼠标键盘输入发回来。
func Example_openAuthorization() {
	ctx := context.Background()
	// Robin2API 现有的 PKCE 流程：手动粘贴回调模式，回调地址形如 http://127.0.0.1:18765/?state=...&code=...
	flow, err := oauth.StartManualFlow(ctx, oauth.Config{ClientID: "client-id.apps.googleusercontent.com"})
	if err != nil {
		log.Fatal(err)
	}
	defer flow.Close("DONE")

	// LiveView 把无头浏览器的画面推给管理页面并转发输入；把它交给管理页面的 WebSocket 处理函数
	view := camoufoxnative.NewLiveView()
	upgrader := websocket.Upgrader{}
	http.HandleFunc("GET /oauth/view", func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = view.Serve(r.Context(), connection)
	})

	session, err := browserid.Open(ctx, browserid.Options{
		ExecutablePath: `D:\camoufox\camoufox.exe`,     // 可用 camoufoxnative.FindExecutable 定位或下载
		AccountDir:     `D:\robin\data\accounts\alice`, // AIStudio2API 为该账号保存 camoufox-fingerprint.json 的目录
		Proxy:          "http://user:pass@127.0.0.1:8080",
		View:           view,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()

	if err := session.Navigate(ctx, flow.AuthorizationURL); err != nil {
		log.Fatal(err)
	}
	callback, err := session.WaitForURLMatch(ctx, browserid.IsCallback(flow.RedirectURI), 10*time.Minute)
	if err != nil {
		log.Fatal(err)
	}
	tokens, err := flow.CompleteCallbackURL(callback)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("已取得访问令牌，%d 秒后过期", tokens.ExpiresInSeconds)
}

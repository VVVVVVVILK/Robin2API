package camoufoxnative

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// ExportStorageStateJSON 导出会话浏览器此刻的全部 Cookie（含 HttpOnly）与页面当前来源的 localStorage，返回与
// 账号目录里 storage-state.json 相同格式的 JSON，以及页面此刻的地址；会话已关闭时返回 ErrSessionClosed。
//
// 这个文件是 dayie 构建为了「在服务器浏览器里登录别的网站并保存登录状态」新增的，不属于从 AIStudio2API 移植
// 过来的文件；按上游更新移植文件时保留它。
func (session *Session) ExportStorageStateJSON(ctx context.Context) ([]byte, string, error) {
	login, err := session.active()
	if err != nil {
		return nil, "", err
	}
	pageURL, err := session.CurrentURL(ctx)
	if err != nil {
		return nil, "", err
	}
	origins := map[string]storageOrigin{}
	capturePageOrigin(ctx, login, pageURL, origins)
	state, err := login.exportStorageState(ctx, origins)
	if err != nil {
		return nil, pageURL, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, pageURL, fmt.Errorf("编码 storage state: %w", err)
	}
	return encoded, pageURL, nil
}

// capturePageOrigin 记录 pageURL 所属的 http(s) 来源的 localStorage；页面脚本读不到时跳过
func capturePageOrigin(ctx context.Context, login *loginSession, pageURL string, origins map[string]storageOrigin) {
	parsed, err := url.Parse(pageURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return
	}
	const expression = `JSON.stringify(Object.keys(localStorage).sort().map(name => ({name, value: localStorage.getItem(name)})))`
	encoded, err := login.client.evaluateString(ctx, login.contextID, expression)
	if err != nil {
		return
	}
	var items []localStorageItem
	if err := json.Unmarshal([]byte(encoded), &items); err != nil {
		return
	}
	origin := parsed.Scheme + "://" + parsed.Host
	origins[origin] = storageOrigin{Origin: origin, LocalStorage: items}
}

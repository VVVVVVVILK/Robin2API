package browserid

import "context"

// ExportStorageStateJSON 导出会话浏览器此刻的 Cookie 与页面当前来源的 localStorage（与账号目录里
// storage-state.json 相同的格式），并返回页面此刻的地址；会话已关闭时返回包含 ErrClosed 的错误。
//
// 这个文件是 dayie 构建新增的，不属于从 AIStudio2API 移植过来的文件；按上游更新移植文件时保留它。
func (session *Session) ExportStorageStateJSON(ctx context.Context) ([]byte, string, error) {
	return session.browser().ExportStorageStateJSON(ctx)
}

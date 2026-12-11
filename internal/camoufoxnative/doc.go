// Package camoufoxnative 以纯 Go 启动带固定指纹的 Camoufox 浏览器（Firefox 系），通过 WebDriver BiDi（WebSocket + JSON）驾驭页面，并提供 LiveView：把无头浏览器的画面推给管理页面并转发其中的鼠标键盘输入。
//
// 本包整包移植自开源项目 AIStudio2API（https://github.com/Mag1cFall/AIStudio2API，MIT 许可）的 internal/camoufoxnative，来源 commit 为 486a0ea90e108aa8e7e29bc9c2c4d1ed9014ffdb。移植时只把内部包的 import 路径改为本模块（github.com/vilk/robin2api/internal/...），来源文件保持原样；随包新增的文件只有本文件、session.go（供上层复用登录流程启动逻辑的导出入口）、session_test.go 与 LICENSE.aiStudio2api（来源仓库的 MIT 许可证原文）。
//
// 其中与 AI Studio 业务无关、可独立使用的部分：
//   - login.go 的 startLoginSession：按账户目录中的 camoufox-fingerprint.json 启动 Camoufox 并建立 BiDi 会话；
//   - liveview.go 的 LiveView：把画面与输入经 WebSocket 传递给管理页面；
//   - session.go 的 Session：在上述两者之上给出一组通用的导航、读取地址与执行表达式方法。
package camoufoxnative

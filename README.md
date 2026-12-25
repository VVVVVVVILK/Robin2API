# Robin2API

中文 | [English](README_EN.md)

`Robin2API` 是一款使用 Go 1.24+ 纯标准库构建的轻量多协议 AI 网关，面向 Google Gemini 账号池提供多账号轮询调度、配额实时探测、思考档位按模型独立配置、远程 `models.json` 热同步、多轮对话省流缓存、三级自动出站代理，以及支持中英双语的内嵌式单页 Web 管理台（`go:embed` 单文件打包，零外部运行时依赖）。

> **⚠️ 重要合规提示**：本项目仅限个人学习与技术研究使用，严禁用于任何商业售卖、API 转售、有偿代搭、代充代刷、公开/收费共享池或任何违反上游平台服务条款与法律法规的用途。下载、编译或使用本项目即表示您已阅读并同意文末[免责声明](#免责声明)。

- **作者**：`VILK`
- **版本**：`v1.4.0`
- **许可证**：[MIT License](LICENSE)（Copyright © 2026 VILK）
- **技术栈**：Go 1.24+ 纯标准库（零第三方运行时依赖，不启用 CGO，单页控制台使用 `go:embed` 内嵌）

---

## 核心特性

- **多协议 AI 网关**
  - `GET /v1/models`：按账号池当前实际启用且具备套餐资格的账号动态生成可用模型目录（支持根目录 `models.json` 远程热同步、`gemini-helium` 与 `gemini-hydrogen` 透明兼容别名、自定义模型别名与单模型启停规则）。
  - `POST /v1/chat/completions`：兼容 OpenAI Chat Completions 协议（流式 SSE、非流式响应、函数工具调用、`parallel_tool_calls=false` 单工具强约束、结构化 JSON 输出、纯文本内联附件与多模态图片输入）。
  - `POST /v1/responses`：兼容 OpenAI Responses API 双向转换（完整生命周期 SSE 事件、`type: "custom"` 自定义文本工具、`namespace.tools` 映射、有界内存 `previous_response_id` 历史续聊与思考强度配置）。
  - `POST /v1/messages`：兼容 Anthropic Messages API 双向转换（含思考模式、`disable_parallel_tool_use`、纯文本 `document` 附件、Tool Use / Tool Result 与流式 SSE），可直接对接 Claude Code / Codex 等编程客户端。
  - `POST /mcp`：提供 MCP JSON-RPC 2.0 工具接口。
- **多账号调度与高可用**
  - 支持 Google OAuth PKCE 手动粘贴回调授权、服务条款确认、并发单飞自动续期及订阅等级与配额实时探测。
  - 严格按已确认订阅套餐分级路由（`Free / Plus`、`Pro`、`Ultra`），支持按模型独立配置思考强度（`model_efforts`、`reasoning_effort` / `thinking_level` 或 `模型名@档位`）。
  - 支持多账号轮询、会话粘性绑定、模型感知并发排队控制、限流自动重试、空响应单次自动重试、有界并发一次性会话清理以及多轮对话省流缓存。
  - 支持 `vk-` 独立 API 密钥鉴权、管理台登录限流（支持显式开启反代可信头）与安全会话隔离。
- **三级动态出站代理与运维自检**
  - 当网页「系统设置」出站代理留空时，按优先级自动选择：**手动代理 > 系统环境变量（`HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY`）> Windows 系统代理自动跟随 > 直连**，并在日志中自动脱敏代理凭据。
  - 提供 `/healthz`（支持 `?strict=1` 严格探活）与 `robin2api healthcheck` 命令行健康检查子命令。
- **内置纯 Go 零依赖 Cloudflare Tunnel 公网穿透（v1.4.0 新增）**
  - 无需安装或下载 `cloudflared`，电脑、服务器、Android 四端通用，且自动复用网关出站代理配置（国内环境也能稳定接入 Cloudflare 边缘节点）。
  - **临时域名（Quick Tunnel）**：免 Cloudflare 账号，控制台一键开启即可获得临时公网 HTTPS 地址（`https://*.trycloudflare.com`），支持随时一键换新域名与 SSE 零缓冲流式输出。
  - **自备域名（Named Tunnel）**：支持粘贴裸 Base64 Token（`eyJ...`）或完整 `cloudflared service install <token>` 命令接入固定域名，令牌持久化自动脱敏。
  - **默认安全边界**：开启前强制要求已创建至少 1 把未吊销 API Key；公网隧道默认仅放行 `/v1/*`、`/mcp` 与 `/healthz`，自动屏蔽 Web 管理台（返回 `403`），高级用户可按需显式开启管理台公网访问。
- **内嵌单页中英双语 Web 管理台 & Android 版**
  - 默认简体中文，支持登录页与控制台一键切换 **中文 / English**（`localStorage` 持久化）；提供「暖纸浅色（默认）」「暗夜赛博」「奶油复古」三套主题。
  - 覆盖「系统概览（含原生 SVG Token 消耗统计看板）」「账号管理」「模型列表」「API 密钥」「运行日志」「系统设置」六大模块，内置软件内 GitHub Release 自动更新提醒，并完整适配手机窄屏与 Android 签名 APK。

---

## 快速启动

### 方式一：使用预编译发布包

解压对应平台压缩包后直接运行：

- **Windows**：双击 `start.bat`（自动编译或启动）或直接运行 `robin2api.exe`
- **Linux / macOS**：执行 `chmod +x robin2api && ./robin2api`
- **Android**：安装 `Robin2API-v1.4.0-android-arm64.apk`，启动本地前台服务即可在内置控制台或手机端 AI 客户端中访问 `http://127.0.0.1:8787/v1`

默认监听 `http://127.0.0.1:8787`，首次打开网页管理台按引导设置管理员密码后即可使用。

### 方式二：源码编译（Go 1.24+）

```bash
# 运行静态检查与全部单元测试
go vet ./...
go test ./...

# 跨平台无 CGO 干净编译（剥离本机路径与调试符号）
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api.exe ./cmd/robin2api
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api ./cmd/robin2api
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api ./cmd/robin2api
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o robin2api ./cmd/robin2api
```

### 常用环境变量

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `ROBIN_HOST` | `127.0.0.1` | 监听地址 |
| `ROBIN_PORT` | `8787` | 监听端口 |
| `ROBIN_DATA_DIR` | `./data` | 配置与账号状态持久化目录 |
| `ROBIN_ADMIN_PASSWORD` | 空（首次网页设置） | 可选预设管理台登录密码 |
| `ROBIN_TRUST_PROXY_HEADERS` | `false` | 设为 `1` 或 `true` 时，仅对回环/私网来源信任反代客户端 IP 头（用于管理台限流隔离） |
| `ROBIN_MODELS_URL` | 仓库 `models.json` Raw 地址 | 可选覆盖远程模型目录同步地址 |
| `ROBIN_OAUTH_CLIENT_ID` | 内置默认值（可选环境变量或 `config.json` 覆盖） | 可选自定义 Google OAuth Client ID |
| `ROBIN_OAUTH_CLIENT_SECRET` | 内置默认值（可选环境变量或 `config.json` 覆盖） | 可选自定义 Google OAuth Client Secret |
| `HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY` | 空 | 可选环境变量代理（优先级低于网页手动代理） |

### 接口调用示例

```bash
# 查询当前账号池可用模型
curl -s http://127.0.0.1:8787/v1/models \
  -H "Authorization: Bearer vk-你的密钥"

# OpenAI Chat Completions
curl -s http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer vk-你的密钥" \
  -H "Content-Type: application/json" \
  -d '{"model":"gemini-neon","messages":[{"role":"user","content":"你好"}]}'

# Anthropic Messages API
curl -s http://127.0.0.1:8787/v1/messages \
  -H "x-api-key: vk-你的密钥" \
  -H "Content-Type: application/json" \
  -d '{"model":"gemini-neon","max_tokens":256,"messages":[{"role":"user","content":"你好"}]}'

# 严格健康检查（同时可用于容器探针）
./robin2api healthcheck --strict
```

---

## 免责声明

1. **仅限个人学习与技术研究**：本项目（`Robin2API`）仅用于个人学习、技术交流与协议互操作性研究，严禁将本项目（或其源码、编译产物、衍生服务）用于任何形式的商业售卖、API 转售、有偿代搭、代充代刷、公开或收费算力共享池，以及任何违反法律法规的用途。
2. **无官方关联**：本项目与 Google LLC、OpenAI、Anthropic 或任何其他上游平台均无任何隶属、合作、授权或背书关系。涉及的商标、产品名称及服务权益均归其各自权利人所有。
3. **合规与风险自负**：通过非官方客户端或网关调用接口可能违反上游平台的用户服务协议（ToS），并可能引发账号受限、配额清零、封禁及其他合规风险。使用者必须在遵守当地法律法规及个人自用范围内谨慎使用本项目；因使用、修改或滥用本项目产生的一切直接或间接后果（包括但不限于账号损失、数据损失及法律责任）均由使用者本人自行承担，项目作者不承担任何责任。
4. **条款生效**：任何个人或组织在下载、克隆、编译、部署或使用本项目的任意部分时，即视为已充分阅读、理解并完全同意上述全部条款；如不同意，请立即停止使用并删除本项目全部文件。

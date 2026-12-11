# Robin2API

`Robin2API` 是一款使用 Go 构建的轻量多协议 AI 网关，面向 Google Gemini 账号池提供多账号轮询调度、配额实时探测、多轮对话省流缓存、三级自动出站代理，以及内嵌式单页 Web 管理台（`go:embed` 单文件打包，运行时只依赖少数几个 Go 库）。

> **⚠️ 重要合规提示**：本项目仅限个人学习与技术研究使用，严禁用于任何商业售卖、API 转售、有偿代搭、代充代刷、公开/收费共享池或任何违反上游平台服务条款与法律法规的用途。下载、编译或使用本项目即表示您已阅读并同意文末[免责声明](#免责声明)。

- **作者**：`VILK`
- **版本**：`v1.1.0-dayie.7`（在上游 `v1.1.0` 之上加了「每个账号单独设置出口」「在服务器浏览器里授权」和「在服务器浏览器里打开网页并保存登录状态」）
- **许可证**：[MIT License](LICENSE)（Copyright © 2026 VILK）
- **技术栈**：Go 1.26+，不启用 CGO，单页控制台使用 `go:embed` 内嵌；运行时依赖 `gofrs/flock`、`gorilla/websocket`、`klauspost/compress`、`golang.org/x/net`、`golang.org/x/sys`（均随「在服务器浏览器里授权」从 AIStudio2API 移植，许可见 `LICENSE.aiStudio2api`）

---

## 核心特性

- **多协议 AI 网关**
  - `GET /v1/models`：按账号池当前实际启用且具备资格的账号动态生成可用模型目录（无有效账号时返回空列表），支持自定义模型别名与单模型启停规则。
  - `POST /v1/chat/completions`：兼容 OpenAI Chat Completions 协议（流式 SSE、非流式响应、函数工具调用、结构化 JSON 输出与多模态图片输入）。
  - `POST /v1/responses`：兼容 OpenAI Responses API 双向转换（含推理强度配置与流式事件）。
  - `POST /v1/messages`：兼容 Anthropic Messages API 双向转换（含思考模式、Tool Use / Tool Result 与流式 SSE），可直接对接 Claude Code 等客户端。
  - `POST /mcp`：提供 MCP JSON-RPC 2.0 工具接口。
- **多账号调度与高可用**
  - 支持 Google OAuth PKCE 手动粘贴回调授权、服务条款确认、并发单飞自动续期及订阅等级与配额实时探测。
  - **在服务器浏览器里授权**（dayie 版新增）：在管理台里打开一个远程窗口，直接操作服务器上的浏览器完成 Google 登录，登录成功后自动完成授权，不用再复制回调链接。浏览器带每个账号自己的指纹：可以沿用 AIStudio2API 为这个账号生成的指纹（两个网关共用同一份），也可以用账号已有的或新生成的指纹。同一时间只能有一个授权窗口。新建的指纹，语言和时区按账号出口所在地取值（与 AIStudio2API 相同）。选用的 AIStudio2API 指纹如果连同一个账号的登录状态一起同步了过来（`<数据目录>/logins/ais/<账号>/storage-state.json`），授权时浏览器带上这份登录状态：Google 已经认得这个账号，一般只需点「同意」，不用再输密码；弹窗里可以取消勾选，每次打开弹窗都是默认勾上的。给已有账号重新授权时，如果它上一次用的就是 AIStudio2API 里某个账号的指纹、而那个账号带着登录状态，默认选中的是这一项。这份登录状态只在一次授权的工作目录里使用，授权结束就删除。授权窗口随管理台登录一起结束：退出登录后窗口关闭、未完成的授权取消；刷新页面时正在进行的授权窗口重新打开。
  - **每个账号单独设置出口**（dayie 版新增）：每个账号可以绑定一个代理地址或一个出口节点，访问 Google 时走这个出口；留空时使用「系统设置」里的出站代理。
  - **在服务器浏览器里打开网页并保存登录状态**（dayie 版新增）：在「Google 账号授权」弹窗里填一个网址（留空是 X 的注册页），用弹窗里选好的出口、指纹和「沿用登录状态」的勾选，在服务器上的浏览器里打开它；用途是用同一个 Google 账号注册或登录别的网站（例如 X），网站看到的浏览器设备和网络与 AIStudio2API 里相同。你在远程窗口里手动完成注册或登录后点窗口上的「保存登录状态」，服务器把这个网站自己的 Cookie 和网页本地存储存到 `<数据目录>/weblogins/<网站>/<账号>/storage-state.json`（仅服务用户可读；带进去的 Google 登录状态不另存一份，旁边的 `source.json` 记着它是哪个账号、经哪个出口保存的）。直接关闭窗口则什么都不保存。这个窗口与授权窗口共用同一个名额，同一时间只有一个服务器浏览器；窗口随管理台登录一起结束，刷新页面时正在进行的窗口重新打开；一个窗口最多开 20 分钟。
  - 支持多账号轮询、会话粘性绑定、模型感知并发排队控制、限流自动重试、空响应单次自动重试以及多轮对话省流缓存。
  - 支持 `vk-` 独立 API 密钥鉴权与管理台密码隔离。
- **三级动态出站代理与出口节点**
  - 当网页「系统设置」出站代理留空时，按优先级自动选择：**手动代理 > 系统环境变量（`HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY`）> Windows 系统代理自动跟随 > 直连**。
  - 实时响应本地代理开关与端口切换，无需重启服务；在无系统代理的 Linux / macOS 服务器环境下自动直连。
  - 可以用 `ROBIN_EGRESS_NODES_FILE` 指定出口节点清单（JSON 数组，每项含 `name` 与 `port`），管理台里给账号选出口时直接从清单里选。
- **内嵌单页 Web 管理台**
  - 提供「暗夜赛博（默认）」「暖纸浅色」「奶油复古」三套主题一键切换（`localStorage` 持久化），覆盖「系统概览」「账号管理」「模型列表」「API 密钥」「运行日志」「系统设置」六大模块。
  - 支持一键并发刷新全部账号额度、查看周额度明细弹窗、四级内存日志实时检索与代理连通性测速。

---

## 快速启动

### 方式一：使用预编译发布包

解压对应平台压缩包后直接运行：

- **Windows**：双击 `start.bat`（自动编译或启动）或直接运行 `robin2api.exe`
- **Linux / macOS**：执行 `chmod +x robin2api && ./robin2api`

默认监听 `http://127.0.0.1:8787`，首次打开网页管理台按引导设置管理员密码后即可使用。

### 方式二：源码编译（Go 1.26+）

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
| `ROBIN_OAUTH_CLIENT_ID` | 内置默认值（可选环境变量或 `config.json` 覆盖） | 可选自定义 Google OAuth Client ID |
| `ROBIN_OAUTH_CLIENT_SECRET` | 内置默认值（可选环境变量或 `config.json` 覆盖） | 可选自定义 Google OAuth Client Secret |
| `ROBIN_EGRESS_NODES_FILE` | 空 | 出口节点清单文件（JSON），填了之后管理台可以按名称选择出口节点 |
| `ROBIN_CAMOUFOX_PATH` | 空 | 「在服务器浏览器里授权」使用的浏览器程序路径（Camoufox，需与 AIStudio2API 使用同一个版本 `159.0-beta.44-stealth.1`）；留空时该功能显示为不可用，手动粘贴回调的授权方式不受影响。Linux 上还需要 Xvfb 和 GTK 3 等运行库 |
| `HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY` | 空 | 可选环境变量代理（优先级低于网页手动代理） |

dayie 版新增的管理台接口（都需要管理台登录，写操作带 `X-CSRF-Token`）：

| 接口 | 说明 |
| --- | --- |
| `GET /api/console/fingerprints` | 服务器浏览器是否可用、可以沿用的指纹清单，以及正在进行的授权（`running`）或正在打开的网页（`web`），页面刷新后据此重新打开窗口 |
| `POST /api/console/accounts/oauth/browser/begin` | 在服务器浏览器里开始一次授权（请求体含 `fingerprint`：`{"source":"ais","name":"…"}`、`{"source":"account"}` 或 `{"source":"new"}`） |
| `GET /api/console/accounts/oauth/browser/{id}` | 这次授权的进度：`starting` → `waiting`（等待你在窗口里登录）→ `finishing` → `done`，出错时为 `failed` |
| `GET /api/console/accounts/oauth/browser/{id}/view` | 远程窗口的 WebSocket，只接受本站页面发起的连接 |
| `DELETE /api/console/accounts/oauth/browser/{id}` | 关闭窗口并结束这次授权 |
| `POST /api/console/weblogin/begin` | 在服务器浏览器里打开一个网址（请求体含 `url`、`proxy`，以及 `fingerprint`：`{"source":"ais","name":"…"}` 或 `{"source":"account"}` 配 `target_account_id`；`reuse_login` 不填时带上登录状态） |
| `GET /api/console/weblogin/{id}` | 这次打开的进度：`starting` → `open`（等你操作并保存）→ `saving` → `done`（`saved_to` 是保存位置、`cookies` 是保存的 Cookie 数），出错时为 `failed` |
| `POST /api/console/weblogin/{id}/save` | 保存这个网站此刻的登录状态（窗口保持打开，保存完成后自动关闭） |
| `GET /api/console/weblogin/{id}/view` | 远程窗口的 WebSocket，只接受本站页面发起的连接 |
| `DELETE /api/console/weblogin/{id}` | 关闭窗口并结束这次打开（没有保存的不保留） |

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
```

---

## 免责声明

1. **仅限个人学习与技术研究**：本项目（`Robin2API`）仅用于个人学习、技术交流与协议互操作性研究，严禁将本项目（或其源码、编译产物、衍生服务）用于任何形式的商业售卖、API 转售、有偿代搭、代充代刷、公开或收费算力共享池，以及任何违反法律法规的用途。
2. **无官方关联**：本项目与 Google LLC、OpenAI、Anthropic 或任何其他上游平台均无任何隶属、合作、授权或背书关系。涉及的商标、产品名称及服务权益均归其各自权利人所有。
3. **合规与风险自负**：通过非官方客户端或网关调用接口可能违反上游平台的用户服务协议（ToS），并可能引发账号受限、配额清零、封禁及其他合规风险。使用者必须在遵守当地法律法规及个人自用范围内谨慎使用本项目；因使用、修改或滥用本项目产生的一切直接或间接后果（包括但不限于账号损失、数据损失及法律责任）均由使用者本人自行承担，项目作者不承担任何责任。
4. **条款生效**：任何个人或组织在下载、克隆、编译、部署或使用本项目的任意部分时，即视为已充分阅读、理解并完全同意上述全部条款；如不同意，请立即停止使用并删除本项目全部文件。

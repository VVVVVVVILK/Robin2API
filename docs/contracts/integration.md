# D+C 并行开发接线与写入边界 v1

状态：阶段 0 冻结；目标是让 C/D/F/R/G/A 在统一基线上并行而不争写共享文件。
统一约束：只用模拟服务和合成数据；C2 保持禁用；只有 A 修改共享启动、路由注册和设置接线。

## 1. 模块写入边界

| 模块 | 独占写入范围 | 禁止/需等待 | 交付接口 |
|---|---|---|---|
| C 用量计量 | `internal/usage/` 新增事件、v2 存储、迁移、健康文件及测试 | 不改四类 handler、engine、server；不直接写 `tracker.go` 调用点 | `NewSuccessEvent`、`Recorder`、查询 Reader |
| D 额度查询 | `internal/quota/`、`internal/gateway/usage_query.go`、`internal/gateway/usage_query_test.go` | 不改 `server.go/admin.go/store.go`；不接路由 | `quota.NewService`、`quota.NewHandler` |
| F 对话任务 | `internal/conversations/`、`internal/gateway/conversations_dc.go` 及对应新测试 | 不改 `server.go/admin.go/cache/prefix.go/engine/turn.go`；缓存适配由 A 接线 | `conversations.NewService/NewHandler`、Protector |
| R 既有修复 | 仅 H1–H3 所列共享文件及回归测试 | 不加入 D+C 新功能；与 A/G 按下列顺序串行 | H1/H2/H3 修复和反例测试 |
| G 管理台 | `internal/webui/static/{index.html,app.js,style.css}`、前端交互测试 | R 的 H1 UI 修复合入前不得写 `app.js`；不改 Go | 用量/额度/对话/任务界面，C2 禁用态 |
| A 集成 | `cmd/robin2api/main.go`、`internal/gateway/server.go`、新 `dc_routes.go/dc_settings.go`、最终共享接线 | R 合入前不改 `admin.go/store.go/turn.go/openai.go/responses.go/anthropic.go` | 构造函数、路由、设置、计量完成点和缓存适配 |

辅助边界：

- B 只写 `docs/cc-switch/` 和本地假接口，不修改真实 CC Switch 配置。
- E 可写 `internal/geminihistory/` 模拟适配层及测试；不得提供生产 C2 启用开关，不得把模拟 List/Delete 声明为真实可用。
- H 写独立验收、模拟服务和测试矩阵；需要改共享测试文件时先由 A 协调，不在生产环境压测或故障注入。

## 2. 串行合并顺序

1. 阶段 0：本契约及 fixture 冻结。
2. R 合入 H1–H3 共享修复；C/D/F 同期只在各自新增模块开发，不碰 R 文件。
3. R 合入后，G 取得三个静态文件写权限；A 取得 `store/admin/turn` 和四个计量入口的最终接线权限。
4. A 按 C → D → F 顺序接线，再接 G；E 只提供禁用能力和模拟适配。
5. H 执行全量回归、权限/删除边界、迁移、重启和资源测试。

若主 agent 调整顺序，必须先解决 `app.js`、`admin.go`、`store.go`、`turn.go` 和非流式 handler 的写锁，不能靠并行覆盖合并。

## 3. C：统一事件与计量接线

冻结公开签名：

      func NewSuccessEvent(in SuccessInput) (Event, error)

      type Recorder interface {
          RecordSuccess(ctx context.Context, ev Event) error
          Health() Health
      }

      type Reader interface {
          Report(ctx context.Context, q Query) (Report, error)
          History(ctx context.Context, q Query) (History, error)
      }

A 在唯一完成点调用：

      func (s *Server) recordTurnUsageV2(
          operation usage.Operation,
          req engine.TurnRequest,
          res *engine.TurnResult,
      )

接线不变量：

- `SuccessInput.KeyID = req.OwnerID`，该值已由各 handler 从 `keyRec.ID` 写入；MCP 从 `handleMCP` 的认证结果传入。
- `AccountID/Model/InputTokens/OutputTokens/CachedTokens` 取最终 `TurnResult`；总量由 C 计算和验证。
- `StartedAt` 在 handler 入口保存，`CompletedAt` 在 `ExecuteTurn` 成功返回时生成；`LogicalRequestID` 在同一 handler 内固定。
- 原 `recordTurnUsage(protocol,res)` 不得与 v2 同时写两份。A 选择单一聚合写入点并保留旧 API 视图，迁移由 C 负责。
- Chat/Responses/Messages/MCP ask/search 分别映射 `usage-events.md` 的 Operation；管理员测试、robin_status 和查询路由不调用。

## 4. D：额度与查询 Handler

建议公开签名：

      func NewService(store Store, provider Provider, cfg Config, clock Clock) *Service
      func NewHandler(s *Service) *Handler

      func (h *Handler) Quota(w http.ResponseWriter, r *http.Request, scope Scope)
      func (h *Handler) AdminQuota(w http.ResponseWriter, r *http.Request)
      func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request)

业务 Scope 只能由 A 构造：

      type Scope struct {
          KeyID         string
          ReadOnly      bool
          SharedVisible bool
      }

- A 在 `authenticateBearer` 成功后写入认证记录的 KeyID；D 不读取 `key_id/account_id` 请求参数。
- D 负责 unknown/null、partial/stale、singleflight、快照和刷新语义，不直接序列化 `oauth.QuotaInfo`。
- A 负责功能开关、限流、认证和路由；D 负责请求/响应领域校验。管理员写操作继续由 `requireAdmin` 统一检查 CSRF。

## 5. F：对话服务与缓存适配

冻结签名见 `conversations.md`。A 只调用：

      svc := conversations.NewService(repo, protector, upstream, cfg, clock)
      handler := conversations.NewHandler(svc)

      handler.Capabilities(w, r)
      handler.Preview(w, r, principal)
      handler.CreateJob(w, r, principal)
      handler.Job(w, r, principal)
      handler.Cancel(w, r, principal)
      handler.Retry(w, r, principal)

共享接线点：

- `principal.AdminID` 来自当前管理员会话，不来自表单或业务 Key。
- A 在 `internal/gateway/dc_routes.go` 中注册所有 F 路由；写路由仍包在现有 `requireAdmin` 内，避免重复认证实现。
- A 提供 `Protector` 适配器连接 `Engine.PrefixCache` 和活跃回合状态。F 不直接修改缓存内部结构。
- A 提供 `KnownConversationGateway` 适配现有 RPC；当前 nil error 不得直接当 confirmed。
- 旧即时清理由 A 调用 F 的同一归属/去重/许可入口，保持原尽力清理行为且不启动新批任务。

## 6. A：统一构造、路由与设置

建议新增依赖结构，保留旧构造函数供现有测试使用：

      type DCDependencies struct {
          UsageRecorder  usage.Recorder
          UsageReader    usage.Reader
          Quota          *quota.Service
          Conversations  *conversations.Service
      }

      func NewServerWithDependencies(
          eng *engine.Engine,
          logger *logging.Logger,
          deps DCDependencies,
      ) *Server

      func (s *Server) registerDCRoutes(mux *http.ServeMux)

`NewServerWithLogger` 继续使用安全的默认关闭配置并调用新构造函数；已有测试无需因为新依赖被迫启用功能。

路由注册只集中在 A 的新文件：

      /v1/usage
      /v1/usage/history
      /v1/usage/quota
      /api/admin/usage/quota
      /api/admin/usage/quota/refresh
      /api/admin/conversations/capabilities
      /api/admin/conversations/preview
      /api/admin/conversations/jobs
      /api/admin/conversations/jobs/{id}
      /api/admin/conversations/jobs/{id}/cancel
      /api/admin/conversations/jobs/{id}/retry

`server.go` 只保留构造依赖和一次 `registerDCRoutes(mux)` 调用；`admin.go` 的旧 `GET /api/admin/usage` 和 `POST /clear` 不重复注册。

设置接线遵循 R 的候选状态规则：深度复制候选 Settings → 校验 → 原子落盘 → 发布内存 → 更新调度器。任何一步失败，内存、磁盘和后台任务均保持旧值。

## 7. R：H1–H3 冻结修复契约

### H1 条款选择

- 只有管理员在明确管理操作中主动确认时，才允许 `AcceptMainTerms`；记录账号、条款版本、操作者和确认时间。
- 普通 `ExecuteTurn` 不自动接受条款，不得因 gRPC 9、空错误文本或普通推理而调用确认 RPC。
- 未接受时向推理调用方返回可操作的 412，提示到账号管理操作确认；地区限制单独映射，不能借地区错误自动接受。
- OAuth 的 `accept_terms` 只在管理员当次明确选择时生效；重复回调不得扩大或继承选择。
- 回归断言：未勾选、地区限制、重复回调的确认 RPC 调用数均为 0。

R 写入：`engine/turn.go`、`gateway/admin.go`、`webui/static/app.js`、既有对应测试。

### H2 候选持久化

- `UpdateSettings/UpdateAccount` 等保持现有函数签名时，内部也必须先对候选深复制，包含 map/slice 和嵌套结构。
- 校验和审计加入候选后，原子写盘成功才替换活动状态；写临时文件或 Rename 失败都不发布。
- 保存失败后，后续无关保存不得携带失败变更；OAuth Token 刷新也不能忽略错误后发布。
- 代理、日志级别、队列、调度器和 UI 只在持久化成功后更新。
- 回归覆盖写失败、Rename 失败、下一次无关保存、账号更新及 Token 刷新。

R 写入：`store/store.go`、`gateway/admin.go`、`engine/turn.go`、相关测试。

### H3 非流式提交状态

- Chat、Responses、Messages 非流式默认等待结果确定后再写 HTTP 状态，15 秒心跳不得提前提交 200。
- 默认关闭 `newNonstreamKeepalive` 的自动提交；若保留兼容模式，必须显式配置且默认 false，不得改变默认状态语义。
- 晚到 429/503、排队超时和上游失败返回真实非 200 状态及适用 Retry-After，不再依赖 `X-Robin-Keepalive`。
- 流式 SSE 的现有事件名、顺序、ID、心跳和错误帧保持兼容；H3 不改变工具调用和 SSE 生命周期。
- 长任务推荐使用 SSE；非流式回归至少覆盖 16 秒后 429/503 和队列超时。

R 写入：`gateway/keepalive.go/openai.go/responses.go/anthropic.go` 及相关测试。A 的计量接线必须等 R 合入后再改这些 handler。

## 8. G：界面冻结边界

- 只调用本契约路由，不读取其他 Key 明文，不在浏览器保存管理 CSRF 之外的凭据。
- 默认智能模式；切换账号/时间范围立即废弃旧预览。全量模式入口固定禁用并展示 C2 原因和官方链接。
- 用量数字与 fixture 一致，缓存不重复加入总量；额度 unknown/null 显示“未知”，stale 显示原快照时间。
- 任务页区分受理、确认、已不存在、跳过、失败和未知；partial/needs_review 不得显示为全部清空。
- 新批量和定时开关默认关闭；清空本地用量与删除远端对话使用完全不同文案和确认。

## 9. 共享测试 fixture 与完成点

- `fixtures/usage-dual-key-timezone.json`：C/D/H 共用计量、时区、去重和重启期望。
- `fixtures/quota-partial-unavailable.json`：D/G/H 共用 unknown、stale、部分失败和不可聚合期望。
- `fixtures/conversations-mixed-active-cache.json`：F/G/H 共用来源、保护、跨账号同 ID 和 C2 禁用期望。
- `../cc-switch/fixtures/cc-switch-cases.json`：B/D/G/H 共用 HTTP 状态、额度窗口和脱敏错误样例。

任何实现不得通过修改 fixture 期望来掩盖重复计量、跨 Key 泄漏、未知补零、活跃会话删除或 C2 误启用；变更须先经 A 契约评审。

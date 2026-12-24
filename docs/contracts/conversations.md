# 对话归属、预览与清理任务契约 v1

状态：v1 对话归属与清理契约。
范围：C1 仅清理有本地创建证据的已知 ID；C2 `all` 当前禁用。

## 1. 归属台账

联合主键固定为 `(AccountID, ConversationID)`。不同账号出现相同 ConversationID 时不得去重、串号或共享游标。

      type Origin string
      const (
          OriginGateway Origin = "gateway"
          OriginManual  Origin = "manual"
          OriginUnknown Origin = "unknown"
      )

      type EvidenceKind string
      const (
          EvidenceGatewayCreated EvidenceKind = "gateway_created"
          EvidenceNone           EvidenceKind = "none"
      )

      type Record struct {
          AccountID        string       `json:"account_id"`
          ConversationID   string       `json:"conversation_id"`
          ExpectedSubject  string       `json:"expected_subject"`
          Origin           Origin       `json:"origin"`
          Evidence         EvidenceKind `json:"evidence"`
          FirstObservedAt  time.Time    `json:"first_observed_at"`
          LastActivityAt   *time.Time   `json:"last_activity_at"`
          CleanupState     string       `json:"cleanup_state"`
          Attempts         int          `json:"attempts"`
          LastErrorClass   string       `json:"last_error_class"`
          TrackingComplete bool         `json:"tracking_complete"`
      }

- 只有本网关在实际创建路径拿到可信 ConversationID 时，才同时写 `OriginGateway` 和 `EvidenceGatewayCreated`。续聊只更新既有记录。
- 旧记录、手动对话、外部或来源不明 ID 一律不能进入 C1 候选。不得按标题、时间、模型或邮箱猜测来源。
- `ExpectedSubject` 来自本地已验证 OIDC `sub`，不是邮箱。重连为不同 subject 时旧预览失效并停止该账号处理。
- 在可信 ID 可用时尽早记录，覆盖成功、重试切号、超时和中途断开。台账写失败须标 `TrackingComplete=false`；存在影响候选完整性的缺口时禁止批删。
- 不保存正文、标题、提示词、Token、Cookie 或完整上游响应。管理 UI 只显示必要元数据和计数。

## 2. 时间与预览请求

`POST /api/admin/conversations/preview` 仅接受 `mode:"gateway"`：

      {
        "mode": "gateway",
        "account_ids": ["acc_demo_a", "acc_demo_b"],
        "from": "2026-12-01T00:00:00+08:00",
        "to": "2026-12-15T00:00:00+08:00"
      }

- `account_ids` 必填、非空、去重且不得默认代表“全部账号”。`from/to` 必须同时省略或同时提供，采用左闭右开 `[from,to)`。
- 过滤字段是 `LastActivityAt`，展示时区固定 `Asia/Shanghai`。时间过滤存在时，时间为 null 的记录不进入候选，并单列 `time_unknown`。
- 两个时间都省略只表示“当前选定账号的全部已追踪 gateway 记录”，不表示 Gemini 网页全量历史，更不是 `all` 模式。
- 预览和执行前均重新核验账号身份、归属、活跃状态和清单版本。

预览响应：

      {
        "preview_id": "prev_demo_001",
        "mode": "gateway",
        "principal_id": "admin_demo_session",
        "filters_hash": "sha256:synthetic",
        "listing_version": "sha256:synthetic",
        "created_at": "2026-12-22T04:00:00Z",
        "expires_at": "2026-12-22T04:05:00Z",
        "accounts": [
          {"account_id":"acc_demo_a","subject":"sub_demo_a","identity_verified":true}
        ],
        "candidates": [],
        "protected": [],
        "excluded": [],
        "counts": {},
        "complete": true,
        "delete_calls": 0
      }

- 服务端冻结候选、保护项、排除项、筛选条件、账号身份、管理员和 5 分钟有效期；客户端不能替换清单。
- `listing_version` 是规范化冻结内容的 SHA-256。预览后出现的新对话不进入旧批次；清单版本、设置、身份或保护状态语义变化使旧预览失效。
- `complete=false`、台账不完整、账号身份无法核实或候选超过 500 时不得创建可执行预览。
- 预览阶段禁止调用删除，禁止通过试删探测能力。`delete_calls` 是测试不变量，不是依赖客户端上报。

## 3. 创建、确认和幂等

`POST /api/admin/conversations/jobs` 只接受 `preview_id + confirm + Idempotency-Key`，不得接受客户端自报 `conversation_ids`。

服务端必须验证：预览存在且未过期、当前管理员一致、账号及 subject 一致、mode/candidate_count/account_ids/acknowledge 与冻结内容完全一致、追踪仍完整、功能仍启用。失败分别返回 `api.md` 的 400/403/409/503。

- 同一管理员、同一路由、同一幂等键和同一规范化正文返回原任务 202，不新增删除。
- 同键不同正文返回 409、`ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT`。
- 每项删除的幂等键由 `job_id + AccountID + ConversationID + attempt` 稳定派生；重试沿用逻辑项身份，不扩大清单。
- 每项总尝试最多 3 次。已派发但结果未知先复查，不占下一次盲目删除尝试，不直接重删。

## 4. 任务状态机

      type JobState string
      const (
          JobQueued      JobState = "queued"
          JobRunning     JobState = "running"
          JobCancelling  JobState = "cancelling"
          JobCancelled   JobState = "cancelled"
          JobSucceeded   JobState = "succeeded"
          JobPartial     JobState = "partial"
          JobFailed      JobState = "failed"
          JobNeedsReview JobState = "needs_review"
      )

| 当前 | 允许迁移 | 条件 |
|---|---|---|
| queued | running、cancelled | 开始派发或取消尚未派发的任务 |
| running | cancelling、needs_review | 收到取消；遇到身份变化、未知结果或重启恢复 |
| running | succeeded、partial、failed | 全部在途项有最终分类后按计数决定 |
| cancelling | cancelled、needs_review | 停止新派发，等待在途结果；重启转待复核 |
| needs_review | running、cancelled | 只读复核完成后新建受限预览，或管理员取消；不得自动盲目重删 |
| succeeded/partial/failed/cancelled | 无直接执行迁移 | retry 只创建新预览，不改写历史任务 |

终态判定：

- `succeeded`：全部冻结候选均为 `confirmed` 或 `already_absent`，且无失败、未知或待复核。它只表示本预览候选完成，不表示远端历史为空。
- `partial`：至少一项 confirmed/already_absent，同时存在永久失败、可重试失败或执行时新增保护；无未知项。
- `failed`：无 confirmed/already_absent，且存在阻止完成的失败；无未知项。
- `needs_review`：任何 accepted_unconfirmed、超时未知、身份不一致、缺页、持久化状态不明或重启未完成项存在。
- `cancelled`：取消后不再有在途项；保留已完成计数，不撤销远端删除。

每项结果分类固定为 `confirmed/already_absent/accepted_unconfirmed/skipped_protected/failed_retryable/failed_permanent/unknown`。`accepted` 不等于 `confirmed`。

任务接口计数至少包括 `candidates/confirmed/already_absent/accepted_unconfirmed/skipped_protected/failed_retryable/failed_permanent/unknown`，可与冻结清单逐项对账。

## 5. 缓存与活跃会话保护

以下任一条件成立时禁止取得清理资格：

- 正在生成、持有前缀缓存 Lease、存在可用续聊游标、正在提交游标；
- 已存在相同账号和 ConversationID 的清理许可或删除请求；
- 账号身份、清单版本或台账完整性校验失败。

清理许可必须在短锁内原子取得，同时设置 `cleanup_pending`，阻止同一会话的新 Lease、Seed、Commit 和新清理。不得持有全局缓存锁执行网络请求，也不得为清理而取消正在进行的回合。

      type Protection struct {
          Generating    bool `json:"generating"`
          Leased        bool `json:"leased"`
          UsableCursor  bool `json:"usable_cursor"`
          Committing    bool `json:"committing"`
          CleanupPending bool `json:"cleanup_pending"`
      }

      type Permit struct {
          AccountID      string
          ConversationID string
          ListingVersion string
          Generation     uint64
      }

      type Protector interface {
          Inspect(ctx context.Context, accountID, conversationID string) (Protection, error)
          Acquire(ctx context.Context, permit Permit) (bool, error)
          Confirm(ctx context.Context, permit Permit) error
          Release(ctx context.Context, permit Permit, keepProtected bool) error
      }

- `Acquire` 再次检查保护条件并锁定清单版本/代际；失败只记 `skipped_protected`。
- `Confirm` 仅在权威确认 deleted/already_absent 后调用，失效对应游标并推进代际，阻止迟到的提交复活游标。
- 请求未派发的临时失败可释放许可；已派发超时或结果未知必须 `keepProtected=true`，先复查，不自动放开续聊或重删。
- 进程重启后所有内存许可按保守未知处理，未完成项进入 `needs_review`，不自动恢复破坏性操作。

## 6. 重试、取消与重启

- `cancel` 停止派发新项；queued 可直接 cancelled，running 变 cancelling。已发请求不能假装撤回，等待其结果或转待复核。
- `retry` 只处理 `failed_retryable`，生成包含原失败子集的新预览，账号、时间范围和清单来源不得扩大；其他失败和 unknown 不得混入。
- 新预览仍需独立确认和新任务幂等键，原任务审计不可改写。单逻辑项总尝试不得超过 3。
- 429 按已验证的 Retry-After 退避；暂时失败使用有界退避。超时未知先 `Recheck`，不能按普通临时失败重试。
- 重启后 queued/running/cancelling 的未完成破坏性任务一律暂停为 needs_review。管理员只能先查看和复核，之后通过范围不扩大的新预览继续。
- 定时任务默认关闭，停机错过的计划不自动补跑；单实例执行，紧急暂停后停止新任务但保留查询和取消。

## 7. 上游适配与 C2 禁用

C1 的生产适配器只需要已知 ID 删除和复查草案，不需要也不得有历史 List 能力：

      type DeleteStatus string
      const (
          DeleteAccepted      DeleteStatus = "accepted"
          DeleteConfirmed     DeleteStatus = "confirmed"
          DeleteAlreadyAbsent DeleteStatus = "already_absent"
          DeleteUnknown       DeleteStatus = "unknown"
      )

      type DeleteRequest struct {
          AccountID       string
          ExpectedSubject string
          ConversationID  string
          ListingVersion  string
          IdempotencyKey  string
      }

      type KnownConversationGateway interface {
          DeleteKnown(ctx context.Context, req DeleteRequest) (DeleteResult, error)
          Recheck(ctx context.Context, req RecheckRequest) (RecheckResult, error)
      }

- 每次返回必须同时匹配 AccountID 和 ExpectedSubject；不匹配停止该账号。
- 现有 Robin RPC 的 nil error 只能先映射为 accepted/unknown，不能直接映射 confirmed。真实删除语义仍待授权测试。
- 模拟器可以实现这些接口，但 `Capabilities` 仍必须返回 `enumeration=unsupported`、`full_clean=unsupported`。
- `mode:"all"` 在服务端统一返回 503、`GEMINI_WEB_HISTORY_API_UNAVAILABLE`；UI 全量按钮禁用。
- 官方入口固定为 `https://myactivity.google.com/product/gemini`、`https://support.google.com/gemini/answer/13278892?hl=zh-Hans`；公开链接使用 `https://gemini.google.com/sharing`。

## 8. F 公开服务与 A 接线接口

      type Principal struct {
          AdminID string
      }

      type Service struct { /* repository, protector, gateway, clock, limits */ }

      func NewService(repo Repository, protector Protector,
          upstream KnownConversationGateway, cfg Config, clock Clock) *Service

      func (s *Service) Capabilities(ctx context.Context) (CapabilityReport, error)
      func (s *Service) Preview(ctx context.Context, p Principal, req PreviewRequest) (Preview, error)
      func (s *Service) CreateJob(ctx context.Context, p Principal,
          req CreateJobRequest, idempotencyKey string) (Job, error)
      func (s *Service) Job(ctx context.Context, p Principal, id string) (Job, error)
      func (s *Service) Cancel(ctx context.Context, p Principal, id string) (Job, error)
      func (s *Service) Retry(ctx context.Context, p Principal, id string) (Preview, error)

      type Handler struct { /* *Service */ }
      func NewHandler(s *Service) *Handler
      func (h *Handler) Capabilities(w http.ResponseWriter, r *http.Request)
      func (h *Handler) Preview(w http.ResponseWriter, r *http.Request, p Principal)
      func (h *Handler) CreateJob(w http.ResponseWriter, r *http.Request, p Principal)
      func (h *Handler) Job(w http.ResponseWriter, r *http.Request, p Principal)
      func (h *Handler) Cancel(w http.ResponseWriter, r *http.Request, p Principal)
      func (h *Handler) Retry(w http.ResponseWriter, r *http.Request, p Principal)

A 在 `internal/gateway` 新文件中负责管理员会话/CSRF 和路由注册，F 不修改 `server.go/admin.go`。A 还为现有即时清理提供 `ImmediateRequest`，使其复用同一台账、许可和去重路径；新批量功能关闭时仍保持旧即时清理的尽力而为语义。

## 9. 审计

审计字段固定为 `event_id/job_id/principal_id/mode/account_id/conversation_id/action/attempt/result/error_class/at/listing_version`。账号可用内部 ID 或脱敏标签，禁止邮箱、正文、标题、凭据、完整上游响应。

审计保留 30 天；审计删除或轮换不得删除未完成台账。UI 必须分开显示“已发送（云端未核实）”和“已确认”，部分完成不能显示为“清空成功”，本地备份也不能被描述为可恢复远端已删除对话。


### 删除结果的证据范围

保留 accepted_unconfirmed 接口值以兼容历史记录。新版本只在删除 RPC 的 HTTP 状态为 200、媒体类型为 application/grpc 或 application/grpc+proto、唯一 gRPC 状态为 0 且响应为单个完整、未压缩且可解析为 Protobuf 的消息帧时使用该值。消息可以为空。该值只说明调用正常返回，未验证业务字段或云端状态。旧版本记录缺乏足够证据，不能倒推上述检查曾经通过。receipt 是本地关联编号。

缺失、帧数量错误或格式异常的成功响应归入 unknown，保留防重，禁止自动重放。云端核对必须在相同账号中查看原始对话，确认原文是否可打开。未登录、权限不足、链接错误或列表延迟不能作为删除证明。

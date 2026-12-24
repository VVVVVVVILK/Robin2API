# 统一用量事件与迁移契约 v1

状态：v1 用量事件与迁移契约。
关联代码：`gateway.authenticateBearer`、`engine.TurnRequest.OwnerID`、`engine.TurnResult.AccountID`、`usage.Tracker`。

## 1. 计量不变量

1. 用户侧一次逻辑推理成功只产生一个事件；上游重试、空响应重试、工具修复、前缀回退和账号切换不得重复计数。
2. `KeyID` 来自 handler 认证成功的 `APIKeyRecord.ID`，经现有 `TurnRequest.OwnerID` 传递。`AccountID` 取最终成功 `TurnResult.AccountID`。二者都不得信任请求参数。
3. `total_tokens = input_tokens + output_tokens`；`cached_tokens` 是 `input_tokens` 的子集，满足 `0 <= cached_tokens <= input_tokens`，不得再次加入总量。
4. 当前引擎按 UTF-8 字节数估算 Token，因此首版 `estimated=true`、`token_source="estimate"`。未验证的上游计数不得伪装成 provider 精确值。
5. 只读查询、健康检查、MCP 状态、管理员定向测试、失败和取消不进入成功用量。失败/取消若需要观测，写入独立运维计数器，不改变本契约五类成功用量。
6. 事件不保存明文 Key、OAuth 凭据、邮箱、提示词、回答、工具参数、标题或完整上游响应。

## 2. 冻结 Event 结构

JSON 字段和 Go 草案如下；`time.Time` 以 RFC 3339 带偏移输出，持久化 UTC。

      type Event struct {
          SchemaVersion   int       `json:"schema_version"`
          EventID         string    `json:"event_id"`
          LogicalRequestID string   `json:"logical_request_id"`
          KeyID           string    `json:"key_id"`
          AccountID       string    `json:"account_id"`
          Protocol        Protocol  `json:"protocol"`
          Operation       Operation `json:"operation"`
          Model           string    `json:"model"`
          StartedAt       time.Time `json:"started_at"`
          CompletedAt     time.Time `json:"completed_at"`
          Outcome         Outcome   `json:"outcome"`
          InputTokens     int64     `json:"input_tokens"`
          OutputTokens    int64     `json:"output_tokens"`
          CachedTokens    int64     `json:"cached_tokens"`
          TotalTokens     int64     `json:"total_tokens"`
          Estimated       bool      `json:"estimated"`
          TokenSource     string    `json:"token_source"`
      }

      type Protocol string
      const (
          ProtocolChat      Protocol = "chat"
          ProtocolResponses Protocol = "responses"
          ProtocolMessages  Protocol = "messages"
          ProtocolMCP       Protocol = "mcp"
      )

      type Operation string
      const (
          OperationChatCompletions Operation = "chat.completions"
          OperationResponsesCreate Operation = "responses.create"
          OperationMessagesCreate  Operation = "messages.create"
          OperationMCPAsk          Operation = "mcp.robin_ask"
          OperationMCPSearch       Operation = "mcp.robin_search"
      )

      type Outcome string
      const OutcomeSuccess Outcome = "success"

字段约束：

- `schema_version=1`。`EventID` 非空且全局唯一，最大 128 字节；`LogicalRequestID` 在同一次 handler 执行期间稳定。
- 推荐 handler 在进入业务逻辑时生成随机 `LogicalRequestID`，`EventID` 由命名空间和该 ID 做 SHA-256 派生。不得使用上游 conversation ID、请求正文或客户端 `Idempotency-Key` 代替。
- `KeyID/AccountID/Model/StartedAt/CompletedAt` 必填。`CompletedAt` 决定自然日归属，`StartedAt` 只用于诊断；`CompletedAt >= StartedAt`。
- `Model` 使用最终结果的规范模型 ID，不使用用户别名或自报模型。MCP ask/search 共用 `ProtocolMCP`，由 `Operation` 区分。
- 五类计数均为非负整数；持久化前再次验证总量和缓存子集关系。`Outcome` 当前只能为 `success`。

## 3. 去重与持久化语义

- 事件存储对 `EventID` 建唯一约束或唯一索引。重复交付同一 EventID 必须返回原记录，不得再次聚合。
- 同一 `LogicalRequestID` 出现不同 EventID 或不同内容属于冲突，写入 `ROBIN_USAGE_DEDUP_CONFLICT` 健康状态并停止覆盖，不能静默双计或替换。
- 去重键只保证一次逻辑请求，不保证不同客户端请求业务内容相同。最终成功账号只能写一次，失败尝试没有独立成功事件。
- 建议采用版本化独立文件 `usage-events-v2.json`，包含 `events`、按日/Key/账号/模型聚合、迁移标记和健康状态。写临时文件并原子替换，失败时保留旧文件。
- 聚合发布与事件持久化必须处于同一候选事务：先形成候选事件和聚合，落盘成功后发布内存；失败标记 dirty 并有界重试，不静默丢弃。
- 明细、维度和待写队列必须有界。达到上限时返回明确健康降级并阻止无界内存增长，不能通过覆盖旧事件来制造成功假象。
- 每个 Event 只存必要元数据。界面需要名称时再关联当前 Key/账号；重命名保留历史，删除后显示匿名稳定 ID。

建议 C 提供的不依赖 engine/gateway 的公开签名：

      type SuccessInput struct {
          EventID, LogicalRequestID string
          KeyID, AccountID         string
          Protocol                 Protocol
          Operation                Operation
          Model                    string
          StartedAt, CompletedAt   time.Time
          InputTokens              int64
          OutputTokens             int64
          CachedTokens             int64
          Estimated                bool
          TokenSource              string
      }

      func NewSuccessEvent(in SuccessInput) (Event, error)

      type Recorder interface {
          RecordSuccess(ctx context.Context, ev Event) error
          Health() Health
      }

      type Health struct {
          State               string     `json:"state"`
          LastSuccessAt       *time.Time `json:"last_success_at"`
          LastErrorCode       string     `json:"last_error_code"`
          ConsecutiveFailures int        `json:"consecutive_failures"`
          PendingEvents       int        `json:"pending_events"`
          RejectedEvents      int64      `json:"rejected_events"`
      }

A 只负责从现有 `turnReq.OwnerID` 和 `TurnResult` 组装 `SuccessInput`；C 不修改四类入口，不创建 import cycle。

## 4. 成功、失败与取消口径

| 场景 | 成功用量事件 | 说明 |
|---|---|---|
| Chat/Responses/Messages 非流式最终结果成功 | 恰好 1 条 | 以 `ExecuteTurn` 最终成功结果为准 |
| Chat/Responses/Messages 流式最终完成 | 恰好 1 条 | 最终终止事件已按协议生成，客户端稍晚断开不改变已完成事实 |
| MCP `robin_ask` / `robin_search` 成功 | 恰好 1 条 | `robin_status` 不计 |
| 重试/切号后成功 | 恰好 1 条 | 归最终成功账号 |
| 最终失败、排队失败、上游失败 | 0 条 | 可写独立失败运维计数 |
| 客户端取消或 499，且 `ExecuteTurn` 尚未成功返回 | 0 条 | 可写独立取消运维计数 |
| `ExecuteTurn` 已成功返回后客户端断开 | 恰好 1 条 | 完成点已经确定；写回失败不得造成第二次计量 |
| 管理员测试、健康检查、额度/用量查询 | 0 条 | 查询调用链不得调用 `RecordSuccess` |

唯一完成点定义为 `ExecuteTurn` 返回最终成功结果。A 在四类入口的该完成点只调用一次 Recorder；完成点前的取消/失败不计量，完成点后不得因写回或重复收尾再次计量。

## 5. 时间、窗口和筛选

- 统一使用 `Asia/Shanghai` 切日。最近 7 天包含今天和前 6 个自然日。
- 每日序列覆盖完整窗口：有事件为 `observed`，追踪起点后的无事件日期为 `zero`，追踪起点前为 `before_tracking`。
- 无数据与实际零值不得混用。`before_tracking` 计数为 null；`zero` 计数为 0。
- 业务接口始终由认证上下文确定 KeyID；管理接口才可使用 `key_id/account_id/model` 筛选。
- `tracking_since` 是 v2 可靠按键计量的起点，不是旧文件最早一条 recent 的时间。

## 6. 旧数据迁移

- 旧 `usage.json` 保留原 `all_time/daily/recent` 总量和旧 API 字段，不根据最近 50 条反推全量，不按当前 Key/账号比例拆分历史。
- 无法可靠归属的旧汇总进入管理端 `legacy_unassigned`。业务 Key 的 v2 汇总不包含该桶，管理端全局汇总须明确“v2 已归属 + 升级前未分配”的口径。
- 迁移只执行一次，记录 `migration_version`、`migrated_at`、旧文件内容摘要和完成标记。重复启动、重复迁移或崩溃恢复不得翻倍。
- 新版本使用独立文件，旧版回滚只能继续读写旧格式；检测到更高版本时禁止覆盖，并显示恢复方法。
- 损坏旧文件不得静默变成全零；启动可降级运行，但管理端必须显示 `ROBIN_USAGE_STORAGE_CORRUPT` 和保留路径，不泄露文件内容。

## 7. 清空与健康

`POST /api/admin/usage/clear` 在同一候选事务中清除旧格式和 v2 的事件、聚合、明细及迁移后视图，成功才发布空状态。它不得清除额度快照、对话台账、任务审计或账号设置。

清空失败返回旧错误码 `ROBIN_USAGE_CLEAR_FAIL`，旧数据和运行中视图保持一致。后续计量可重新从空状态开始，但 `tracking_since` 更新须明确记录为新的计量周期起点。

管理响应中的 `persistence` 至少包含 `state/last_success_at/last_error_code/consecutive_failures/pending_events/rejected_events`。业务响应只暴露 `state` 和 `estimated` 等必要状态，不返回路径或内部错误正文。任何写盘失败都不得静默显示为持久化成功。

`ROBIN_USAGE_DEDUP_CONFLICT` 和 `ROBIN_USAGE_STORAGE_CORRUPT` 仅作为 persistence 健康枚举，不是额外 HTTP 错误码；HTTP 错误仍使用 `api.md` 的稳定错误表。

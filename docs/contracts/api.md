# ROBIN2API D+F 冻结 HTTP 契约 v1

状态：v1 接口契约。
配套文档：`usage-events.md`、`quota.md`、`conversations.md`、`integration.md`。

## 1. 通用传输约定

- 新接口请求和响应均为 UTF-8 JSON；成功和错误响应都带 `Cache-Control: no-store`。
- 成功响应 `Content-Type` 为 `application/json; charset=utf-8`。错误采用统一信封：

      {
        "error": {
          "code": "ROBIN_PARAM_INVALID",
          "message": "invalid request parameter",
          "retryable": false,
          "details": {}
        }
      }

- `code` 是稳定机器枚举；`message` 可改进，不作为客户端分支依据。`details` 只能含脱敏契约字段，不得含原始上游响应、邮箱、Cookie、令牌、完整 URL、堆栈或其他 Key。
- 方法错误返回 405、`ROBIN_METHOD_FORBIDDEN` 和正确的 `Allow`。路由不存在返回 404、`ROBIN_ROUTE_MISSING`。
- JSON  malformed 返回 400、`ROBIN_PAYLOAD_NOT_JSON`；正文超限返回 413、`ROBIN_PAYLOAD_OVERFLOW`。用量刷新正文上限 32 KiB，对话预览/任务正文上限 64 KiB。
- 所有时间戳使用 RFC 3339 且必须带偏移，持久化优先 UTC。日期切分固定 `Asia/Shanghai`，v1 不接受调用方传入时区。
- `days` 仅允许 7、14、30，默认 7；窗口是今天及之前 `days-1` 个自然日。新接口非法 `days` 返回 400、`ROBIN_USAGE_DAYS_INVALID`。
- 429 必须带整数秒 `Retry-After`。服务端提供该头不代表 CC Switch 会遵守。
- 查询请求不调用模型推理端点、不增加推理请求数或 Token 用量。查询自身的缓存、限流和上游额度 RPC 可单列，不承诺上游请求成本为零。

## 2. 认证、CSRF 与可见范围

| 调用者 | 认证 | CSRF | 数据范围 |
|---|---|---|---|
| 当前业务 Key | `Authorization: Bearer <key>` 或 `x-api-key` | 不适用 | 仅认证记录对应的当前 Key |
| 可选只读查询凭据 | 同上，凭据绑定一个内部 Key ID | 不适用 | 仅绑定的 Key；必须另有 `usage:read` 范围 |
| 管理员 | 现有 `robin2api_console_sid` 会话 | GET/HEAD 不需要 | 管理端允许的账号、Key 和任务元数据 |
| 管理员写操作 | 同上 | `X-CSRF-Token` | 仅在会话和 CSRF 均有效时执行 |

- 管理员未认证统一为 401、`ROBIN_CONSOLE_AUTH_REQUIRED`；CSRF 错误为 403、`ROBIN_CSRF_MISMATCH`。
- 业务凭据缺失、无效或撤销统一为 401、`ROBIN_APIKEY_INVALID`，不区分具体 Key。管理会话、Cookie 或 CSRF Token 不能用于 `/v1`。
- `/v1` 不接受 `key_id`、`account_id`、`scope` 或 `subject` 参数来扩大范围；出现这些参数返回 400、`ROBIN_PARAM_INVALID`。
- Key ID 只能由服务端认证结果 `store.APIKeyRecord.ID` 注入，不能读取请求正文、查询参数或客户端自报 Header。只读凭据与业务 Key 使用不同凭据类型，不得执行推理、管理、清空或对话删除。
- Key 重命名不改变历史归属；撤销后不能读取历史。删除 Key 后管理端仅保留匿名稳定 ID 历史，不恢复明文。
- 业务响应不返回账号 ID、邮箱、其他 Key、内部错误详情或原始上游字段。管理员接口也不返回明文 Key、OAuth Token 或 Cookie。

## 3. 默认关闭与兼容性开关

新设置通过现有 `PATCH /api/console/settings` 管理，要求管理员会话和 CSRF。候选状态持久化成功后才发布到内存和调度器。

| 设置 | 默认 | 冻结行为 |
|---|---:|---|
| `dc_enabled` | `false` | D+F 新模块总开关；关闭时不启动新后台任务 |
| `usage_query_enabled` | `false` | 关闭时三个 `/v1/usage*` 路由返回 503、`ROBIN_FEATURE_DISABLED` |
| `usage_read_only_credentials_enabled` | `false` | 关闭时不接受专用只读查询凭据；普通业务 Key 规则不变 |
| `quota_background_refresh_enabled` | `false` | 不启动后台额度刷新；手动刷新仍须显式请求 |
| `quota_refresh_interval_seconds` | `900` | 允许 300–86400；只影响启用后的后台刷新 |
| `quota_cache_ttl_seconds` | `300` | 允许 60–3600；过期快照标记 stale，不自动清零 |
| `business_shared_pool_visible` | `false` | 关闭时 `/v1/usage/quota` 返回 200、`scope:"none"`、`windows:[]` |
| `conversation_cleanup_enabled` | `false` | 禁止新预览、新任务和重试；保留历史任务查询和取消 |
| `conversation_schedule_enabled` | `false` | 不创建定时清理；手动任务也须单独启用清理 |
| `conversation_schedule_interval_minutes` | `30` | 巡检间隔 5–1440 分钟 |
| `conversation_schedule_since` | 空 | 部署时指定的只读 RFC3339 时间，定时清理排除此时及之前首次记录的对话 |
| `conversation_min_idle_seconds` | `3600` | 定时任务只处理最后活动早于此空闲阈值的候选项 |
| `conversation_audit_retention_days` | `30` | 只控制审计保留；不得为缩短文件而丢弃待处理项 |
| `conversation_all_enabled` | 永远 `false` | 只读能力标志；设为 true 返回 C2 禁用错误 |

关闭行为矩阵：

- `dc_enabled=false`：三个业务用量路由、管理额度路由、新对话预览/创建/重试均返回 503、`ROBIN_FEATURE_DISABLED`。
- 对话 `capabilities` 和历史任务 `GET` 仍返回 200，用于展示禁用原因和已执行结果；`cancel` 仍允许停止已有任务。
- 原 `GET /api/admin/usage`、`POST /api/admin/usage/clear` 保持旧路径和响应字段。没有新筛选参数时，旧 `days` 非法值仍按旧行为回退为 7；携带任一新筛选参数时改用严格 400 校验。
- 新批量清理和定时清理默认关闭，但现有非缓存会话的即时尽力清理行为不因新开关而突然改变；它必须复用对话台账和去重保护。
- 预览从不删除；功能关闭不能改变已经发生的远端删除，也不能伪造回滚。

## 4. D：用量与额度路由

| 方法与路径 | 成功 | 认证/CSRF | 路由专用约束 |
|---|---|---|---|
| `GET /v1/usage?days=7` | 200 | 业务 Key/只读凭据 | 当前 Key 汇总、按模型汇总、tracking_since、estimated |
| `GET /v1/usage/history?days=7` | 200 | 同上 | 连续自然日序列；区分 `observed`、`zero`、`before_tracking` |
| `GET /v1/usage/quota` | 200 | 同上 | 新鲜、stale、unknown、无可见额度均可为 200 |
| `GET /api/admin/usage?days=7&key_id=&account_id=&model=` | 200 | 管理员 | 保留旧字段；可选新筛选默认全局 |
| `POST /api/admin/usage/clear` | 200 `{"ok":true}` | 管理员+CSRF | 清空本地全部用量视图，不清额度、对话台账或任务审计 |
| `GET /api/admin/usage/quota` | 200 | 管理员 | 逐账号/窗口快照、最近尝试/成功和脱敏错误摘要 |
| `POST /api/admin/usage/quota/refresh` | 200 | 管理员+CSRF | 同步返回逐账号尝试结果；部分和全部失败也保留分项 |

`GET /v1/usage` 的必要顶层字段为 `schema_version`、`scope:"current_key"`、`days`、`timezone`、`estimated`、`tracking_since`、`totals`、`by_model`、`persistence`。`totals` 使用 `requests/input_tokens/output_tokens/cached_tokens/total_tokens`。

`GET /v1/usage/history` 的必要字段为 `schema_version`、`scope`、`days`、`timezone`、`tracking_since`、`daily`。每个 `daily` 项包含 `date`、`status` 和五类计数；`before_tracking` 的计数字段为 null，`zero` 的计数字段为 0。

`GET /api/admin/usage` 新增可选 `by_key`、`by_account`、`legacy_unassigned`、`timezone`、`estimated`、`tracking_since`、`persistence`。旧 `today/totals/daily/by_model/recent` 不得改名或改义。`legacy_unassigned` 只在管理端单列，不能摊派给任何 Key。

额度刷新请求必须二选一，禁止空范围隐式刷新：

      {"account_ids":["acc_demo_a"],"all_enabled":false}
      {"account_ids":[],"all_enabled":true}

同时给出非空 `account_ids` 和 `all_enabled:true`、两者均为空、账号重复或 ID 非法均返回 400。刷新响应包含 `total/success/partial/results`；每个 result 只有内部账号 ID、`status`、`snapshot`、`error.code`。单账号 singleflight 和全局并发 2 见 `quota.md`。

业务额度接口在没有旧快照且受控刷新失败时返回 503、`ROBIN_QUOTA_UNAVAILABLE`；有旧快照时返回 200、`stale:true`，不得改返回 0。

## 5. F：对话归属与清理路由

| 方法与路径 | 成功 | 认证/CSRF | 路由专用约束 |
|---|---|---|---|
| `GET /api/admin/conversations/capabilities` | 200 | 管理员 | 返回逐账号能力、追踪起点和 C2 禁用原因；不做试删 |
| `POST /api/admin/conversations/preview` | 200 | 管理员+CSRF | 冻结清单；删除调用数必须为零 |
| `POST /api/admin/conversations/jobs` | 202 | 管理员+CSRF+幂等键 | 只接受有效 preview_id 和匹配确认 |
| `GET /api/admin/conversations/jobs/{id}` | 200 | 管理员 | 返回进度、逐项分类和复核状态 |
| `POST /api/admin/conversations/jobs/{id}/cancel` | 202/200 | 管理员+CSRF | 202 表示状态推进；已终态幂等返回 200 |
| `POST /api/admin/conversations/jobs/{id}/retry` | 201 | 管理员+CSRF | 只生成范围不扩大的新预览，不直接删除 |

`jobs` 必须带 `Idempotency-Key`（16–128 个可打印 ASCII 字符）。同一管理员、同一路由、同一幂等键和同一规范化正文返回原任务 202；正文不同返回 409、`ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT`。

创建正文冻结为：

      {
        "preview_id": "prev_demo_001",
        "confirm": {
          "mode": "gateway",
          "candidate_count": 2,
          "account_ids": ["acc_demo_a"],
          "acknowledge": "DELETE_GATEWAY_CONVERSATIONS"
        }
      }

服务端逐项核对预览、管理员、账号身份、候选数和确认文本。客户端提交任意 `conversation_ids`、修改范围或省略确认均返回 400/409，不进入执行器。

## 6. C2 `all` 模式当前禁用契约与重新启用门槛

当前没有经确认的公开受支持 Gemini 网页历史分页枚举、删除及复查 API。C2 在服务端和 UI 均禁用，模拟适配器和 fixture 不能改变此结论。

- `capabilities` 中 `all.enabled=false`、`all.reason_code="GEMINI_WEB_HISTORY_API_UNAVAILABLE"`。
- `preview`、`jobs`、`retry` 或任何后续请求出现 `mode:"all"`，统一返回 503：
  `error.code="GEMINI_WEB_HISTORY_API_UNAVAILABLE"`、`retryable:false`。
- UI 不显示可执行的全量预览/删除按钮，不通过默认选中全部账号、循环调用已知 ID 单删或前端隐藏来绕过。
- 官方手动入口：
  - `https://myactivity.google.com/product/gemini`
  - `https://support.google.com/gemini/answer/13278892?hl=zh-Hans`
  - 公开链接独立管理：`https://gemini.google.com/sharing`
- 不宣称覆盖固定项、分支、公开链接、Workspace 历史或其他产品记录。未来启用必须重新经过官方 API 证据、账号类型、完整性、复查和授权测试评审。

## 7. 稳定错误码总表

| HTTP | 错误码 | 用途 |
|---:|---|---|
| 400 | `ROBIN_PARAM_INVALID` | 非法字段、范围、确认或客户端自报可见范围 |
| 400 | `ROBIN_PAYLOAD_NOT_JSON` | JSON 无法解析 |
| 400 | `ROBIN_USAGE_DAYS_INVALID` | days 非 7/14/30 |
| 401 | `ROBIN_APIKEY_INVALID` | 业务凭据缺失、无效或撤销 |
| 401 | `ROBIN_CONSOLE_AUTH_REQUIRED` | 管理会话缺失或失效 |
| 403 | `ROBIN_CSRF_MISMATCH` | 管理写操作 CSRF 失败 |
| 403 | `ROBIN_SCOPE_FORBIDDEN` | 凭据缺少所需只读范围 |
| 404 | `ROBIN_ROUTE_MISSING` | 路由不存在 |
| 404 | `ROBIN_CONVERSATION_PREVIEW_NOT_FOUND` | 预览不存在 |
| 404 | `ROBIN_CONVERSATION_JOB_NOT_FOUND` | 任务不存在 |
| 405 | `ROBIN_METHOD_FORBIDDEN` | 方法不允许 |
| 409 | `ROBIN_CONVERSATION_PREVIEW_EXPIRED` | 预览超过 5 分钟 |
| 409 | `ROBIN_CONVERSATION_PREVIEW_CONFLICT` | 范围、身份、清单版本或设置变化 |
| 409 | `ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT` | 同幂等键对应不同请求 |
| 409 | `ROBIN_CONVERSATION_JOB_STATE_CONFLICT` | 当前状态不允许操作或无可用重试项 |
| 409 | `ROBIN_CONVERSATION_INCOMPLETE_LEDGER` | 归属台账不完整，禁止依赖缺失证据批删 |
| 413 | `ROBIN_PAYLOAD_OVERFLOW` | 请求正文超限 |
| 413 | `ROBIN_CONVERSATION_BATCH_TOO_LARGE` | 冻结候选超过 500 项 |
| 429 | `ROBIN_QUERY_RATE_LIMITED` | 业务查询限流 |
| 429 | `ROBIN_QUOTA_REFRESH_QUEUE_FULL` | 额度刷新等待队列已满 |
| 429 | `ROBIN_CONVERSATION_QUEUE_FULL` | 清理等待队列已满 16 个任务 |
| 500 | `ROBIN_USAGE_CLEAR_FAIL` | 旧清空路径持久化失败，保留旧错误码 |
| 503 | `ROBIN_FEATURE_DISABLED` | 对应新功能未启用 |
| 503 | `ROBIN_USAGE_PERSISTENCE_UNHEALTHY` | 必需用量持久化不可用且无可靠结果 |
| 503 | `ROBIN_QUOTA_UNAVAILABLE` | 无快照且刷新失败，或额度功能不可用 |
| 503 | `ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY` | 无法可靠保存预览、任务或审计 |
| 503 | `GEMINI_WEB_HISTORY_API_UNAVAILABLE` | 当前 C2 all 模式唯一禁用原因 |

未列出的内部错误必须映射为脱敏通用错误，不能新增零散文本码。新增枚举需要契约版本评审。

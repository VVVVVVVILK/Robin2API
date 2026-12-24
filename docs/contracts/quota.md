# 额度快照、刷新与未知值契约 v1

状态：v1 额度快照与刷新契约。
原则：区分主动 provider 查询和推理中的 passive 观测；未经证实的上游字段语义一律 `unknown/null`。

## 1. 来源与证据边界

- `provider`：由显式 `GetUsageInfo` 刷新获得的本地快照。它只证明 RPC 调用和解析成功，不证明每个字段的方向、单位或窗口语义已经确认。
- `passive`：在成功推理响应中观测到的预算或重置信息。`observed_at` 是本地观测时间，不代表上游完整账户快照，也不主动触发额外推理。
- `mixed`：管理或共享视图同时包含 provider 和 passive 数据。
- `unknown`：来源或字段语义不足。现有 `QuotaInfo.Source="official"`、字段名 `ProviderPercent`、`RatioMode` 或 `RefillAt` 不能单独作为语义证明。

主动字段 `UsageRow.ProviderPercent` 不得自动解释为已用或剩余，更不得未经核实执行 `100-x`。被动 `Available/Max` 只有在同窗口、同单位、方向明确且 `Max>0`、`0<=Available<=Max` 时才允许计算剩余比例；此前保持 null。

`ProviderTimestamp` 不直接替代本地 `as_of`。`RefillAt` 只有在能关联同一窗口且重置语义明确时才映射 `reset_at`，否则为 null。

## 2. 快照结构

管理端单账号快照和业务可见视图共用以下字段子集。账号 ID 只能出现在管理端。

      {
        "schema_version": 1,
        "scope": "account",
        "account_id": "acc_demo_a",
        "state": "fresh",
        "source": "provider",
        "as_of": "2026-12-22T04:08:00Z",
        "observed_at": "2026-12-22T04:08:01Z",
        "last_attempt_at": "2026-12-22T04:08:01Z",
        "last_success_at": "2026-12-22T04:08:01Z",
        "stale": false,
        "partial": false,
        "windows": [
          {
            "window_id": "win_demo_5h",
            "label": "合成 5 小时窗口",
            "kind": "unknown",
            "duration_seconds": null,
            "unit": "percent",
            "used_percent": null,
            "remaining_percent": 62.5,
            "used": null,
            "remaining": null,
            "total": null,
            "reset_at": "2026-12-22T09:00:00Z",
            "source": "provider",
            "semantics": "confirmed"
          }
        ],
        "last_error": null
      }

冻结规则：

- `scope` 为 `account/current_key/shared_pool/none`。`none` 仅用于管理员关闭业务共享池后的明确空视图。
- `state` 为 `fresh/stale/missing/unavailable/disabled`。`fresh` 要求缓存未过期且本轮覆盖完整；`missing` 表示没有 last-good，不把 `stale` 伪装为 true。
- `as_of` 是最后一次成功形成该快照的本地时间，不是失败尝试时间；无可信时间为 null。共享视图有多个快照时取最早 `as_of`，避免以最新单账号掩盖其他旧数据。
- `observed_at` 是最近一次 provider/passive 观测时间；`last_attempt_at` 和 `last_success_at` 分开保存。
- `stale=true` 表示存在 last-good，但它已超出缓存 TTL 或最近刷新失败。不得把旧值覆盖为 0。
- `partial=true` 表示可见账号、窗口或必要字段不完整。unknown 是合法状态，不等于失败，也不等于零。
- 百分比仅在方向确认且位于 0–100 时返回数值，否则 null。绝对量 `used/remaining/total` 使用 number 或 null；`unit` 无法确认时为 `unknown`。
- `window_id` 是服务端稳定 ID，不能由客户端指定可见范围。`label` 必须说明窗口口径，不使用笼统“总额”。`kind/duration_seconds` 不确定时为 `unknown/null`。
- `last_error` 仅包含稳定 `code`、`retryable` 和脱敏时间，不包含上游正文、邮箱或凭据。

## 3. unknown、null、部分失败与聚合

1. 数值未知必须为 null，禁止填 0、-1、NaN、1970 时间或“套餐已过期”。剩余未知不能反推 `used_percent=100`。
2. `reset_at` 无法确认时为 null；`as_of` 没有成功快照时为 null。客户端显示“未知”。
3. 单账号刷新失败保留其 last-good 和原 `as_of`，更新 `last_attempt_at/last_error`。其他账号可独立成功，管理响应 `partial=true`。
4. 没有 last-good 的账号返回 `state:"missing"` 和空 `windows`。若这是共享范围的一部分，共享响应 `partial=true`，不能把缺失账号当成零额度。
5. 不允许跨模型、时间窗、单位或未知权重求和，不允许把共享池称为个人余额。
6. 只有同一账号或明确共享池、同一窗口、同一单位且所有组成项的绝对 `remaining` 和 `total` 都已知时，才可计算汇总剩余比例。任一组成缺失则不得给出“总剩余/总容量”数值。
7. 无法可靠聚合时可以返回明确标注的独立窗口或空 `windows`，但不得把某一个账号的额度冒充整个共享池总额。

## 4. 新鲜度与缓存

- 默认 `quota_cache_ttl_seconds=300`，允许 60–3600。缓存判断使用服务端时间，测试注入 Clock。
- `now-last_success_at <= TTL` 且覆盖完整时可为 fresh；超过 TTL 的 last-good 为 stale。
- 被动观测不能自动把完整 provider 快照标记为 fresh；它只更新对应窗口的 passive 观测和新鲜度。
- 查询优先读快照。后台刷新默认关闭；业务轮询不得直接放大为上游 RPC。
- 快照按账号独立原子持久化。一个账号写盘或解析失败不得删除其他账号快照，也不得把最后成功值覆盖为 0。

## 5. singleflight、并发、退避与抖动

- 单账号最多 1 个实际刷新，全局最多 2 个账号同时刷新。业务查询、管理手动刷新和后台任务共享同一 singleflight 和并发限制。
- 同一账号已有进行中调用时，新调用等待并复用结果，不新增上游 RPC。等待受调用方 context 和服务端上限约束。
- 默认单次上游超时 10 秒。全局等待队列有界，拒绝新等待者返回 429、`ROBIN_QUOTA_REFRESH_QUEUE_FULL` 和 `Retry-After`。
- 连续失败采用有界指数退避：基准 1 秒、上限 30 秒，第 n 次基础值为 `min(30s, 2^(n-1)*1s)`，在 `[0,基础值]` 内取全抖动。成功后清零。
- 429 或其他明确限流可按已验证的传输信息延迟下次刷新；不把未验证的上游字段解释为重置时间。超时后不立即盲目重试。
- 快照仍在 TTL 内时，手动和后台请求共享缓存；手动请求也不得无限制绕过 singleflight。

## 6. 刷新接口

`POST /api/admin/usage/quota/refresh` 要求管理员会话和 CSRF，正文见 `api.md`。请求必须显式选择非空账号集合或 `all_enabled:true`。

响应 200 表示服务端已完成本次分项尝试，不代表所有账号成功：

      {
        "total": 2,
        "success": 1,
        "partial": true,
        "results": [
          {"account_id":"acc_demo_a","status":"ok","snapshot":{},"error":null},
          {"account_id":"acc_demo_b","status":"error","snapshot":null,
           "error":{"code":"ROBIN_QUOTA_UNAVAILABLE","retryable":true}}
        ]
      }

- 部分或全部账号失败仍返回 200 和分项结果；旧快照保留在对应 snapshot 中。
- 功能关闭、请求根本无法进入执行器或持久化机制不可用时，才按 `api.md` 返回 503。
- 新等待队列已满返回 429；singleflight 合并不视为队列失败。
- 管理刷新可返回账号 ID；业务响应不得据此泄露账号 ID、邮箱或其他 Key。

## 7. 设置与默认行为

| 设置 | 默认/范围 | 说明 |
|---|---|---|
| `usage_query_enabled` | false | 关闭业务查询，管理快照仍可按总开关查看 |
| `quota_background_refresh_enabled` | false | 禁止后台上游刷新 |
| `quota_refresh_interval_seconds` | 900，300–86400 | 后台刷新间隔，最短 5 分钟 |
| `quota_cache_ttl_seconds` | 300，60–3600 | 快照新鲜度窗口 |
| `business_shared_pool_visible` | false | 关闭时业务返回 scope=none、空窗口、明确不可见 |

`dc_enabled=false` 时不启动后台刷新，管理刷新返回 `ROBIN_FEATURE_DISABLED`。`business_shared_pool_visible=false` 时 `/v1/usage/quota` 返回 200：

      {
        "schema_version":1,
        "scope":"none",
        "state":"disabled",
        "source":"unknown",
        "as_of":null,
        "stale":false,
        "partial":false,
        "windows":[]
      }

个人 `/v1/usage` 和 `/v1/usage/history` 不受共享池可见性设置影响。

## 8. 建议 Go 接口

      type Store interface {
          Get(accountID string) (Snapshot, bool, error)
          PutCandidate(accountID string, snap Snapshot) error
          Health() Health
      }

      type Provider interface {
          Refresh(ctx context.Context, account AccountRef) (Snapshot, error)
      }

      type Refresher interface {
          Refresh(ctx context.Context, req RefreshRequest) (RefreshReport, error)
          Snapshot(ctx context.Context, scope Scope) (View, error)
      }

      func NewService(store Store, provider Provider, cfg Config, clock Clock) *Service
      func (s *Service) Refresh(ctx context.Context, req RefreshRequest) (RefreshReport, error)
      func (s *Service) Snapshot(ctx context.Context, scope Scope) (View, error)

`PutCandidate` 只有在候选快照完整校验并成功落盘后才替换活动值。Provider 返回的原始字段留在适配器内部，公开 View 不得直接序列化 `UsageRow/QuotaInfo`。

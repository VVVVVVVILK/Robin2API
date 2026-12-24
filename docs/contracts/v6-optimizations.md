# ROBIN2API V6 优化与加固记录

本文档总结在多轮工具链增强之后完成的性能、调度、协议对齐、健康检查与安全加固改动。

## 一、性能与内存开销优化

1. **状态落盘合并与节流**
   - `internal/store/store.go` 新增 `UpdateAccountIfChanged`，当回调函数返回 `changed=false` 时跳过全量深拷贝与 `state.json` 原子写盘。
   - `internal/engine/account_persist.go` 与 `internal/engine/turn.go` 接管回合成功与失败后的账号诊断持久化。错误码清零、首次模型验证、验证状态变化以及被动额度实质变化会立即落盘，同一模型重复验证与相同诊断错误码在节流窗口内（默认成功状态 5 分钟、相同错误 1 分钟）不再反复触发整库写盘。
2. **`responseHistory` 快照流式压缩与池化**
   - `internal/gateway/response_history.go` 对超过 2 KiB 的 `store=true` 历史快照在流式 JSON 编码阶段即时使用 `compress/flate`（`BestSpeed`）压缩，并通过 `sync.Pool` 复用编码缓冲、压缩写入器和解压读取器。
   - 单份快照和总预算仍严格遵守 8 MiB 原文序列化上限与 15 分钟 TTL，超出上限时在流式写入阶段提前中止并返回 `store=false`，不破坏已有条目。
3. **`PrefixCache` 清理拦截表有界化**
   - `internal/cache/prefix.go` 将 `cleanupBlocked` 改为带 24 小时 TTL 和 4096 条容量上限的链表索引结构，并在淘汰或过期时同步清理关联的 `cleanupGenerations` 与 `convEpochs` 元数据，保留活跃租约和在途清理保护不变。

## 二、多账号额度感知调度与动态冷却

1. **零 I/O 内存额度提示通道**
   - `internal/quota/service.go` 新增 `CachedAccountSnapshot`，在快照加载、刷新成功、失败保留与被动观测更新时同步刷新进程内只读缓存，避免调度热路径触碰磁盘或发起上游 RPC。
   - `internal/gateway/server.go` 通过 `schedulerQuotaHint` 将 5h 额度、周额度与未来重置时间注入 `AccountPool.SetQuotaHintFunc`。
2. **订阅权重、剩余额度与在途负载综合选号**
   - `internal/scheduler/pool.go` 在 `TryReserve` 中保留 `preferredID` 亲和优先和同分游标轮询公平性，在多个可用账号间按 `subscriptionWeight * (remainingPercent / 100) / (inFlight + 1)` 评分择优。订阅权重对齐 Gemini 官方配比（Free 1、AI Plus 2、AI Pro 4、AI Ultra 5x 20、AI Ultra 20x 80，Ultra 未手动配置倍率时按 5x 即 20 计权；共享池额度展示接口 `quotaWeight` 在未配置倍率时仍返回 0，保持人工确认后才参与加权展示）。未知额度账号采用 50% 中性分值，已过期的重置窗口不再压低分值。
3. **动态冷却与到期主动唤醒队列**
   - `internal/scheduler/pool.go` 新增 `ComputeQuotaCooldown` 与 `MarkQuotaCooldownForAccount`，结合内存额度快照与账号 `Quota.Refills`/`UsageRows`/`Budgets` 中最早的未来重置时间推导冷却时长（钳制在 15 秒至 30 分钟，无重置时间时回退默认 2 分钟）。
   - `MarkQuotaCooldown` 增加 `time.AfterFunc` 到期定时器，在冷却窗口结束后清理冷却键并触发 `onCapChange`，主动唤醒 `AdmissionQueue` 中的等待请求。

## 三、Anthropic `/v1/messages` 协议对齐

- `internal/translator/anthropic.go` 支持解析 `tool_choice.disable_parallel_tool_use`，并在用户消息与 `tool_result` 中支持内联 UTF-8 文本 `document` 块（`text` 和 `base64` 两种来源，支持 `text/plain`、`text/markdown`、`text/csv`、`application/json`，单条累计上限 256 KiB，非法媒体类型或二进制返回 400 `ROBIN_TOOL_OUTPUT_INVALID`，超限返回 413 `ROBIN_TOOL_FILE_OVERFLOW`）。
- `internal/gateway/anthropic.go` 接入统一的 `validateToolHistory` 校验、`assembleScopedPrompt` 组装、`warnLongHistory`（超 3.5 MiB 发出 `X-Robin-Context-Advice: compact-completed-turns`）、`policy.SingleCall` 串行约束以及结构化 `writeAnthropicProtoError` 错误映射。

## 四、流式体验与客户端闭环

- `internal/engine/turn.go`、`openai.go`、`responses.go` 与 `anthropic.go` 新增显式请求头 `X-Robin-Stream-Single-Call: optimistic`，允许调用方在 `SingleCall` 场景下按需开启安全纯文本增量预览以降低首字延迟。默认不带该请求头时保持原有整轮校验与自动纠偏语义不变。
- `docs/client-middleware/robin_client_guard.py` 交付零依赖的客户端闭环组件（`ToolLoopGuard`、`HistoryCompactor`、`SessionController`），支持消费 `X-Robin-Context-Advice` 响应头、确定性折叠中间已完结回合、轮换 `prompt_cache_key` 并在连续 3 次相同不可重试工具失败时触发熔断。

## 五、健康检查、版本溯源与工程整理

- `internal/gateway/server.go` 新增可由 `-ldflags -X` 注入的 `BuildCommit` 与 `BuildTime`，暴露于 `/healthz` 和 `robin2api version`。当 `usage`、`conversations` 或 `quota` 存储不健康时，`/healthz` 报告 `status: degraded`，带 `?strict=1` 时返回 HTTP 503。
- `cmd/robin2api/main.go` 新增直连回环的 `robin2api healthcheck` 子命令（绕过代理环境变量），用于容器健康探针。
- `internal/gateway/server.go` 将 `NewServerWithLogger` 与 `NewServerWithDependencies` 合并到统一的 `newServer` 内部构造函数，消除重复初始化与路由注册。

## 六、安全与稳定性加固

1. **MCP 接口脱敏与入参边界**
   - `internal/gateway/mcp.go` 中的 `robin_status` 改为仅返回聚合数量、启用数、套餐分布、队列与前缀缓存摘要，不再输出账号邮箱或内部账号 ID。
   - `robin_ask` 在解析图片前先执行 `MaxRequestImages` 数量上限校验，`robin_search` 补齐提示词组装错误检查以及 `gemini-neon` 禁用规则校验。
2. **`usage_v2.json` 滚动归档与内存索引**
   - `internal/usage/store.go` 与 `query.go` 为 `OpenV2` 启用 `AutoCompact`，当事件明细达到 `MaxEvents` 上限时，将较旧事件按自然日、Key、账号和模型无损折叠至 `archived_buckets`，并结合内存索引维持 O(1) 判重与维度校验，同时采用紧凑 JSON 序列化减小落盘体积。
3. **`/healthz` 精确降级**
   - `internal/quota/store.go` 改为按账号维度维护损坏集合 `corruptAccounts`，避免写入健康账号后覆盖其他损坏账号的 `degraded` 状态。
   - `cmd/robin2api/main.go`、`internal/gateway/dc_deps.go` 与 `server.go` 透传 `usage`、`quota`、`conversations` 初始化错误，并在任意子存储处于 `degraded` 或 `unhealthy` 时让 `/healthz` 报告 `status=degraded`（`?strict=1` 返回 HTTP 503）。
4. **流式预览与兜底工具提取一致性**
   - `internal/toolproto/splitter.go` 在开启工具模式时暂扣 `<tool_call>` 及其不完整前缀，`internal/engine/turn.go` 在流式已开始后仅在清理结果保留已推送前缀（允许末尾纯空白差异）时应用兜底工具提取，防止流式正文与终包不一致。
5. **存储落盘可靠性、有界读取与台账降频**
   - `internal/store/store.go` 增加 16 MiB 读取上限、拒绝高于当前版本的未来 `state.json`、`Open` 透传保存错误、`RecordQuotaEvent` 返回落盘错误，并采用 64 位随机临时文件、`O_CREATE|O_EXCL`、`f.Sync()` 与非 Windows 目录 `syncDir`。
   - `internal/usage/storage.go`、`internal/quota/store.go`、`internal/conversations/repository.go` 补齐有界读取、目录同步与平台 `Chmod` 守卫；`conversations` 新增单事务 `ObserveGatewayTurn` 合并每轮读写，跳过非身份变更回调的无效保存，并在 `pruneState` 中安全裁剪超过 10000 条且超期的已完成清理记录，同时为 `immediateSeenEntry` 增加 10 分钟 pending TTL。
6. **额度缓存、代理脱敏、管理会话与协议隔离加固**
   - `internal/quota/service.go` 在 `WarmCache`、`load`、`AdminSnapshot` 与 `RecordPassive` 中保留未剥离的原始 `ResetAt` 于内存快照，并在对外物化视图中隐藏过期时间；`Engine.OnPassiveQuota` 接入 `quota.Service`，`AccountPool.Close()` 在 `Engine.Shutdown()` 时统一回收节流与冷却定时器。
   - `internal/proxy/tunnel.go` 增加 `RedactProxyURL` 遮蔽代理凭据；`internal/media/image.go` 限制远程图片与重定向仅允许 `https://`，单图与总图片上限下调至 10 MiB 与 24 MiB。
   - `internal/gateway/admin.go` 为管理员会话设置 64 条上限，修改密码时吊销全部旧会话并轮换当前会话与 `csrf_token`，登出接口强制校验管理员会话、`POST` 与 `SameSite=Strict`；`internal/webui/static/app.js` 为鉴权写接口自动附带 CSRF 头。
   - `internal/usage/tracker.go` 固定 `Asia/Shanghai` 自然日分桶并新增 `ResetMemory()`，避免 v2 清空后二次写盘；`Store.Clear` 在回滚旧文件失败时透传错误。
   - `internal/cache/prefix.go` 补严按账号获取租约时的 `owner`、`partition` 与前缀键校验；`internal/translator/anthropic.go` 改为结构化顶层解析并补充中途断流闭合 `content_block_stop`；`internal/gateway/anthropic.go` 支持 `X-Robin-Prefix-Reuse=session` 分区。
   - `docs/client-middleware/robin_client_guard.py` 扩展支持 Anthropic `tool_use` 与 `tool_result` 内容块、压缩时合并相邻 `user` 轮次以及自定义 `error_predicate`。
   - `StartUpgradeReprobeIfNeeded` 将 `BuildCommit` 纳入版本比较；管理台移除外链字体并在 `securityMiddleware` 中启用 `Content-Security-Policy`；Android 清单关闭明文流量；`.gitignore` 忽略 Python 缓存文件。

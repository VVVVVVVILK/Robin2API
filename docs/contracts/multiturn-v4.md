# ROBIN2API 多轮工具链增强（V4）

## 核心行为与约束

- **串行工具调用约束（`parallel_tool_calls=false`）**：在 `internal/gateway/openai.go`、`responses.go`、`internal/toolproto/schema.go`、`internal/engine/turn.go` 和 `internal/cache/prefix.go` 中实现串行约束并区分缓存策略。流式响应在校验完成前暂缓放行；上游首次违规时最多纠偏一次，连续违规返回 HTTP 502 `ROBIN_PARALLEL_TOOL_CALLS_DISABLED` 且不下发工具调用。省略该参数时保持并行行为。
- **工具结果内联文本附件**：`internal/gateway/tool_output.go` 支持工具返回的 `input_file` 内联 Base64 UTF-8 文本，允许 `text/plain`、`text/csv`、`text/markdown`、`application/json`，单次工具结果累计上限 256 KiB。超限返回 HTTP 413，不支持的内容块、外部文件引用或无效编码返回 HTTP 400。
- **长上下文增量续聊与游标轮换**：纯文本且支持续聊的请求在组装历史超过 4 MiB 且不超过 8 MiB 时，仅允许使用有效游标和不超过 4 MiB 的增量，不截断旧消息。`internal/cache/prefix.go` 记录游标占用、未命中及提交时的轮数/年龄轮换计数，冷重放超限时返回 HTTP 413。

## 自动化验证

- `internal/gateway/v4_test.go` 覆盖串行约束（流式与非流式纠偏及连续违规 502）、内联文本附件校验与超限拦截、长历史游标命中与冷重放 413，以及百轮多工具反序回填模拟回归。

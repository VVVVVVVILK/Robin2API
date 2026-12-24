# ROBIN2API 多轮工具链增强（V5）

## 核心变更

- **工具历史统一校验**：`internal/gateway/response_history.go` 与 `internal/gateway/openai.go` 抽出 `validateToolHistory`，在 `/v1/responses` 与 `/v1/chat/completions` 同时生效。`call_id` 不匹配、缺失结果、重复结果或非 `assistant` 角色携带 `ToolCalls` 会在上游调用前返回 HTTP 400 `ROBIN_TOOL_HISTORY_INVALID`。
- **长上下文快照对齐与压缩宽限**：`internal/gateway/response_history.go` 将单份快照上限提升至与总预算一致的 8 MiB（15 分钟 TTL 与 8 MiB 总预算不变），修复 4–8 MiB `store=true` 回合被降级为 `store=false` 导致下一轮 404 的问题。`internal/cache/prefix.go`、`internal/engine/turn.go`、`internal/gateway/openai.go` 与 `internal/gateway/responses.go` 新增 3.5 MiB 预警阈值 `CompactThreshold`，超阈时返回响应头 `X-Robin-Context-Advice: compact-completed-turns`；在上游维持同一会话 ID 时为 >= 3.5 MiB 历史提供 8 轮压缩宽限（活跃游标轮换上限由 48 轮延至 56 轮），换会话 ID 仍返回 HTTP 413 `ROBIN_PROMPT_OVERFLOW`。
- **用户消息与 Chat 内联文本文件**：`internal/gateway/openai.go` 与 `internal/gateway/tool_output.go` 将 `user`/`tool` 角色中的 `input_file` 与 `file` 块统一交由 `extractToolOutput` 解码，支持内联 Base64 UTF-8 `text/plain`、`text/csv`、`text/markdown`、`application/json`（单次结果累计上限 256 KiB）；非 `user`/`tool` 角色返回 400 `ROBIN_FILE_ROLE_INVALID`，文件引用或非法/二进制内容返回 400 `ROBIN_TOOL_OUTPUT_INVALID`，超限返回 413 `ROBIN_TOOL_FILE_OVERFLOW`。
- **Custom 文本工具**：`internal/gateway/response_namespace.go` 与 `internal/gateway/responses.go` 支持 `type: "custom"` 文本工具声明、`tool_choice`、历史项（`custom_tool_call` / `custom_tool_call_output`）、非流式输出及流式 SSE 事件（`response.custom_tool_call_input.delta` / `response.custom_tool_call_input.done`）。语法约束（grammar）及其他非 text 格式明确返回 400 `ROBIN_TOOL_DECL_INVALID`。

## 客户端闭环与边界

- 工具循环熔断与历史压缩在独立客户端中间件 `docs/client-middleware/robin_client_guard.py` 中提供参考实现，网关保持不静默改写客户端历史。
- Custom 工具仅支持 `text` 格式，有意拒绝 `grammar` 格式。
- `internal/gateway/v5_test.go` 覆盖上述校验、宽限、文件附件与 Custom 文本工具回归。

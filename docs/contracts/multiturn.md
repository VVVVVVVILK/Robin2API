# ROBIN2API 多轮工具调用契约

## `store=false` 下的会话前缀游标复用

仅适用于 `/v1/responses`。客户端仍须回传完整历史，并在请求头设置 `X-Robin-Prefix-Reuse: session`，同时为本次会话提供稳定的 `prompt_cache_key`（缺失时回退 `X-Session-Id`）。会话标识最长 256 字节，每个独立任务应使用不同值。服务端前缀缓存也必须开启；无显式许可或无有效标识时，`store=false` 仍绕过缓存。

网关不会为此模式建立可按 response ID 读取的正文快照，仅在进程内保留上游会话游标，按业务 Key、会话标识摘要和消息前缀隔离。上游会话可能继续留在远端，前缀缓存有效时可能延迟即时清理；需要即时清理时不要开启该头。命中后仅向上游发送增量，对话丢失或前缀变化时自动回退全量重放。

## Responses 客户端

完整历史模式下，每次回传原始用户消息、助手消息、函数调用和对应输出。连续的 `function_call` 会和前面的助手消息归为同一轮。若客户端不希望网关留存文本快照，省略 `store` 或使用 `false`。

增量模式下，首轮及后续需要续接的每一轮均设置 `"store": true`。确认最终响应或 SSE `response.completed` 中的 `response.store` 为 `true`，再使用其 `id`。示例请求如下：

```json
{
  "model": "gemini-neon",
  "store": true,
  "previous_response_id": "resp_example",
  "input": [
    {"type":"function_call_output","call_id":"call_example","output":"42"}
  ]
}
```

- 同一轮每个函数调用必须恰好有一个结果，支持逆序回传。缺失、重复或孤立的结果返回 HTTP 400 `ROBIN_TOOL_HISTORY_INVALID`。
- 顶层 `instructions` 仅作用于当前请求。历史 `input` 中的 `system` 和 `developer` 消息随快照保留；客户端需自行携带工具定义。
- 快照包含文本、工具参数和结果，按 API Key ID 隔离。单进程内保留 15 分钟，最多 128 份、总计 8 MiB 序列化内容，单份上限与总预算一致为 8 MiB，按最早保存顺序淘汰。敏感任务建议使用完整历史模式。
- 含图回合或过大快照返回 `store=false`，客户端应保留完整历史。重启、切换实例、过期、淘汰、跨 Key 或未保存时，引用失效 ID 返回 HTTP 404 `previous_response_not_found`，此时可去掉该 ID 并回传完整历史。
- 支持命名空间函数目录（`namespace.tools`）到内部函数名的映射，并在流式与非流式输出中恢复 `namespace` 与 `name`，重名冲突返回 HTTP 400。

## Anthropic Messages

工具结果中的 `is_error=true` 在提交给模型的文本里保留失败标志。工具返回的 URL 或 Base64 图片走已有图片通道，与普通图片共用数量限制。无法处理的工具结果分块返回 HTTP 400，避免静默丢失。

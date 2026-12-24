# ROBIN2API 客户端闭环中间件（压缩与循环熔断）

`robin_client_guard.py` 提供零第三方依赖的 Python 客户端辅助组件，用于配合 ROBIN2API V5/V6 长对话工具链网关：

- `ToolLoopGuard`：连续出现 3 次（可配置）完全相同的不可重试工具错误（`ok=false` 且 `retryable=false`）时触发熔断；正常轮询（`ok=true`）或可重试错误（`retryable=true`）不会误拦。
- `HistoryCompactor`：消费服务端预警响应头 `X-Robin-Context-Advice: compact-completed-turns`（或本地字节阈值），保留系统/初始任务指令与最近已配对的工具调用/结果，将中间已完结回合确定性折叠为摘要，避免撞上 4 MiB 轮换 413。
- `SessionController`：串联响应头观察、历史压缩、压缩后自动轮换 `prompt_cache_key`（如 `sess-alpha:c1`）与新用户轮次重置熔断器。

## 本地测试

```sh
python -X utf8 -m unittest discover -s docs/client-middleware -v
```

# T01–T12 验收检查清单

> 机器可读单一来源：`../../tests/acceptance/matrix.json`。原计划 T01–T12 原文未提供，本清单只是 H 按冻结契约建立的临时映射；待原计划补齐后必须复核。`PASS` 只能来自实际行为测试输出，不能来自编译、文档存在或模拟器自检。

| ID | 核心验收动作 | 自动入口 | 手工/阻塞边界 |
|---|---|---|---|
| T01 | 基线全量回归及 H1/H2/H3 反例 | `go test -count=1 -timeout=120s ./...`、`go vet ./...` | R 合入后复跑；编译不算行为验收 |
| T02 | 事件去重、双 Key、时区、重启、缓存 Token 口径 | contracts fixture 测试；后续真实事件投递 | C/A 真实完成点和重启入口未接线，blocked |
| T03 | 查询不计量、Key 隔离、自报范围拒绝、只读凭据 | `TestLiveReadOnlyNoMeteringAndPermissionIsolation` | 专用只读凭据 provisioning 未冻结，子项必须 blocked |
| T04 | unknown/null、stale、部分刷新和 singleflight | `TestLiveQuotaUnknownAndPartial` | singleflight 确定性屏障待补；模拟额度自检不算产品通过 |
| T05 | 迁移、清空、写失败、回退数据 | RB-01～RB-06 | 无 v2/故障注入/高版本检测时全部 blocked |
| T06 | 默认关闭、设置生效与失败不发布 | `TestLiveDefaultSwitches` | 设置写失败反例需隔离故障注入 |
| T07 | 联合主键、来源/活跃保护、预览零删除 | `TestLivePreviewZeroDeleteAndProtection` | 无候选 seed 或无上游观察器不得通过 |
| T08 | 直接绕过 UI 请求 C2 all | `TestLiveC2ServerSideReject` | G 的禁用按钮和官方链接需浏览器手工复核 |
| T09 | 任务确认、重复幂等、冲突、范围不扩大重试 | `TestLiveJobIdempotencyCancelAndRetry` | 空预览、无 failed_retryable 时对应子项 blocked |
| T10 | 取消、重启 needs_review、旧即时清理不重复 | `TestLegacyImmediateCleanupSingleDelete` + RS-01 | 旧路径可测；真实进程重启等待 F/A 生命周期入口 |
| T11 | UI/CC Switch unknown、stale、多窗口及脱敏 | `node --test docs/cc-switch/adapter.test.cjs` | 目标客户端和管理台展示未实测，保持 unverified |
| T12 | Linux ARM64/256MiB 相同负载资源和回退 | `resource_linux.sh` + `resourcecompare` | Windows 仅功能；缺 Linux 样本或回退证据即 blocked |

## 最终放行要求

1. 使用 `ROBIN_ACCEPTANCE_REQUIRE_WIRED=1`，所有声称自动化的行必须有非 SKIP 的真实行为结果。
2. 手工行附环境、步骤、预期、实际和证据；未执行明确写 `UNVERIFIED`，不写“理论通过”。
3. 模拟上游只提供可控响应与调用观察；产品验收断言必须落在真实 `gateway`/候选进程上。
4. C2 永远保持服务端禁用，UI 检查不能替代直接 HTTP 拒绝测试。
5. 资源报告必须同时包含原始 samples、metrics、负载签名、基线/候选摘要和回退证据；缺任一项不得整体签收。

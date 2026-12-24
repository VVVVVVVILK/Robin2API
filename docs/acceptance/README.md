# 隔离验收测试指南

本目录只描述隔离验收，不表示 D/F/A/G/R 已接线或验收已通过。唯一机器可读矩阵为 `../../tests/acceptance/matrix.json`。

## 1. 验收口径

- `go test`/`go build` 成功只证明可构建，不能替代行为断言。
- 默认测试包含矩阵完整性、fixture-backed 模拟上游自检、真实旧即时清理单次删除，以及资源比较器单测。
- `-tags=acceptance` 启用真实 HTTP 集成 scaffold。接口未接线时输出 `BLOCKED` 并 `SKIP`；设置 `ROBIN_ACCEPTANCE_REQUIRE_WIRED=1` 后同一缺口直接失败，适合最终门禁。
- 任何空预览、缺少删除观察器、缺少 failed_retryable、缺少只读凭据 provisioning 的情况都不会被当成对应场景通过。
- 原计划 T01–T12 原文未随 H 基线提供，矩阵编号暂为冻结契约映射，状态明确为 `provisional_contract_mapping`；拿到原计划后必须逐行复核，不能声称已核对。

## 2. Windows 可执行命令

在仓库根目录运行（Go 不在 PATH 时通过 `ROBIN_GO` 指定）：

```powershell
$env:ROBIN_GO = "C:\path\to\go.exe"
powershell -NoProfile -ExecutionPolicy Bypass -File tests/acceptance/run_windows.ps1 -Baseline -Live
```

或分别执行：

```sh
go test -count=1 -v ./tests/acceptance/...
go test -count=1 -v -tags=acceptance ./tests/acceptance
go test -count=1 -timeout=120s ./...
go vet ./...
node --test docs/cc-switch/adapter.test.cjs
```

默认 `-Live` 允许准备阶段的明确 SKIP。最终合入门禁：

```sh
ROBIN_ACCEPTANCE_REQUIRE_WIRED=1 go test -count=1 -v -tags=acceptance ./tests/acceptance
```

## 3. 两种隔离集成模式

### 进程内模式（默认）

无需外部服务。harness 使用 `t.TempDir()`、动态 loopback 端口、两个合成账号和两个运行时生成的 API Key；真实构造 `store → engine → gateway`，模拟上游只返回合成 gRPC 帧。删除观察器直接统计模拟上游调用，因此“预览零删除”和“旧即时清理不重复”不是读取客户端自报值。

### 外部候选模式（资源测试及黑盒复验）

设置：

```sh
ROBIN_ACCEPTANCE_BASE_URL=http://127.0.0.1:18787
ROBIN_ACCEPTANCE_EXTERNAL_ISOLATED=1
ROBIN_ACCEPTANCE_ADMIN_PASSWORD=<仅隔离实例的合成密码>
```

只接受 loopback，且必须显式确认隔离。harness 登录后在隔离实例创建两个合成 Key；不得指向本机正在使用的真实 Robin2API。外部模式没有删除观察器时，预览和删除任务用例会 BLOCKED，而不是相信 `delete_calls=0` 自报。

`ROBIN_ACCEPTANCE_METRICS_FILE` 可指定隔离 JSONL 延迟文件。只有 `TestLiveResourceWorkload` 的固定请求记录延迟，登录、建 Key、设置和探针不会混入 P95。

## 4. 文件导航

- `../../tests/acceptance/matrix.json`：T01–T12、行为口径、测试/命令、准备状态和阻塞原因。
- `../../tests/acceptance/harness_test.go`：双模式客户端、模拟上游、CSRF/Key/删除观察器。
- `../../tests/acceptance/live_test.go`：构建标签 `acceptance` 的真实 HTTP 行为用例。
- `../../tests/acceptance/run_windows.ps1`：Windows 功能入口，不声明 Linux 压测。
- `../../tests/acceptance/resource_linux.sh`：有硬环境门禁的 Linux ARM64/256MiB 固定负载采样。
- `../../tests/acceptance/cmd/resourcecompare`：JSONL 延迟和 `/proc` 样本汇总、同负载比较及回退证据门禁。
- `resource-rollback.md`：RSS/P95/CPU/写盘定义、相同负载流程、进程重启和回退数据检查清单。

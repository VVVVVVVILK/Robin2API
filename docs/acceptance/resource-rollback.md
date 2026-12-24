# 资源、进程重启与回退验收方案

本方案只允许隔离实例、模拟上游和合成数据。Windows 可执行功能测试，但不能据此声明 Linux ARM64、ARM64 内存占用或 256MiB 压测结果。

## 1. 固定负载与环境门禁

固定负载只有 `TestLiveResourceWorkload`：默认 200 次、8 并发，按 `/v1/usage`、`/v1/usage/history`、`/v1/usage/quota` 顺序轮询。负载前后比较管理用量和推理调用，查询不得计量。基线和候选必须使用同一 harness commit、请求数、并发数、查询顺序、Go 版本、cgroup 限制和采样间隔。

`resource_linux.sh` 在任何采样前强制检查：

1. `uname` 为 Linux 且架构为 `aarch64/arm64`；当前 Windows 宿主直接退出。
2. 操作者设置 `ROBIN_ACCEPTANCE_ISOLATED_LINUX=1`，输出目录是隔离根目录下不存在的新目录。
3. cgroup v2 `memory.max` 精确等于 `268435456`；也可通过 `ROBIN_ACCEPTANCE_CGROUP_MEMORY_MAX` 指向候选所属 cgroup 文件。
4. 候选只绑定 `127.0.0.1`，数据目录是输出目录内新建的 `data/`；服务退出时执行有界清理，不残留后台进程。
5. 测试以 `ROBIN_ACCEPTANCE_REQUIRE_WIRED=1` 运行。未接线、失败、超时或没有样本均不生成通过摘要。

示例（只展示接口，未在本 Windows 宿主执行）：

```sh
export ROBIN_ACCEPTANCE_ISOLATED_LINUX=1
export ROBIN_ACCEPTANCE_ISOLATION_ROOT=/srv/robin-acceptance-isolated
export ROBIN_ACCEPTANCE_OUTPUT_DIR=/srv/robin-acceptance-isolated/candidate-run-01
export ROBIN_ACCEPTANCE_PORT=18787
export ROBIN_ACCEPTANCE_ROLE=candidate
export ROBIN_ACCEPTANCE_SOURCE_DIR=/path/to/candidate-source
export ROBIN_ACCEPTANCE_TEST_DIR=/path/to/robin2api
export ROBIN_ACCEPTANCE_LOAD_REQUESTS=200
export ROBIN_ACCEPTANCE_LOAD_CONCURRENCY=8
bash "$ROBIN_ACCEPTANCE_TEST_DIR/tests/acceptance/resource_linux.sh"
```

基线另用全新输出目录并设 `ROBIN_ACCEPTANCE_ROLE=baseline`。不得复用候选数据目录，也不得对生产或真实部署运行本脚本。

## 2. RSS、P95、CPU 与写盘定义

| 指标 | 采样方法 | 输出 |
|---|---|---|
| RSS | 每 1 秒读取候选 PID 的 `/proc/<pid>/status` `VmRSS`，KiB 转字节；采样对象是候选服务进程，不是 `go test` 或负载客户端 | `max_rss_bytes`、`p95_rss_bytes`（最近秩） |
| 请求延迟 | harness 在 HTTP 调用前后取单调时钟，微秒转毫秒写 JSONL；只记录固定负载请求 | `p50/p95/p99_latency_ms`、HTTP 状态分布、请求数 |
| CPU | 读取 `/proc/<pid>/stat` 的 `utime+stime`，以 `getconf CLK_TCK` 换算；除以首末样本墙钟差，100% 表示一个核 | `cpu_percent_one_core` |
| 进程写盘 | 读取 `/proc/<pid>/io` 的 `write_bytes` 首末差；这是进程写系统调用累计字节，不等于物理介质实际落盘，也不包含其他进程 | `write_bytes_delta` |
| 数据目录大小 | 同刻执行 `du -sb <隔离 data 目录>`，取样本最大值；不能冒充总写盘量 | `max_data_dir_bytes` |
| 功能结果 | 固定负载测试退出码及请求状态断言；任何非零退出都停止 finalize | `go_test_exit` |

采样启动前记录源 commit、harness commit、负载签名和内存限制。采样文件是原始证据，汇总是派生证据，二者都保留。网络延迟包含 loopback 客户端到服务端往返，不能解释为上游 Gemini 延迟。

## 3. 基线/候选对比与通过门禁

各自生成 `summary.json` 后，在同一分析环境运行：

```sh
go run ./tests/acceptance/cmd/resourcecompare \
  -mode compare \
  -baseline /isolated/baseline/summary.json \
  -candidate /isolated/candidate/summary.json \
  -output /isolated/comparison.json \
  -max-rss-regression-pct 10 \
  -max-p95-regression-pct 20
```

10%/20% 只是命令示例，不是原计划已批准阈值；正式验收前必须由主计划确认。比较器要求负载签名和平台/内存完全一致，基线或候选零基线时出现新增非零值按回归处理。缺少任一侧回退证据时输出 `blocked_rollback_evidence` 且退出非零，即使资源数值没有回归也不能整体通过。

## 4. 回退数据检查（RB，当前均未执行）

所有步骤先在独立临时目录准备合成旧 `usage.json`、账号/Key 和预期 SHA-256 清单，不复制任何生产或真实数据。

| 编号 | 可执行步骤 | 必须断言 |
|---|---|---|
| RB-01 单次迁移 | 在候选副本启动两次并重复投递 `usage-dual-key-timezone.json` | `migration_version=1` 和旧文件摘要不变；唯一事件=3，总 requests=3、total_tokens=200；第二次启动不翻倍 |
| RB-02 旧汇总归属 | 加入无可靠 Key 归属的合成旧汇总 | 只进入管理端 `legacy_unassigned`；任一业务 Key 均不包含该桶，不按当前比例摊派 |
| RB-03 写盘/Rename 失败 | 用隔离故障注入使临时写入或 Rename 失败 | 旧文件 SHA-256 和运行视图不变；health 显示 dirty/错误；下一次无关保存不携带失败变更 |
| RB-04 高版本回退 | 候选生成 v2 后停机，复制整个隔离目录，再启动旧版二进制 | 旧版不覆盖或清零高版本文件；若检测到更高版本必须拒绝覆盖并给出恢复提示；逐文件 SHA-256 只允许白名单中的非业务运行日志变化 |
| RB-05 清空边界 | 对含用量、额度快照、对话台账和任务审计的合成副本执行旧 `/api/admin/usage/clear` | 只清用量；额度/台账/审计/账号设置逐项哈希或语义相等；写失败返回 `ROBIN_USAGE_CLEAR_FAIL` 且视图不变 |
| RB-06 备份恢复口径 | 从隔离备份恢复本地文件并重启 | 本地数据按备份恢复；不得宣称远端已删除对话被恢复；恢复后重复迁移不增加事件 |

RB-04 只有在候选真实生成 v2 文件后才可执行；当前基线没有该文件，脚本/检查者必须报 BLOCKED，不能创建一个空文件后宣称通过。回退比较应同时检查文件内容和管理 API 语义，不能只看进程退出码。

## 5. 进程重启与取消（RS-01，当前 blocked）

1. 用模拟上游制造一个 `accepted_unconfirmed` 或超时未知的在途删除，并确保许可已持有。
2. 对候选进程发 SIGTERM/SIGINT；若测试要求崩溃恢复，在隔离环境使用 SIGKILL。记录停止前的任务、逐项审计和上游调用数。
3. 用同一隔离数据目录启动新进程，等待只读健康检查通过，期间上游继续记录调用。
4. 断言 queued/running/cancelling 的未完成项全部转为 `needs_review`，不自动重删、不释放未知许可、不补跑错过的计划；已完成项不重复。
5. 调用取消，确认停止新派发；已发请求不伪称撤回。重试必须创建范围不扩大的新预览，仍需独立确认和新幂等键。
6. 对比重启前后删除调用数、任务审计和数据文件；任何自动破坏性恢复都失败。

当前 `CloseFlows` 只处理 OAuth 流程，不等于 D/F 后台任务的完整进程关闭钩子。A/F 提供明确启动、停止和恢复入口前，不用“新建一个 HTTP httptest.Server”冒充真实进程重启验收。

#!/usr/bin/env bash
set -euo pipefail

# 仅在用户显式准备的隔离 Linux ARM64/256MiB cgroup 中运行。
# 不在 Windows、非 ARM64、非 256MiB 或非隔离环境中伪装采样。
fail() { printf 'BLOCKED/FAIL: %s\n' "$*" >&2; exit 2; }
[[ "$(uname -s)" == "Linux" ]] || fail "必须原生 Linux，当前=$(uname -s)"
[[ "$(uname -m)" == "aarch64" || "$(uname -m)" == "arm64" ]] || fail "必须 ARM64，当前=$(uname -m)"
[[ "${ROBIN_ACCEPTANCE_ISOLATED_LINUX:-}" == "1" ]] || fail "设置 ROBIN_ACCEPTANCE_ISOLATED_LINUX=1 以确认隔离环境"
[[ -n "${ROBIN_ACCEPTANCE_ISOLATION_ROOT:-}" ]] || fail "缺少隔离根目录"
[[ -n "${ROBIN_ACCEPTANCE_OUTPUT_DIR:-}" ]] || fail "缺少全新输出目录"
[[ -n "${ROBIN_ACCEPTANCE_PORT:-}" ]] || fail "缺少 loopback 候选端口"
GO_BIN="${GO_BIN:-go}"
TEST_DIR="${ROBIN_ACCEPTANCE_TEST_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
SOURCE_DIR="${ROBIN_ACCEPTANCE_SOURCE_DIR:-$TEST_DIR}"
MEMORY_FILE="${ROBIN_ACCEPTANCE_CGROUP_MEMORY_MAX:-/sys/fs/cgroup/memory.max}"
ROLE="${ROBIN_ACCEPTANCE_ROLE:-candidate}"
REQUESTS="${ROBIN_ACCEPTANCE_LOAD_REQUESTS:-200}"
CONCURRENCY="${ROBIN_ACCEPTANCE_LOAD_CONCURRENCY:-8}"
MAX_SECONDS="${ROBIN_ACCEPTANCE_MAX_SECONDS:-300}"
SAMPLE_INTERVAL="${ROBIN_ACCEPTANCE_SAMPLE_INTERVAL:-1}"

[[ -d "$ROBIN_ACCEPTANCE_ISOLATION_ROOT" ]] || fail "隔离根目录不存在"
ISOLATION_REAL="$(realpath "$ROBIN_ACCEPTANCE_ISOLATION_ROOT")"
[[ ! -e "$ROBIN_ACCEPTANCE_OUTPUT_DIR" ]] || fail "输出目录必须不存在，拒绝覆盖既有或真实数据"
mkdir -p "$ROBIN_ACCEPTANCE_OUTPUT_DIR"
OUT="$(realpath "$ROBIN_ACCEPTANCE_OUTPUT_DIR")"
[[ "$OUT" == "$ISOLATION_REAL"/* ]] || fail "输出目录必须位于隔离根目录内"
DATA_DIR="$OUT/data"
mkdir -p "$DATA_DIR"
[[ -r "$MEMORY_FILE" ]] || fail "无法读取 cgroup memory.max：$MEMORY_FILE"
MEMORY_LIMIT="$(<"$MEMORY_FILE")"
[[ "$MEMORY_LIMIT" == "268435456" ]] || fail "cgroup 内存必须精确为 268435456，实际=$MEMORY_LIMIT"
[[ "$ROBIN_ACCEPTANCE_PORT" =~ ^[0-9]+$ ]] || fail "端口无效"
(( ROBIN_ACCEPTANCE_PORT >= 1024 && ROBIN_ACCEPTANCE_PORT <= 65535 )) || fail "端口必须在 1024..65535"
[[ "$REQUESTS" =~ ^[0-9]+$ && "$CONCURRENCY" =~ ^[0-9]+$ ]] || fail "负载参数必须为整数"
(( REQUESTS > 0 && REQUESTS <= 5000 && CONCURRENCY > 0 && CONCURRENCY <= 32 )) || fail "负载超出有界范围"
command -v "$GO_BIN" >/dev/null || fail "找不到 Go"
command -v curl >/dev/null || fail "找不到 curl"
command -v realpath >/dev/null || fail "找不到 realpath"
command -v du >/dev/null || fail "找不到 du"

CANDIDATE_PID=""
TEST_PID=""
cleanup() {
  if [[ -n "$TEST_PID" ]] && kill -0 "$TEST_PID" 2>/dev/null; then kill -TERM "$TEST_PID" 2>/dev/null || true; fi
  if [[ -n "$CANDIDATE_PID" ]] && kill -0 "$CANDIDATE_PID" 2>/dev/null; then
    kill -TERM "$CANDIDATE_PID" 2>/dev/null || true
    for _ in {1..50}; do
      kill -0 "$CANDIDATE_PID" 2>/dev/null || break
      sleep 0.1
    done
    kill -KILL "$CANDIDATE_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT INT TERM

printf '[acceptance] 构建隔离候选与验收二进制；输出=%s\n' "$OUT"
(cd "$SOURCE_DIR" && "$GO_BIN" build -trimpath -o "$OUT/robin2api" ./cmd/robin2api)
(cd "$TEST_DIR" && "$GO_BIN" test -c -tags=acceptance -o "$OUT/acceptance.test" ./tests/acceptance)
SOURCE_REVISION="unknown"
if git -C "$SOURCE_DIR" rev-parse HEAD >/dev/null 2>&1; then SOURCE_REVISION="$(git -C "$SOURCE_DIR" rev-parse HEAD)"; fi
HARNESS_REVISION="unknown"
if git -C "$TEST_DIR" rev-parse HEAD >/dev/null 2>&1; then HARNESS_REVISION="$(git -C "$TEST_DIR" rev-parse HEAD)"; fi

ROBIN_ADMIN_PASSWORD='acceptance-synthetic-admin-password' "$OUT/robin2api" serve \
  --host 127.0.0.1 --port "$ROBIN_ACCEPTANCE_PORT" --data-dir "$DATA_DIR" >"$OUT/server.log" 2>&1 &
CANDIDATE_PID=$!
[[ -r "/proc/$CANDIDATE_PID/status" && -r "/proc/$CANDIDATE_PID/stat" && -r "/proc/$CANDIDATE_PID/io" ]] || fail "无法读取候选 /proc 采样字段"
BASE_URL="http://127.0.0.1:$ROBIN_ACCEPTANCE_PORT"
READY=0
for _ in {1..100}; do
  kill -0 "$CANDIDATE_PID" 2>/dev/null || break
  if curl --noproxy '*' -fsS "$BASE_URL/healthz" >/dev/null 2>&1; then READY=1; break; fi
  sleep 0.1
done
[[ "$READY" == "1" ]] || fail "候选未就绪，查看 $OUT/server.log"

set +e
ROBIN_ACCEPTANCE_BASE_URL="$BASE_URL" \
ROBIN_ACCEPTANCE_EXTERNAL_ISOLATED=1 \
ROBIN_ACCEPTANCE_ADMIN_PASSWORD='acceptance-synthetic-admin-password' \
ROBIN_ACCEPTANCE_REQUIRE_WIRED=1 \
ROBIN_ACCEPTANCE_REQUIRE_RESOURCE_METRICS=1 \
ROBIN_ACCEPTANCE_METRICS_FILE="$OUT/metrics.jsonl" \
ROBIN_ACCEPTANCE_LOAD_REQUESTS="$REQUESTS" \
ROBIN_ACCEPTANCE_LOAD_CONCURRENCY="$CONCURRENCY" \
  "$OUT/acceptance.test" -test.v -test.run '^TestLiveResourceWorkload$' >"$OUT/workload.log" 2>&1 &
TEST_PID=$!
set -e

SAMPLES_JSON="$OUT/samples.json"
printf '{"schema_version":1,"platform":"linux/arm64","role":"%s","source":"%s","memory_limit_bytes":268435456,"ticks_per_second":%s,"load":{"test":"TestLiveResourceWorkload","requests":%s,"concurrency":%s,"harness":"%s"},"samples":[' \
  "$ROLE" "$SOURCE_REVISION" "$(getconf CLK_TCK)" "$REQUESTS" "$CONCURRENCY" "$HARNESS_REVISION" >"$SAMPLES_JSON"
START_MS="$(date +%s%3N)"
SAMPLE_COUNT=0
TEST_DONE=0
while (( $(($(date +%s%3N) - START_MS)) < MAX_SECONDS * 1000 )); do
  if ! kill -0 "$TEST_PID" 2>/dev/null; then TEST_DONE=1; break; fi
  kill -0 "$CANDIDATE_PID" 2>/dev/null || fail "候选进程提前退出"
  ELAPSED=$(( $(date +%s%3N) - START_MS ))
  RSS_KIB=""
  while read -r key value unit; do [[ "$key" == "VmRSS:" ]] && RSS_KIB="$value"; done <"/proc/$CANDIDATE_PID/status"
  [[ -n "$RSS_KIB" ]] || fail "VmRSS 缺失"
  STAT="$(<"/proc/$CANDIDATE_PID/stat")"
  REST="${STAT##*) }"
  read -r -a FIELDS <<<"$REST"
  CPU_TICKS=$(( ${FIELDS[11]} + ${FIELDS[12]} ))
  WRITE_BYTES=""
  while read -r key value; do [[ "$key" == "write_bytes:" ]] && WRITE_BYTES="$value"; done <"/proc/$CANDIDATE_PID/io"
  [[ -n "$WRITE_BYTES" ]] || fail "write_bytes 缺失"
  read -r DATA_BYTES _ < <(du -sb "$DATA_DIR")
  [[ "$SAMPLE_COUNT" == "0" ]] || printf ',' >>"$SAMPLES_JSON"
  printf '{"elapsed_ms":%s,"rss_bytes":%s,"cpu_ticks":%s,"write_bytes":%s,"data_dir_bytes":%s}' \
    "$ELAPSED" "$((RSS_KIB * 1024))" "$CPU_TICKS" "$WRITE_BYTES" "$DATA_BYTES" >>"$SAMPLES_JSON"
  SAMPLE_COUNT=$((SAMPLE_COUNT + 1))
  sleep "$SAMPLE_INTERVAL"
done
if [[ "$TEST_DONE" == "0" ]]; then
  kill -TERM "$TEST_PID" 2>/dev/null || true
  wait "$TEST_PID" 2>/dev/null || true
  TEST_EXIT=124
else
  set +e
  wait "$TEST_PID"
  TEST_EXIT=$?
  set -e
fi
TEST_PID=""
printf '],"go_test_exit":%s,"rollback":{"checked":false,"passed":false,"reason":"未执行隔离回退数据检查；整体验收仍 blocked"}}\n' "$TEST_EXIT" >>"$SAMPLES_JSON"
[[ "$SAMPLE_COUNT" -gt 0 ]] || fail "没有有效进程样本"
[[ "$TEST_EXIT" == "0" ]] || fail "功能负载失败或被阻塞，exit=$TEST_EXIT；保留 $OUT，不能生成实测通过摘要"

(cd "$TEST_DIR" && "$GO_BIN" run ./tests/acceptance/cmd/resourcecompare \
  -samples "$SAMPLES_JSON" -metrics "$OUT/metrics.jsonl" -output "$OUT/summary.json")
printf '[acceptance] Linux ARM64/256MiB 功能与资源采样完成；回退证据仍须按 docs/acceptance/resource-rollback.md 补齐。\n'

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const fixturePath = path.join(__dirname, "fixtures", "cc-switch-cases.json");
const adapterPath = path.join(__dirname, "robin2api-usage.js");
const fixture = JSON.parse(fs.readFileSync(fixturePath, "utf8"));
const cases = new Map(fixture.cases.map((item) => [item.name, item]));

class TestDate extends Date {
  static now() { return Date.parse("2026-12-22T01:00:00Z"); }
  getHours() { throw new Error("host timezone must not be used"); }
}
function loadAdapter() {
  const source = fs
    .readFileSync(adapterPath, "utf8")
    .replaceAll("{{baseUrl}}", "https://service.invalid/v1/")
    .replaceAll("{{apiKey}}", "synthetic-placeholder");
  // Node VM 仅验证通用 JS 逻辑；沙箱不提供 process、网络或 Node 模块。
  return vm.runInNewContext(source, { isFinite, Date: TestDate }, { timeout: 1000 });
}

function extract(name) {
  const adapter = loadAdapter();
  return adapter.extractor(cases.get(name).http.body);
}

test("请求只含占位符、GET 和无 Body", () => {
  const adapter = loadAdapter();
  assert.equal(adapter.request.method, "GET");
  assert.equal(adapter.request.url, "https://service.invalid/v1/usage/quota");
  assert.equal(adapter.request.body, undefined);
  assert.equal(adapter.request.headers.Authorization, "Bearer synthetic-placeholder");
  assert.equal(fixture.target_client_tested, false);
});

test("fresh-200 保留剩余值并计算互补已用值", () => {
  const result = extract("fresh-200");
  assert.equal(result.length, 1);
  assert.equal(result[0].remaining, 62.5);
  assert.equal(result[0].total, 100);
  assert.equal(result[0].used, 37.5);
  assert.match(result[0].extra, /^共享池 · 重置 \d{2}-\d{2} \d{2}:\d{2}$/);
});

test("unknown-200 不伪造数值或过期状态", () => {
  const result = extract("unknown-200");
  assert.equal(result.length, 1);
  assert.equal(Object.hasOwn(result[0], "remaining"), false);
  assert.equal(Object.hasOwn(result[0], "used"), false);
  assert.equal(Object.hasOwn(result[0], "isValid"), false);
  assert.match(result[0].extra, /剩余未知/);
});

test("stale-200 保留旧值并显示旧快照和部分缺失", () => {
  const result = extract("stale-200");
  assert.equal(result[0].remaining, 62.5);
  assert.match(result[0].planName, /旧快照/);
  assert.match(result[0].extra, /旧快照/);
  assert.match(result[0].extra, /部分缺失/);
  assert.match(result[0].extra, /重置 \d{2}-\d{2} \d{2}:\d{2}/);
});

test("multi-window-200 独立映射且不相加", () => {
  const result = extract("multi-window-200");
  assert.equal(result.length, 2);
  assert.deepEqual(result.map((item) => item.remaining), [62.5, 80]);
  assert.match(result[0].extra, /重置 \d{2}-\d{2} \d{2}:\d{2}/);
  assert.match(result[1].extra, /重置 \d{2}-\d{2} \d{2}:\d{2}/);
  assert.notEqual(result[0].extra, result[1].extra);
});

test("null-time-200 显示未知而不构造日期", () => {
  const result = extract("null-time-200");
  assert.match(result[0].extra, /重置 未知/);
  assert.doesNotMatch(result[0].extra, /1970|Invalid Date|NaN/);
});

test("北京时间与宿主时区无关，兼容小数秒、跨日和失效时间", () => {
  const dc = require("../../internal/webui/static/dc.js");
  const example = vm.runInNewContext(dc.ccSwitchExample("https://service.invalid", "").js, { Date: TestDate });
  for (const adapter of [loadAdapter(), example]) {
    const show = reset_at => adapter.extractor({scope:"shared_pool", windows:[{reset_at,remaining_percent:100}]})[0].extra;
    for (const [stamp, expected] of [
      ["2026-12-24T06:31:13.677867Z","12-24 14:31"],
      ["2026-12-25T16:40:59.094271Z","12-26 00:40"],
      ["2026-12-31T19:20:00-03:00","01-01 06:20"],
      ["2026-12-24T14:31:13.677867123+08:00","12-24 14:31"],
      ["2026-12-22T01:00:00Z","待刷新"],
      ["2026-12-21T23:00:00Z","待刷新"],
      ["2026-02-30T00:00:00Z","未知"],
      [null,"未知"]
    ]) assert.equal(show(stamp),"共享池 · 重置 "+expected);
  }
});

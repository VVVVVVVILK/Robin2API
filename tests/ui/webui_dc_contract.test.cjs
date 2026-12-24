const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');

const ROOT = path.join(__dirname, '..', '..');
const STATIC = path.join(ROOT, 'internal', 'webui', 'static');
const FIXTURES = path.join(ROOT, 'docs', 'contracts', 'fixtures');
const CC_FIXTURE = path.join(ROOT, 'docs', 'cc-switch', 'fixtures', 'cc-switch-cases.json');

const read = (p) => fs.readFileSync(p, 'utf8');
const html = read(path.join(STATIC, 'index.html'));
const appJs = read(path.join(STATIC, 'app.js'));
const pagesJs = read(path.join(STATIC, 'dc-pages.js'));
const css = read(path.join(STATIC, 'style.css'));
const dc = require(path.join(STATIC, 'dc.js'));

const usageFixture = JSON.parse(read(path.join(FIXTURES, 'usage-dual-key-timezone.json')));
const quotaFixture = JSON.parse(read(path.join(FIXTURES, 'quota-partial-unavailable.json')));
const convFixture = JSON.parse(read(path.join(FIXTURES, 'conversations-mixed-active-cache.json')));
const ccFixture = JSON.parse(read(CC_FIXTURE));

function idAttr(id) {
  return new RegExp(`id="${id.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}"`);
}

function htmlHasId(id) {
  return idAttr(id).test(html);
}

function displayText(rendered) {
  return String(rendered).replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ');
}

test('h1_terms_checkbox_default_unchecked_and_not_auto_accepted', () => {
  const m = html.match(/<input[^>]*id="oauthAcceptTermsCheck"[^>]*>/);
  assert.ok(m, 'oauthAcceptTermsCheck 必须存在');
  assert.ok(!/\bchecked\b/.test(m[0]), 'H1 条款复选框不能默认勾选');
  const termsLines = appJs.split('\n').filter((l) => l.includes('oauthAcceptTermsCheck'));
  assert.ok(termsLines.length > 0, 'OAuth 流程需读取条款勾选状态');
  assert.ok(!termsLines.some((l) => /checked\s*=\s*true/.test(l)), '普通流程不得强制给条款勾选默认值');
  assert.ok(termsLines.every((l) => /\.checked\b/.test(l)), '只允许读取勾选状态，不得改写');
});

test('existing_tabs_and_new_tabs_all_present', () => {
  const panels = ['overview', 'accounts', 'models', 'keys', 'logs', 'settings', 'usage', 'quota', 'access', 'conversations', 'tasks'];
  for (const p of panels) {
    assert.ok(htmlHasId(`tab-${p}`), `缺少面板 tab-${p}`);
  }
  const tabBar = html.match(/<div class="tab-bar dc-nav"[\s\S]*?<\/div>/);
  assert.ok(tabBar, '缺少扩展导航 tab-bar');
  for (const t of ['usage', 'quota', 'access', 'conversations', 'tasks']) {
    assert.ok(tabBar[0].includes(`data-tab="${t}"`), `导航缺少 data-tab=${t}`);
  }
});

test('existing_pages_preserved_in_index(self-contained)', () => {
  // 既有页面的关键锚点不能被移除或改名
  for (const id of ['usageBoardCard', 'accountGrid', 'keysList', 'logTerminal', 'changePwForm', 'btnSaveSettings']) {
    assert.ok(htmlHasId(id), `既有锚点缺失: ${id}`);
  }
});

test('usage_page_distinguishes_no_data_from_zero_and_requires_confirm', () => {
  assert.ok(html.includes('dcUsageNoData'));
  assert.ok(/暂无用量数据（追踪尚未开始或未产生事件；这不是数值 0）/.test(read(path.join(STATIC, 'dc.js'))));
  assert.ok(pagesJs.includes('清空本地用量'), '用量清空需要独立确认口令');
  assert.ok(pagesJs.includes('与“删除远端对话”完全不同') || html.includes('与“删除远端对话”完全不同'), '必须区分清空用量与删除对话');
  assert.ok(pagesJs.includes("await api('/api/admin/usage/clear'"), '清空用量走独立接口');
  for (const d of ['7', '14', '30']) {
    assert.ok(html.includes(`data-days="${d}"`), `用量页缺少 ${d} 天切换`);
  }
  for (const k of ['dcUsageModel', 'dcUsageAccount', 'dcUsageKey']) {
    assert.ok(htmlHasId(k), `缺少筛选控件 ${k}`);
  }
  assert.ok(pagesJs.includes('idempotent') || pagesJs.includes('usageState.seq'), '用量筛选需要请求序号防旧响应回写');
});

test('usage_model_fixture_totals_keep_cache_separate_from_total', () => {
  const rep = {
    schema_version: 1,
    scope: 'admin',
    days: 7,
    timezone: 'Asia/Shanghai',
    estimated: true,
    tracking_since: usageFixture.tracking_since,
    totals: usageFixture.expected.totals,
    today: { status: usageFixture.expected.today.status, counts: usageFixture.expected.today.counts },
    daily: usageFixture.expected.daily,
    by_model: [{ model: 'gemini-neon', requests: 2, input_tokens: 108, output_tokens: 22, cached_tokens: 40, total_tokens: 130 }],
    persistence: { state: 'healthy', last_success_at: '2026-12-22T16:10:00Z', last_error_code: '', consecutive_failures: 0, pending_events: 0, rejected_events: 0 },
  };
  const m = dc.usageModel(rep);
  assert.equal(m.totals.total_tokens, 200);
  assert.equal(m.totals.cached_tokens, 40);
  // 缓存是输入子集，不能再次加入 total；输入 168 + 输出 32 = 200
  assert.equal(m.totals.input_tokens + m.totals.output_tokens, m.totals.total_tokens);
  assert.notEqual(m.totals.total_tokens, m.totals.input_tokens + m.totals.output_tokens + m.totals.cached_tokens);
  assert.equal(m.estimated, true);
  assert.match(m.estimated_text, /估算值/);
  assert.equal(m.daily_rows.length, 2);
  assert.equal(m.daily_rows[0].status, 'observed');
  assert.equal(m.today.requests, 1);
});

test('usage_model_treats_missing_fields_as_unknown_not_zero', () => {
  const m = dc.usageModel({});
  assert.equal(m.has_data, false);
  assert.equal(m.tracking_since, null);
  assert.match(m.tracking_text, /未知/);
  assert.match(m.no_data_text, /暂无用量数据/);
  assert.equal(m.estimated, false);
  assert.match(m.estimated_text, /非估算值/);
  assert.equal(m.legacy_text, '无');
  const before = dc.usageModel({ tracking_since: usageFixture.tracking_since, daily: [{ date: '2026-12-21', status: 'before_tracking', counts: { requests: null } }, { date: '2026-12-22', status: 'zero', counts: { requests: 0, total_tokens: 0 } }] });
  assert.equal(before.daily_rows[0].status, 'before_tracking');
  assert.match(before.daily_rows[0].text, /无数据/);
  assert.equal(before.daily_rows[1].status, 'zero');
  assert.match(before.daily_rows[1].text, /零值/);
  assert.notEqual(before.daily_rows[0].text, before.daily_rows[1].text);
});

test('usage_model_legacy_unassigned_and_persistence_unhealthy_are_shown', () => {
  const m = dc.usageModel({
    tracking_since: '2026-12-20T01:00:00Z',
    totals: { requests: 3 },
    legacy_unassigned: { requests: 7, input_tokens: 70, output_tokens: 10, cached_tokens: 0, total_tokens: 80 },
    persistence: { state: 'ROBIN_USAGE_STORAGE_CORRUPT', last_error_code: 'ROBIN_USAGE_STORAGE_CORRUPT', consecutive_failures: 2, pending_events: 1, rejected_events: 3 },
  });
  assert.equal(m.legacy_unassigned.requests, 7);
  assert.equal(m.persistence.unhealthy, true);
  assert.equal(m.persistence.healthy, false);
  assert.equal(m.persistence.last_error_code, 'ROBIN_USAGE_STORAGE_CORRUPT');
  assert.equal(m.persistence.consecutive_failures, 2);
});

test('quota_model_unknown_and_null_never_render_zero_or_epoch', () => {
  const stale = quotaFixture.accounts[2];
  const m = dc.quotaModel(stale);
  assert.equal(m.stale, true);
  assert.equal(m.as_of_text.startsWith('2026-12-22'), true);
  assert.equal(m.windows.length, 1);
  const w = m.windows[0];
  assert.equal(w.remaining_unknown, true);
  assert.equal(w.used_unknown, true);
  assert.equal(w.remaining_text, '未知');
  assert.equal(w.used_text, '未知');
  assert.equal(w.reset_text, '未知');
  assert.equal(w.bar_width, 0);
  const rendered = dc.quotaHtml(stale);
  assert.ok(rendered.includes('未知'));
  assert.ok(!displayText(rendered).includes('0%'), 'unknown 不得显示 0%');
  assert.ok(!rendered.includes('1970'));
  assert.ok(!rendered.includes('NaN'));
  assert.ok(!rendered.includes('套餐已过期'));
  assert.ok(rendered.includes('旧快照'));
  assert.ok(rendered.includes('部分数据不可用'));
  assert.ok(rendered.includes('2026-12-22'));
});

test('quota_model_fresh_and_missing_accounts_fixture', () => {
  const fresh = dc.quotaModel(quotaFixture.accounts[0]);
  assert.equal(fresh.stale, false);
  assert.equal(fresh.windows[0].remaining_text, '62.5%');
  assert.equal(fresh.windows[0].used_text, '37.5%');
  assert.equal(fresh.windows[0].reset_text.includes('2026-12-22'), true);
  const missing = dc.quotaModel(quotaFixture.accounts[1]);
  assert.equal(missing.windows.length, 0);
  assert.equal(missing.state, 'missing');
  assert.equal(missing.error_code, 'ROBIN_QUOTA_UNAVAILABLE');
  assert.match(missing.as_of_text, /未知/);
  assert.match(missing.last_success_text, /未知/);
  const rendered = dc.quotaHtml(quotaFixture.accounts[1]);
  assert.ok(rendered.includes('ROBIN_QUOTA_UNAVAILABLE'));
  assert.ok(rendered.includes('未知'));
  assert.ok(!/\b0%/.test(rendered));
});

test('quota_shared_pool_disabled_explains_no_visible_quota_and_personal_usage_still_available', () => {
  const rendered = dc.quotaHtml({ scope: 'none', state: 'disabled', source: 'unknown', as_of: null, stale: false, partial: false, windows: [] });
  assert.ok(rendered.includes('共享池额度摘要未开启'));
  assert.ok(rendered.includes('无可见额度'));
  assert.ok(rendered.includes('个人用量'));
  assert.ok(!/\b0%/.test(rendered));
  const m = dc.quotaModel({ scope: 'none', state: 'disabled', windows: [] });
  assert.equal(m.disabled, true);
  assert.equal(m.as_of_text, '未知');
});

test('quota_multi_window_never_summed_and_unknown_time_safe', () => {
  const cases = new Map(ccFixture.cases.map((c) => [c.name, c]));
  const multi = dc.quotaModel(cases.get('multi-window-200').http.body);
  assert.equal(multi.windows.length, 2);
  assert.deepEqual(multi.windows.map((w) => w.remaining_percent), [62.5, 80]);
  const text = dc.quotaHtml(cases.get('multi-window-200').http.body);
  assert.ok(!text.includes('142.5'), '多窗口不得相加');
  const unknown = dc.quotaHtml(cases.get('unknown-200').http.body);
  const unknownText = displayText(unknown);
  assert.ok(unknown.includes('未知'));
  assert.ok(!unknownText.includes('0%'), 'unknown 文本不得出现 0%');
  assert.ok(!/(^|\s)-1(\s|$)/.test(unknownText), 'unknown 文本不得出现独立 -1 数值');
  assert.ok(!unknownText.includes('套餐已过期'));
  const nullTime = dc.quotaModel(cases.get('null-time-200').http.body);
  assert.equal(nullTime.as_of_text, '未知');
  assert.equal(nullTime.windows[0].reset_text, '未知');
  const nullHtml = dc.quotaHtml(cases.get('null-time-200').http.body);
  assert.ok(!nullHtml.includes('1970'));
  assert.ok(!nullHtml.includes('Invalid Date'));
  assert.ok(!nullHtml.includes('NaN'));
});

test('quota_refresher_prevents_duplicate_submission_and_merges_background', async () => {
  let calls = 0;
  let release;
  const pending = new Promise((resolve) => { release = resolve; });
  const refresher = dc.makeQuotaRefresher(async (body) => {
    calls += 1;
    await pending;
    return { total: 1, success: 1, partial: false, results: [{ account_id: 'acc_demo_a', status: 'ok', snapshot: {}, error: null }], _body: body };
  });
  const p1 = refresher.refreshOne('acc_demo_a');
  const p2 = refresher.refreshOne('acc_demo_a');
  assert.equal(p1, p2, '同账号进行中必须复用同一 Promise');
  assert.equal(refresher.isRefreshing('acc_demo_a'), true);
  assert.equal(calls, 1);
  release();
  const [r1, r2] = await Promise.all([p1, p2]);
  assert.equal(r1, r2);
  assert.equal(calls, 1);
  assert.equal(r1._body.all_enabled, false);
  assert.equal(refresher.isRefreshing('acc_demo_a'), false);
  // 全部刷新不重复
  let callsAll = 0;
  let releaseAll;
  const pendingAll = new Promise((resolve) => { releaseAll = resolve; });
  const ref2 = dc.makeQuotaRefresher(async (body) => {
    callsAll += 1;
    await pendingAll;
    return { total: 1, success: 1, partial: false, results: [], _body: body };
  });
  const a1 = ref2.refreshAll();
  const a2 = ref2.refreshAll();
  assert.equal(a1, a2);
  assert.equal(callsAll, 1);
  releaseAll();
  const [x1, x2] = await Promise.all([a1, a2]);
  assert.equal(x1, x2);
  assert.equal(x1._body.all_enabled, true);
  assert.equal(x1._body.account_ids.length, 0);
});

test('quota_refresher_request_shape_matches_contract', async () => {
  const seen = [];
  const refresher = dc.makeQuotaRefresher(async (body) => { seen.push(body); return { total: 1, success: 1 }; });
  await refresher.refreshOne('acc_demo_a');
  await refresher.refreshAll();
  assert.deepEqual(seen[0], { account_ids: ['acc_demo_a'], all_enabled: false });
  assert.deepEqual(seen[1], { account_ids: [], all_enabled: true });
  await assert.rejects(() => refresher.refreshOne(''));
});

test('cc_switch_example_has_no_plaintext_and_marks_untested', () => {
  const ex = dc.ccSwitchExample('https://service.example/v1/', 'key_demo_alpha');
  assert.equal(ex.endpoint, 'https://service.example/v1/usage/quota');
  assert.ok(ex.js.includes('{{apiKey}}'));
  assert.ok(ex.js.includes('/v1/usage/quota'));
  assert.ok(!/vk-[0-9a-zA-Z]{6,}/.test(ex.js), '示例不得含真实/明文 Key');
  assert.ok(!ex.js.includes('Cookie'));
  assert.ok(!ex.js.includes('X-CSRF-Token'));
  assert.equal(ccFixture.target_client_tested, false);
  assert.ok(html.includes('CC Switch 未实测'), '页面必须明确标注未实测');
  assert.ok(html.includes('不显示或复制任何其他 Key 明文') || html.includes('不显示也不复制任何其他 Key 明文'));
});

test('c2_all_mode_is_disabled_everywhere_with_reason_and_official_links', () => {
  assert.ok(html.includes('GEMINI_WEB_HISTORY_API_UNAVAILABLE'), 'C2 禁用原因必须在页面可见');
  assert.ok(/id="dcConvAllRadio"[^>]*disabled/.test(html), '全量模式单选必须禁用');
  assert.ok(html.includes('https://myactivity.google.com/product/gemini'));
  assert.ok(html.includes('https://support.google.com/gemini/answer/13278892?hl=zh-Hans'));
  assert.ok(html.includes('https://gemini.google.com/sharing'));
  // 不得提供可执行的全量预览/删除按钮
  assert.ok(!/data-tab="all"/.test(html));
  assert.ok(!/mode["']?\s*[:=]\s*["']all["']/.test(pagesJs), '前端不得构造 mode:all 请求');
  // 单选项在页面被禁用，且 JS 也强制不允许勾选
  assert.ok(pagesJs.includes("if (t && t.value === 'all')"), 'JS 需兜底拒绝勾选全量');
  assert.equal(convFixture.all_mode.enabled, false);
  assert.equal(convFixture.all_mode.reason_code, 'GEMINI_WEB_HISTORY_API_UNAVAILABLE');
  for (const url of convFixture.all_mode.official_urls) {
    assert.ok(html.includes(url), `缺少官方入口 ${url}`);
  }
});

test('conversation_preview_is_read_only_and_stale_preview_is_invalidated_on_filter_change', () => {
  assert.ok(pagesJs.includes('只读预览'), '必须标注只读预览');
  assert.ok(pagesJs.includes('不删除任何内容'));
  assert.ok(pagesJs.includes('invalidatePreview'));
  assert.ok(pagesJs.includes('convState.previewToken'));
  assert.ok(pagesJs.includes("invalidatePreview('筛选条件已变化')"));
  assert.ok(pagesJs.includes("invalidatePreview('时间范围已变化')"));
  // 预览响应里的 delete_calls 必须被展示并保持为 0
  assert.ok(pagesJs.includes('delete_calls'));
  // 默认模式为 gateway，且不默认选中全部账号
  assert.ok(/name="dcConvMode" value="gateway" checked/.test(html));
  assert.ok(pagesJs.includes('不能默认代表全部账号') || html.includes('不能默认代表全部账号') || pagesJs.includes('不默认代表全部'));
  // 预览卡片不渲染正文/标题字段
  assert.ok(!/conversation_title|prompt_text|messages\s*\[/.test(pagesJs));
});

test('manual_job_creation_requires_exact_candidate_count_and_acknowledge', () => {
  assert.ok(pagesJs.includes('confirm: {'));
  assert.ok(pagesJs.includes("acknowledge: 'DELETE_GATEWAY_CONVERSATIONS'"));
  assert.ok(pagesJs.includes('candidate_count: expected'));
  assert.ok(pagesJs.includes('确认数量与候选数量不一致，禁止提交'));
  assert.ok(pagesJs.includes("'Idempotency-Key'"));
  assert.ok(pagesJs.includes('D.nextIdemKey'));
  assert.ok(pagesJs.includes("'/api/admin/conversations/jobs'"));
});

test('schedule_cleanup_default_off_and_emergency_pause_present', () => {
  assert.ok(html.includes('定时清理'));
  assert.ok(html.includes('默认关闭'));
  assert.ok(html.includes('紧急暂停'));
  assert.ok(/id="dcScheduleSwitch"[^>]*disabled/.test(html), '定时开关默认禁用（需门槛满足）');
  assert.ok(pagesJs.includes('canEnableScheduled'));
  assert.equal(dc.canEnableScheduled({ enumeration: 'unsupported', full_clean: 'unsupported' }, { conversation_cleanup_enabled: true, conversation_schedule_enabled: false, conversation_all_enabled: false }), true);
  assert.equal(dc.canEnableScheduled({ enumeration: 'unsupported', full_clean: 'unsupported' }, { conversation_cleanup_enabled: false, conversation_schedule_enabled: false, conversation_all_enabled: false }), false);
  assert.equal(dc.canEnableScheduled({ enumeration: 'unsupported', full_clean: 'unsupported' }, { conversation_cleanup_enabled: true, conversation_schedule_enabled: true, conversation_all_enabled: false }), true);
  assert.equal(dc.canEnableScheduled({ enumeration: 'unsupported', full_clean: 'unsupported' }, { conversation_cleanup_enabled: true, conversation_schedule_enabled: false, conversation_all_enabled: true }), false);
  assert.ok(htmlHasId('dcSetScheduleInterval'), '接入设置缺少定时巡检间隔输入框');
  assert.ok(htmlHasId('dcScheduleLastRun'), '对话清理页缺少最近巡检状态展示');
  assert.ok(htmlHasId('dcTaskFilterBar'), '任务页缺少来源与异常筛选栏');
});

test('tasks_page_partial_never_shown_as_cleared_and_no_local_backup_claim', () => {
  assert.ok(pagesJs.includes('partial') && pagesJs.includes('needs_review'));
  assert.ok(pagesJs.includes('未清空成功'));
  assert.ok(pagesJs.includes('无法证明云端删除'));
  assert.ok(pagesJs.includes('本地备份不能找回远端已删除对话'));
  assert.ok(pagesJs.includes('已发送（云端未核实）') && pagesJs.includes('任务回执由本地生成'));
  assert.ok(!pagesJs.includes('上游已受理'));
  assert.ok(pagesJs.includes('listed.jobs.map'), '刷新时以服务端任务列表为准');
  const j = {principal_id:'scheduler', state:'needs_review', counts:{accepted_unconfirmed:1}, error_class:'accepted'};
  assert.ok(dc.matchesTask(j,'scheduled') && !dc.matchesTask(j,'manual'));
  assert.ok(dc.routineAccepted(j) && !dc.matchesTask(j,'anomaly'));
  j.counts.unknown = 1;
  assert.ok(!dc.routineAccepted(j) && dc.matchesTask(j,'anomaly'));
  assert.ok(pagesJs.includes('/cancel'));
  assert.ok(pagesJs.includes('/retry'));
  assert.ok(pagesJs.includes('audit'));
  // 不得承诺备份能恢复
  assert.ok(!/可恢复.*远端|找回.*远端.*对话/.test(pagesJs.replace('本地备份不能找回远端已删除对话', '')));
});

test('access_settings_exposes_all_contract_switches_with_safe_defaults', () => {
  for (const id of ['dcSetDcEnabled', 'dcSetUsageQuery', 'dcSetRoCreds', 'dcSetQuotaBg', 'dcSetQuotaInterval', 'dcSetQuotaTtl', 'dcSetSharedVisible', 'dcSetCleanupEnabled', 'dcSetScheduleEnabled', 'dcSetMinIdle', 'dcSetScheduleInterval', 'dcSetAuditRetention']) {
    assert.ok(htmlHasId(id), `接入设置缺少 ${id}`);
  }
  assert.ok(pagesJs.includes('dc_enabled'));
  assert.ok(pagesJs.includes('usage_query_enabled'));
  assert.ok(pagesJs.includes('usage_read_only_credentials_enabled'));
  assert.ok(pagesJs.includes('quota_background_refresh_enabled'));
  assert.ok(pagesJs.includes('quota_refresh_interval_seconds'));
  assert.ok(pagesJs.includes('quota_cache_ttl_seconds'));
  assert.ok(pagesJs.includes('business_shared_pool_visible'));
  assert.ok(pagesJs.includes('conversation_cleanup_enabled'));
  assert.ok(pagesJs.includes('conversation_schedule_enabled'));
  assert.ok(pagesJs.includes('conversation_min_idle_seconds'));
  assert.ok(pagesJs.includes('conversation_audit_retention_days'));
  assert.ok(pagesJs.includes('conversation_all_enabled'));
  assert.ok(pagesJs.includes('300') && pagesJs.includes('86400'));
  assert.ok(pagesJs.includes('60') && pagesJs.includes('3600'));
});

test('admin_api_paths_match_contract_and_csrf_header_is_reused', () => {
  const paths = [
    '/api/admin/usage',
    '/api/admin/usage/clear',
    '/api/admin/usage/quota',
    '/api/admin/usage/quota/refresh',
    '/api/admin/conversations/capabilities',
    '/api/admin/conversations/preview',
    '/api/admin/conversations/jobs',
    '/api/console/settings',
  ];
  for (const p of paths) {
    assert.ok(pagesJs.includes(p) || appJs.includes(p), `缺少契约路径调用: ${p}`);
  }
  assert.ok(appJs.includes("headers['X-CSRF-Token'] = csrfToken"));
  assert.ok(appJs.includes("ROBIN_CSRF_MISMATCH"));
  assert.ok(appJs.includes("credentials: 'same-origin'"));
});

test('usage_clear_is_separate_from_conversation_delete_copy', () => {
  const usageZone = html.slice(html.indexOf('id="tab-usage"'), html.indexOf('id="tab-quota"'));
  assert.ok(usageZone.includes('清空本地用量'));
  assert.ok(!/删除远端对话/.test(usageZone) || usageZone.includes('与“删除远端对话”完全不同'), '用量清空区不能暗示删除对话');
  assert.ok(!/DELETE_GATEWAY_CONVERSATIONS/.test(usageZone));
  const convZone = html.slice(html.indexOf('id="tab-conversations"'), html.indexOf('id="tab-tasks"'));
  assert.ok(convZone.includes('只读预览'));
  assert.ok(!convZone.includes('/api/admin/usage/clear'));
});

test('dc_css_reuses_theme_variables_and_has_responsive_rules', () => {
  const dcCss = css.slice(css.indexOf('用量 / 额度 / 接入设置'));
  assert.ok(dcCss.length > 1000, '缺少 DC 扩展页样式');
  assert.ok(dcCss.includes('var(--surface)'));
  assert.ok(dcCss.includes('var(--border)'));
  assert.ok(dcCss.includes('var(--accent)'));
  assert.ok(/@media \(max-width: 768px\)/.test(dcCss), '缺少窄屏规则');
  assert.ok(/@media \(max-width: 1100px\)/.test(dcCss), '缺少中等屏幕规则');
  assert.ok(/overflow-wrap: anywhere/.test(dcCss), '窄屏需防止长文本溢出');
});

test('dc_pages_script_is_loaded_after_core_scripts', () => {
  const s1 = html.indexOf('src="/dc.js"');
  const s2 = html.indexOf('src="/app.js"');
  const s3 = html.indexOf('src="/dc-pages.js"');
  assert.ok(s1 > 0 && s2 > s1 && s3 > s2, '脚本顺序必须为 dc.js -> app.js -> dc-pages.js');
});

test('window_helpers_exported_from_app_js', () => {
  for (const k of ['window.api', 'window.getCSRF', 'window.refreshCSRF', 'window.showToast', 'window.checkAuth', 'window.switchTab']) {
    assert.ok(appJs.includes(`${k} =`), `缺少导出 ${k}`);
  }
});

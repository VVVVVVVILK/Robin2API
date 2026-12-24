(function () {
  'use strict';

  const D = window.RobinDC;
  if (!D) return;

  const $ = (id) => document.getElementById(id);
  const esc = D.esc;

  if (typeof window.api !== 'function') {
    window.api = async function apiFetch(path, opts = {}, _retried = false) {
      const method = (opts.method || 'GET').toUpperCase();
      const headers = Object.assign({ 'Content-Type': 'application/json' }, opts.headers || {});
      if (method !== 'GET' && method !== 'HEAD') {
        if (window.refreshCSRF) await window.refreshCSRF();
        const tok = window.getCSRF ? window.getCSRF() : '';
        if (tok) headers['X-CSRF-Token'] = tok;
      }
      const res = await fetch(path, { credentials: 'same-origin', cache: 'no-store', ...opts, method, headers });
      let data = {};
      try { data = await res.json(); } catch {}
      if (!res.ok) {
        if (res.status === 403 && data && data.error && data.error.code === 'ROBIN_CSRF_MISMATCH' && !_retried && window.refreshCSRF) {
          if (await window.refreshCSRF()) return window.api(path, opts, true);
        }
        const err = new Error((data && data.error && data.error.message) || (data && data.error && data.error.code) || ('HTTP ' + res.status));
        err.code = (data && data.error && data.error.code) || 'REQUEST_FAILED';
        err.status = res.status;
        throw err;
      }
      return data;
    };
  }

  function api(path, opts) {
    return window.api(path, opts);
  }

  function toast(msg) {
    if (window.showToast) { window.showToast(msg); return; }
    const el = $('globalToast');
    if (el) { el.textContent = msg; el.hidden = false; }
  }

  function copy(txt, okMsg, resultEl, failMsg) {
    const done = (ok) => {
      if (resultEl) resultEl.textContent = ok ? (okMsg || '已复制') : (failMsg || '复制失败，请手动选中复制');
      toast(ok ? (okMsg || '已复制') : (failMsg || '复制失败'));
    };
    const text = String(txt == null ? '' : txt);
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(() => done(true)).catch(() => fallbackCopy(text, done));
        return;
      }
    } catch (e) { /* fall through */ }
    fallbackCopy(text, done);
  }

  function fallbackCopy(text, done) {
    try {
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      const ok = document.execCommand('copy');
      document.body.removeChild(ta);
      done(Boolean(ok));
    } catch (e) {
      done(false);
    }
  }

  function showErr(el, msg) {
    if (!el) return;
    el.textContent = msg || '';
    el.hidden = !msg;
  }

  function authGuard(err) {
    if (err && err.status === 401) {
      if (window.checkAuth) window.checkAuth();
      return true;
    }
    return false;
  }

  // dcOverview 在缺少 window.overview 时回退到 app.js 的 getOverview()，兼容旧版 app.js。
  function dcOverview() {
    if (!window.overview && typeof window.getOverview === 'function') {
      try { window.overview = window.getOverview() || null; } catch (e) { /* ignore */ }
    }
    return window.overview || null;
  }

  function optionsFromAccounts() {
    const ovAcc = dcOverview();
    const accs = (ovAcc && ovAcc.accounts) || [];
    return accs.map((a) => ({
      id: a.id || a.account_id || '',
      label: a.label || a.email || a.id || a.account_id || '账号',
    })).filter((x) => x.id);
  }

  function optionsFromKeys() {
    const ovKey = dcOverview();
    const keys = (ovKey && ovKey.api_keys) || [];
    return keys.map((k) => ({
      id: k.id || k.key_id || '',
      label: (k.name || '未命名') + ' · ' + (k.prefix || k.id || ''),
      revoked: Boolean(k.revoked),
    })).filter((x) => x.id);
  }

  // ============================================================
  // 用量页
  // ============================================================
  const usageState = {
    days: 7,
    seq: 0,
    overviewPending: false,
    filter: { model: '', account_id: '', key_id: '' },
    report: null,
    cleared: false,
    clearBusy: false,
  };

  function setUsagePills() {
    const wrap = $('dcUsageDaysPills');
    if (!wrap) return;
    wrap.querySelectorAll('[data-days]').forEach((b) => {
      const on = Number(b.dataset.days) === usageState.days;
      b.classList.toggle('active', on);
      b.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
  }

  function ensureUsageFilterOptions(report) {
    if (!dcOverview() && !usageState.overviewPending) {
      usageState.overviewPending = true;
      api('/api/console/overview').then((ov) => {
        usageState.overviewPending = false;
        if (ov) {
          window.overview = ov;
          ensureUsageFilterOptions(usageState.report || report);
        }
      }).catch(() => { usageState.overviewPending = false; });
    }
    const accOpts = optionsFromAccounts();
    const keyOpts = optionsFromKeys();
    const modelNames = [];
    ((report && report.by_model) || []).forEach((m) => { if (m && m.model) modelNames.push(m.model); });
    const fill = (sel, items, allLabel) => {
      if (!sel) return;
      const cur = sel.value;
      const seen = new Set();
      const opts = ['<option value="">' + esc(allLabel) + '</option>'];
      items.forEach((it) => {
        if (!it.value || seen.has(it.value)) return;
        seen.add(it.value);
        opts.push('<option value="' + esc(it.value) + '">' + esc(it.label) + '</option>');
      });
      sel.innerHTML = opts.join('');
      sel.value = seen.has(cur) ? cur : '';
    };
    fill($('dcUsageAccount'), accOpts.map((a) => ({ value: a.id, label: a.label })), '全部账号');
    fill($('dcUsageKey'), keyOpts.map((k) => ({ value: k.id, label: k.label })), '全部 Key');
    fill($('dcUsageModel'), modelNames.map((m) => ({ value: m, label: m })), '全部模型');
  }

  function renderUsage(rep) {
    const m = D.usageModel(rep, usageState.filter);
    const noDataEl = $('dcUsageNoData');
    if (noDataEl) {
      const msg = usageState.cleared
        ? '本地用量已清空：当前无数据（清空后从新的追踪起点开始计量）。'
        : m.no_data_text;
      noDataEl.textContent = msg;
      noDataEl.hidden = !msg;
    }
    const persist = m.persistence;
    const pw = $('dcUsagePersistWarn');
    if (pw) {
      const parts = [];
      if (persist.unhealthy) {
        parts.push('持久化异常：状态 ' + persist.state + (persist.last_error_code ? '（' + persist.last_error_code + '）' : ''));
      }
      if (persist.unhealthy || !persist.healthy) {
        parts.push('持久化状态：' + persist.label + ' · 最后成功：' + persist.last_success_text +
          ' · 连续失败：' + persist.consecutive_failures + ' · 待写：' + persist.pending_events + ' · 已拒绝：' + persist.rejected_events);
      }
      pw.textContent = parts.join('；');
      pw.hidden = parts.length === 0;
    }
    const estEl = $('dcUsageEstimated');
    if (estEl) {
      estEl.textContent = m.estimated ? '估算值' : '非估算值';
      estEl.title = m.estimated_text;
    }
    if ($('dcUsageSince')) $('dcUsageSince').textContent = m.tracking_text;
    if ($('dcUsageDays')) $('dcUsageDays').textContent = String(m.days);
    if ($('dcUsageTz')) $('dcUsageTz').textContent = m.timezone;
    if ($('dcUsageSub')) {
      $('dcUsageSub').textContent = '统计口径：' + m.days + ' 个自然日（' + m.timezone + '）· ' + m.estimated_text;
    }
    if ($('dcUsageTodayReqs')) $('dcUsageTodayReqs').textContent = m.today ? D.fmt(m.today.requests) : '暂无';
    if ($('dcUsageTodaySub')) $('dcUsageTodaySub').textContent = '今日：' + m.today_text;
    if ($('dcUsageReqs')) $('dcUsageReqs').textContent = m.has_data ? D.fmt(m.totals.requests) : '暂无';
    if ($('dcUsageReqsSub')) $('dcUsageReqsSub').textContent = m.has_data ? '来源：v2 已归属事件' : '暂无用量数据（不是 0）';
    if ($('dcUsageIn')) $('dcUsageIn').textContent = m.has_data ? D.fmt(m.totals.input_tokens) : '暂无';
    if ($('dcUsageInSub')) $('dcUsageInSub').textContent = m.has_data ? '含缓存子集' : '暂无';
    if ($('dcUsageOut')) $('dcUsageOut').textContent = m.has_data ? D.fmt(m.totals.output_tokens) : '暂无';
    if ($('dcUsageTotal')) {
      $('dcUsageTotal').textContent = m.has_data ? D.fmt(m.totals.total_tokens) : '暂无';
    } else if ($('dcUsageOutSub')) {
      $('dcUsageOutSub').textContent = m.has_data ? ('总计 ' + D.fmt(m.totals.total_tokens)) : '暂无';
    }
    if ($('dcUsageCached')) $('dcUsageCached').textContent = m.has_data ? D.fmt(m.totals.cached_tokens) : '暂无';
    if ($('dcUsageLegacyReqs')) $('dcUsageLegacyReqs').textContent = m.legacy_unassigned ? D.fmt(m.legacy_unassigned.requests) : '无';
    if ($('dcUsageLegacyText')) $('dcUsageLegacyText').textContent = m.legacy_text;
    if ($('dcUsageDaily')) {
      $('dcUsageDaily').innerHTML = m.daily_html || '<div class="usage-empty">暂无每日趋势数据</div>';
    }
    if ($('dcUsageByKey')) $('dcUsageByKey').innerHTML = m.by_key_html || '<span class="dc-muted">暂无</span>';
    if ($('dcUsageByAccount')) $('dcUsageByAccount').innerHTML = m.by_account_html || '<span class="dc-muted">暂无</span>';
    if ($('dcUsageByModel')) $('dcUsageByModel').innerHTML = m.by_model_html || '<span class="dc-muted">暂无</span>';
  }

  function usageQuery(seq) {
    const p = new URLSearchParams();
    p.set('days', String(usageState.days));
    if (usageState.filter.model) p.set('model', usageState.filter.model);
    if (usageState.filter.account_id) p.set('account_id', usageState.filter.account_id);
    if (usageState.filter.key_id) p.set('key_id', usageState.filter.key_id);
    return '/api/admin/usage?' + p.toString();
  }

  async function refreshUsagePage() {
    const seq = ++usageState.seq;
    showErr($('dcUsageErr'), '');
    try {
      const rep = await api(usageQuery(seq));
      if (seq !== usageState.seq) return;
      usageState.report = rep;
      if (usageState.cleared && rep && rep.tracking_since && Number((rep.totals || {}).requests || 0) > 0) {
        usageState.cleared = false;
      }
      usageState.cleared = Boolean(rep && rep.cleared === true) || usageState.cleared;
      ensureUsageFilterOptions(rep);
      renderUsage(rep);
    } catch (err) {
      if (authGuard(err)) return;
      if (seq !== usageState.seq) return;
      showErr($('dcUsageErr'), '用量查询失败：' + D.errText(err));
    }
  }

  function bindUsagePage() {
    const pills = $('dcUsageDaysPills');
    if (pills) {
      pills.querySelectorAll('[data-days]').forEach((b) => {
        const days = Number(b.dataset.days);
        if (![7, 14, 30].includes(days)) return;
        b.onclick = () => {
          if (usageState.days === days) return;
          usageState.days = days;
          usageState.cleared = false;
          setUsagePills();
          refreshUsagePage();
        };
      });
    }
    const bindFilter = (id, key) => {
      const sel = $(id);
      if (!sel) return;
      sel.onchange = () => {
        usageState.filter[key] = sel.value;
        usageState.cleared = false;
        refreshUsagePage();
      };
    };
    bindFilter('dcUsageModel', 'model');
    bindFilter('dcUsageAccount', 'account_id');
    bindFilter('dcUsageKey', 'key_id');
    if ($('dcUsageRefresh')) $('dcUsageRefresh').onclick = () => refreshUsagePage();

    const openBtn = $('dcUsageClearOpen');
    const box = $('dcUsageClearBox');
    const input = $('dcUsageClearInput');
    const confirmBtn = $('dcUsageClearConfirm');
    const cancelBtn = $('dcUsageClearCancel');
    const PHRASE = '清空本地用量';
    if (openBtn && box) {
      openBtn.onclick = () => {
        box.hidden = false;
        if (input) { input.value = ''; input.focus(); }
        if (confirmBtn) confirmBtn.disabled = true;
      };
    }
    if (input && confirmBtn) {
      input.oninput = () => { confirmBtn.disabled = input.value.trim() !== PHRASE; };
      input.onkeydown = (e) => { if (e.key === 'Enter' && !confirmBtn.disabled) confirmBtn.click(); };
    }
    if (cancelBtn) {
      cancelBtn.onclick = () => {
        if (box) box.hidden = true;
        if (input) input.value = '';
        if (confirmBtn) confirmBtn.disabled = true;
      };
    }
    if (confirmBtn) {
      confirmBtn.onclick = async () => {
        if (usageState.clearBusy) return;
        if (!input || input.value.trim() !== PHRASE) return;
        usageState.clearBusy = true;
        confirmBtn.disabled = true;
        showErr($('dcUsageErr'), '');
        try {
          await api('/api/admin/usage/clear', { method: 'POST' });
          usageState.cleared = true;
          usageState.report = null;
          if (box) box.hidden = true;
          if (input) input.value = '';
          toast('本地用量统计已清空');
          await refreshUsagePage();
        } catch (err) {
          if (authGuard(err)) return;
          showErr($('dcUsageErr'), '清空失败：' + D.errText(err));
          toast('清空失败');
        } finally {
          usageState.clearBusy = false;
          if (confirmBtn) confirmBtn.disabled = !input || input.value.trim() !== PHRASE;
        }
      };
    }
  }

  // ============================================================
  // 额度页
  // ============================================================
  const quotaState = {
    seq: 0,
    accounts: [],
    shared: null,
    sharedLoaded: false,
    quotaEnabled: false,
    busyOne: Object.create(null),
    busyAll: false,
  };

  const quotaRefresher = D.makeQuotaRefresher(async (body) => {
    return api('/api/admin/usage/quota/refresh', {
      method: 'POST',
      body: JSON.stringify(body),
    });
  });

  function mergeRefreshReports(report, singleAccountId) {
    if (!report || !Array.isArray(report.results)) return;
    const byId = new Map(quotaState.accounts.map((a) => [a.account_id, a]));
    report.results.forEach((r) => {
      const id = r && (r.account_id || singleAccountId);
      if (!id) return;
      const cur = byId.get(id) || { account_id: id };
      if (r.snapshot) {
        cur.snapshot = r.snapshot;
        cur.state = r.snapshot.state || cur.state;
        cur.source = r.snapshot.source || cur.source;
        cur.stale = r.snapshot.stale === true || r.status === 'stale';
        cur.windows = Array.isArray(r.snapshot.windows) ? r.snapshot.windows : [];
        cur.last_error = r.snapshot.last_error || (r.status === 'error' ? (r.error || cur.last_error) : null);
        cur.last_attempt_at = r.snapshot.last_attempt_at || cur.last_attempt_at;
        cur.as_of = r.snapshot.as_of || cur.as_of || null;
        cur.observed_at = r.snapshot.observed_at || cur.observed_at || null;
        cur.last_success_at = r.snapshot.last_success_at || cur.last_success_at || null;
        cur.partial = r.snapshot.partial === true;
        cur.account_id = r.snapshot.account_id || cur.account_id;
      } else {
        if (r.status === 'error' && r.error) {
          cur.last_error = { code: r.error.code || 'ROBIN_QUOTA_UNAVAILABLE', retryable: Boolean(r.error.retryable) };
          if (cur.state !== 'fresh' && cur.state !== 'stale' && cur.state !== 'missing') cur.state = 'unavailable';
        }
        if (r.status === 'stale') cur.stale = true;
      }
      if (!byId.has(id)) {
        byId.set(id, cur);
        quotaState.accounts.push(cur);
      }
    });
  }

  function renderQuotaAccounts() {
    const list = $('dcQuotaList');
    if (!list) return;
    if (!quotaState.accounts.length) {
      list.innerHTML = '<div class="dc-empty">暂无可展示的账号额度。</div>';
      return;
    }
    list.innerHTML = quotaState.accounts.map((a) => {
      const id = a.account_id || '';
      const m = D.quotaModel(a);
      const name = a.label || a.email || id || '账号';
      const busy = quotaRefresher.isRefreshing(id) || Boolean(quotaState.busyOne[id]);
      const disabledAttr = busy ? ' disabled aria-busy="true"' : '';
      const winHtml = m.windows_html || '<div class="dc-empty">无可见窗口；未知数值显示为“未知”，不代表 0%。</div>';
      const staleBlock = m.stale ? '<div class="dc-banner dc-banner-warn" role="status">旧快照：保留 ' + esc(m.as_of_text) + ' 的原值，未清零。</div>' : '';
      const errLine = m.error_code ? '<div class="dc-banner dc-banner-err" role="alert">最近失败原因：<strong>' + esc(m.error_code) + '</strong></div>' : '';
      const statePill = '<span class="pill ' + (m.state === 'fresh' ? 'tier-pro' : 'tier-badge') + '">' + esc(m.state) + '</span>';
      return '<article class="dc-quota-card" data-account="' + esc(id) + '">' +
        '<div class="dc-quota-card-head">' +
          '<div class="dc-quota-card-title">' + esc(name) + ' <span class="dc-muted">' + esc(id) + '</span> ' + statePill + '</div>' +
          '<div class="dc-quota-card-actions">' +
            '<button class="btn-mini-accent" data-quota-refresh="' + esc(id) + '" type="button"' + disabledAttr + '>' + (busy ? '刷新中...' : '刷新此账号') + '</button>' +
          '</div>' +
        '</div>' +
        '<div class="dc-quota-meta">最后成功：<strong>' + esc(m.last_success_text) + '</strong> · 最后尝试：<strong>' + esc(m.last_attempt_text) + '</strong> · 来源：<strong>' + esc(m.source_label) + '</strong> · 重置时间见各窗口</div>' +
        staleBlock + errLine +
        '<div class="dc-quota-state">状态：<strong>' + esc(m.state) + '</strong>' + (m.partial ? ' · 部分数据不可用' : '') + ' · 快照时间：<strong>' + esc(m.as_of_text) + '</strong></div>' +
        winHtml +
        '</article>';
    }).join('');
    list.querySelectorAll('[data-quota-refresh]').forEach((btn) => {
      btn.onclick = () => refreshQuotaAccount(btn.dataset.quotaRefresh, btn);
    });
  }

  function setQuotaBusy(accountId, busy) {
    if (accountId) quotaState.busyOne[accountId] = busy;
    else quotaState.busyAll = busy;
    const allBtn = $('dcQuotaRefreshAll');
    if (allBtn) {
      allBtn.disabled = quotaState.busyAll || quotaRefresher.isRefreshing();
      allBtn.textContent = quotaState.busyAll ? '全部刷新中...' : '全部刷新 ↻';
    }
    renderQuotaAccounts();
  }

  async function refreshQuotaAccount(accountId, sourceBtn) {
    if (!accountId) return;
    if (quotaState.busyOne[accountId] || quotaRefresher.isRefreshing(accountId)) return;
    quotaState.busyOne[accountId] = true;
    if (sourceBtn) { sourceBtn.disabled = true; sourceBtn.textContent = '刷新中...'; }
    showErr($('dcQuotaErr'), '');
    if ($('dcQuotaStatus')) $('dcQuotaStatus').textContent = '正在刷新账号 ' + accountId + ' …';
    try {
      const report = await quotaRefresher.refreshOne(accountId);
      mergeRefreshReports(report, accountId);
      const failed = report && Array.isArray(report.results) && report.results.some((r) => r && r.status === 'error');
      if (failed) toast('账号额度刷新部分失败，请查看失败原因');
      else toast('账号额度已刷新');
    } catch (err) {
      if (authGuard(err)) return;
      showErr($('dcQuotaErr'), '刷新失败：' + D.errText(err));
      toast('刷新失败：' + D.errText(err));
    } finally {
      quotaState.busyOne[accountId] = false;
      if ($('dcQuotaStatus')) $('dcQuotaStatus').textContent = '后台刷新与手动刷新共享同一分项结果；同一账号进行中的刷新不会重复发起。';
      renderQuotaAccounts();
    }
  }

  async function refreshQuotaAll() {
    if (quotaState.busyAll || quotaRefresher.isRefreshing()) return;
    quotaState.busyAll = true;
    const btn = $('dcQuotaRefreshAll');
    if (btn) { btn.disabled = true; btn.textContent = '全部刷新中...'; }
    showErr($('dcQuotaErr'), '');
    if ($('dcQuotaStatus')) $('dcQuotaStatus').textContent = '正在全部刷新（后台任务与手动状态共享）…';
    try {
      const report = await quotaRefresher.refreshAll();
      mergeRefreshReports(report, '');
      const total = report && Number(report.total || 0);
      const ok = report && Number(report.success || 0);
      if (report && (report.partial || ok < total)) {
        toast('全部刷新完成：成功 ' + ok + ' / ' + total + '（存在失败项，已保留旧快照）');
      } else {
        toast('全部刷新完成：成功 ' + ok + ' / ' + total);
      }
    } catch (err) {
      if (authGuard(err)) return;
      showErr($('dcQuotaErr'), '全部刷新失败：' + D.errText(err));
    } finally {
      quotaState.busyAll = false;
      if ($('dcQuotaStatus')) $('dcQuotaStatus').textContent = '后台刷新与手动刷新共享同一分项结果；同一账号进行中的刷新不会重复发起。';
      renderQuotaAccounts();
    }
  }

  function renderSharedQuota(shared) {
    const box = $('dcSharedQuota');
    if (!box) return;
    if (!shared) { box.innerHTML = '<div class="dc-muted">暂无共享池快照。</div>'; return; }
    const m = D.quotaModel(shared);
    box.innerHTML = D.quotaHtml(shared);
    if ($('dcSharedNote')) {
      $('dcSharedNote').textContent = m.disabled
        ? '共享池摘要已关闭：当前无可见额度。个人用量与历史仍可在「用量」页查询。'
        : '共享池按订阅权重估算，重置时间取各窗口最近一次。';
    }
    if ($('dcSharedMeta')) {
      $('dcSharedMeta').textContent = '范围：' + m.scope + ' · 状态：' + m.state + ' · 来源：' + m.source_label + ' · 快照时间：' + m.as_of_text;
    }
  }

  async function loadQuotaPage() {
    const seq = ++quotaState.seq;
    showErr($('dcQuotaErr'), '');
    try {
      const rep = await api('/api/admin/usage/quota');
      if (seq !== quotaState.seq) return;
      if (!rep || typeof rep !== 'object') throw new Error('额度响应为空');
      const accounts = Array.isArray(rep.accounts) ? rep.accounts : [];
      quotaState.accounts = accounts.map((a) => {
        const snap = a.snapshot && typeof a.snapshot === 'object' ? a.snapshot : a;
        const out = Object.assign({}, snap);
        out.account_id = a.account_id || snap.account_id || '';
        out.label = a.label || a.email || snap.label || '';
        out.state = a.state || snap.state || 'unknown';
        out.source = a.source || snap.source || 'unknown';
        out.stale = a.stale === true || snap.stale === true || out.state === 'stale';
        out.partial = a.partial === true || snap.partial === true;
        out.windows = Array.isArray(a.windows) ? a.windows : (Array.isArray(snap.windows) ? snap.windows : []);
        out.last_error = a.last_error !== undefined ? a.last_error : (snap.last_error || null);
        return out;
      });
      quotaState.shared = rep.shared || rep.shared_pool || null;
      quotaState.sharedLoaded = true;
      renderSharedQuota(quotaState.shared);
      renderQuotaAccounts();
    } catch (err) {
      if (authGuard(err)) return;
      if (seq !== quotaState.seq) return;
      showErr($('dcQuotaErr'), '额度加载失败：' + D.errText(err));
      if ($('dcSharedNote')) $('dcSharedNote').textContent = '共享池摘要不可用；个人用量仍可在「用量」页查询。';
    }
    try {
      const accs = await api('/api/console/overview');
      if (seq !== quotaState.seq) return;
      if (window.overview !== accs) window.overview = accs;
      const items = [];
      (accs.accounts || []).forEach((a) => {
        items.push({ account_id: a.id, label: a.label || a.email || '', email: a.email || '', _from_overview: true });
      });
      const existing = new Set(quotaState.accounts.map((a) => a.account_id));
      const known = quotaState.accounts.length > 0;
      if (known) {
        quotaState.accounts.forEach((a) => {
          if (!a.label || !a.email) {
            const hit = items.find((it) => it.account_id === a.account_id);
            if (hit) { a.label = hit.label || a.label; a.email = hit.email || a.email; }
          }
        });
        renderQuotaAccounts();
      } else {
        quotaState.accounts = items.map((it) => Object.assign({ state: 'unknown', source: 'unknown', stale: false, partial: false, windows: [], last_error: null }, it));
        renderQuotaAccounts();
      }
    } catch (e) { /* 账号标签仅是辅助展示 */ }
  }

  function bindQuotaPage() {
    if ($('dcQuotaRefreshAll')) $('dcQuotaRefreshAll').onclick = () => refreshQuotaAll();
    if ($('dcQuotaReload')) $('dcQuotaReload').onclick = () => loadQuotaPage();
  }

  // ============================================================
  // 接入设置
  // ============================================================
  const accessState = {
    seq: 0,
    settings: {},
    phrase: '',
    saveBusy: false,
    loaded: false,
  };

  const SETTING_KEYS = [
    'dc_enabled',
    'usage_query_enabled',
    'usage_read_only_credentials_enabled',
    'quota_background_refresh_enabled',
    'quota_refresh_interval_seconds',
    'quota_cache_ttl_seconds',
    'business_shared_pool_visible',
    'conversation_cleanup_enabled',
    'conversation_schedule_enabled',
    'conversation_schedule_interval_minutes',
    'conversation_min_idle_seconds',
    'conversation_audit_retention_days',
    'conversation_all_enabled',
  ];

  const SETTING_DEFAULTS = {
    dc_enabled: false,
    usage_query_enabled: false,
    usage_read_only_credentials_enabled: false,
    quota_background_refresh_enabled: false,
    quota_refresh_interval_seconds: 900,
    quota_cache_ttl_seconds: 300,
    business_shared_pool_visible: false,
    conversation_cleanup_enabled: false,
    conversation_schedule_enabled: false,
    conversation_schedule_interval_minutes: 30,
    conversation_min_idle_seconds: 3600,
    conversation_audit_retention_days: 30,
    conversation_all_enabled: false,
  };

  function accessSettings() {
    return Object.assign({}, SETTING_DEFAULTS, accessState.settings || {});
  }

  function valOf(id, def) {
    const s = accessSettings();
    return s[def] === undefined || s[def] === null ? undefined : s[def];
  }

  function ensureOverviewLoaded() {
    if (dcOverview() || accessState.pendingOverview) return;
    accessState.pendingOverview = true;
    api('/api/console/overview').then((ov) => {
      if (!ov) return;
      window.overview = ov;
      renderAccess();
      if (currentPage() === 'quota') renderQuotaAccounts();
    }).catch(() => {}).finally(() => { accessState.pendingOverview = false; });
  }

  function currentPage() {
    const p = document.querySelector('.tab-panel.active');
    return p && p.id ? p.id.replace(/^tab-/, '') : '';
  }

  function renderAccess() {
    const s = accessSettings();
    ensureOverviewLoaded();
    const setChk = (id, v) => { const el = $(id); if (el) el.checked = Boolean(v); };
    setChk('dcSetDcEnabled', s.dc_enabled);
    setChk('dcSetUsageQuery', s.usage_query_enabled);
    setChk('dcSetRoCreds', s.usage_read_only_credentials_enabled);
    setChk('dcSetQuotaBg', s.quota_background_refresh_enabled);
    setChk('dcSetSharedVisible', s.business_shared_pool_visible);
    setChk('dcSetCleanupEnabled', s.conversation_cleanup_enabled);
    setChk('dcSetScheduleEnabled', s.conversation_schedule_enabled);
    const num = (id, v) => { const el = $(id); if (el) el.value = v; };
    num('dcSetQuotaInterval', s.quota_refresh_interval_seconds || 900);
    num('dcSetQuotaTtl', s.quota_cache_ttl_seconds || 300);
    num('dcSetScheduleInterval', s.conversation_schedule_interval_minutes);
    num('dcSetMinIdle', s.conversation_min_idle_seconds == null ? 3600 : s.conversation_min_idle_seconds);
    num('dcSetAuditRetention', s.conversation_audit_retention_days || 30);
    const sched = $('dcSetScheduleEnabled');
    if (sched) {
      const can = D.canEnableScheduled(accessState.capabilities, s);
      sched.disabled = !can;
      sched.setAttribute('aria-disabled', String(!can));
      $('dcSetCleanupEnabled').onchange = function () {
        sched.disabled = !this.checked;
        sched.setAttribute('aria-disabled', String(sched.disabled));
        if (!this.checked) sched.checked = false;
      };
      if (!can) sched.checked = Boolean(s.conversation_schedule_enabled);
    }
    const keyOpts = optionsFromKeys();
    const keySel = $('dcAccessKeySelect');
    if (keySel) {
      const cur = keySel.value;
      const items = ['<option value="">不选择（仅占位符）</option>'].concat(keyOpts.map((k) =>
        '<option value="' + esc(k.id) + '">' + esc(k.label) + (k.revoked ? '（已停用）' : '') + '</option>'));
      keySel.innerHTML = items.join('');
      if (keyOpts.some((k) => k.id === cur)) keySel.value = cur;
    }
    const origin = apiOrigin();
    const example = D.ccSwitchExample(origin, ($('dcAccessKeySelect') || {}).value || '');
    if ($('dcAccessEndpoint')) $('dcAccessEndpoint').textContent = example.endpoint;
    if ($('dcCcSwitchExample')) $('dcCcSwitchExample').textContent = example.js;
    if ($('dcAccessKeyHint')) $('dcAccessKeyHint').textContent = '只展示 Key 名称与匿名 ID；任何情况下都不显示或复制明文。占位符 {{apiKey}} 仅为 CC Switch 变量。';
  }

  function apiOrigin() {
    const base = window.location.origin || '';
    return base.replace(/\/+$/, '');
  }

  async function loadAccessPage() {
    const seq = ++accessState.seq;
    showErr($('dcAccessErr'), '');
    try {
      const rep = await api('/api/console/settings');
      if (seq !== accessState.seq) return;
      const bag = (rep && (rep.settings || rep)) || {};
      const picked = {};
      SETTING_KEYS.forEach((k) => {
        if (bag[k] !== undefined) picked[k] = bag[k];
      });
      accessState.settings = picked;
      accessState.loaded = true;
      if (accessState.capabilities === undefined) {
        try {
          accessState.capabilities = await api('/api/admin/conversations/capabilities');
        } catch (e) { /* 能力由对话页单独展示 */ }
      }
      renderAccess();
    } catch (err) {
      if (authGuard(err)) return;
      if (seq !== accessState.seq) return;
      showErr($('dcAccessErr'), '接入设置加载失败：' + D.errText(err));
      renderAccess();
    }
  }

  function validationError() {
    const s = accessSettings();
    const intervalRaw = String(($('dcSetQuotaInterval') || {}).value || '').trim();
    const interval = Number(intervalRaw);
    if (!Number.isInteger(interval) || interval < 300 || interval > 86400) return '刷新间隔必须是 300–86400 的整数秒';
    const ttlRaw = String(($('dcSetQuotaTtl') || {}).value || '').trim();
    const ttl = Number(ttlRaw);
    if (!Number.isInteger(ttl) || ttl < 60 || ttl > 3600) return '缓存 TTL 必须是 60–3600 的整数秒';
    const idle = Number(($('dcSetMinIdle') || {}).value);
    if (!$('dcSetMinIdle').value.trim() || !Number.isInteger(idle) || idle < 0 || idle > 2592000) return '空闲时间须为 0–2592000 整数秒';
    const mins = Number($('dcSetScheduleInterval').value);
    if (!Number.isInteger(mins) || mins < 5 || mins > 1440) return '巡检间隔须为 5–1440 整数分钟';
    const ret = Number(($('dcSetAuditRetention') || {}).value);
    if (!Number.isFinite(ret) || ret < 1) return '审计保留天数必须大于 0';
    const allChk = Boolean(s.conversation_all_enabled);
    if (allChk) return '全量清理（conversation_all_enabled）固定禁用，不能提交为 true';
    return '';
  }

  async function saveAccess() {
    if (accessState.saveBusy) return;
    const btn = $('dcAccessSave');
    const err = validationError();
    if (err) { showErr($('dcAccessErr'), err); return; }
    const s = accessSettings();
    const scheduleEnabled = Boolean(($('dcSetScheduleEnabled') || {}).checked);
    const wantSched = scheduleEnabled && D.canEnableScheduled(accessState.capabilities, Object.assign({}, s, {
      conversation_cleanup_enabled: Boolean(($('dcSetCleanupEnabled') || {}).checked),
      conversation_schedule_enabled: false,
    }));
    const payload = {
      dc_enabled: Boolean(($('dcSetDcEnabled') || {}).checked),
      usage_query_enabled: Boolean(($('dcSetUsageQuery') || {}).checked),
      usage_read_only_credentials_enabled: Boolean(($('dcSetRoCreds') || {}).checked),
      quota_background_refresh_enabled: Boolean(($('dcSetQuotaBg') || {}).checked),
      quota_refresh_interval_seconds: Number(($('dcSetQuotaInterval') || {}).value),
      quota_cache_ttl_seconds: Number(($('dcSetQuotaTtl') || {}).value),
      business_shared_pool_visible: Boolean(($('dcSetSharedVisible') || {}).checked),
      conversation_cleanup_enabled: Boolean(($('dcSetCleanupEnabled') || {}).checked),
      conversation_schedule_enabled: wantSched,
      conversation_schedule_interval_minutes: Number($('dcSetScheduleInterval').value),
      conversation_min_idle_seconds: Number(($('dcSetMinIdle') || {}).value),
      conversation_audit_retention_days: Number(($('dcSetAuditRetention') || {}).value),
    };
    accessState.saveBusy = true;
    if (btn) { btn.disabled = true; btn.textContent = '保存中...'; }
    showErr($('dcAccessErr'), '');
    const csrf = (window.getCSRF && window.getCSRF()) || '';
    try {
      if (!csrf && window.refreshCSRF) await window.refreshCSRF();
      const tok = (window.getCSRF && window.getCSRF()) || '';
      if (!tok) {
        // 没有 CSRF 时不发起写入，避免 403
      }
      const res = await api('/api/console/settings', {
        method: 'PATCH',
        body: JSON.stringify(payload),
      });
      const savedSettings = (res && (res.settings || res)) || {};
      accessState.settings = Object.assign({}, accessState.settings, payload);
      SETTING_KEYS.forEach(k => { if (k in savedSettings) accessState.settings[k] = savedSettings[k]; });
      const saved = $('dcAccessSaved');
      if (saved) {
        saved.textContent = '接入设置已保存并生效（服务端返回确认）。';
        saved.hidden = false;
      }
      toast('接入设置已保存');
      renderAccess();
    } catch (e) {
      if (authGuard(e)) return;
      showErr($('dcAccessErr'), '保存失败：' + D.errText(e));
    } finally {
      accessState.saveBusy = false;
      if (btn) { btn.disabled = false; btn.textContent = '保存接入设置'; }
    }
  }

  function bindAccessPage() {
    const bind = (id, fn) => { const el = $(id); if (el) el.onclick = fn; };
    bind('dcAccessReload', () => loadAccessPage());
    bind('dcAccessSave', () => saveAccess());
    bind('dcCopyEndpoint', () => {
      const example = D.ccSwitchExample(apiOrigin(), ($('dcAccessKeySelect') || {}).value || '');
      copy(example.endpoint, '已复制查询端点', $('dcCopyResult'));
    });
    bind('dcCopyCcSwitch', () => {
      const example = D.ccSwitchExample(apiOrigin(), ($('dcAccessKeySelect') || {}).value || '');
      copy(example.js, '已复制脱敏 CC Switch 示例', $('dcCopyResult'));
    });
    const keySel = $('dcAccessKeySelect');
    if (keySel) {
      keySel.onchange = () => {
        const example = D.ccSwitchExample(apiOrigin(), keySel.value || '');
        if ($('dcCcSwitchExample')) $('dcCcSwitchExample').textContent = example.js;
        if ($('dcCopyResult')) $('dcCopyResult').textContent = '';
      };
    }
    const visible = $('dcSetSharedVisible');
    if (visible) {
      visible.onchange = () => {
        if ($('dcSharedNote')) {
          $('dcSharedNote').textContent = visible.checked
            ? '共享池摘要已开启：业务 Key 可见共享池额度摘要（不代表个人余额）。'
            : '共享池摘要已关闭：/v1/usage/quota 返回 scope=none、空窗口，明确无可见额度；个人用量与历史仍可查询。';
        }
      };
    }
  }

  // ============================================================
  // 对话清理 + 任务
  // ============================================================
  const convState = {
    seq: 0,
    capabilities: null,
    accounts: [],
    selected: new Set(),
    from: '',
    to: '',
    preview: null,
    previewSeq: 0,
    previewToken: 0,
    previewBusy: false,
    confirmCount: '',
    jobs: [],
    jobsLoaded: false,
    jobsSeq: 0,
    pollTimer: null,
    emergencyPaused: false,
    taskFilter: 'all',
  };

  const JOB_STATE_LABEL = {
    queued: '排队中',
    running: '执行中',
    cancelling: '取消中',
    cancelled: '已取消',
    succeeded: '已完成（本预览候选）',
    partial: '部分完成（未清空）',
    failed: '失败（未清空）',
    needs_review: '待复核（未清空）',
  };

  const CLASS_LABEL = {
    confirmed: '已确认',
    already_absent: '已不存在',
    accepted_unconfirmed: '已发送（云端未核实）',
    skipped_protected: '跳过（受保护）',
    failed_retryable: '失败（可重试）',
    failed_permanent: '失败（永久）',
    unknown: '未知',
  };

  function isTerminal(state) {
    return ['cancelled', 'succeeded', 'partial', 'failed', 'needs_review'].includes(state);
  }

  function canCancel(state) {
    return ['queued', 'running', 'cancelling', 'needs_review'].includes(state);
  }

  function canRetry(job) {
    if (!job) return false;
    if (!['partial', 'failed', 'needs_review', 'cancelled'].includes(job.state)) return false;
    const c = job.counts || {};
    const retryable = Number(c.failed_retryable || 0);
    return retryable > 0;
  }

  function capAccounts(cap) {
    if (!cap) return [];
    const out = [];
    const push = (a) => {
      if (!a) return;
      const id = a.account_id || a.id || '';
      if (!id || out.some((x) => x.account_id === id)) return;
      out.push({
        account_id: id,
        subject: a.subject || '',
        identity_verified: a.identity_verified !== false,
        tracked: a.tracked !== false,
        available: a.available !== false,
        reason_code: a.reason_code || a.reason || '',
        reason: a.reason || '',
        origin_counts: a.origin_counts || null,
      });
    };
    if (Array.isArray(cap.accounts)) cap.accounts.forEach(push);
    else if (cap.accounts && typeof cap.accounts === 'object') Object.keys(cap.accounts).forEach((k) => push(Object.assign({ account_id: k }, cap.accounts[k])));
    return out;
  }

  function capAllReason(cap) {
    if (!cap) return 'GEMINI_WEB_HISTORY_API_UNAVAILABLE';
    const all = cap.all || {};
    return all.reason_code || 'GEMINI_WEB_HISTORY_API_UNAVAILABLE';
  }

  function renderCaps() {
    const cap = convState.capabilities || {};
    const all = cap.all || {};
    const allEnabled = all.enabled === true;
    const reason = capAllReason(cap);
    const enumeration = cap.enumeration || 'unsupported';
    const fullClean = cap.full_clean || 'unsupported';
    if ($('dcConvCapMeta')) {
      $('dcConvCapMeta').textContent = 'enumeration=' + enumeration + ' · full_clean=' + fullClean +
        ' · tracking_since=' + (cap.tracking_since ? D.fmtTime(cap.tracking_since) : '未知');
    }
    if ($('dcConvCaps')) {
      const rows = [];
      rows.push('<div class="dc-quota-meta">历史枚举：<strong>' + esc(enumeration) + '</strong> · 全量清理：<strong>' + esc(fullClean) + '</strong>' +
        ' · C2 all：<strong>' + (allEnabled ? '已启用' : '禁用') + '</strong>（' + esc(reason) + '）</div>');
      rows.push('<div class="dc-table-wrap"><table class="dc-table"><thead><tr><th>账号</th><th>身份</th><th>能力</th><th>追踪起点</th><th>说明</th></tr></thead><tbody>');
      if (!convState.accounts.length) {
        rows.push('<tr><td colspan="5">暂无账号能力数据。</td></tr>');
      }
      convState.accounts.forEach((a) => {
        const identity = a.identity_verified ? '已验证' : '未验证';
        const ability = a.available ? '可用' : '不可用';
        rows.push('<tr><td>' + esc(a.btnLabel || a.account_id) + ' <span class="dc-muted">' + esc(a.account_id) + '</span></td>' +
          '<td>' + identity + '</td><td>' + ability + '</td>' +
          '<td>' + esc(a.tracking_since ? D.fmtTime(a.tracking_since) : (cap.tracking_since ? D.fmtTime(cap.tracking_since) : '未知')) + '</td>' +
          '<td>' + esc(a.reason || (a.available ? '可生成只读预览' : (a.reason_code || '账号或权限不可用'))) + '</td></tr>');
      });
      rows.push('</tbody></table></div>');
      if (cap.tracking_since) rows.push('<div class="dc-muted">追踪起点：' + esc(D.fmtTime(cap.tracking_since)) + '</div>');
      $('dcConvCaps').innerHTML = rows.join('');
    }
    // 模式锁定与 C2 禁用态
    const allRadio = $('dcConvAllRadio');
    if (allRadio) {
      allRadio.disabled = !allEnabled;
      allRadio.checked = false;
      allRadio.setAttribute('aria-disabled', allEnabled ? 'false' : 'true');
    }
    const c2 = $('dcConvC2Box');
    if (c2) {
      const title = c2.querySelector('strong');
      if (title) {
        title.textContent = allEnabled
          ? '全量 all 模式未启用（原因：' + reason + '）'
          : '全量 all 模式已禁用 · ' + reason;
      }
      c2.hidden = allEnabled;
    }
    // 账号勾选
    const box = $('dcConvAccounts');
    if (box) {
      if (!convState.accounts.length) {
        box.innerHTML = '<div class="dc-empty">当前无可用账号能力数据，无法生成预览。</div>';
      } else {
        box.innerHTML = convState.accounts.map((a) => {
          const disabled = !a.available || !a.identity_verified;
          const checked = convState.selected.has(a.account_id) && !disabled;
          const reason = a.reason || (disabled ? (a.identity_verified ? '账号能力不可用：' + (a.reason_code || '未就绪') : '账号身份未验证，禁止依赖缺失证据批删') : '');
          return '<label class="dc-account-check ' + (disabled ? 'unavailable' : '') + '" data-account="' + esc(a.account_id) + '">' +
            '<input type="checkbox" data-conv-account="' + esc(a.account_id) + '"' + (checked ? ' checked' : '') + (disabled ? ' disabled' : '') + '>' +
            '<span><strong>' + esc(a.btnLabel || a.account_id) + '</strong> <span class="dc-muted">' + esc(a.subject || a.account_id) + '</span></span>' +
            (reason ? '<span class="dc-account-reason">' + esc(reason) + '</span>' : '') +
            '</label>';
        }).join('');
        box.querySelectorAll('[data-conv-account]').forEach((chk) => {
          chk.onchange = () => {
            const id = chk.dataset.convAccount;
            if (chk.checked) convState.selected.add(id); else convState.selected.delete(id);
            invalidatePreview('筛选条件已变化');
          };
        });
      }
    }
    // 定时清理
    renderSchedule();
  }

  function renderSchedule() {
    const cap = convState.capabilities || {};
    const s = accessSettings();
    const run = cap.schedule || {};
    const can = s.dc_enabled && D.canEnableScheduled(cap, s);
    const sw = $('dcScheduleSwitch');
    if (sw) {
      sw.checked = !!s.conversation_schedule_enabled;
      sw.disabled = !!convState.scheduleSaving || (!can && !sw.checked);
      sw.setAttribute('aria-disabled', String(sw.disabled));
    }
    const pause = $('dcSchedulePause');
    if (pause) {
      pause.checked = convState.emergencyPaused;
      pause.disabled = !!convState.pauseSaving;
    }
    const set = (id, value) => { if ($(id)) $(id).textContent = value; };
    set('dcScheduleMetaBadge', convState.emergencyPaused ? '已暂停' : run.running ? '运行中' : '未运行');
    set('dcScheduleStateText', '空闲 ' + s.conversation_min_idle_seconds + ' 秒 · 每 ' + s.conversation_schedule_interval_minutes + ' 分钟巡检');
    const labels = {created:'已创建任务', skipped:'跳过', no_candidates:'无候选', error:'异常'};
    set('dcScheduleLastRun', '最近巡检：' + (run.last_run_at ? D.fmtTime(run.last_run_at) + ' · ' + (labels[run.status] || run.status) + ' · 候选 ' + (run.candidates || 0) + ' ' + (run.reason || run.job_id || '') : '尚未运行'));
    set('dcScheduleWarn', can ? '仅清理网关追踪的空闲对话。即时清理仍生效，云端删除不可恢复。' : '请先启用总开关和对话清理。');
  }

  function invalidatePreview(text) {
    convState.previewToken += 1;
    convState.preview = null;
    convState.confirmCount = '';
    const panel = $('dcConvPreviewPanel');
    const stale = $('dcPreviewStale');
    const body = $('dcPreviewBody');
    const actions = $('dcPreviewActions');
    if (body) body.innerHTML = '';
    if (actions) actions.hidden = true;
    if ($('dcPreviewMeta')) $('dcPreviewMeta').textContent = '-';
    const cnt = $('dcConfirmCount');
    if (cnt) cnt.value = '';
    const run = $('dcConfirmRun');
    if (run) run.disabled = true;
    if (panel) {
      if (text) {
        if (stale) { stale.textContent = text + '：旧预览已废弃，请重新生成只读预览。'; stale.hidden = false; }
        panel.hidden = false;
      } else if (stale) {
        stale.hidden = true;
      }
    }
    showErr($('dcConvJobErr'), '');
  }

  function convFilterSnapshot() {
    const ids = Array.from(convState.selected).sort();
    return {
      mode: 'gateway',
      account_ids: ids,
      from: convState.from || '',
      to: convState.to || '',
    };
  }

  async function reloadConversations() {
    const seq = ++convState.seq;
    const revision = convState.pauseRevision || 0;
    api('/api/console/settings').then((cfg) => {
      if (seq !== convState.seq || convState.pauseSaving || revision !== (convState.pauseRevision || 0)) return;
      accessState.settings = accessState.settings || {};
      SETTING_KEYS.forEach(k => { if (k in cfg) accessState.settings[k] = cfg[k]; });
      convState.emergencyPaused = cfg.conversation_queue_paused === true;
      renderSchedule();
    }).catch(() => toast('无法读取清理队列暂停状态'));
    showErr($('dcConvCapErr'), '');
    try {
      const cap = await api('/api/admin/conversations/capabilities');
      if (seq !== convState.seq) return;
      convState.capabilities = cap || {};
      accessState.capabilities = cap || {};
      const mapped = capAccounts(cap);
      const accSrc = optionsFromAccounts();
      const labels = new Map(accSrc.map((a) => [a.id, a.label]));
      mapped.forEach((a) => { a.btnLabel = labels.get(a.account_id) || a.account_id; });
      // 能力里未列出的账号也展示为不可用，避免误以为可选
      accSrc.forEach((a) => {
        if (!mapped.some((m) => m.account_id === a.id)) {
          mapped.push({
            account_id: a.id, subject: '', identity_verified: true, tracked: true, available: false,
            reason_code: 'CAPABILITY_UNAVAILABLE', reason: '服务端能力清单未列出该账号，无法确认清理能力', btnLabel: a.label,
          });
        }
      });
      convState.accounts = mapped;
      convState.selected.forEach((id) => {
        const hit = mapped.find((a) => a.account_id === id);
        if (!hit || !hit.available || !hit.identity_verified) convState.selected.delete(id);
      });
      renderCaps();
    } catch (err) {
      if (authGuard(err)) return;
      if (seq !== convState.seq) return;
      showErr($('dcConvCapErr'), '能力加载失败：' + D.errText(err));
    }
  }

  function selectedAccountIds() {
    return convState.accounts.filter((a) => a.available && a.identity_verified && convState.selected.has(a.account_id)).map((a) => a.account_id);
  }

  function previewPayload() {
    const body = { mode: 'gateway', account_ids: selectedAccountIds() };
    if (convState.from) body.from = convState.from;
    if (convState.to) body.to = convState.to;
    return body;
  }

  function previewStatsHtml(prev) {
    const counts = prev.counts || {};
    const accounts = Array.isArray(prev.accounts) ? prev.accounts : [];
    const candidates = Array.isArray(prev.candidates) ? prev.candidates : [];
    const protectedItems = Array.isArray(prev.protected) ? prev.protected : [];
    const excluded = Array.isArray(prev.excluded) ? prev.excluded : [];
    const candCount = counts.candidates !== undefined ? counts.candidates : candidates.length;
    const protCount = counts.protected !== undefined ? counts.protected : protectedItems.length;
    const exclCount = counts.excluded !== undefined ? counts.excluded
      : (excluded.length || (Number(counts.excluded_origin || 0) + Number(counts.excluded_time_unknown || 0)));
    const timeUnknown = counts.excluded_time_unknown !== undefined ? counts.excluded_time_unknown : null;
    const originExcl = counts.excluded_origin !== undefined ? counts.excluded_origin : null;
    const stat = (label, value) => '<div class="dc-stat-box">' + esc(label) + '<strong>' + esc(value) + '</strong></div>';
    const parts = ['<div class="dc-preview-stats">'];
    parts.push(stat('候选（可执行）', candCount));
    parts.push(stat('保护项（跳过）', protCount));
    parts.push(stat('排除项', exclCount));
    parts.push(stat('删除调用数', prev.delete_calls === undefined ? 0 : prev.delete_calls));
    parts.push('</div>');
    parts.push('<div class="dc-quota-meta">模式：<strong>' + esc(prev.mode || 'gateway') + '</strong>' +
      ' · 预览 ID：<strong>' + esc(prev.preview_id || '-') + '</strong>' +
      ' · 创建：<strong>' + esc(D.fmtTime(prev.created_at)) + '</strong>' +
      ' · 过期：<strong>' + esc(D.fmtTime(prev.expires_at)) + '</strong>' +
      ' · 清单版本：<strong>' + esc(prev.listing_version || '-') + '</strong>' +
      ' · 完整性：<strong>' + (prev.complete === false ? '不完整（不可执行）' : '完整') + '</strong></div>');
    if (timeUnknown !== null || originExcl !== null) {
      parts.push('<div class="dc-muted">非 gateway 来源排除：' + (originExcl === null ? '未知' : esc(originExcl)) +
        ' · 时间为空（time_unknown）单列：' + (timeUnknown === null ? '未知' : esc(timeUnknown)) + '</div>');
    }
    if (prev.complete === false) {
      parts.push('<div class="dc-banner dc-banner-err" role="alert">预览不完整（complete=false）：不得创建可执行任务。请检查账号身份、台账完整性或候选数量（上限 500）。</div>');
    }
    if (accounts.length) {
      parts.push('<div class="dc-sub-title">纳入账号</div>');
      parts.push('<div class="dc-table-wrap"><table class="dc-table"><thead><tr><th>账号</th><th>subject</th><th>身份</th></tr></thead><tbody>' +
        accounts.map((a) => '<tr><td>' + esc(a.account_id || '-') + '</td><td>' + esc(a.subject || '-') + '</td><td>' + (a.identity_verified ? '已验证' : '未验证') + '</td></tr>').join('') +
        '</tbody></table></div>');
    }
    const itemTable = (title, items, kind) => {
      if (!items || !items.length) return '';
      const rows = items.map((it) => {
        const id = it.conversation_id || it.conv_id || '-';
        const reason = it.reason || it.reason_code || it.class || kind || '-';
        const accId = it.account_id || '-';
        const last = it.last_activity_at ? D.fmtTime(it.last_activity_at) : '未知';
        const prot = it.protection || {};
        const flags = [];
        ['generating', 'leased', 'usable_cursor', 'committing', 'cleanup_pending'].forEach((k) => { if (prot[k]) flags.push(k); });
        return '<tr><td>' + esc(accId) + '</td><td>' + esc(id) + '</td><td>' + esc(last) + '</td><td>' + esc(reason) + '</td><td>' + esc(flags.join(', ') || '-') + '</td></tr>';
      }).join('');
      return '<div class="dc-sub-title">' + esc(title) + '（' + items.length + '）</div>' +
        '<div class="dc-table-wrap"><table class="dc-table"><thead><tr><th>账号</th><th>对话 ID（仅元数据）</th><th>最后活动</th><th>原因</th><th>保护标志</th></tr></thead><tbody>' +
        rows + '</tbody></table></div>';
    };
    parts.push(itemTable('候选清单', candidates, 'candidate'));
    parts.push(itemTable('保护项', protectedItems, 'protected'));
    parts.push(itemTable('排除项', excluded, 'excluded'));
    if (!candidates.length) {
      parts.push('<div class="dc-empty">没有候选会话：不显示正文/标题，仅元数据；候选为空时无法创建执行任务。</div>');
    }
    if (prev.expires_at) {
      parts.push('<div class="dc-muted">预览有效期 5 分钟；过期后需重新生成（错误码 ROBIN_CONVERSATION_PREVIEW_EXPIRED）。</div>');
    }
    return parts.join('');
  }

  function renderPreviewActionState() {
    const prev = convState.preview;
    const actions = $('dcPreviewActions');
    const runBtn = $('dcConfirmRun');
    const cnt = $('dcConfirmCount');
    if (!actions || !runBtn) return;
    if (!prev || prev.complete === false || !Array.isArray(prev.candidates) || prev.candidates.length === 0) {
      actions.hidden = true;
      runBtn.disabled = true;
      return;
    }
    actions.hidden = false;
    const expected = prev.candidates.length;
    const v = String((cnt && cnt.value) || '').trim();
    const parsed = /^\d+$/.test(v) ? Number(v) : -1;
    runBtn.disabled = convState.previewBusy || parsed !== expected || expected <= 0;
    if (cnt) cnt.setAttribute('placeholder', String(expected));
  }

  async function generatePreview() {
    if (convState.previewBusy) return;
    const ids = selectedAccountIds();
    showErr($('dcConvPreviewErr'), '');
    if (!convState.capabilities) {
      showErr($('dcConvPreviewErr'), '能力尚未加载完成，无法生成预览');
      return;
    }
    if (!ids.length) {
      showErr($('dcConvPreviewErr'), '请先显式勾选至少一个可用账号（不能默认代表全部账号）');
      return;
    }
    if ((convState.from && !convState.to) || (!convState.from && convState.to)) {
      showErr($('dcConvPreviewErr'), '起始时间与结束时间必须同时提供或同时省略');
      return;
    }
    if (convState.from && convState.to && new Date(convState.from) >= new Date(convState.to)) {
      showErr($('dcConvPreviewErr'), '时间范围必须满足 from < to（左闭右开）');
      return;
    }
    const seq = ++convState.previewSeq;
    const btn = $('dcConvPreviewBtn');
    convState.previewBusy = true;
    if (btn) { btn.disabled = true; btn.textContent = '生成只读预览中...'; }
    try {
      const prev = await api('/api/admin/conversations/preview', {
        method: 'POST',
        body: JSON.stringify(previewPayload()),
      });
      if (seq !== convState.previewSeq) return;
      convState.preview = prev || null;
      convState.previewToken += 1;
      convState.confirmCount = '';
      const panel = $('dcConvPreviewPanel');
      const stale = $('dcPreviewStale');
      if (stale) stale.hidden = true;
      if ($('dcPreviewBody')) $('dcPreviewBody').innerHTML = prev ? previewStatsHtml(prev) : '<div class="dc-empty">预览为空</div>';
      if ($('dcPreviewMeta')) {
        const exp = prev && prev.expires_at ? D.fmtTime(prev.expires_at) : '未知';
        $('dcPreviewMeta').textContent = '只读预览 · 不删除任何内容 · 有效期至 ' + exp;
      }
      if (panel) panel.hidden = false;
      const cnt = $('dcConfirmCount');
      if (cnt) { cnt.value = ''; }
      renderPreviewActionState();
      if (prev && prev.mode !== 'gateway') {
        showErr($('dcConvPreviewErr'), '服务端返回非 gateway 模式预览，已拒绝用于执行');
      }
    } catch (err) {
      if (authGuard(err)) return;
      if (seq !== convState.previewSeq) return;
      invalidatePreview('');
      showErr($('dcConvPreviewErr'), '预览失败：' + D.errText(err));
    } finally {
      convState.previewBusy = false;
      if (btn) { btn.disabled = false; btn.textContent = '生成只读预览（不删除）'; }
      renderPreviewActionState();
    }
  }

  async function createJobFromPreview() {
    const prev = convState.preview;
    if (!prev || prev.complete === false || !Array.isArray(prev.candidates) || !prev.candidates.length) return;
    const ids = selectedAccountIds();
    const expected = prev.candidates.length;
    const parsed = Number(String(convState.confirmCount || '').trim());
    if (!/^\d+$/.test(String(convState.confirmCount || '').trim()) || parsed !== expected) {
      showErr($('dcConvJobErr'), '确认数量与候选数量不一致，禁止提交');
      return;
    }
    showErr($('dcConvJobErr'), '');
    const runBtn = $('dcConfirmRun');
    if (runBtn) { runBtn.disabled = true; runBtn.textContent = '正在创建任务...'; }
    const body = {
      preview_id: prev.preview_id,
      confirm: {
        mode: 'gateway',
        candidate_count: expected,
        account_ids: ids,
        acknowledge: 'DELETE_GATEWAY_CONVERSATIONS',
      },
    };
    try {
      const job = await api('/api/admin/conversations/jobs', {
        method: 'POST',
        headers: { 'Idempotency-Key': D.nextIdemKey('conv') },
        body: JSON.stringify(body),
      });
      if (job && job.job && job.job.id) {
        upsertJob(job.job);
      } else if (job && job.id) {
        upsertJob(job);
      } else {
        upsertJob(Object.assign({ id: (job && job.job_id) || '', state: (job && job.state) || 'queued', counts: (job && job.counts) || {} }, job || {}));
      }
      convState.preview = null;
      convState.confirmCount = '';
      if (runBtn) { runBtn.disabled = true; runBtn.textContent = '确认手动执行（创建任务）'; }
      toast('已创建清理任务，可在「任务」页查看进度');
      await loadJobs();
      switchTabSafe('tasks');
    } catch (err) {
      if (authGuard(err)) return;
      const msg = D.errText(err);
      if (err && (err.code === 'ROBIN_CONVERSATION_PREVIEW_EXPIRED' || err.code === 'ROBIN_CONVERSATION_PREVIEW_CONFLICT')) {
        invalidatePreview('预览已失效：' + err.code + '，请重新生成只读预览');
        showErr($('dcConvPreviewErr'), '创建失败：' + msg);
      } else {
        showErr($('dcConvJobErr'), '创建任务失败：' + msg);
      }
      if (runBtn) { runBtn.disabled = false; runBtn.textContent = '确认手动执行（创建任务）'; }
    }
  }

  function switchTabSafe(tab) {
    const btn = document.querySelector('.tab-btn[data-tab="' + tab + '"]');
    if (btn) btn.click();
    else if (window.switchTab) window.switchTab(tab);
  }

  function bindConversationsPage() {
    const bind = (id, fn) => { const el = $(id); if (el) el.onclick = fn; };
    bind('dcConvReload', () => reloadConversations());
    bind('dcConvPreviewBtn', () => generatePreview());
    bind('dcConfirmRun', () => createJobFromPreview());
    bind('dcConfirmReset', () => {
      const cnt = $('dcConfirmCount');
      if (cnt) cnt.value = '';
      convState.confirmCount = '';
      renderPreviewActionState();
    });
    const cnt = $('dcConfirmCount');
    if (cnt) {
      cnt.oninput = () => {
        convState.confirmCount = cnt.value;
        renderPreviewActionState();
      };
      cnt.onkeydown = (e) => {
        if (e.key === 'Enter') {
          e.preventDefault();
          const btn = $('dcConfirmRun');
          if (btn && !btn.disabled) btn.click();
        }
      };
    }
    const from = $('dcConvFrom');
    const to = $('dcConvTo');
    const onRange = () => {
      convState.from = from ? from.value : '';
      convState.to = to ? to.value : '';
      if (convState.preview) invalidatePreview('时间范围已变化');
    };
    if (from) from.onchange = onRange;
    if (to) to.onchange = onRange;
    // 全量单选永远不可勾选（即使服务端误报 enabled）
    const group = $('dcConvModeGroup');
    if (group) {
      group.addEventListener('change', (e) => {
        const t = e.target;
        if (t && t.value === 'all') {
          t.checked = false;
          const gw = group.querySelector('input[value="gateway"]');
          if (gw) gw.checked = true;
          const c2 = $('dcConvC2Box');
          if (c2) c2.hidden = false;
        }
      });
    }
    const sw = $('dcScheduleSwitch');
    if (sw) sw.onchange = async () => {
      const value = sw.checked;
      if (convState.scheduleSaving || (value && !D.canEnableScheduled(convState.capabilities, accessSettings()))) return renderSchedule();
      convState.scheduleSaving = true;
      sw.disabled = true;
      try {
        const cfg = await api('/api/console/settings', { method:'PATCH', body:JSON.stringify({ conversation_schedule_enabled:value }) });
        if (!cfg || cfg.conversation_schedule_enabled !== value) throw new Error('unconfirmed');
        accessState.settings.conversation_schedule_enabled = value;
        toast(value ? '定时清理已开启' : '定时清理已关闭');
      } catch (err) { toast('定时开关未确认，请核对服务端状态'); }
      finally { convState.scheduleSaving = false; renderSchedule(); await reloadConversations(); }
    };
    const pause = $('dcSchedulePause');
    async function savePause(value) {
      if (convState.pauseSaving) return;
      convState.pauseSaving = true;
      convState.pauseRevision = (convState.pauseRevision || 0) + 1;
      renderSchedule();
      try {
        const cfg = await api('/api/console/settings', {
          method: 'PATCH', body: JSON.stringify({ conversation_queue_paused: value }),
        });
        if (!cfg || cfg.conversation_queue_paused !== value) throw new Error('queue state unconfirmed');
        convState.emergencyPaused = value;
        toast(value ? '已暂停新派发，在途请求仍可能完成' : '已恢复清理队列');
      } catch (err) {
        toast('无法确认暂停状态，请刷新核对');
      } finally {
        convState.pauseSaving = false;
        renderSchedule();
        await reloadConversations();
      }
    }
    if (pause) pause.onchange = () => savePause(pause.checked);
    bind('dcEmergencyPause', () => savePause(true));
  }

  // ---------- 任务 ----------
  function upsertJob(job) {
    if (!job || !job.id) return;
    const idx = convState.jobs.findIndex((j) => j.id === job.id);
    if (idx >= 0) convState.jobs[idx] = Object.assign({}, convState.jobs[idx], job);
    else convState.jobs.unshift(job);
  }

  function jobCounts(job) {
    const c = job.counts || {};
    return {
      candidates: Number(c.candidates || 0),
      confirmed: Number(c.confirmed || 0),
      already_absent: Number(c.already_absent || 0),
      accepted_unconfirmed: Number(c.accepted_unconfirmed || 0),
      skipped_protected: Number(c.skipped_protected || 0),
      failed_retryable: Number(c.failed_retryable || 0),
      failed_permanent: Number(c.failed_permanent || 0),
      unknown: Number(c.unknown || 0),
    };
  }

  function jobStatusText(job) {
    const state = job.state || 'queued';
    const base = JOB_STATE_LABEL[state] || state;
    const c = jobCounts(job);
    const done = c.confirmed + c.already_absent + c.skipped_protected + c.failed_permanent + c.failed_retryable + c.unknown + c.accepted_unconfirmed;
    const total = c.candidates || 0;
    const progress = job.progress && Number(job.progress.total || 0) > 0
      ? { done: Number(job.progress.done || 0), total: Number(job.progress.total || 0) }
      : { done: Math.min(done, total || done), total: total || done };
    const pctWidth = progress.total > 0 ? Math.max(0, Math.min(100, Math.round((progress.done / progress.total) * 100))) : 0;
    return { state, base, counts: c, progress, pctWidth };
  }

  function taskStateHtml(job) {
    const st = jobStatusText(job);
    const partialLike = ['partial', 'needs_review', 'failed', 'cancelled', 'cancelling'].includes(st.state);
    let summary;
    if (D.routineAccepted(job)) {
      summary = '请求已发送，尚未核实云端对话是否消失。';
      st.base = '已发送（云端未核实）';
    } else if (st.state === 'succeeded') {
      summary = '本预览候选已确认或已不存在；这不表示远端历史为空。';
    } else if (partialLike) {
      summary = '未清空成功：存在未确认/跳过/失败/未知项，不能当作全部清空。';
    } else if (st.state === 'running' || st.state === 'queued') {
      summary = '任务进行中，进度以下方计数为准。';
    } else {
      summary = st.base;
    }
    const countPills = [
      ['候选', st.counts.candidates], ['已确认', st.counts.confirmed], ['已不存在', st.counts.already_absent],
      ['已发送（云端未核实）', st.counts.accepted_unconfirmed], ['跳过（受保护）', st.counts.skipped_protected],
      ['失败（可重试）', st.counts.failed_retryable], ['失败（永久）', st.counts.failed_permanent], ['未知', st.counts.unknown],
    ].map(([k, v]) => '<span class="pill ' + (v > 0 && /失败|未知|已发送/.test(k) ? 'tier-badge' : 'tier-pro') + '">' + esc(k) + ' ' + esc(v) + '</span>').join(' ');
    const progress = '<div class="dc-progress" role="progressbar" aria-valuemin="0" aria-valuemax="100" aria-valuenow="' + st.pctWidth +
      '" aria-label="任务进度"><div class="dc-progress-fill" style="width:' + st.pctWidth + '%"></div>' +
      '<span class="dc-progress-label">' + st.progress.done + ' / ' + st.progress.total + '（' + st.pctWidth + '%）</span></div>';
    return {
      summary,
      countPills,
      progress,
      statePillClass: D.routineAccepted(job) ? 'tier-dark' : st.state === 'succeeded' ? 'tier-pro' : (st.state === 'running' || st.state === 'queued' ? 'tier-dark' : 'tier-badge'),
      base: st.base,
    };
  }

  function jobDetailHtml(job) {
    const items = Array.isArray(job.items) ? job.items : [];
    if (!items.length) return '<div class="dc-muted">暂无逐项分类明细。</div>';
    const rows = items.map((it) => {
      const cls = it.result || it.classification || it.state || 'unknown';
      const retryable = cls === 'failed_retryable';
      return '<tr><td>' + esc(it.account_id || '-') + '</td><td>' + esc(it.conversation_id || '-') + '</td>' +
        '<td>' + esc(CLASS_LABEL[cls] || cls) + (it.review ? ' · 待复核' : '') + '</td>' +
        '<td>' + esc(it.attempt === undefined ? '-' : it.attempt) + '</td>' +
        '<td>' + esc(it.error_class || it.error_code || '-') + '</td></tr>';
    }).join('');
    return '<div class="dc-table-wrap"><table class="dc-table"><thead><tr><th>账号</th><th>对话 ID</th><th>分类</th><th>尝试</th><th>错误类</th></tr></thead><tbody>' + rows + '</tbody></table></div>';
  }

  function ensureJobAudit(job) {
    if (!job || !job.id || job._auditLoaded || job._auditLoading) return;
    job._auditLoading = true;
    job._auditError = '';
    api('/api/admin/conversations/jobs/' + encodeURIComponent(job.id) + '/audit').then((res) => {
      job.audit = Array.isArray(res && res.audit) ? res.audit : [];
      job._auditLoaded = true;
      job._auditLoading = false;
      renderTasks();
    }).catch((e) => {
      job._auditLoading = false;
      job._auditError = (e && (e.code || e.message)) || 'load_failed';
      if (document.getElementById('dcTaskList')) renderTasks();
    });
  }

  function auditSummaryHtml(job) {
    if (!job._auditLoaded) {
      return '<div class="dc-muted">' + (job._auditError ? '审计摘要加载失败：' + esc(job._auditError) : '审计摘要加载中…') + '</div>';
    }
    const audit = Array.isArray(job.audit) ? job.audit : (Array.isArray(job.audit_summary) ? job.audit_summary : []);
    const lines = [];
    if (job.audit_summary && !Array.isArray(job.audit_summary) && typeof job.audit_summary === 'object') {
      const a = job.audit_summary;
      lines.push('事件数：' + (a.count === undefined ? '未知' : a.count) +
        ' · 最近：' + (a.last_at ? D.fmtTime(a.last_at) : '未知') +
        ' · 保留：' + (a.retention_days === undefined ? '未知' : a.retention_days + ' 天') +
        ' · 最后动作：' + (a.last_action || '未知'));
    }
    const recent = audit.slice(0, 8).map((e) => {
      const at = e.at ? D.fmtTime(e.at) : '未知';
      return '<div class="dc-muted">' + esc(at) + ' · ' + esc(e.action || '-') + ' · 账号 ' + esc(e.account_id || '-') +
        ' · 尝试 ' + esc(e.attempt === undefined ? '-' : e.attempt) + ' · ' + esc(e.result || '-') + (e.error_class ? '（' + esc(e.error_class) + '）' : '') + '</div>';
    });
    if (lines.length) recent.unshift('<div class="dc-muted">' + esc(lines.join('')) + '</div>');
    return recent.join('') || '<div class="dc-muted">暂无审计事件摘要。</div>';
  }

  function renderTasks() {
    const list = $('dcTaskList');
    if (!list) return;
    const filtered = convState.jobs.filter(j => D.matchesTask(j, convState.taskFilter));
    if (!filtered.length) {
      if ($('dcTasksNotice')) $('dcTasksNotice').hidden = true;
      list.innerHTML = '<div class="dc-empty">暂无匹配任务。</div>';
      return;
    }
    const notice = $('dcTasksNotice');
    const partialJobs = filtered.filter(j => D.matchesTask(j, 'anomaly'));
    if (notice) {
      if (partialJobs.length) {
        notice.textContent = '存在未清空成功的任务（partial / needs_review / failed）：请勿视为全部清空；可对失败或待复核项再预览。本地备份不能找回远端已删除对话。';
        notice.hidden = false;
      } else {
        notice.hidden = true;
      }
    }
    list.innerHTML = filtered.map((job) => {
      const id = job.id || '';
      const st = taskStateHtml(job);
      const busyCancel = Boolean(job._cancelling);
      const cancelBtn = canCancel(job.state)
        ? '<button class="btn-badge btn-compact" data-task-cancel="' + esc(id) + '" type="button"' + (busyCancel ? ' disabled aria-busy="true"' : '') + '>' + (busyCancel ? '取消中...' : (job.state === 'needs_review' ? '取消此任务' : '取消任务')) + '</button>'
        : '';
      const retryBtn = canRetry(job)
        ? '<button class="btn-outline btn-compact" data-task-retry="' + esc(id) + '" type="button"' + (job._retrying ? ' disabled aria-busy="true"' : '') + '>' + (job._retrying ? '生成预览中...' : '可重试项再预览') + '</button>'
        : '';
      const expandBtn = '<button class="btn-outline btn-compact" data-task-expand="' + esc(id) + '" type="button" aria-expanded="' + (job._expanded ? 'true' : 'false') + '">' + (job._expanded ? '收起明细' : '展开明细') + '</button>';
      const detail = job._expanded
        ? '<div class="dc-task-grid"><div class="dc-task-section"><h4>逐项分类</h4>' + jobDetailHtml(job) + '</div>' +
          '<div class="dc-task-section"><h4>审计摘要</h4>' + auditSummaryHtml(job) + '</div></div>'
        : '';
      return '<article class="dc-task-card" data-job="' + esc(id) + '">' +
        '<div class="dc-task-head">' +
          '<div class="dc-task-id">' + (job.principal_id === 'scheduler' ? '定时 · ' : '手动 · ') + esc(id || '（任务 ID 未返回）') + ' <span class="pill ' + st.statePillClass + '">' + esc(st.base) + '</span></div>' +
          '<div class="dc-task-actions">' + expandBtn + cancelBtn + retryBtn + '</div>' +
        '</div>' +
        '<div class="dc-task-meta">创建：' + esc(D.fmtTime(job.created_at)) + ' · 更新：' + esc(D.fmtTime(job.updated_at || job.finished_at)) +
          ' · 模式：' + esc(job.mode || 'gateway') + ' · 预览：' + esc(job.preview_id || '-') + '</div>' +
        st.progress +
        '<div class="dc-banner ' + (!D.routineAccepted(job) && ['partial', 'needs_review', 'failed', 'cancelling'].includes(job.state) ? 'dc-banner-err' : 'dc-banner-warn') + '" role="status">' + esc(st.summary) + '</div>' +
        '<div class="dc-task-meta"><strong>云端核实</strong> 请在对应账号的 Gemini 历史记录中核对。任务回执由本地生成，无法证明云端删除。</div>' +
        '<div class="pill-row">' + st.countPills + '</div>' +
        detail +
        '</article>';
    }).join('');
    list.querySelectorAll('[data-task-cancel]').forEach((btn) => {
      btn.onclick = () => cancelJob(btn.dataset.taskCancel, btn);
    });
    list.querySelectorAll('[data-task-retry]').forEach((btn) => {
      btn.onclick = () => retryJob(btn.dataset.taskRetry, btn);
    });
    list.querySelectorAll('[data-task-expand]').forEach((btn) => {
      btn.onclick = () => {
        const job = convState.jobs.find((j) => j.id === btn.dataset.taskExpand);
        if (job) { job._expanded = !job._expanded; if (job._expanded) ensureJobAudit(job); renderTasks(); }
      };
    });
  }

  function schedulePoll() {
    if (convState.pollTimer) { clearTimeout(convState.pollTimer); convState.pollTimer = null; }
    const active = convState.jobs.some((j) => !isTerminal(j.state));
    if (!active) return;
    convState.pollTimer = setTimeout(() => {
      convState.pollTimer = null;
      if (document.getElementById('dcTaskList')) loadJobs();
    }, 3000);
  }

  async function loadJobs() {
    const seq = ++convState.jobsSeq;
    try {
      const listed = await api('/api/admin/conversations/jobs');
      if (seq !== convState.jobsSeq) return;
      if (!Array.isArray(listed.jobs)) throw new Error('missing jobs');
      const expanded = new Set(convState.jobs.filter(j => j._expanded).map(j => j.id));
      convState.jobs = listed.jobs.map(j => Object.assign({}, j, { id:j.id || j.job_id, _expanded:expanded.has(j.id || j.job_id) }));
      convState.jobsLoaded = true;
      renderTasks();
    } catch (e) { if (!authGuard(e)) toast('任务列表刷新失败'); }
    finally { if (seq === convState.jobsSeq) schedulePoll(); }
  }

  async function cancelJob(id, btn) {
    const job = convState.jobs.find((j) => j.id === id);
    if (!job || job._cancelling) return;
    if (job.state === 'cancelled') return;
    job._cancelling = true;
    if (btn) { btn.disabled = true; btn.textContent = '取消中...'; }
    try {
      const res = await api('/api/admin/conversations/jobs/' + encodeURIComponent(id) + '/cancel', { method: 'POST' });
      const next = res && (res.job || res);
      if (next && next.state) upsertJob(Object.assign({}, job, next, { _cancelling: false }));
      else upsertJob(Object.assign({}, job, { state: 'cancelling', _cancelling: false }));
      toast('已请求取消任务（保留已完成计数，不撤销远端删除）');
    } catch (err) {
      if (authGuard(err)) return;
      job._cancelling = false;
      showErr($('dcTasksErr'), '取消失败：' + D.errText(err));
    } finally {
      renderTasks();
      schedulePoll();
    }
  }

  async function retryJob(id, btn) {
    const job = convState.jobs.find((j) => j.id === id);
    if (!job || job._retrying) return;
    job._retrying = true;
    if (btn) { btn.disabled = true; btn.textContent = '生成预览中...'; }
    showErr($('dcTasksErr'), '');
    try {
      const prev = await api('/api/admin/conversations/jobs/' + encodeURIComponent(id) + '/retry', { method: 'POST' });
      job._retrying = false;
      renderTasks();
      if (prev && prev.preview_id) {
        convState.preview = prev;
        convState.previewToken += 1;
        if (!convState.capabilities) {
          try { convState.capabilities = await api('/api/admin/conversations/capabilities'); } catch (e) { /* ignore */ }
        }
        const panel = $('dcConvPreviewPanel');
        const stale = $('dcPreviewStale');
        if (stale) stale.hidden = true;
        if ($('dcPreviewBody')) $('dcPreviewBody').innerHTML = previewStatsHtml(prev);
        if ($('dcPreviewMeta')) $('dcPreviewMeta').textContent = '再预览（范围不扩大）· 不删除任何内容';
        if (panel) panel.hidden = false;
        const cnt = $('dcConfirmCount');
        if (cnt) cnt.value = '';
        renderPreviewActionState();
        toast('已生成范围不扩大的再预览，请回到「对话清理」确认新任务');
        switchTabSafe('conversations');
      } else {
        showErr($('dcTasksErr'), '再预览未返回有效预览，请稍后重试');
      }
    } catch (err) {
      if (authGuard(err)) return;
      job._retrying = false;
      showErr($('dcTasksErr'), '再预览失败：' + D.errText(err));
      renderTasks();
    }
  }

  function bindTasksPage() {
    const buttons = document.querySelectorAll('[data-task-filter]');
    buttons.forEach(btn => { btn.onclick = () => {
      convState.taskFilter = btn.dataset.taskFilter;
      buttons.forEach(b => b.setAttribute('aria-pressed', String(b === btn)));
      renderTasks();
    }; });
    if ($('dcTasksReload')) $('dcTasksReload').onclick = () => loadJobs();
  }

  // ============================================================
  // 页面调度入口（由 app.js 在切页时调用）
  // ============================================================
  window.RobinDCPages = {
    onShow(tab) {
      if (tab === 'usage') { setUsagePills(); refreshUsagePage(); }
      else if (tab === 'quota') { loadQuotaPage(); }
      else if (tab === 'access') { loadAccessPage(); }
      else if (tab === 'conversations') { reloadConversations(); }
      else if (tab === 'tasks') { loadJobs(); }
    },
    refresh: {
      usage: refreshUsagePage,
      quota: loadQuotaPage,
      access: loadAccessPage,
      conversations: reloadConversations,
      tasks: loadJobs,
    },
    state: { usageState, quotaState, accessState, convState },
  };

  function boot() {
    bindUsagePage();
    bindQuotaPage();
    bindAccessPage();
    bindConversationsPage();
    bindTasksPage();
    setUsagePills();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();

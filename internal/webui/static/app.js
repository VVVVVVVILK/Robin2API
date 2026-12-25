(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);
  const I18N = window.RobinI18n || {
    getLang: () => 'zh',
    setLang: () => 'zh',
    toggleLang: () => 'zh',
    t: (k) => k,
    applyDOM: () => {},
    translateTierReq: (s) => s,
    translateEffectiveProxy: (s) => s,
  };
  const tr = (key, params) => I18N.t(key, params);

  // 3 Craft Themes persisted in localStorage (default: paper-light, icon-only switcher)
  const THEMES = [
    { id: 'paper-light', icon: '☀', nameKey: 'theme_paper_light', metaColor: '#ece5d5' },
    { id: 'cyber-dark', icon: '☾', nameKey: 'theme_cyber_dark', metaColor: '#171629' },
    { id: 'warm-retro', icon: '◐', nameKey: 'theme_warm_retro', metaColor: '#f1e6c9' },
  ];
  const THEME_STORAGE_KEY = 'robin2api_theme';

  function applyTheme(themeId) {
    const found = THEMES.find((th) => th.id === themeId) || THEMES[0];
    const themeName = tr(found.nameKey);
    document.documentElement.setAttribute('data-theme', found.id);
    const metaTheme = document.querySelector('meta[name="theme-color"]');
    if (metaTheme && found.metaColor) {
      metaTheme.setAttribute('content', found.metaColor);
    }
    try { localStorage.setItem(THEME_STORAGE_KEY, found.id); } catch {}
    const btn = $('btnThemeSwitch');
    if (btn) {
      btn.textContent = found.icon;
      btn.title = tr('theme_btn_title', { name: themeName });
      btn.setAttribute('aria-label', tr('theme_btn_aria', { name: themeName }));
    }
    const mbBtn = $('btnMobileThemeSwitch');
    if (mbBtn) {
      mbBtn.textContent = tr('theme_mobile_btn', { icon: found.icon, name: themeName });
    }
  }

  function cycleTheme() {
    const cur = document.documentElement.getAttribute('data-theme') || THEMES[0].id;
    const idx = THEMES.findIndex((th) => th.id === cur);
    const next = THEMES[(idx + 1) % THEMES.length];
    applyTheme(next.id);
    showToast(tr('theme_switched', { name: tr(next.nameKey) }));
  }

  function initTheme() {
    if (window.RobinAndroid) {
      document.documentElement.classList.add('is-android-webview');
    }
    let saved = 'paper-light';
    try { saved = localStorage.getItem(THEME_STORAGE_KEY) || 'paper-light'; } catch {}
    applyTheme(saved);
    const btn = $('btnThemeSwitch');
    if (btn) {
      btn.onclick = cycleTheme;
    }
    const mbBtn = $('btnMobileThemeSwitch');
    if (mbBtn) {
      mbBtn.onclick = cycleTheme;
    }
  }

  let csrfToken = '';
  let overview = null;
  let lastUsageReport = null;
  let lastTunnelStatus = null;
  let tunnelPollTimer = null;
  let currentTab = 'overview';
  let selectedAccountId = null;
  let activeFlowId = null;
  let logTimer = null;
  let logLevelFilter = 'ALL';

  function syncDefaultTestPrompt() {
    const inp = $('testPromptInput');
    if (!inp) return;
    const cur = inp.value.trim();
    if (!cur || cur === '请只回复正常两个字' || cur === 'Reply with OK only.') {
      inp.value = tr('acc_test_default_prompt');
    }
  }

  function handleLanguageToggle() {
    I18N.toggleLang();
    const curTheme = document.documentElement.getAttribute('data-theme') || THEMES[0].id;
    applyTheme(curTheme);
    syncDefaultTestPrompt();
    if (overview) {
      renderAll();
    }
    if (lastUsageReport) {
      renderUsageBoard(lastUsageReport);
    }
    if (lastTunnelStatus) {
      renderTunnelStatus(lastTunnelStatus);
    }
    if (latestUpdateStatus) {
      renderUpdateStatus(latestUpdateStatus, false);
      if ($('updateDialog') && $('updateDialog').open) {
        openUpdateModal(latestUpdateStatus);
      }
    }
    if ($('quotaDetailDialog') && $('quotaDetailDialog').open && quotaModalAccountId && overview) {
      const acc = (overview.accounts || []).find((a) => a.id === quotaModalAccountId);
      if (acc) openQuotaDetailModal(acc);
    }
    if (currentTab === 'logs') {
      refreshLogs();
    }
    showToast(tr('lang_switched'));
  }

  function initI18n() {
    I18N.applyDOM();
    syncDefaultTestPrompt();
    ['btnLangSwitch', 'btnLoginLangSwitch', 'btnMobileLangSwitch'].forEach((id) => {
      const el = $(id);
      if (el) el.onclick = handleLanguageToggle;
    });
  }

  function formatLocalTime(raw) {
    if (!raw) return '-';
    const s = String(raw).trim();
    if (!s) return '-';
    if (/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/.test(s)) return s;
    const d = new Date(s);
    if (Number.isNaN(d.getTime())) return s;
    const pad = (n) => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function showToast(msg) {
    const el = $('globalToast');
    el.textContent = msg;
    el.hidden = false;
    clearTimeout(el._t);
    el._t = setTimeout(() => { el.hidden = true; }, 3200);
  }

  function escapeHtml(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
    }[c]));
  }

  async function copyText(txt, okMsg) {
    const doneMsg = okMsg || tr('copy_ok');
    try {
      if (window.RobinAndroid && typeof window.RobinAndroid.copyText === 'function') {
        window.RobinAndroid.copyText(String(txt ?? ''));
        showToast(doneMsg);
        return;
      }
      await navigator.clipboard.writeText(txt);
      showToast(doneMsg);
    } catch {
      try {
        const ta = document.createElement('textarea');
        ta.value = String(txt ?? '');
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        document.execCommand('copy');
        document.body.removeChild(ta);
        showToast(doneMsg);
      } catch {
        showToast(tr('copy_restricted'));
      }
    }
  }

  async function syncCSRFToken() {
    try {
      const res = await fetch('/api/console/auth/status', { credentials: 'same-origin', cache: 'no-store' });
      const data = await res.json();
      if (data && data.authenticated && data.csrf_token) {
        csrfToken = data.csrf_token;
        return true;
      }
    } catch {}
    return false;
  }

  async function api(path, opts = {}, _retried = false) {
    const method = (opts.method || 'GET').toUpperCase();
    const headers = Object.assign({ 'Content-Type': 'application/json' }, opts.headers || {});
    if (method !== 'GET' && method !== 'HEAD') {
      if (!csrfToken && !path.startsWith('/api/console/auth/')) {
        await syncCSRFToken();
      }
      if (csrfToken) {
        headers['X-CSRF-Token'] = csrfToken;
      }
    }
    const res = await fetch(path, { credentials: 'same-origin', cache: 'no-store', ...opts, method, headers });
    let data = {};
    try { data = await res.json(); } catch {}
    if (data && typeof data.csrf_token === 'string' && data.csrf_token) {
      csrfToken = data.csrf_token;
    }
    if (!res.ok) {
      if (res.status === 403 && data?.error?.code === 'ROBIN_CSRF_MISMATCH' && !_retried) {
        if (await syncCSRFToken()) {
          return api(path, opts, true);
        }
      }
      const err = new Error(data?.error?.message || data?.error?.code || `HTTP ${res.status}`);
      err.code = data?.error?.code || 'REQUEST_FAILED';
      err.status = res.status;
      throw err;
    }
    return data;
  }

  const VALID_TABS = new Set(['overview', 'accounts', 'models', 'keys', 'logs', 'settings']);

  function switchTab(tab) {
    if (!VALID_TABS.has(tab)) tab = 'overview';
    currentTab = tab;
    document.querySelectorAll('.tab-btn, .mb-tab').forEach((b) => {
      b.classList.toggle('active', b.dataset.tab === tab);
    });
    document.querySelectorAll('.tab-panel').forEach((p) => {
      const active = p.id === 'tab-' + tab;
      p.hidden = !active;
      p.classList.toggle('active', active);
      p.style.display = active ? 'block' : 'none';
    });
    if (window.location.hash !== '#' + tab) {
      try { history.replaceState(null, '', '#' + tab); } catch {}
    }
    window.scrollTo(0, 0);
    if (tab === 'logs') {
      refreshLogs();
    } else {
      refreshOverview();
    }
  }

  document.querySelectorAll('.tab-btn, .mb-tab').forEach((btn) => {
    btn.onclick = () => switchTab(btn.dataset.tab);
  });
  $('brandLink').onclick = (e) => { e.preventDefault(); switchTab('overview'); };

  async function checkAuth() {
    try {
      const status = await api('/api/console/auth/status');
      const verTag = 'v' + (status.version || '1.4.0');
      $('navVersion').textContent = verTag;
      if ($('setCurrentVersion')) $('setCurrentVersion').textContent = verTag;
      if (status.authenticated) {
        csrfToken = status.csrf_token || '';
        enterConsole();
      } else {
        showAuth(Boolean(status.needs_setup));
      }
    } catch {
      showAuth(false);
    }
  }

  function showAuth(needsSetup) {
    clearInterval(logTimer);
    clearInterval(tunnelPollTimer);
    tunnelPollTimer = null;
    $('authView').hidden = false;
    $('authView').style.display = 'grid';
    $('appView').hidden = true;
    $('appView').style.display = 'none';
    $('tabBar').hidden = true;
    $('btnLogout').hidden = true;
    if ($('navUpdateBadge')) $('navUpdateBadge').hidden = true;
    if ($('mobileUpdateBanner')) $('mobileUpdateBanner').hidden = true;
    if ($('mobileBottomNav')) $('mobileBottomNav').hidden = true;
    $('setupBox').hidden = !needsSetup;
    $('loginBox').hidden = needsSetup;
    window.scrollTo(0, 0);
    if (needsSetup) $('setupPassword').focus();
    else $('loginPassword').focus();
  }

  async function enterConsole() {
    $('authView').hidden = true;
    $('authView').style.display = 'none';
    $('appView').hidden = false;
    $('appView').style.display = 'flex';
    $('tabBar').hidden = false;
    $('btnLogout').hidden = false;
    if ($('mobileBottomNav')) $('mobileBottomNav').hidden = false;
    const hashTab = (window.location.hash || '').replace(/^#/, '');
    switchTab(VALID_TABS.has(hashTab) ? hashTab : 'overview');
    clearInterval(logTimer);
    logTimer = setInterval(() => {
      if (currentTab === 'logs' && $('logAutoRefresh').checked) {
        refreshLogs();
      }
    }, 3000);
    fetchUpdateStatus(true);
    setTimeout(() => fetchUpdateStatus(true), 4500);
    setTimeout(() => fetchUpdateStatus(true), 10000);
  }

  // First-Run Setup & Login
  $('setupForm').onsubmit = async (e) => {
    e.preventDefault();
    $('setupError').hidden = true;
    const p1 = $('setupPassword').value;
    const p2 = $('setupConfirm').value;
    if (p1 !== p2) {
      $('setupError').textContent = tr('setup_pw_mismatch');
      $('setupError').hidden = false;
      return;
    }
    try {
      const data = await api('/api/console/auth/setup', {
        method: 'POST',
        body: JSON.stringify({ password: p1 }),
      });
      csrfToken = data.csrf_token || '';
      $('setupPassword').value = '';
      $('setupConfirm').value = '';
      showToast(tr('setup_success'));
      await enterConsole();
    } catch (err) {
      $('setupError').textContent = err.message;
      $('setupError').hidden = false;
    }
  };

  $('loginForm').onsubmit = async (e) => {
    e.preventDefault();
    $('loginError').hidden = true;
    try {
      const data = await api('/api/console/auth/login', {
        method: 'POST',
        body: JSON.stringify({ password: $('loginPassword').value }),
      });
      csrfToken = data.csrf_token || '';
      $('loginPassword').value = '';
      await enterConsole();
    } catch (err) {
      $('loginError').textContent = err.message || tr('login_wrong_pw');
      $('loginError').hidden = false;
    }
  };

  async function doLogout() {
    try { await api('/api/console/auth/logout', { method: 'POST' }); } catch {}
    csrfToken = '';
    showAuth(false);
  }
  $('btnLogout').onclick = doLogout;
  if ($('btnMobileLogout')) $('btnMobileLogout').onclick = doLogout;

  async function refreshOverview() {
    try {
      overview = await api('/api/console/overview');
      renderAll();
    } catch (err) {
      if (err.status === 401) { checkAuth(); return; }
      showToast(tr('refresh_failed', { msg: err.message }));
    }
  }

  function formatUptime(sec) {
    sec = Number(sec || 0);
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = sec % 60;
    if (h > 0) return tr('uptime_hms', { h, m, s });
    if (m > 0) return tr('uptime_ms', { m, s });
    return tr('uptime_s', { s });
  }

  function renderAll() {
    if (!overview) return;
    renderOverview();
    renderAccounts(overview.accounts || []);
    renderModels(overview.models || [], overview.settings || {});
    renderKeys(overview.api_keys || []);
    renderSettings(overview.settings || {});
    if (overview.tunnel) {
      renderTunnelStatus(overview.tunnel);
    }
  }

  // 统一计算账号剩余额度百分比（0~100），供「系统概览」和「账号管理」共同使用
  function computeRemainingPercent(q) {
    if (!q || q.status === 'unqueried' || q.status === 'error') return null;
    if (typeof q.remaining_percent === 'number' && !Number.isNaN(q.remaining_percent)) {
      return Math.max(0, Math.min(100, q.remaining_percent));
    }
    if (Array.isArray(q.usage_rows) && q.usage_rows.length > 0) {
      const vals = [];
      for (const row of q.usage_rows) {
        if (typeof row.provider_percent === 'number' && !Number.isNaN(row.provider_percent)) {
          const ratioMode = String(row.ratio_mode || '').toLowerCase();
          const rem = (ratioMode.includes('remain') || ratioMode.includes('avail'))
            ? row.provider_percent
            : (100 - row.provider_percent);
          vals.push(Math.max(0, Math.min(100, rem)));
        }
      }
      if (vals.length > 0) {
        return Math.min(...vals);
      }
    }
    if (Array.isArray(q.budgets) && q.budgets.length > 0) {
      for (const b of q.budgets) {
        if (typeof b.remaining_percent === 'number' && !Number.isNaN(b.remaining_percent)) {
          return Math.max(0, Math.min(100, b.remaining_percent));
        }
      }
    }
    return null;
  }

  function renderOverview() {
    const accs = overview.accounts || [];
    const totalAccs = accs.length;
    const readyAccs = accs.filter((a) => a.enabled && !a.needs_reconnect).length;
    const disabledAccs = accs.filter((a) => !a.enabled).length;
    const reconnectAccs = accs.filter((a) => a.needs_reconnect).length;
    const pc = overview.prefix_cache || {};
    const q = overview.queue || {};
    const ls = overview.log_stats || {};
    const activeKeys = (overview.api_keys || []).filter((k) => !k.revoked);

    if ($('heroStamp')) $('heroStamp').textContent = readyAccs > 0 ? tr('hero_running') : tr('hero_standby');

    $('ovListen').textContent = overview.listen_addr || '127.0.0.1:8787';
    $('ovUptime').textContent = formatUptime(overview.uptime_sec);
    $('ovStartedAt').textContent = overview.started_at || '-';

    $('ovReadyRatio').textContent = tr('ov_ready_ratio', { ready: readyAccs, total: totalAccs });
    let healthPct = 0;
    if (totalAccs > 0) {
      const remSamples = accs
        .filter((a) => a.enabled && !a.needs_reconnect)
        .map((a) => computeRemainingPercent(a.quota))
        .filter((v) => v !== null);
      if (remSamples.length > 0) {
        healthPct = Number((remSamples.reduce((s, v) => s + v, 0) / remSamples.length).toFixed(1));
      } else {
        healthPct = Math.round((readyAccs / totalAccs) * 100);
      }
    }
    $('ovHealthPct').textContent = `${healthPct}%`;
    $('ovHealthBar').style.width = `${Math.max(0, Math.min(100, healthPct))}%`;

    const maxConc = Math.max(1, Number(q.max_concurrent || 12));
    const activeConc = Number(q.active || 0);
    const concPct = Math.min(100, Math.round((activeConc / maxConc) * 100));
    $('ovConcText').textContent = `${activeConc} / ${maxConc}`;
    $('ovConcBar').style.width = `${concPct}%`;
    $('ovQueueSub').textContent = tr('ov_queue_sub', { n: q.queued || 0 });
    $('ovDisabledCount').textContent = String(disabledAccs);
    $('ovReconnectCount').textContent = String(reconnectAccs);

    $('ovTodayRequests').textContent = String(overview.today_requests || 0);
    $('ovTotalRequests').textContent = String(overview.total_requests || 0);
    $('ovModels').textContent = String(overview.active_model_cnt || 0);
    $('ovAuthState').textContent = activeKeys.length > 0 ? tr('ov_auth_on', { n: activeKeys.length }) : tr('ov_auth_off');
    const savedKB = Math.round((pc.saved_wire_bytes || 0) / 1024);
    $('ovCache').textContent = pc.enabled
      ? tr('ov_cache_on', { hits: pc.hits || 0, kb: savedKB })
      : tr('ov_cache_off');
    const proxyUrl = (overview.settings && overview.settings.outbound_proxy) || '';
    $('ovProxy').textContent = overview.effective_proxy
      ? I18N.translateEffectiveProxy(overview.effective_proxy)
      : (proxyUrl ? tr('ov_proxy_using', { url: proxyUrl }) : tr('ov_proxy_direct'));

    $('ovErrCnt').textContent = String(ls.error_count || 0);
    $('ovWarnCnt').textContent = String(ls.warn_count || 0);
    $('ovAbnormalCnt').textContent = String(overview.abnormal_count || 0);

    const qList = $('quotaEventList');
    const qEvents = overview.quota_history || [];
    if (qEvents.length === 0) {
      qList.innerHTML = `<div class="qe-row"><span>${escapeHtml(tr('ov_quota_empty'))}</span></div>`;
    } else {
      qList.innerHTML = qEvents.slice(0, 8).map((ev) => `
        <div class="qe-row ${ev.abnormal ? 'abnormal' : ''}">
          <div><strong>${escapeHtml(ev.email || ev.account_id)}</strong> · ${escapeHtml(ev.summary)}</div>
          <span>${escapeHtml(ev.at)}</span>
        </div>
      `).join('');
    }

    const base = window.location.origin;
    const eps = [
      { label: tr('ep_openai_chat'), url: base + '/v1/chat/completions' },
      { label: tr('ep_openai_resp'), url: base + '/v1/responses' },
      { label: tr('ep_anthropic'), url: base + '/v1/messages' },
      { label: tr('ep_models'), url: base + '/v1/models' },
      { label: tr('ep_mcp'), url: base + '/mcp' },
    ];
    $('endpointList').innerHTML = eps.map((ep) => `
      <div class="ep-row">
        <div class="ep-row-left">
          <span class="ep-name">${escapeHtml(ep.label)}</span>
          <code class="ep-url" title="${escapeHtml(ep.url)}">${escapeHtml(ep.url)}</code>
        </div>
        <button class="btn-mini-accent" data-copy-ep="${escapeHtml(ep.url)}" type="button">${escapeHtml(tr('btn_copy'))}</button>
      </div>
    `).join('');
    $('endpointList').querySelectorAll('[data-copy-ep]').forEach((b) => {
      b.onclick = () => copyText(b.dataset.copyEp, tr('toast_ep_copied'));
    });

    refreshUsage();
  }

  let usageDays = 7;

  function formatTok(n) {
    const v = Number(n || 0);
    if (v >= 1_000_000) return (v / 1_000_000).toFixed(2) + 'M';
    if (v >= 10_000) return (v / 1_000).toFixed(1) + 'K';
    return v.toLocaleString(I18N.getLang() === 'en' ? 'en-US' : 'zh-CN');
  }

  async function refreshUsage(daysOverride) {
    if (daysOverride) usageDays = daysOverride;
    try {
      const report = await api(`/api/admin/usage?days=${usageDays}`);
      lastUsageReport = report;
      renderUsageBoard(report);
    } catch {
      // ignore transient usage fetch errors
    }
  }

  function renderUsageBoard(rep) {
    if (!rep || !rep.totals) return;
    const tot = rep.totals;
    const today = rep.today || {};

    $('usageKpiReqs').textContent = formatTok(tot.requests);
    $('usageKpiReqsSub').textContent = tr('usage_kpi_reqs_sub', {
      today: formatTok(today.requests || 0),
      all: formatTok(tot.all_time_requests || 0),
    });

    $('usageKpiIn').textContent = formatTok(tot.input_tokens);
    $('usageKpiInSub').textContent = tr('usage_kpi_in_sub', { today: formatTok(today.input_tokens || 0) });

    $('usageKpiOut').textContent = formatTok(tot.output_tokens);
    $('usageKpiOutSub').textContent = tr('usage_kpi_out_sub', { total: formatTok(tot.total_tokens) });

    $('usageKpiCached').textContent = formatTok(tot.cached_tokens);
    $('usageKpiCachedSub').textContent = tr('usage_kpi_cached_sub', { rate: Number(tot.cache_hit_rate || 0).toFixed(1) });

    renderUsageChart(rep.daily || []);
    renderUsageModels(rep.by_model || []);
    renderUsageRecent(rep.recent || []);
  }

  function renderUsageChart(daily) {
    const wrap = $('usageChartWrap');
    const tip = $('usageTooltip');
    if (tip) tip.hidden = true;
    if (!wrap) return;
    if (!Array.isArray(daily) || daily.length === 0) {
      wrap.innerHTML = `<div class="usage-empty">${escapeHtml(tr('usage_empty_daily'))}</div>`;
      return;
    }

    const maxTot = Math.max(1, ...daily.map((d) => Number(d.total_tokens || 0)));
    const W = 560;
    const H = 180;
    const padL = 12;
    const padR = 12;
    const padT = 16;
    const padB = 26;
    const plotW = W - padL - padR;
    const plotH = H - padT - padB;
    const n = daily.length;
    const slotW = plotW / n;
    const barW = Math.max(6, Math.min(24, slotW * 0.62));

    const bars = [];
    const linePts = [];
    const labels = [];
    const labelStep = n > 14 ? 5 : (n > 7 ? 2 : 1);

    daily.forEach((d, idx) => {
      const inTok = Number(d.input_tokens || 0);
      const outTok = Number(d.output_tokens || 0);
      const tot = Number(d.total_tokens || (inTok + outTok));
      const cx = padL + slotW * idx + slotW / 2;
      const x = cx - barW / 2;
      const totH = tot > 0 ? Math.max(3, (tot / maxTot) * plotH) : 0;
      const outH = tot > 0 ? (outTok / tot) * totH : 0;
      const inH = Math.max(0, totH - outH);
      const yTop = padT + plotH - totH;
      const yIn = padT + plotH - inH;

      linePts.push(`${cx.toFixed(1)},${yTop.toFixed(1)}`);

      const shortDate = String(d.date || '').slice(5);
      if (idx % labelStep === 0 || idx === n - 1) {
        labels.push(`<text class="usage-svg-label" x="${cx.toFixed(1)}" y="${H - 6}" text-anchor="middle">${escapeHtml(shortDate)}</text>`);
      }

      bars.push(`
        <g class="usage-bar-col" data-idx="${idx}" tabindex="0">
          <rect class="usage-bar-hit" x="${(padL + slotW * idx).toFixed(1)}" y="${padT}" width="${slotW.toFixed(1)}" height="${plotH}" fill="transparent"></rect>
          ${inH > 0 ? `<rect class="usage-bar-in" x="${x.toFixed(1)}" y="${yIn.toFixed(1)}" width="${barW.toFixed(1)}" height="${inH.toFixed(1)}" rx="2"></rect>` : ''}
          ${outH > 0 ? `<rect class="usage-bar-out" x="${x.toFixed(1)}" y="${yTop.toFixed(1)}" width="${barW.toFixed(1)}" height="${outH.toFixed(1)}" rx="2"></rect>` : ''}
          ${tot > 0 ? `<circle class="usage-dot" cx="${cx.toFixed(1)}" cy="${yTop.toFixed(1)}" r="2.6"></circle>` : ''}
        </g>
      `);
    });

    const gridLines = [0, 0.5, 1].map((r) => {
      const gy = (padT + plotH * (1 - r)).toFixed(1);
      return `<line class="usage-grid-line" x1="${padL}" y1="${gy}" x2="${W - padR}" y2="${gy}"></line>`;
    }).join('');

    wrap.innerHTML = `
      <svg class="usage-svg" viewBox="0 0 ${W} ${H}" preserveAspectRatio="xMidYMid meet" role="img" aria-label="${escapeHtml(tr('usage_chart_aria'))}">
        ${gridLines}
        <polyline class="usage-trend-line" fill="none" points="${linePts.join(' ')}"></polyline>
        ${bars.join('')}
        ${labels.join('')}
      </svg>
    `;

    const showTip = (idx) => {
      const d = daily[idx];
      if (!d || !tip) return;
      tip.innerHTML = tr('usage_tip_fmt', {
        date: escapeHtml(d.date),
        reqs: d.requests || 0,
        total: formatTok(d.total_tokens || 0),
        inTok: formatTok(d.input_tokens || 0),
        outTok: formatTok(d.output_tokens || 0),
        cached: formatTok(d.cached_tokens || 0),
      });
      tip.hidden = false;
    };
    wrap.querySelectorAll('.usage-bar-col').forEach((g) => {
      const idx = Number(g.dataset.idx);
      g.addEventListener('mouseenter', () => showTip(idx));
      g.addEventListener('click', () => showTip(idx));
      g.addEventListener('focus', () => showTip(idx));
    });
  }

  function renderUsageModels(models) {
    const list = $('usageModelList');
    const cnt = $('usageModelCount');
    if (cnt) cnt.textContent = tr('usage_model_count', { n: models.length });
    if (!list) return;
    if (!Array.isArray(models) || models.length === 0) {
      list.innerHTML = `<div class="usage-empty">${escapeHtml(tr('usage_model_empty'))}</div>`;
      return;
    }
    list.innerHTML = models.map((m) => {
      const pct = Math.max(2, Math.min(100, Number(m.share_percent || 0)));
      return `
        <div class="usage-model-row">
          <div class="usage-model-top">
            <strong class="usage-model-name">${escapeHtml(m.model)}</strong>
            <span class="usage-model-meta">${escapeHtml(tr('usage_model_meta', { total: formatTok(m.total_tokens), pct: Number(m.share_percent || 0).toFixed(1), reqs: m.requests }))}</span>
          </div>
          <div class="acc-bar-track"><div class="acc-bar-fill usage-share-fill" style="width:${pct}%"></div></div>
        </div>
      `;
    }).join('');
  }

  function renderUsageRecent(records) {
    const list = $('usageRecentList');
    const cnt = $('usageRecentCount');
    if (cnt) cnt.textContent = tr('usage_recent_showing', { n: records.length });
    if (!list) return;
    if (!Array.isArray(records) || records.length === 0) {
      list.innerHTML = `<div class="usage-empty">${escapeHtml(tr('usage_recent_empty'))}</div>`;
      return;
    }
    list.innerHTML = records.map((r) => `
      <div class="usage-rec-row">
        <div class="usage-rec-main">
          <span class="pill usage-proto-pill">${escapeHtml(String(r.protocol || 'openai').toUpperCase())}</span>
          <strong class="usage-rec-model">${escapeHtml(r.model || '-')}</strong>
          <span class="usage-rec-acc">${escapeHtml(r.account_label || '-')}</span>
        </div>
        <div class="usage-rec-nums">
          <span>${escapeHtml(tr('usage_rec_in', { n: formatTok(r.input_tokens) }))}</span>
          <span>${escapeHtml(tr('usage_rec_out', { n: formatTok(r.output_tokens) }))}</span>
          ${Number(r.cached_tokens || 0) > 0 ? `<span class="usage-rec-cache">${escapeHtml(tr('usage_rec_cache', { n: formatTok(r.cached_tokens) }))}</span>` : ''}
          <span class="usage-rec-time">${escapeHtml(formatLocalTime(r.timestamp))}</span>
        </div>
      </div>
    `).join('');
  }

  if ($('usageDaysPills')) {
    $('usageDaysPills').querySelectorAll('[data-days]').forEach((btn) => {
      btn.onclick = () => {
        const d = Number(btn.dataset.days || 7);
        $('usageDaysPills').querySelectorAll('[data-days]').forEach((b) => b.classList.toggle('active', b === btn));
        refreshUsage(d);
      };
    });
  }
  if ($('btnClearUsage')) {
    $('btnClearUsage').onclick = async () => {
      if (!confirm(tr('usage_clear_confirm'))) return;
      try {
        await api('/api/admin/usage/clear', { method: 'POST' });
        showToast(tr('usage_cleared'));
        await refreshUsage();
      } catch (err) {
        showToast(tr('usage_clear_failed', { msg: err.message }));
      }
    };
  }

  $('btnOverviewRefresh').onclick = refreshOverview;
  $('btnOverviewGoOAuth').onclick = () => { switchTab('accounts'); startOAuthFlow(''); };

  function tierLabel(sub) {
    const t = (sub && sub.tier) ? String(sub.tier).toLowerCase() : 'unknown';
    const map = {
      free: tr('tier_free'),
      plus: tr('tier_plus'),
      pro: tr('tier_pro'),
      ultra: tr('tier_ultra'),
      ultra_pro: tr('tier_ultra_pro'),
      unknown: tr('tier_unknown'),
    };
    return map[t] || t.toUpperCase();
  }

  function quotaSummary(q) {
    if (!q || q.status === 'unqueried') return tr('quota_unqueried');
    if (q.status === 'error') return tr('quota_error', { code: q.error_code || tr('quota_error_fallback') });
    if (Array.isArray(q.usage_rows) && q.usage_rows.length > 0) {
      const row = q.usage_rows[0];
      const pct = typeof row.provider_percent === 'number'
        ? tr('quota_used_pct', { pct: row.provider_percent.toFixed(1) })
        : tr('quota_synced');
      return `${row.label || tr('quota_usage_label')}: ${pct}`;
    }
    if (typeof q.remaining_percent === 'number') return tr('quota_rem_pct', { pct: q.remaining_percent.toFixed(1) });
    return q.status;
  }

  let quotaModalAccountId = null;

  function openQuotaDetailModal(acc) {
    if (!acc) return;
    quotaModalAccountId = acc.id;
    $('quotaModalTitle').textContent = acc.email || acc.id;
    $('quotaModalSub').textContent = tr('qm_sub', {
      id: acc.id,
      time: formatLocalTime(acc.quota?.updated_at || acc.updated_at),
    });
    $('quotaModalTier').textContent = tierLabel(acc.subscription);

    const q = acc.quota || {};
    const parts = [];

    const rows = Array.isArray(q.usage_rows) ? q.usage_rows : [];
    parts.push(`<div class="qm-section-title">${escapeHtml(tr('qm_sec_weekly'))}</div>`);
    if (rows.length === 0) {
      const rem = computeRemainingPercent(q);
      parts.push(`<div class="qm-row">
        <div class="qm-row-top"><strong>${escapeHtml(tr('qm_overall'))}</strong><strong>${rem !== null ? escapeHtml(tr('quota_rem_pct', { pct: rem.toFixed(1) })) : escapeHtml(quotaSummary(q))}</strong></div>
        <div class="qm-row-sub">${q.status === 'error' ? escapeHtml(tr('qm_err_code', { code: q.error_code || '-' })) : escapeHtml(tr('qm_click_refresh'))}</div>
      </div>`);
    } else {
      for (const row of rows) {
        const used = typeof row.provider_percent === 'number' ? row.provider_percent : null;
        const ratioMode = String(row.ratio_mode || '').toLowerCase();
        const rem = used !== null ? ((ratioMode.includes('remain') || ratioMode.includes('avail')) ? used : Math.max(0, 100 - used)) : null;
        const pctWidth = rem !== null ? Math.max(0, Math.min(100, rem)) : 0;
        const resetText = row.provider_timestamp ? tr('qm_reset_at', { time: formatLocalTime(row.provider_timestamp) }) : '';
        parts.push(`<div class="qm-row">
          <div class="qm-row-top">
            <strong>${escapeHtml(row.label || tr('qm_window_default'))}</strong>
            <strong>${rem !== null ? escapeHtml(tr('qm_rem_used', { rem: rem.toFixed(1), used: (100 - rem).toFixed(1) })) : escapeHtml(tr('quota_synced'))}</strong>
          </div>
          <div class="acc-bar-track"><div class="acc-bar-fill ${rem !== null && rem < 20 ? 'warn' : ''}" style="width:${pctWidth}%"></div></div>
          ${resetText ? `<div class="qm-row-sub">${escapeHtml(resetText)}</div>` : ''}
        </div>`);
      }
    }

    const budgets = Array.isArray(q.budgets) ? q.budgets : [];
    if (budgets.length > 0) {
      parts.push(`<div class="qm-section-title">${escapeHtml(tr('qm_sec_budgets'))}</div>`);
      for (const b of budgets) {
        const rem = typeof b.remaining_percent === 'number' ? tr('quota_rem_pct', { pct: b.remaining_percent.toFixed(1) }) : '-';
        const avail = (typeof b.available === 'number' && typeof b.max === 'number') ? `(${b.available} / ${b.max})` : '';
        parts.push(`<div class="qm-row">
          <div class="qm-row-top"><span>${escapeHtml(b.source_path || 'Budget')}</span><strong>${escapeHtml(rem)} ${escapeHtml(avail)}</strong></div>
          ${b.refill_at ? `<div class="qm-row-sub">${escapeHtml(tr('qm_refill_at', { time: formatLocalTime(b.refill_at) }))}</div>` : ''}
        </div>`);
      }
    }

    const ms = acc.model_states || {};
    const msEntries = Object.entries(ms);
    if (msEntries.length > 0) {
      parts.push(`<div class="qm-section-title">${escapeHtml(tr('qm_sec_models'))}</div>`);
      const stateLabel = (st) => st === 'verified' ? tr('qm_state_verified') : tr('qm_state_unverified');
      parts.push('<div class="qm-model-grid">' + msEntries.map(([mid, info]) => `
        <div class="qm-model-chip">
          <span>${escapeHtml(mid)}</span>
          <strong>${escapeHtml(stateLabel(info.state))}</strong>
        </div>
      `).join('') + '</div>');
    }

    $('quotaModalBody').innerHTML = parts.join('');
    if (!$('quotaDetailDialog').open) {
      $('quotaDetailDialog').showModal();
    }
  }

  $('btnCloseQuotaModal').onclick = () => $('quotaDetailDialog').close();
  $('btnQuotaModalRefresh').onclick = async () => {
    if (!quotaModalAccountId) return;
    const btn = $('btnQuotaModalRefresh');
    btn.disabled = true;
    btn.textContent = tr('acc_refreshing');
    try {
      await api('/api/console/accounts/' + encodeURIComponent(quotaModalAccountId) + '/refresh', { method: 'POST' });
      showToast(tr('qm_toast_refreshed'));
      await refreshOverview();
      const updated = (overview?.accounts || []).find((a) => a.id === quotaModalAccountId);
      if (updated) openQuotaDetailModal(updated);
    } catch (err) {
      showToast(tr('acc_toast_refresh_fail', { msg: err.message }));
    } finally {
      btn.disabled = false;
      btn.textContent = tr('qm_btn_refresh');
    }
  };

  function renderAccounts(accs) {
    if (selectedAccountId && !accs.some((a) => a.id === selectedAccountId)) selectedAccountId = null;
    if (!selectedAccountId && accs.length > 0) selectedAccountId = accs[0].id;

    const grid = $('accountGrid');
    grid.innerHTML = '';
    $('emptyAccounts').hidden = accs.length > 0;
    const runtimeMap = (overview && overview.runtime) || {};

    accs.forEach((acc) => {
      const card = document.createElement('article');
      card.className = 'acc-card' + (acc.id === selectedAccountId ? ' active' : '');
      const tier = (acc.subscription && acc.subscription.tier) || 'unknown';
      const tierClass = (tier === 'ultra' || tier === 'ultra_pro' || tier === 'pro') ? 'tier-pro' : 'tier-badge';
      const remPct = computeRemainingPercent(acc.quota);
      const remText = remPct !== null ? `${remPct.toFixed(1)}%` : tr('quota_unqueried');
      const remBarW = remPct !== null ? Math.max(2, Math.min(100, remPct)) : 0;

      const tokValid = acc.has_refresh && !acc.needs_reconnect;
      const tokText = acc.needs_reconnect ? tr('acc_tok_reauth') : (tokValid ? tr('acc_tok_ok') : tr('acc_tok_no_refresh'));
      const tokBarW = tokValid ? 100 : (acc.needs_reconnect ? 15 : 50);

      const rt = runtimeMap[acc.id] || {};
      const inFlight = Number(rt.in_flight || 0);
      const maxSlot = 2;
      const slotPct = Math.min(100, Math.round((inFlight / maxSlot) * 100));
      const reqCnt = Number(rt.requests || 0);
      const errCnt = Number(rt.failures || 0);

      const dotClass = acc.needs_reconnect ? 'err' : (acc.enabled ? '' : 'paused');
      const statusBadge = acc.needs_reconnect
        ? `<span class="pill tier-badge">${escapeHtml(tr('acc_status_reauth'))}</span>`
        : (acc.enabled ? `<span class="pill tier-pro">${escapeHtml(tr('acc_status_ready'))}</span>` : `<span class="pill">${escapeHtml(tr('acc_status_disabled'))}</span>`);
      const termsShort = (acc.terms && acc.terms.status === 'accepted') ? tr('acc_terms_ok') : tr('acc_terms_pending');

      card.innerHTML = `
        <div class="acc-top">
          <div class="acc-top-left">
            <span class="acc-dot ${dotClass}"></span>
            <h3 class="acc-email" title="${escapeHtml(acc.email || acc.id)}">${escapeHtml(acc.email || acc.id)}</h3>
          </div>
          <div class="acc-top-badges">
            <span class="pill ${tierClass}">${escapeHtml(tierLabel(acc.subscription))}</span>
            ${statusBadge}
          </div>
        </div>
        <div class="acc-body">
          <div class="acc-metrics-3">
            <div class="acc-metric">
              <div class="acc-metric-head"><span>${escapeHtml(tr('acc_metric_quota'))}</span><strong>${escapeHtml(remText)}</strong></div>
              <div class="acc-bar-track"><div class="acc-bar-fill ${remPct !== null && remPct < 20 ? 'warn' : ''}" style="width:${remBarW}%"></div></div>
            </div>
            <div class="acc-metric">
              <div class="acc-metric-head"><span>${escapeHtml(tr('acc_metric_token'))}</span><strong>${escapeHtml(tokText)}</strong></div>
              <div class="acc-bar-track"><div class="acc-bar-fill ${tokValid ? 'alt' : 'warn'}" style="width:${tokBarW}%"></div></div>
            </div>
            <div class="acc-metric">
              <div class="acc-metric-head"><span>${escapeHtml(tr('acc_metric_slots'))}</span><strong>${inFlight}/${maxSlot}</strong></div>
              <div class="acc-bar-track"><div class="acc-bar-fill" style="width:${slotPct}%"></div></div>
            </div>
          </div>

          <div class="acc-meta-line">
            <span>${escapeHtml(tr('acc_meta_label'))}<strong>${escapeHtml(acc.label || tr('acc_meta_unset'))}</strong> · ${escapeHtml(termsShort)}</span>
            <span>${escapeHtml(tr('acc_meta_reqs'))}<strong>${reqCnt}</strong> · ${escapeHtml(tr('acc_meta_errs'))}<strong>${errCnt}</strong></span>
          </div>

          <div class="acc-actions">
            <button class="btn-mini-accent" data-act="refresh" type="button">${escapeHtml(tr('acc_act_refresh'))}</button>
            <button class="btn-mini-outline" data-act="detail" type="button">${escapeHtml(tr('acc_act_detail'))}</button>
            <button class="btn-mini-outline" data-act="toggle" type="button">${escapeHtml(acc.enabled ? tr('acc_act_disable') : tr('acc_act_enable'))}</button>
            <button class="btn-mini-badge" data-act="delete" type="button">${escapeHtml(tr('acc_act_delete'))}</button>
          </div>
        </div>
        ${acc.needs_reconnect ? `<div class="acc-alert">${escapeHtml(tr('acc_alert_reauth'))}</div>` : ''}
      `;

      card.onclick = () => { selectedAccountId = acc.id; renderAccounts(accs); };

      card.querySelector('[data-act="refresh"]').onclick = async (e) => {
        e.stopPropagation();
        const btn = e.currentTarget;
        btn.disabled = true;
        btn.textContent = tr('acc_refreshing');
        try {
          await api('/api/console/accounts/' + encodeURIComponent(acc.id) + '/refresh', { method: 'POST' });
          showToast(tr('acc_toast_refreshed', { name: acc.email || acc.id }));
          await refreshOverview();
        } catch (err) {
          showToast(tr('acc_toast_refresh_fail', { msg: err.message }));
          btn.disabled = false;
          btn.textContent = tr('acc_act_refresh');
        }
      };

      card.querySelector('[data-act="detail"]').onclick = (e) => {
        e.stopPropagation();
        selectedAccountId = acc.id;
        openQuotaDetailModal(acc);
      };

      card.querySelector('[data-act="toggle"]').onclick = async (e) => {
        e.stopPropagation();
        try {
          await api('/api/console/accounts/' + encodeURIComponent(acc.id), {
            method: 'PATCH',
            body: JSON.stringify({ enabled: !acc.enabled }),
          });
          showToast(acc.enabled ? tr('acc_toast_disabled') : tr('acc_toast_enabled'));
          await refreshOverview();
        } catch (err) {
          showToast(tr('acc_toast_toggle_fail', { msg: err.message }));
        }
      };

      card.querySelector('[data-act="delete"]').onclick = async (e) => {
        e.stopPropagation();
        if (!confirm(tr('acc_confirm_delete', { name: acc.email || acc.id }))) return;
        try {
          await api('/api/console/accounts/' + encodeURIComponent(acc.id), { method: 'DELETE' });
          if (selectedAccountId === acc.id) selectedAccountId = null;
          showToast(tr('acc_toast_deleted'));
          await refreshOverview();
        } catch (err) {
          showToast(tr('delete_failed', { msg: err.message }));
        }
      };

      grid.appendChild(card);
    });

    const selected = accs.find((a) => a.id === selectedAccountId) || null;
    const panelEl = $('controlPanel');
    if (panelEl) {
      panelEl.classList.toggle('is-empty', !selected);
    }
    if (!selected) {
      $('panelTitle').textContent = tr('acc_panel_none');
      $('panelSub').textContent = tr('acc_panel_none_short');
      $('panelAccountControls').hidden = true;
      return;
    }
    $('panelAccountControls').hidden = false;
    $('panelTitle').textContent = selected.email || selected.id;
    $('panelSub').textContent = tr('acc_panel_sub', { id: selected.id, time: formatLocalTime(selected.updated_at) });
    $('panelTier').textContent = tierLabel(selected.subscription);
    $('panelTerms').textContent = (selected.terms && selected.terms.status === 'accepted')
      ? tr('acc_terms_accepted_ver', { ver: selected.terms.version || '-' })
      : (selected.terms?.status === 'pending' ? tr('acc_terms_wait') : tr('tier_unknown'));
    const selRem = computeRemainingPercent(selected.quota);
    $('panelQuota').textContent = selRem !== null
      ? tr('quota_rem_detail', { pct: selRem.toFixed(1), summary: quotaSummary(selected.quota) })
      : quotaSummary(selected.quota);
    $('editLabelInput').value = selected.label || '';
    $('btnToggleEnable').textContent = selected.enabled ? tr('acc_btn_disable_this') : tr('acc_btn_enable_this');
  }

  function renderCatalogStatus(st) {
    const el = $('catalogSyncMeta');
    if (!el) return;
    if (!st) {
      el.textContent = tr('mod_src_prefix') + tr('mod_src_builtin');
      return;
    }
    const sourceMap = {
      remote: tr('mod_src_remote'),
      cache: tr('mod_src_cache'),
      builtin: tr('mod_src_builtin'),
    };
    const parts = [tr('mod_src_prefix') + (sourceMap[st.source] || tr('mod_src_builtin'))];
    if (st.model_count) parts.push(tr('mod_src_count', { n: st.model_count }));
    if (st.last_sync_at) parts.push(tr('mod_src_sync_at', { time: st.last_sync_at }));
    else if (st.updated_at) parts.push(tr('mod_src_updated_at', { time: st.updated_at }));
    if (st.last_error) parts.push(tr('mod_src_err', { err: st.last_error }));
    el.textContent = parts.join(' · ');
  }

  // Strictly dynamic account-driven Models Tab (zero static models when no enabled accounts)
  function renderModels(models, settings) {
    renderCatalogStatus(overview?.catalog_status);
    const grid = $('modelGrid');
    const hasModels = Array.isArray(models) && models.length > 0;
    $('emptyModels').hidden = hasModels;
    $('aliasPanel').hidden = !hasModels;

    if (!hasModels) {
      grid.innerHTML = '';
      return;
    }

    const disabledSet = new Set(settings.disabled_models || []);
    const modelEfforts = settings.model_efforts || {};
    const effortOptions = [
      { value: '', label: tr('mod_effort_default') },
      { value: 'none', label: tr('mod_effort_none') },
      { value: 'low', label: tr('mod_effort_low') },
      { value: 'medium', label: tr('mod_effort_medium') },
      { value: 'high', label: tr('mod_effort_high') },
    ];
    grid.innerHTML = models.map((m) => {
      let effortHtml = '';
      if (!m.alias_of) {
        if (m.reasoning) {
          const curVal = m.configured_reasoning_effort || modelEfforts[m.id] || '';
          const opts = effortOptions.map((o) => `<option value="${o.value}"${curVal === o.value ? ' selected' : ''}>${escapeHtml(o.label)}</option>`).join('');
          effortHtml = `
            <div class="model-effort-row">
              <label class="model-effort-label" for="effort-${escapeHtml(m.id)}">${escapeHtml(tr('mod_effort_label'))}</label>
              <select class="model-effort-select" id="effort-${escapeHtml(m.id)}" data-effort-model="${escapeHtml(m.id)}">${opts}</select>
            </div>`;
        } else {
          effortHtml = `
            <div class="model-effort-row">
              <label class="model-effort-label">${escapeHtml(tr('mod_effort_label'))}</label>
              <select class="model-effort-select" disabled><option value="">${escapeHtml(tr('mod_effort_auto_locked'))}</option></select>
            </div>`;
        }
      } else {
        const effLabel = m.reasoning ? (m.default_reasoning_effort || 'high') : tr('mod_effort_auto');
        effortHtml = `<div class="key-meta">${escapeHtml(tr('mod_effort_active'))}<strong>${escapeHtml(effLabel)}</strong></div>`;
      }
      const tierReqText = I18N.translateTierReq(m.tier_requirement || '');
      return `
      <article class="model-card ${m.disabled ? 'is-disabled' : ''}">
        <div class="model-card-head">
          <span class="model-id">${escapeHtml(m.id)}</span>
          <div class="model-card-actions">
            <button class="btn-mini-accent" data-copy-model="${escapeHtml(m.id)}" type="button">${escapeHtml(tr('mod_copy_id'))}</button>
            ${!m.alias_of ? `<button class="btn-mini-outline" data-toggle-model="${escapeHtml(m.id)}" type="button">${escapeHtml(m.disabled ? tr('acc_act_enable') : tr('acc_act_disable'))}</button>` : ''}
          </div>
        </div>
        <div class="pill-row">
          <span class="pill tier-dark">${escapeHtml(tr('mod_ctx_suffix', { n: Math.round((m.context_window || 128000) / 1000) }))}</span>
          <span class="pill tier-pro">${escapeHtml(tr('mod_eligible', { n: m.eligible_accounts }))}</span>
          ${m.reasoning ? `<span class="pill">${escapeHtml(tr('mod_reasoning'))}</span>` : `<span class="pill">${escapeHtml(tr('mod_smart'))}</span>`}
          ${Array.isArray(m.aliases) && m.aliases.length > 0 ? `<span class="pill">${escapeHtml(tr('mod_compat', { list: m.aliases.join(', ') }))}</span>` : ''}
          ${m.alias_of ? `<span class="pill tier-badge">${escapeHtml(tr('mod_alias_to', { target: m.alias_of }))}</span>` : ''}
          ${m.disabled ? `<span class="pill tier-badge">${escapeHtml(tr('mod_disabled_pill'))}</span>` : ''}
        </div>
        <div class="key-meta">${escapeHtml(tr('mod_tier_req', { req: tierReqText }))}</div>
        ${effortHtml}
      </article>
      `;
    }).join('');

    grid.querySelectorAll('[data-copy-model]').forEach((b) => {
      b.onclick = () => copyText(b.dataset.copyModel, tr('mod_toast_copied', { id: b.dataset.copyModel }));
    });
    grid.querySelectorAll('[data-toggle-model]').forEach((b) => {
      b.onclick = async () => {
        const id = b.dataset.toggleModel;
        const next = new Set(disabledSet);
        if (next.has(id)) next.delete(id); else next.add(id);
        try {
          await api('/api/console/models/rules', {
            method: 'PATCH',
            body: JSON.stringify({ disabled_models: Array.from(next) }),
          });
          showToast(next.has(id) ? tr('mod_toast_disabled', { id }) : tr('mod_toast_enabled', { id }));
          await refreshOverview();
        } catch (err) { showToast(tr('mod_toast_rule_fail', { msg: err.message })); }
      };
    });
    grid.querySelectorAll('[data-effort-model]').forEach((sel) => {
      sel.onchange = async () => {
        const id = sel.dataset.effortModel;
        const val = sel.value;
        const next = Object.assign({}, overview?.settings?.model_efforts || {});
        if (!val) {
          delete next[id];
        } else {
          next[id] = val;
        }
        sel.disabled = true;
        try {
          await api('/api/console/models/rules', {
            method: 'PATCH',
            body: JSON.stringify({ model_efforts: next }),
          });
          showToast(tr('mod_toast_effort_saved', { id, val: val || tr('mod_effort_default') }));
          await refreshOverview();
        } catch (err) {
          showToast(tr('mod_toast_effort_fail', { msg: err.message }));
          sel.disabled = false;
        }
      };
    });

    const baseModels = models.filter((m) => !m.alias_of);
    const aliasSelect = $('aliasToSelect');
    if (aliasSelect && baseModels.length > 0) {
      const prevVal = aliasSelect.value;
      aliasSelect.innerHTML = baseModels.map((m) => `<option value="${escapeHtml(m.id)}">→ ${escapeHtml(m.id)}</option>`).join('');
      if (baseModels.some((m) => m.id === prevVal)) {
        aliasSelect.value = prevVal;
      }
    }
    const testSelect = $('testModelSelect');
    if (testSelect && baseModels.length > 0) {
      const prevTest = testSelect.value;
      testSelect.innerHTML = baseModels.map((m) => {
        const label = (I18N.getLang() === 'en' || !m.name || m.name === m.id) ? m.id : `${m.id}（${m.name}）`;
        return `<option value="${escapeHtml(m.id)}">${escapeHtml(label)}</option>`;
      }).join('');
      if (baseModels.some((m) => m.id === prevTest)) {
        testSelect.value = prevTest;
      }
    }

    const aliases = settings.model_aliases || {};
    const entries = Object.entries(aliases);
    const listEl = $('aliasList');
    if (entries.length === 0) {
      listEl.innerHTML = `<span class="key-meta">${escapeHtml(tr('mod_alias_empty'))}</span>`;
    } else {
      listEl.innerHTML = entries.map(([from, to]) => `
        <span class="alias-chip">
          <strong>${escapeHtml(from)}</strong> → ${escapeHtml(to)}
          <button data-del-alias="${escapeHtml(from)}" type="button" title="${escapeHtml(tr('mod_alias_del_title'))}">×</button>
        </span>
      `).join('');
      listEl.querySelectorAll('[data-del-alias]').forEach((btn) => {
        btn.onclick = async () => {
          const next = Object.assign({}, aliases);
          delete next[btn.dataset.delAlias];
          try {
            await api('/api/console/models/rules', {
              method: 'PATCH',
              body: JSON.stringify({ model_aliases: next }),
            });
            showToast(tr('mod_alias_deleted', { name: btn.dataset.delAlias }));
            await refreshOverview();
          } catch (err) { showToast(tr('delete_failed', { msg: err.message })); }
        };
      });
    }
  }

  $('btnModelsGoAccounts').onclick = () => switchTab('accounts');
  const syncModelsBtn = $('btnSyncModels');
  if (syncModelsBtn) {
    syncModelsBtn.onclick = async () => {
      syncModelsBtn.disabled = true;
      showToast(tr('mod_toast_syncing'));
      try {
        const res = await api('/api/admin/models/sync', { method: 'POST' });
        if (res.catalog_status) renderCatalogStatus(res.catalog_status);
        if (res.ok) {
          showToast(tr('mod_toast_sync_ok', { n: res.catalog_status?.model_count || (res.models || []).length }));
        } else {
          showToast(tr('mod_toast_sync_fail', { err: res.error || tr('mod_toast_sync_net_err') }));
        }
        await refreshOverview();
      } catch (err) {
        showToast(tr('mod_toast_sync_req_fail', { msg: err.message }));
      } finally {
        syncModelsBtn.disabled = false;
      }
    };
  }
  $('btnRefreshModels').onclick = async () => {
    showToast(tr('mod_toast_refreshing'));
    try {
      const res = await api('/api/console/models/refresh', { method: 'POST' });
      showToast(tr('mod_toast_refresh_done', { n: (res.models || []).length }));
      await refreshOverview();
    } catch (err) { showToast(tr('refresh_failed', { msg: err.message })); }
  };

  $('btnAddAlias').onclick = async () => {
    const from = $('aliasFromInput').value.trim();
    const to = $('aliasToSelect').value;
    if (!from) { showToast(tr('mod_alias_need_name')); return; }
    const next = Object.assign({}, overview?.settings?.model_aliases || {});
    next[from] = to;
    try {
      await api('/api/console/models/rules', {
        method: 'PATCH',
        body: JSON.stringify({ model_aliases: next }),
      });
      $('aliasFromInput').value = '';
      showToast(tr('mod_alias_added', { from, to }));
      await refreshOverview();
    } catch (err) { showToast(tr('mod_alias_add_fail', { msg: err.message })); }
  };

  function renderKeys(keys) {
    const list = $('keysList');
    list.innerHTML = '';
    if (keys.length === 0) {
      list.innerHTML = `<div class="key-card"><div class="key-prefix">${escapeHtml(tr('key_empty_title'))}</div><div class="key-meta">${escapeHtml(tr('key_empty_desc'))}</div></div>`;
      return;
    }
    for (const k of keys) {
      const el = document.createElement('div');
      el.className = 'key-card' + (k.revoked ? ' revoked' : '');
      const createdFmt = formatLocalTime(k.created_at);
      const lastUsedFmt = k.last_used_at ? formatLocalTime(k.last_used_at) : tr('key_never_used');
      el.innerHTML = `
        <div class="key-head">
          <strong>${escapeHtml(k.name)}</strong>
          <span class="pill ${k.revoked ? 'tier-badge' : 'tier-pro'}">${escapeHtml(k.revoked ? tr('key_status_revoked') : tr('key_status_active'))}</span>
        </div>
        <div class="key-prefix">${escapeHtml(k.prefix)}</div>
        <div class="key-meta">${escapeHtml(tr('key_created', { time: createdFmt }))}</div>
        <div class="key-meta">${escapeHtml(tr('key_last_used', { time: lastUsedFmt }))}</div>
        <div class="key-actions">
          <button class="btn-mini-accent" data-copy-key="${escapeHtml(k.id)}" type="button">${escapeHtml(tr('key_btn_copy'))}</button>
          <button class="btn-mini-outline" data-rename="${escapeHtml(k.id)}" type="button">${escapeHtml(tr('key_btn_rename'))}</button>
          <button class="btn-mini-outline" data-toggle="${escapeHtml(k.id)}" type="button">${escapeHtml(k.revoked ? tr('key_btn_reenable') : tr('key_btn_disable'))}</button>
          <button class="btn-mini-badge" data-del="${escapeHtml(k.id)}" type="button">${escapeHtml(tr('key_btn_delete'))}</button>
        </div>
      `;
      el.querySelector('[data-copy-key]').onclick = () => {
        if (k.secret) {
          copyText(k.secret, tr('key_toast_copied'));
        } else {
          showToast(tr('key_toast_no_secret'));
        }
      };
      el.querySelector('[data-rename]').onclick = async () => {
        const nextName = prompt(tr('key_prompt_rename'), k.name);
        if (!nextName || nextName.trim() === k.name) return;
        try {
          await api('/api/console/keys/' + encodeURIComponent(k.id), {
            method: 'PATCH',
            body: JSON.stringify({ name: nextName.trim() }),
          });
          showToast(tr('key_toast_renamed'));
          await refreshOverview();
        } catch (err) { showToast(tr('key_toast_rename_fail', { msg: err.message })); }
      };
      el.querySelector('[data-toggle]').onclick = async () => {
        try {
          await api('/api/console/keys/' + encodeURIComponent(k.id), {
            method: 'PATCH',
            body: JSON.stringify({ enabled: Boolean(k.revoked) }),
          });
          showToast(k.revoked ? tr('key_toast_enabled') : tr('key_toast_disabled'));
          await refreshOverview();
        } catch (err) { showToast(tr('op_failed', { msg: err.message })); }
      };
      el.querySelector('[data-del]').onclick = async () => {
        if (!confirm(tr('key_confirm_delete', { name: k.name }))) return;
        try {
          await api('/api/console/keys/' + encodeURIComponent(k.id), { method: 'DELETE' });
          showToast(tr('key_toast_deleted'));
          await refreshOverview();
        } catch (err) { showToast(tr('delete_failed', { msg: err.message })); }
      };
      list.appendChild(el);
    }
  }

  function renderSettings(s) {
    $('setPrefixCache').checked = Boolean(s.prefix_cache_enabled);
    $('setMaxConc').value = s.max_concurrent ?? 12;
    $('setQueueWait').value = Math.round((s.queue_wait_ms ?? 0) / 1000);
    $('setQueuePending').value = s.queue_max_pending ?? 16;
    $('setBackoff').value = s.downgrade_backoff_retries ?? 0;
    $('setPostTextIdleGrace').value = Math.round((s.post_text_idle_grace_ms ?? 30000) / 1000);
    $('setMaxImages').value = s.max_request_images ?? 24;
    $('setLogLevel').value = s.log_level || 'info';
    $('setProxy').value = s.outbound_proxy || '';
    const pc = overview.prefix_cache || {};
    const savedKB = Math.round((pc.saved_wire_bytes || 0) / 1024);
    $('cacheStatsNote').textContent = tr('set_cache_stats', {
      hits: pc.hits || 0,
      entries: pc.entries || 0,
      max: pc.max_entries || 160,
      kb: savedKB,
    });
  }

  // Logs Tab
  async function refreshLogs() {
    try {
      const q = encodeURIComponent($('logSearchInput').value.trim());
      const res = await api(`/api/console/logs?level=${encodeURIComponent(logLevelFilter)}&q=${q}&limit=250`);
      const entries = res.entries || [];
      const term = $('logTerminal');
      if (entries.length === 0) {
        term.innerHTML = `<div style="opacity:0.7">${escapeHtml(tr('log_empty'))}</div>`;
        return;
      }
      term.innerHTML = entries.map((e) => `
        <div class="log-line">
          <span>${escapeHtml(e.time)}</span>
          <span class="log-lvl log-lvl-${escapeHtml(e.level)}">[${escapeHtml(e.level)}]</span>
          <span class="log-mod">[${escapeHtml(e.module)}]</span>
          <span class="log-msg">${escapeHtml(e.message)}</span>
        </div>
      `).join('');
      term.scrollTop = term.scrollHeight;
    } catch (err) {
      if (err.status === 401) checkAuth();
    }
  }

  document.querySelectorAll('.lvl-btn').forEach((btn) => {
    btn.onclick = () => {
      logLevelFilter = btn.dataset.level;
      document.querySelectorAll('.lvl-btn').forEach((b) => b.classList.toggle('active', b === btn));
      refreshLogs();
    };
  });
  $('logSearchInput').oninput = () => refreshLogs();
  $('btnRefreshLogs').onclick = () => refreshLogs();
  $('btnClearLogs').onclick = async () => {
    try {
      await api('/api/console/logs', { method: 'DELETE' });
      showToast(tr('log_cleared'));
      await refreshLogs();
    } catch (err) { showToast(tr('usage_clear_failed', { msg: err.message })); }
  };

  // Account Actions
  $('btnRefreshAllAccounts').onclick = async () => {
    const btn = $('btnRefreshAllAccounts');
    btn.disabled = true;
    btn.textContent = tr('acc_refreshing');
    showToast(tr('acc_toast_refresh_all_start'));
    try {
      const res = await api('/api/console/accounts/refresh-all', { method: 'POST' });
      showToast(tr('acc_toast_refresh_all_done', { ok: res.success, total: res.total }));
      await refreshOverview();
    } catch (err) {
      showToast(tr('acc_toast_refresh_all_fail', { msg: err.message }));
    } finally {
      btn.disabled = false;
      btn.textContent = tr('acc_btn_refresh_all');
    }
  };

  $('btnSaveLabel').onclick = async () => {
    if (!selectedAccountId) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId), {
        method: 'PATCH',
        body: JSON.stringify({ label: $('editLabelInput').value }),
      });
      showToast(tr('acc_toast_label_saved'));
      await refreshOverview();
    } catch (err) { showToast(tr('save_failed', { msg: err.message })); }
  };

  $('btnToggleEnable').onclick = async () => {
    const acc = (overview?.accounts || []).find((a) => a.id === selectedAccountId);
    if (!acc) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(acc.id), {
        method: 'PATCH',
        body: JSON.stringify({ enabled: !acc.enabled }),
      });
      showToast(acc.enabled ? tr('acc_toast_paused') : tr('acc_toast_enabled'));
      await refreshOverview();
    } catch (err) { showToast(tr('acc_toast_toggle_fail', { msg: err.message })); }
  };

  $('btnRefreshAccount').onclick = async () => {
    if (!selectedAccountId) return;
    showToast(tr('acc_toast_probe_start'));
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId) + '/refresh', { method: 'POST' });
      showToast(tr('acc_toast_probe_done'));
      await refreshOverview();
    } catch (err) { showToast(tr('acc_toast_probe_fail', { msg: err.message })); }
  };

  $('btnAcceptTerms').onclick = async () => {
    if (!selectedAccountId) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId) + '/terms', { method: 'POST' });
      showToast(tr('acc_toast_terms_ok'));
      await refreshOverview();
    } catch (err) { showToast(tr('acc_toast_terms_fail', { msg: err.message })); }
  };

  $('btnRunTest').onclick = async () => {
    if (!selectedAccountId) return;
    const out = $('testOutput');
    out.hidden = false;
    out.textContent = tr('acc_test_sending');
    try {
      const res = await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId) + '/test', {
        method: 'POST',
        body: JSON.stringify({
          model: $('testModelSelect').value,
          prompt: $('testPromptInput').value || 'Reply with OK.',
        }),
      });
      out.textContent = `[${res.model}] ${res.text}`;
      await refreshOverview();
    } catch (err) {
      out.textContent = `FAILED (${err.code}): ${err.message}`;
    }
  };

  $('btnDeleteAccount').onclick = async () => {
    if (!selectedAccountId) return;
    if (!confirm(tr('acc_confirm_delete_this'))) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId), { method: 'DELETE' });
      selectedAccountId = null;
      showToast(tr('acc_toast_deleted'));
      await refreshOverview();
    } catch (err) { showToast(tr('delete_failed', { msg: err.message })); }
  };

  // API Key Ticket
  $('btnCreateKey').onclick = async () => {
    try {
      const data = await api('/api/console/keys', {
        method: 'POST',
        body: JSON.stringify({ name: $('newKeyName').value.trim() || tr('key_default_name') }),
      });
      $('newKeyName').value = '';
      $('keyTicketMeta').textContent = tr('key_dlg_meta', { name: data.key.name });
      $('keyTicketValue').textContent = data.plaintext;
      $('keyTicketDialog').showModal();
      await refreshOverview();
    } catch (err) { showToast(tr('key_toast_create_fail', { msg: err.message })); }
  };
  $('btnCopyKey').onclick = () => copyText($('keyTicketValue').textContent, tr('key_toast_api_copied'));
  $('btnCopyKeySnippet').onclick = () => {
    const base = window.location.origin;
    copyText(`set ANTHROPIC_BASE_URL=${base}\nset ANTHROPIC_AUTH_TOKEN=${$('keyTicketValue').textContent}\nset ANTHROPIC_MODEL=gemini-neon`, tr('key_toast_claude_copied'));
  };
  $('btnCloseKeyTicket').onclick = () => $('keyTicketDialog').close();
  if ($('btnKeyDialogX')) $('btnKeyDialogX').onclick = () => $('keyTicketDialog').close();
  if ($('btnQuotaDialogX')) $('btnQuotaDialogX').onclick = () => $('quotaDetailDialog').close();

  // Settings Save + Proxy Test + Change Password + Updates
  let latestUpdateStatus = null;
  let autoPromptedUpdateVer = '';

  function openExternalLink(url) {
    if (!url || url === '#') return;
    if (window.RobinAndroid && typeof window.RobinAndroid.openExternalUrl === 'function') {
      window.RobinAndroid.openExternalUrl(url);
      return;
    }
    window.open(url, '_blank', 'noopener,noreferrer');
  }

  function renderUpdateStatus(st, allowAutoPopup = false) {
    if (!st) return;
    latestUpdateStatus = st;
    if ($('setCurrentVersion') && st.current_version) {
      $('setCurrentVersion').textContent = st.current_version;
    }
    const hasUpd = Boolean(st.has_update && st.latest_version);
    const navBadge = $('navUpdateBadge');
    const mobBanner = $('mobileUpdateBanner');
    const openBtn = $('btnOpenUpdateModal');
    const metaEl = $('updateCheckMeta');

    if (navBadge) {
      navBadge.hidden = !hasUpd;
      if (hasUpd) navBadge.textContent = tr('nav_update_badge_ver', { ver: st.latest_version });
    }
    if (mobBanner) {
      mobBanner.hidden = !hasUpd;
      if (hasUpd && $('mobileUpdateText')) {
        $('mobileUpdateText').textContent = tr('mob_upd_ver', {
          latest: st.latest_version,
          cur: st.current_version || 'v1.4.0',
        });
      }
    }
    if (openBtn) {
      openBtn.hidden = !hasUpd;
      if (hasUpd) openBtn.textContent = tr('set_upd_btn_view_ver', { ver: st.latest_version });
    }
    if (metaEl) {
      if (!st.enabled) {
        metaEl.textContent = tr('set_upd_disabled');
      } else if (hasUpd) {
        metaEl.textContent = tr('set_upd_found', { ver: st.latest_version });
      } else if (st.last_error) {
        metaEl.textContent = tr('set_upd_failed', { err: st.last_error });
      } else if (st.checked_at) {
        metaEl.textContent = tr('set_upd_latest', { time: formatLocalTime(st.checked_at) });
      } else {
        metaEl.textContent = tr('set_upd_checking_bg');
      }
    }

    if (allowAutoPopup && hasUpd && autoPromptedUpdateVer !== st.latest_version) {
      if (!document.querySelector('dialog[open]')) {
        autoPromptedUpdateVer = st.latest_version;
        openUpdateModal(st);
      }
    }
  }

  function openUpdateModal(st) {
    const data = st || latestUpdateStatus;
    if (!data) return;
    $('updateModalTitle').textContent = data.has_update
      ? tr('upd_dlg_title_ver', { ver: data.latest_version })
      : tr('upd_dlg_title_latest');
    $('updateCurVer').textContent = data.current_version || 'v1.4.0';
    $('updateLatestVer').textContent = data.latest_version || data.current_version || 'v1.4.0';
    const pubText = data.published_at ? tr('upd_dlg_pub', { time: formatLocalTime(data.published_at) }) : '';
    const titleText = data.release_name ? `${data.release_name}` : '';
    $('updateReleaseMeta').textContent = [titleText, pubText].filter(Boolean).join(' · ') || (data.repo || '');
    $('updateReleaseNotes').textContent = (data.release_notes && data.release_notes.trim())
      ? data.release_notes.trim()
      : tr('upd_dlg_notes_fallback');
    const dlBtn = $('btnUpdateDownload');
    dlBtn.onclick = () => openExternalLink(data.release_url || data.repo_url || 'https://github.com/VVVVVVVILK/Robin2API/releases');
    if (!$('updateDialog').open) {
      $('updateDialog').showModal();
    }
  }

  async function fetchUpdateStatus(allowAutoPopup = false) {
    try {
      const st = await api('/api/admin/update');
      renderUpdateStatus(st, allowAutoPopup);
    } catch {
      // silently ignore
    }
  }

  if ($('navUpdateBadge')) $('navUpdateBadge').onclick = () => openUpdateModal();
  if ($('btnMobileUpdateView')) $('btnMobileUpdateView').onclick = () => openUpdateModal();
  if ($('btnOpenUpdateModal')) $('btnOpenUpdateModal').onclick = () => openUpdateModal();
  if ($('btnCloseUpdateModal')) $('btnCloseUpdateModal').onclick = () => $('updateDialog').close();
  if ($('btnUpdateDialogX')) $('btnUpdateDialogX').onclick = () => $('updateDialog').close();
  if ($('btnCheckUpdate')) {
    $('btnCheckUpdate').onclick = async () => {
      const btn = $('btnCheckUpdate');
      btn.disabled = true;
      btn.textContent = tr('set_upd_btn_checking');
      try {
        const st = await api('/api/admin/update/check', { method: 'POST' });
        renderUpdateStatus(st);
        if (st.has_update) {
          openUpdateModal(st);
        } else if (st.throttled) {
          showToast(tr('set_upd_toast_throttled'));
        } else if (!st.enabled) {
          showToast(tr('set_upd_toast_disabled'));
        } else if (st.last_error || !st.checked_at) {
          showToast(tr('set_upd_toast_fail', { err: st.last_error || tr('set_upd_toast_cant_connect') }));
        } else {
          showToast(tr('set_upd_toast_latest', { ver: st.current_version }));
        }
      } catch (err) {
        showToast(tr('set_upd_toast_fail', { err: err.message }));
      } finally {
        btn.disabled = false;
        btn.textContent = tr('set_upd_btn_check');
      }
    };
  }

  $('btnSaveSettings').onclick = async () => {
    try {
      await api('/api/console/settings', {
        method: 'PATCH',
        body: JSON.stringify({
          prefix_cache_enabled: $('setPrefixCache').checked,
          max_concurrent: Number($('setMaxConc').value),
          queue_wait_ms: Math.round(Number($('setQueueWait').value) * 1000),
          queue_max_pending: Number($('setQueuePending').value),
          downgrade_backoff_retries: Number($('setBackoff').value),
          post_text_idle_grace_ms: Math.round(Number($('setPostTextIdleGrace').value) * 1000),
          max_request_images: Number($('setMaxImages').value),
          log_level: $('setLogLevel').value,
          outbound_proxy: $('setProxy').value,
        }),
      });
      const toast = $('settingsToast');
      toast.textContent = tr('set_saved_toast');
      toast.hidden = false;
      setTimeout(() => { toast.hidden = true; }, 3000);
      await refreshOverview();
    } catch (err) { showToast(tr('save_failed', { msg: err.message })); }
  };

  $('btnTestProxy').onclick = async () => {
    const resEl = $('proxyTestResult');
    resEl.textContent = tr('set_proxy_testing');
    try {
      const res = await api('/api/console/proxy/test', {
        method: 'POST',
        body: JSON.stringify({ proxy_url: $('setProxy').value.trim() }),
      });
      if (res.ok) {
        resEl.textContent = tr('set_proxy_ok', { status: res.http_status, ms: res.latency_ms });
      } else {
        resEl.textContent = tr('set_proxy_fail', { ms: res.latency_ms, err: res.error });
      }
    } catch (err) {
      resEl.textContent = tr('set_proxy_err', { msg: err.message });
    }
  };

  $('changePwForm').onsubmit = async (e) => {
    e.preventDefault();
    const cur = $('curPwInput').value;
    const np = $('newPwInput').value;
    const cf = $('confirmPwInput').value;
    if (np !== cf) { showToast(tr('set_pw_mismatch')); return; }
    try {
      const res = await api('/api/console/auth/password', {
        method: 'POST',
        body: JSON.stringify({ current_password: cur, new_password: np }),
      });
      if (res && res.csrf_token) {
        csrfToken = res.csrf_token;
      }
      $('curPwInput').value = '';
      $('newPwInput').value = '';
      $('confirmPwInput').value = '';
      showToast(tr('set_pw_updated'));
    } catch (err) { showToast(tr('set_pw_fail', { msg: err.message })); }
  };

  // Built-in Cloudflare Tunnel UI
  function tunnelStateLabel(state) {
    switch (state) {
      case 'starting': return tr('tun_state_starting');
      case 'connected': return tr('tun_state_connected');
      case 'reconnecting': return tr('tun_state_reconnecting');
      case 'error': return tr('tun_state_error');
      default: return tr('tun_state_stopped');
    }
  }

  function syncTunnelModeVisibility() {
    const modeSel = $('setTunnelMode');
    const tokField = $('tunTokenField');
    if (modeSel && tokField) {
      tokField.hidden = modeSel.value !== 'named';
    }
  }

  function ensureTunnelPolling(st) {
    const needPoll = Boolean(st && st.running && (st.state === 'starting' || st.state === 'reconnecting'));
    if (needPoll && !tunnelPollTimer) {
      tunnelPollTimer = setInterval(async () => {
        try {
          const fresh = await api('/api/admin/tunnel');
          renderTunnelStatus(fresh);
        } catch {
          clearInterval(tunnelPollTimer);
          tunnelPollTimer = null;
        }
      }, 2500);
    } else if (!needPoll && tunnelPollTimer) {
      clearInterval(tunnelPollTimer);
      tunnelPollTimer = null;
    }
  }

  function renderTunnelStatus(st) {
    if (!st) return;
    lastTunnelStatus = st;
    ensureTunnelPolling(st);

    const running = Boolean(st.running);
    const mode = st.mode === 'named' ? 'named' : 'quick';
    const pubUrl = st.public_url || '';
    const stateText = tunnelStateLabel(st.state);
    const stateClass = st.state === 'connected' ? 'pill tier-pro' : (st.state === 'error' || st.state === 'reconnecting' ? 'pill tier-badge' : 'pill');

    // Settings card
    const pill = $('tunStatePill');
    if (pill) {
      pill.className = stateClass;
      pill.textContent = st.edge_location && st.state === 'connected' ? `${stateText} · ${st.edge_location}` : stateText;
    }
    if ($('btnTunnelStart')) $('btnTunnelStart').hidden = running;
    if ($('btnTunnelStop')) $('btnTunnelStop').hidden = !running;
    if ($('btnTunnelRegen')) $('btnTunnelRegen').hidden = !(running && mode === 'quick');

    const urlBox = $('tunUrlBox');
    if (urlBox) {
      urlBox.hidden = !pubUrl;
      if (pubUrl && $('tunPublicUrl')) {
        $('tunPublicUrl').textContent = pubUrl;
        $('tunPublicUrl').title = pubUrl;
      }
    }

    const modeSel = $('setTunnelMode');
    if (modeSel && document.activeElement !== modeSel) {
      modeSel.value = mode;
    }
    syncTunnelModeVisibility();

    const allowEl = $('setTunnelAllowAdmin');
    if (allowEl && document.activeElement !== allowEl) {
      allowEl.checked = Boolean(st.allow_admin);
    }

    const tokHint = $('tunTokenHint');
    if (tokHint) {
      tokHint.textContent = st.has_token
        ? tr('tun_token_saved', { masked: st.token_masked || '***' })
        : tr('tun_token_none');
    }

    const metaLines = [];
    if (st.state === 'connected') {
      metaLines.push(tr('tun_meta_connected', { colo: st.edge_location || '-', time: st.connected_at || '-' }));
      if (mode === 'named' && !pubUrl) {
        metaLines.push(tr('tun_meta_named_hint'));
      }
    } else if (st.state === 'starting') {
      metaLines.push(tr('tun_meta_waiting'));
    }
    if (st.last_error) {
      metaLines.push(tr('tun_meta_err', { err: st.last_error }));
    }
    if ($('tunStatusMeta')) {
      $('tunStatusMeta').textContent = metaLines.join(' · ');
    }

    // Overview card (shown only while tunnel is running)
    const ovCard = $('ovTunnelCard');
    if (ovCard) {
      ovCard.hidden = !running;
      if (running) {
        if ($('ovTunnelStatePill')) {
          $('ovTunnelStatePill').className = stateClass;
          $('ovTunnelStatePill').textContent = st.edge_location && st.state === 'connected' ? `${stateText} · ${st.edge_location}` : stateText;
        }
        if ($('ovTunnelModePill')) {
          $('ovTunnelModePill').textContent = mode === 'named' ? tr('tun_mode_named_short') : tr('tun_mode_quick_short');
        }
        if ($('ovTunnelUrl')) {
          $('ovTunnelUrl').textContent = pubUrl || tr('tun_meta_waiting');
        }
        if ($('btnOvCopyTunUrl')) $('btnOvCopyTunUrl').disabled = !pubUrl;
        if ($('btnOvCopyTunV1')) $('btnOvCopyTunV1').disabled = !pubUrl;
        if ($('ovTunnelMeta')) $('ovTunnelMeta').textContent = metaLines.join(' · ');
      }
    }
  }

  if ($('setTunnelMode')) $('setTunnelMode').onchange = syncTunnelModeVisibility;
  if ($('btnOvTunnelManage')) $('btnOvTunnelManage').onclick = () => switchTab('settings');

  const copyPubUrl = () => {
    const u = lastTunnelStatus?.public_url;
    if (u) copyText(u, tr('tun_toast_copied_url'));
  };
  const copyPubV1 = () => {
    const u = lastTunnelStatus?.public_url;
    if (u) copyText(u.replace(/\/+$/, '') + '/v1', tr('tun_toast_copied_v1'));
  };
  const copyPubAnth = () => {
    const u = lastTunnelStatus?.public_url;
    if (u) copyText(u.replace(/\/+$/, ''), tr('tun_toast_copied_anth'));
  };
  if ($('btnTunCopyUrl')) $('btnTunCopyUrl').onclick = copyPubUrl;
  if ($('btnTunCopyV1')) $('btnTunCopyV1').onclick = copyPubV1;
  if ($('btnTunCopyAnth')) $('btnTunCopyAnth').onclick = copyPubAnth;
  if ($('btnOvCopyTunUrl')) $('btnOvCopyTunUrl').onclick = copyPubUrl;
  if ($('btnOvCopyTunV1')) $('btnOvCopyTunV1').onclick = copyPubV1;

  if ($('btnTunnelStart')) {
    $('btnTunnelStart').onclick = async () => {
      const btn = $('btnTunnelStart');
      btn.disabled = true;
      try {
        const mode = $('setTunnelMode') ? $('setTunnelMode').value : 'quick';
        const token = $('setTunnelToken') ? $('setTunnelToken').value.trim() : '';
        const allowAdmin = $('setTunnelAllowAdmin') ? $('setTunnelAllowAdmin').checked : false;
        const st = await api('/api/admin/tunnel/start', {
          method: 'POST',
          body: JSON.stringify({ mode, token, allow_admin: allowAdmin }),
        });
        if ($('setTunnelToken')) $('setTunnelToken').value = '';
        renderTunnelStatus(st);
        showToast(tr('tun_toast_started'));
      } catch (err) {
        showToast(tr('tun_toast_start_fail', { msg: err.message }));
      } finally {
        btn.disabled = false;
      }
    };
  }

  if ($('btnTunnelStop')) {
    $('btnTunnelStop').onclick = async () => {
      const btn = $('btnTunnelStop');
      btn.disabled = true;
      try {
        const st = await api('/api/admin/tunnel/stop', { method: 'POST' });
        renderTunnelStatus(st);
        showToast(tr('tun_toast_stopped'));
      } catch (err) {
        showToast(tr('tun_toast_stop_fail', { msg: err.message }));
      } finally {
        btn.disabled = false;
      }
    };
  }

  if ($('btnTunnelRegen')) {
    $('btnTunnelRegen').onclick = async () => {
      const btn = $('btnTunnelRegen');
      btn.disabled = true;
      try {
        const st = await api('/api/admin/tunnel/regenerate', { method: 'POST' });
        renderTunnelStatus(st);
        showToast(tr('tun_toast_regen'));
      } catch (err) {
        showToast(tr('tun_toast_start_fail', { msg: err.message }));
      } finally {
        btn.disabled = false;
      }
    };
  }

  if ($('btnTunnelSaveConfig')) {
    $('btnTunnelSaveConfig').onclick = async () => {
      const btn = $('btnTunnelSaveConfig');
      btn.disabled = true;
      try {
        const mode = $('setTunnelMode') ? $('setTunnelMode').value : 'quick';
        const token = $('setTunnelToken') ? $('setTunnelToken').value.trim() : '';
        const allowAdmin = $('setTunnelAllowAdmin') ? $('setTunnelAllowAdmin').checked : false;
        const payload = { mode, allow_admin: allowAdmin };
        if (token) payload.token = token;
        const st = await api('/api/admin/tunnel/config', {
          method: 'PATCH',
          body: JSON.stringify(payload),
        });
        if ($('setTunnelToken')) $('setTunnelToken').value = '';
        renderTunnelStatus(st);
        showToast(tr('tun_toast_cfg_saved'));
      } catch (err) {
        showToast(tr('tun_toast_cfg_fail', { msg: err.message }));
      } finally {
        btn.disabled = false;
      }
    };
  }

  if ($('btnTunnelClearToken')) {
    $('btnTunnelClearToken').onclick = async () => {
      try {
        const st = await api('/api/admin/tunnel/config', {
          method: 'PATCH',
          body: JSON.stringify({ clear_token: true }),
        });
        if ($('setTunnelToken')) $('setTunnelToken').value = '';
        renderTunnelStatus(st);
        showToast(tr('tun_toast_tok_cleared'));
      } catch (err) {
        showToast(tr('tun_toast_cfg_fail', { msg: err.message }));
      }
    };
  }

  // 手动粘贴回调完成 Google 账号授权
  async function startOAuthFlow(targetAccountId = '') {
    activeFlowId = null;
    $('oauthTicketTitle').textContent = targetAccountId ? tr('oauth_title_reauth') : tr('oauth_title');
    $('oauthTicketStatus').textContent = tr('oauth_status_gen');
    $('oauthAuthUrlDisplay').textContent = tr('oauth_url_gen');
    $('oauthOpenLink').href = '#';
    $('oauthCallbackInput').value = '';
    $('oauthCallbackErr').hidden = true;
    $('oauthTicketDialog').showModal();

    try {
      const data = await api('/api/console/accounts/oauth/begin', {
        method: 'POST',
        body: JSON.stringify({
          target_account_id: targetAccountId,
          accept_terms: $('oauthAcceptTermsCheck').checked,
        }),
      });
      activeFlowId = data.flow_id;
      $('oauthAuthUrlDisplay').textContent = data.authorization_url;
      $('oauthOpenLink').href = data.authorization_url;
      $('oauthTicketStatus').textContent = tr('oauth_status_ready');
      if (window.innerWidth > 768 && !window.RobinAndroid) {
        $('oauthCallbackInput').focus();
      }
    } catch (err) {
      $('oauthTicketStatus').textContent = tr('oauth_status_fail', { msg: err.message });
      $('oauthAuthUrlDisplay').textContent = tr('oauth_url_fail');
    }
  }

  $('btnStartOAuthMain').onclick = () => startOAuthFlow('');
  $('btnNewOAuthPanel').onclick = () => startOAuthFlow('');
  $('btnReconnect').onclick = () => { if (selectedAccountId) startOAuthFlow(selectedAccountId); };
  $('btnCopyOAuthUrl').onclick = () => copyText($('oauthAuthUrlDisplay').textContent, tr('oauth_toast_copied'));
  $('oauthOpenLink').addEventListener('click', (ev) => {
    const href = $('oauthOpenLink').href;
    if (href && href !== '#' && window.RobinAndroid && typeof window.RobinAndroid.openExternalUrl === 'function') {
      ev.preventDefault();
      window.RobinAndroid.openExternalUrl(href);
    }
  });

  async function submitManualCallback() {
    if (!activeFlowId) {
      $('oauthCallbackErr').textContent = tr('oauth_err_not_ready');
      $('oauthCallbackErr').hidden = false;
      return;
    }
    $('oauthCallbackErr').hidden = true;
    const raw = $('oauthCallbackInput').value.trim();
    if (!raw) {
      $('oauthCallbackErr').textContent = tr('oauth_err_empty_url');
      $('oauthCallbackErr').hidden = false;
      return;
    }
    const submitBtn = $('btnSubmitCallback');
    submitBtn.disabled = true;
    submitBtn.textContent = tr('oauth_btn_submitting');
    try {
      const res = await api('/api/console/accounts/oauth/' + encodeURIComponent(activeFlowId) + '/callback', {
        method: 'POST',
        body: JSON.stringify({
          callback_url: raw,
          accept_terms: $('oauthAcceptTermsCheck').checked,
        }),
      });
      if (res.status === 'completed') {
        activeFlowId = null;
        $('oauthCallbackInput').value = '';
        $('oauthTicketDialog').close();
        showToast(tr('oauth_toast_ok', { email: res.account?.email || '' }));
        await refreshOverview();
      } else {
        $('oauthCallbackErr').textContent = tr('oauth_err_incomplete');
        $('oauthCallbackErr').hidden = false;
      }
    } catch (err) {
      const msg = String(err.message || '');
      $('oauthCallbackErr').textContent = (err.code && !msg.startsWith(err.code)) ? `${err.code}: ${msg}` : (msg || tr('oauth_err_generic'));
      $('oauthCallbackErr').hidden = false;
    } finally {
      submitBtn.disabled = false;
      submitBtn.textContent = tr('oauth_btn_submit');
    }
  }

  $('btnSubmitCallback').onclick = submitManualCallback;
  $('oauthCallbackInput').onkeydown = (e) => {
    if (e.key === 'Enter') { e.preventDefault(); submitManualCallback(); }
  };
  async function cancelOAuthDialog() {
    if (activeFlowId) {
      const fid = activeFlowId;
      activeFlowId = null;
      try { await api('/api/console/accounts/oauth/' + encodeURIComponent(fid), { method: 'DELETE' }); } catch {}
    }
    $('oauthTicketDialog').close();
  }
  $('btnCancelOAuth').onclick = cancelOAuthDialog;
  if ($('btnOAuthDialogX')) $('btnOAuthDialogX').onclick = cancelOAuthDialog;

  initI18n();
  initTheme();
  checkAuth();
})();

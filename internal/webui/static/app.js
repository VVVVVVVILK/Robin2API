(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);

  // 3 Craft Themes persisted in localStorage (default: paper-light, icon-only switcher)
  const THEMES = [
    { id: 'paper-light', icon: '☀', name: '暖纸浅色', metaColor: '#ece5d5' },
    { id: 'cyber-dark', icon: '☾', name: '暗夜赛博', metaColor: '#171629' },
    { id: 'warm-retro', icon: '◐', name: '奶油复古', metaColor: '#f1e6c9' },
  ];
  const THEME_STORAGE_KEY = 'robin2api_theme';

  function applyTheme(themeId) {
    const found = THEMES.find((t) => t.id === themeId) || THEMES[0];
    document.documentElement.setAttribute('data-theme', found.id);
    const metaTheme = document.querySelector('meta[name="theme-color"]');
    if (metaTheme && found.metaColor) {
      metaTheme.setAttribute('content', found.metaColor);
    }
    try { localStorage.setItem(THEME_STORAGE_KEY, found.id); } catch {}
    const btn = $('btnThemeSwitch');
    if (btn) {
      btn.textContent = found.icon;
      btn.title = `当前主题：${found.name}（点击切换）`;
      btn.setAttribute('aria-label', `切换主题，当前：${found.name}`);
    }
    const mbBtn = $('btnMobileThemeSwitch');
    if (mbBtn) {
      mbBtn.textContent = `${found.icon} 切换主题（${found.name}）`;
    }
  }

  function cycleTheme() {
    const cur = document.documentElement.getAttribute('data-theme') || THEMES[0].id;
    const idx = THEMES.findIndex((t) => t.id === cur);
    const next = THEMES[(idx + 1) % THEMES.length];
    applyTheme(next.id);
    showToast('已切换主题：' + next.name);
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
  let currentTab = 'overview';
  window.api = api;
  window.getCSRF = () => csrfToken;
  window.refreshCSRF = syncCSRFToken;
  window.showToast = showToast;
  window.checkAuth = checkAuth;
  window.switchTab = switchTab;
  window.getOverview = () => overview;
  let selectedAccountId = null;
  let activeFlowId = null;
  let logTimer = null;
  let logLevelFilter = 'ALL';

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

  async function copyText(txt, okMsg = '已复制到剪贴板') {
    try {
      if (window.RobinAndroid && typeof window.RobinAndroid.copyText === 'function') {
        window.RobinAndroid.copyText(String(txt ?? ''));
        showToast(okMsg);
        return;
      }
      await navigator.clipboard.writeText(txt);
      showToast(okMsg);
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
        showToast(okMsg);
      } catch {
        showToast('剪贴板受限，请手动选中复制');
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
      const isPublicAuth = path === '/api/console/auth/login' || path === '/api/console/auth/setup' || path === '/api/console/auth/status';
      if (!csrfToken && !isPublicAuth) {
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

  const VALID_TABS = new Set(['overview', 'accounts', 'models', 'keys', 'logs', 'settings', 'usage', 'quota', 'access', 'conversations', 'tasks']);
  const DC_TABS = new Set(['usage', 'quota', 'access', 'conversations', 'tasks']);

  function switchTab(tab) {
    if (!VALID_TABS.has(tab)) tab = 'overview';
    currentTab = tab;
    document.querySelectorAll('.tab-btn, .mb-tab, .dc-extra-tab').forEach((b) => {
      const on = b.dataset.tab === tab;
      b.classList.toggle('active', on);
      if (on) b.setAttribute('aria-current', 'page'); else b.removeAttribute('aria-current');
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
    } else if (DC_TABS.has(tab)) {
      if (window.RobinDCPages) window.RobinDCPages.onShow(tab);
    } else {
      refreshOverview();
    }
  }

  document.querySelectorAll('.tab-btn, .mb-tab, .dc-extra-tab').forEach((btn) => {
    btn.onclick = () => switchTab(btn.dataset.tab);
  });
  $('brandLink').onclick = (e) => { e.preventDefault(); switchTab('overview'); };

  async function checkAuth() {
    try {
      const status = await api('/api/console/auth/status');
      const verTag = 'v' + (status.version || '1.2.4');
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
    $('authView').hidden = false;
    $('authView').style.display = 'grid';
    $('appView').hidden = true;
    $('appView').style.display = 'none';
    $('tabBar').hidden = true;
    if ($('dcTabBar')) $('dcTabBar').hidden = true;
    $('btnLogout').hidden = true;
    if ($('navUpdateBadge')) $('navUpdateBadge').hidden = true;
    if ($('mobileUpdateBanner')) $('mobileUpdateBanner').hidden = true;
    if ($('mobileBottomNav')) $('mobileBottomNav').hidden = true;
    if ($('dcMobileExtraNav')) $('dcMobileExtraNav').hidden = true;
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
    if ($('dcTabBar')) $('dcTabBar').hidden = false;
    $('btnLogout').hidden = false;
    if ($('mobileBottomNav')) $('mobileBottomNav').hidden = false;
    if ($('dcMobileExtraNav')) $('dcMobileExtraNav').hidden = false;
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
      $('setupError').textContent = '两次输入的密码不一致';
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
      showToast('管理员密码设置成功');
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
      $('loginError').textContent = err.message || '密码错误';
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
      window.overview = overview;
      renderAll();
    } catch (err) {
      if (err.status === 401) { checkAuth(); return; }
      showToast('刷新数据失败: ' + err.message);
    }
  }

  function formatUptime(sec) {
    sec = Number(sec || 0);
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = sec % 60;
    if (h > 0) return `${h}小时 ${m}分 ${s}秒`;
    if (m > 0) return `${m}分 ${s}秒`;
    return `${s}秒`;
  }

  function renderAll() {
    if (!overview) return;
    renderOverview();
    renderAccounts(overview.accounts || []);
    renderModels(overview.models || [], overview.settings || {});
    renderKeys(overview.api_keys || []);
    renderSettings(overview.settings || {});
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

    // 紧凑 Hero 徽章（全中文）
    if ($('heroStamp')) $('heroStamp').textContent = readyAccs > 0 ? '运行中' : '待命中';

    // 顶部元信息
    $('ovListen').textContent = overview.listen_addr || '127.0.0.1:8787';
    $('ovUptime').textContent = formatUptime(overview.uptime_sec);
    $('ovStartedAt').textContent = overview.started_at || '-';

    // 卡片 1: 账号池状态与进度条（同步账号真实剩余额度百分比）
    $('ovReadyRatio').textContent = `就绪 ${readyAccs} / ${totalAccs}`;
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
    $('ovQueueSub').textContent = `当前排队：${q.queued || 0} 人`;
    $('ovDisabledCount').textContent = String(disabledAccs);
    $('ovReconnectCount').textContent = String(reconnectAccs);

    // 卡片 2: 网关运行指标
    $('ovTodayRequests').textContent = String(overview.today_requests || 0);
    $('ovTotalRequests').textContent = String(overview.total_requests || 0);
    $('ovModels').textContent = String(overview.active_model_cnt || 0);
    $('ovAuthState').textContent = activeKeys.length > 0 ? `已开启（${activeKeys.length} 把）` : '未开启';
    const savedKB = Math.round((pc.saved_wire_bytes || 0) / 1024);
    $('ovCache').textContent = pc.enabled
      ? `已开启（命中 ${pc.hits || 0} · 省 ${savedKB} KB）`
      : '已关闭';
    const proxyUrl = (overview.settings && overview.settings.outbound_proxy) || '';
    $('ovProxy').textContent = overview.effective_proxy || (proxyUrl ? `代理（${proxyUrl}）` : '直连');

    // 卡片 3: 最近配额与异常监控
    $('ovErrCnt').textContent = String(ls.error_count || 0);
    $('ovWarnCnt').textContent = String(ls.warn_count || 0);
    $('ovAbnormalCnt').textContent = String(overview.abnormal_count || 0);

    const qList = $('quotaEventList');
    const qEvents = overview.quota_history || [];
    if (qEvents.length === 0) {
      qList.innerHTML = '<div class="qe-row"><span>暂无配额变动记录，请在「账号管理」授权或刷新账号。</span></div>';
    } else {
      qList.innerHTML = qEvents.slice(0, 8).map((ev) => `
        <div class="qe-row ${ev.abnormal ? 'abnormal' : ''}">
          <div><strong>${escapeHtml(ev.email || ev.account_id)}</strong> · ${escapeHtml(ev.summary)}</div>
          <span>${escapeHtml(ev.at)}</span>
        </div>
      `).join('');
    }

    // 底部两列网格: 接口地址一览
    const base = window.location.origin;
    const eps = [
      { label: 'OpenAI 对话', url: base + '/v1/chat/completions' },
      { label: 'OpenAI Responses', url: base + '/v1/responses' },
      { label: 'Anthropic 对话', url: base + '/v1/messages' },
      { label: '模型列表', url: base + '/v1/models' },
      { label: 'MCP 接口', url: base + '/mcp' },
    ];
    $('endpointList').innerHTML = eps.map((ep) => `
      <div class="ep-row">
        <div class="ep-row-left">
          <span class="ep-name">${ep.label}</span>
          <code class="ep-url" title="${escapeHtml(ep.url)}">${escapeHtml(ep.url)}</code>
        </div>
        <button class="btn-mini-accent" data-copy-ep="${escapeHtml(ep.url)}" type="button">复制</button>
      </div>
    `).join('');
    $('endpointList').querySelectorAll('[data-copy-ep]').forEach((b) => {
      b.onclick = () => copyText(b.dataset.copyEp, '已复制接口地址');
    });

    refreshUsage();
  }

  let usageDays = 7;

  function formatTok(n) {
    const v = Number(n || 0);
    if (v >= 1_000_000) return (v / 1_000_000).toFixed(2) + 'M';
    if (v >= 10_000) return (v / 1_000).toFixed(1) + 'K';
    return v.toLocaleString('zh-CN');
  }

  async function refreshUsage(daysOverride) {
    if (daysOverride) usageDays = daysOverride;
    try {
      const report = await api(`/api/admin/usage?days=${usageDays}`);
      renderUsageBoard(report);
    } catch {
      // 忽略暂时的统计拉取失败，不影响主概览
    }
  }

  function renderUsageBoard(rep) {
    if (!rep || !rep.totals) return;
    const t = rep.totals;
    const today = rep.today || {};

    $('usageKpiReqs').textContent = formatTok(t.requests);
    $('usageKpiReqsSub').textContent = `今日 ${formatTok(today.requests || 0)} 次 · 累计 ${formatTok(t.all_time_requests || 0)}`;

    $('usageKpiIn').textContent = formatTok(t.input_tokens);
    $('usageKpiInSub').textContent = `今日 ${formatTok(today.input_tokens || 0)}`;

    $('usageKpiOut').textContent = formatTok(t.output_tokens);
    $('usageKpiOutSub').textContent = `区间总计 ${formatTok(t.total_tokens)}`;

    $('usageKpiCached').textContent = formatTok(t.cached_tokens);
    $('usageKpiCachedSub').textContent = `命中率 ${Number(t.cache_hit_rate || 0).toFixed(1)}%`;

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
      wrap.innerHTML = '<div class="usage-empty">暂无每日趋势数据</div>';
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
      <svg class="usage-svg" viewBox="0 0 ${W} ${H}" preserveAspectRatio="xMidYMid meet" role="img" aria-label="每日 Token 消耗趋势图">
        ${gridLines}
        <polyline class="usage-trend-line" fill="none" points="${linePts.join(' ')}"></polyline>
        ${bars.join('')}
        ${labels.join('')}
      </svg>
    `;

    const showTip = (idx) => {
      const d = daily[idx];
      if (!d || !tip) return;
      tip.innerHTML = `<strong>${escapeHtml(d.date)}</strong> · 请求 ${d.requests || 0} 次 · 总计 ${formatTok(d.total_tokens || 0)}（输入 ${formatTok(d.input_tokens || 0)} / 输出 ${formatTok(d.output_tokens || 0)} / 缓存 ${formatTok(d.cached_tokens || 0)}）`;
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
    if (cnt) cnt.textContent = `${models.length} 个模型`;
    if (!list) return;
    if (!Array.isArray(models) || models.length === 0) {
      list.innerHTML = '<div class="usage-empty">当前时间窗内暂无模型消耗</div>';
      return;
    }
    list.innerHTML = models.map((m) => {
      const pct = Math.max(2, Math.min(100, Number(m.share_percent || 0)));
      return `
        <div class="usage-model-row">
          <div class="usage-model-top">
            <strong class="usage-model-name">${escapeHtml(m.model)}</strong>
            <span class="usage-model-meta">${formatTok(m.total_tokens)} (${Number(m.share_percent || 0).toFixed(1)}%) · ${m.requests} 次</span>
          </div>
          <div class="acc-bar-track"><div class="acc-bar-fill usage-share-fill" style="width:${pct}%"></div></div>
        </div>
      `;
    }).join('');
  }

  function renderUsageRecent(records) {
    const list = $('usageRecentList');
    const cnt = $('usageRecentCount');
    if (cnt) cnt.textContent = `显示 ${records.length} / 50 条`;
    if (!list) return;
    if (!Array.isArray(records) || records.length === 0) {
      list.innerHTML = '<div class="usage-empty">暂无最近调用记录</div>';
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
          <span>输入 ${formatTok(r.input_tokens)}</span>
          <span>输出 ${formatTok(r.output_tokens)}</span>
          ${Number(r.cached_tokens || 0) > 0 ? `<span class="usage-rec-cache">缓存 ${formatTok(r.cached_tokens)}</span>` : ''}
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
      if (!confirm('确认清空全部 Token 消耗统计与调用明细？此操作不可撤销。')) return;
      try {
        await api('/api/admin/usage/clear', { method: 'POST' });
        showToast('已清空 Token 消耗统计记录');
        await refreshUsage();
      } catch (err) {
        showToast('清空失败: ' + err.message);
      }
    };
  }

  $('btnOverviewRefresh').onclick = refreshOverview;
  $('btnOverviewGoOAuth').onclick = () => { switchTab('accounts'); startOAuthFlow(''); };

  function tierLabel(sub) {
    const t = (sub && sub.tier) ? String(sub.tier).toLowerCase() : 'unknown';
    const map = {
      free: '免费版',
      plus: 'Plus 会员',
      pro: 'Pro 会员',
      ultra: 'Ultra 会员',
      ultra_pro: 'Ultra 尊享',
      unknown: '未检测',
    };
    return map[t] || t.toUpperCase();
  }

  function usageWindowLabel(row) {
    const label = row && row.label ? String(row.label).trim() : '';
    if (row && row.group_type === 1 && label === 'Current usage') return '5h额度';
    if (row && row.group_type === 2 && label === 'Weekly limit') return '周额度';
    return row ? row.label : '';
  }

  function quotaSummary(q) {
    if (!q || q.status === 'unqueried') return '未探测';
    if (q.status === 'error') return '探测异常：' + (q.error_code || '失败');
    if (Array.isArray(q.usage_rows) && q.usage_rows.length > 0) {
      const row = q.usage_rows[0];
      const pct = typeof row.provider_percent === 'number' ? `已用 ${row.provider_percent.toFixed(1)}%` : '已同步';
      return `${usageWindowLabel(row) || '用量'}：${pct}`;
    }
    if (typeof q.remaining_percent === 'number') return `剩余 ${q.remaining_percent.toFixed(1)}%`;
    return q.status;
  }

  let quotaModalAccountId = null;

  function openQuotaDetailModal(acc) {
    if (!acc) return;
    quotaModalAccountId = acc.id;
    $('quotaModalTitle').textContent = acc.email || acc.id;
    $('quotaModalSub').textContent = `编号：${acc.id} · 最近探测：${formatLocalTime(acc.quota?.updated_at || acc.updated_at)}`;
    $('quotaModalTier').textContent = tierLabel(acc.subscription);

    const q = acc.quota || {};
    const parts = [];

    const rows = Array.isArray(q.usage_rows) ? q.usage_rows : [];
    parts.push('<div class="qm-section-title">周额度 / 配额周期明细</div>');
    if (rows.length === 0) {
      const rem = computeRemainingPercent(q);
      parts.push(`<div class="qm-row">
        <div class="qm-row-top"><strong>总体配额状态</strong><strong>${rem !== null ? `剩余 ${rem.toFixed(1)}%` : escapeHtml(quotaSummary(q))}</strong></div>
        <div class="qm-row-sub">${q.status === 'error' ? '错误码：' + escapeHtml(q.error_code || '-') : '点击下方「立即刷新额度」可拉取最新明细。'}</div>
      </div>`);
    } else {
      for (const row of rows) {
        const used = typeof row.provider_percent === 'number' ? row.provider_percent : null;
        const ratioMode = String(row.ratio_mode || '').toLowerCase();
        const rem = used !== null ? ((ratioMode.includes('remain') || ratioMode.includes('avail')) ? used : Math.max(0, 100 - used)) : null;
        const pctWidth = rem !== null ? Math.max(0, Math.min(100, rem)) : 0;
        const resetText = row.provider_timestamp ? `重置时间：${formatLocalTime(row.provider_timestamp)}` : '';
        parts.push(`<div class="qm-row">
          <div class="qm-row-top">
            <strong>${escapeHtml(usageWindowLabel(row) || '配额窗口')}</strong>
            <strong>${rem !== null ? `剩余 ${rem.toFixed(1)}%（已用 ${(100 - rem).toFixed(1)}%）` : '已同步'}</strong>
          </div>
          <div class="acc-bar-track"><div class="acc-bar-fill ${rem !== null && rem < 20 ? 'warn' : ''}" style="width:${pctWidth}%"></div></div>
          ${resetText ? `<div class="qm-row-sub">${escapeHtml(resetText)}</div>` : ''}
        </div>`);
      }
    }

    const budgets = Array.isArray(q.budgets) ? q.budgets : [];
    if (budgets.length > 0) {
      parts.push('<div class="qm-section-title">实时返回预算快照</div>');
      for (const b of budgets) {
        const rem = typeof b.remaining_percent === 'number' ? `${b.remaining_percent.toFixed(1)}%` : '-';
        const avail = (typeof b.available === 'number' && typeof b.max === 'number') ? `${b.available} / ${b.max}` : '';
        parts.push(`<div class="qm-row">
          <div class="qm-row-top"><span>${escapeHtml(b.source_path || 'Budget')}</span><strong>剩余 ${rem} ${avail ? `(${avail})` : ''}</strong></div>
          ${b.refill_at ? `<div class="qm-row-sub">补充时间：${escapeHtml(formatLocalTime(b.refill_at))}</div>` : ''}
        </div>`);
      }
    }

    const ms = acc.model_states || {};
    const msEntries = Object.entries(ms);
    if (msEntries.length > 0) {
      parts.push('<div class="qm-section-title">模型级验证状态</div>');
      const stateLabel = (st) => st === 'verified' ? '已验证' : '未验证';
      parts.push('<div class="qm-model-grid">' + msEntries.map(([mid, info]) => `
        <div class="qm-model-chip">
          <span>${escapeHtml(mid)}</span>
          <strong>${stateLabel(info.state)}</strong>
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
    btn.textContent = '刷新中...';
    try {
      await api('/api/console/accounts/' + encodeURIComponent(quotaModalAccountId) + '/refresh', { method: 'POST' });
      showToast('账号额度已刷新');
      await refreshOverview();
      const updated = (overview?.accounts || []).find((a) => a.id === quotaModalAccountId);
      if (updated) openQuotaDetailModal(updated);
    } catch (err) {
      showToast('刷新失败：' + err.message);
    } finally {
      btn.disabled = false;
      btn.textContent = '立即刷新额度 ↻';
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
      const remText = remPct !== null ? `${remPct.toFixed(1)}%` : '未探测';
      const remBarW = remPct !== null ? Math.max(2, Math.min(100, remPct)) : 0;

      const tokValid = acc.has_refresh && !acc.needs_reconnect;
      const tokText = acc.needs_reconnect ? '需重新授权' : (tokValid ? '自动续期有效' : '无刷新凭据');
      const tokBarW = tokValid ? 100 : (acc.needs_reconnect ? 15 : 50);

      const rt = runtimeMap[acc.id] || {};
      const inFlight = Number(rt.in_flight || 0);
      const maxSlot = 2;
      const slotPct = Math.min(100, Math.round((inFlight / maxSlot) * 100));
      const reqCnt = Number(rt.requests || 0);
      const errCnt = Number(rt.failures || 0);

      const dotClass = acc.needs_reconnect ? 'err' : (acc.enabled ? '' : 'paused');
      const statusBadge = acc.needs_reconnect
        ? '<span class="pill tier-badge">需重登</span>'
        : (acc.enabled ? '<span class="pill tier-pro">就绪</span>' : '<span class="pill">已停用</span>');
      const termsShort = (acc.terms && acc.terms.status === 'accepted') ? '条款已确认' : '条款未确认';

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
              <div class="acc-metric-head"><span>剩余额度</span><strong>${escapeHtml(remText)}</strong></div>
              <div class="acc-bar-track"><div class="acc-bar-fill ${remPct !== null && remPct < 20 ? 'warn' : ''}" style="width:${remBarW}%"></div></div>
            </div>
            <div class="acc-metric">
              <div class="acc-metric-head"><span>Token 状态</span><strong>${escapeHtml(tokText)}</strong></div>
              <div class="acc-bar-track"><div class="acc-bar-fill ${tokValid ? 'alt' : 'warn'}" style="width:${tokBarW}%"></div></div>
            </div>
            <div class="acc-metric">
              <div class="acc-metric-head"><span>并发槽位</span><strong>${inFlight}/${maxSlot}</strong></div>
              <div class="acc-bar-track"><div class="acc-bar-fill" style="width:${slotPct}%"></div></div>
            </div>
          </div>

          <div class="acc-meta-line">
            <span>备注：<strong>${escapeHtml(acc.label || '未设置')}</strong> · ${termsShort}</span>
            <span>请求：<strong>${reqCnt}</strong> · 错误：<strong>${errCnt}</strong></span>
          </div>

          <div class="acc-actions">
            <button class="btn-mini-accent" data-act="refresh" type="button">刷新额度</button>
            <button class="btn-mini-outline" data-act="detail" type="button">额度详情</button>
            <button class="btn-mini-outline" data-act="toggle" type="button">${acc.enabled ? '停用' : '启用'}</button>
            <button class="btn-mini-badge" data-act="delete" type="button">删除</button>
          </div>
        </div>
        ${acc.needs_reconnect ? '<div class="acc-alert">⚠ 登录凭据已失效 · 点击右侧「重新登录授权」恢复</div>' : ''}
      `;

      card.onclick = () => { selectedAccountId = acc.id; renderAccounts(accs); };

      card.querySelector('[data-act="refresh"]').onclick = async (e) => {
        e.stopPropagation();
        const btn = e.currentTarget;
        btn.disabled = true;
        btn.textContent = '刷新中...';
        try {
          await api('/api/console/accounts/' + encodeURIComponent(acc.id) + '/refresh', { method: 'POST' });
          showToast(`已刷新 ${acc.email || acc.id} 额度`);
          await refreshOverview();
        } catch (err) {
          showToast('刷新失败：' + err.message);
          btn.disabled = false;
          btn.textContent = '刷新额度';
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
          showToast(acc.enabled ? '账号已停用' : '账号已启用');
          await refreshOverview();
        } catch (err) {
          showToast('切换失败：' + err.message);
        }
      };

      card.querySelector('[data-act="delete"]').onclick = async (e) => {
        e.stopPropagation();
        if (!confirm(`确认永久删除账号 ${acc.email || acc.id}？`)) return;
        try {
          await api('/api/console/accounts/' + encodeURIComponent(acc.id), { method: 'DELETE' });
          if (selectedAccountId === acc.id) selectedAccountId = null;
          showToast('账号已删除');
          await refreshOverview();
        } catch (err) {
          showToast('删除失败：' + err.message);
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
      $('panelTitle').textContent = '未选中账号';
      $('panelSub').textContent = '请从左侧选择账号卡片，或点击下方按钮新增 Google 账号。';
      $('panelAccountControls').hidden = true;
      return;
    }
    $('panelAccountControls').hidden = false;
    $('panelTitle').textContent = selected.email || selected.id;
    $('panelSub').textContent = `编号：${selected.id} · 更新于 ${formatLocalTime(selected.updated_at)}`;
    $('panelTier').textContent = tierLabel(selected.subscription);
    const sub = selected.subscription;
    $('ultraWeightPanel').hidden = !(sub?.status === 'ok' && sub.source === 'official' && sub.rpc === 'GetUserStatus' && ['ultra','ultra_pro'].includes(sub.tier));
    $('ultraWeight').value = String(selected.ultra_multiplier || 0);
    $('panelTerms').textContent = (selected.terms && selected.terms.status === 'accepted')
      ? `已确认（v${selected.terms.version || '-'}）`
      : (selected.terms?.status === 'pending' ? '待确认' : '未检测');
    const selRem = computeRemainingPercent(selected.quota);
    $('panelQuota').textContent = selRem !== null
      ? `剩余 ${selRem.toFixed(1)}%（${quotaSummary(selected.quota)}）`
      : quotaSummary(selected.quota);
    $('editLabelInput').value = selected.label || '';
    $('btnToggleEnable').textContent = selected.enabled ? '停用此账号' : '启用此账号';
  }

  function renderCatalogStatus(st) {
    const el = $('catalogSyncMeta');
    if (!el) return;
    if (!st) {
      el.textContent = '目录来源：内置默认';
      return;
    }
    const sourceMap = {
      remote: '远程已同步',
      cache: '本地缓存',
      builtin: '内置默认',
    };
    const parts = [`目录来源：${sourceMap[st.source] || '内置默认'}`];
    if (st.model_count) parts.push(`共 ${st.model_count} 个模型`);
    if (st.last_sync_at) parts.push(`同步时间 ${st.last_sync_at}`);
    else if (st.updated_at) parts.push(`目录日期 ${st.updated_at}`);
    if (st.last_error) parts.push(`最近失败：${st.last_error}`);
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
      { value: '', label: '默认（high）' },
      { value: 'none', label: 'none（关闭思考）' },
      { value: 'low', label: 'low（低）' },
      { value: 'medium', label: 'medium（中）' },
      { value: 'high', label: 'high（高，上游默认）' },
    ];
    grid.innerHTML = models.map((m) => {
      let effortHtml = '';
      if (!m.alias_of) {
        if (m.reasoning) {
          const curVal = m.configured_reasoning_effort || modelEfforts[m.id] || '';
          const opts = effortOptions.map((o) => `<option value="${o.value}"${curVal === o.value ? ' selected' : ''}>${o.label}</option>`).join('');
          effortHtml = `
            <div class="model-effort-row">
              <label class="model-effort-label" for="effort-${escapeHtml(m.id)}">思考档位</label>
              <select class="model-effort-select" id="effort-${escapeHtml(m.id)}" data-effort-model="${escapeHtml(m.id)}">${opts}</select>
            </div>`;
        } else {
          effortHtml = `
            <div class="model-effort-row">
              <label class="model-effort-label">思考档位</label>
              <select class="model-effort-select" disabled><option value="">自动（不可选）</option></select>
            </div>`;
        }
      } else {
        const effLabel = m.reasoning ? (m.default_reasoning_effort || 'high') : '自动';
        effortHtml = `<div class="key-meta">生效思考档位：<strong>${escapeHtml(effLabel)}</strong></div>`;
      }
      return `
      <article class="model-card ${m.disabled ? 'is-disabled' : ''}">
        <div class="model-card-head">
          <span class="model-id">${escapeHtml(m.id)}</span>
          <div class="model-card-actions">
            <button class="btn-mini-accent" data-copy-model="${escapeHtml(m.id)}" type="button">复制 ID</button>
            ${!m.alias_of ? `<button class="btn-mini-outline" data-toggle-model="${escapeHtml(m.id)}" type="button">${m.disabled ? '启用' : '禁用'}</button>` : ''}
          </div>
        </div>
        <div class="pill-row">
          <span class="pill tier-dark">${Math.round((m.context_window || 128000) / 1000)}K 上下文</span>
          <span class="pill tier-pro">可用账号：${m.eligible_accounts}</span>
          ${m.reasoning ? '<span class="pill">支持思考</span>' : '<span class="pill">智能路由</span>'}
          ${Array.isArray(m.aliases) && m.aliases.length > 0 ? `<span class="pill">兼容：${escapeHtml(m.aliases.join(', '))}</span>` : ''}
          ${m.alias_of ? `<span class="pill tier-badge">别名 → ${escapeHtml(m.alias_of)}</span>` : ''}
          ${m.disabled ? '<span class="pill tier-badge">已禁用</span>' : ''}
        </div>
        <div class="key-meta">订阅门槛: ${escapeHtml(m.tier_requirement || '')}</div>
        ${effortHtml}
      </article>
      `;
    }).join('');

    grid.querySelectorAll('[data-copy-model]').forEach((b) => {
      b.onclick = () => copyText(b.dataset.copyModel, '已复制模型 ID: ' + b.dataset.copyModel);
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
          showToast(next.has(id) ? `已禁用模型 ${id}` : `已重新启用模型 ${id}`);
          await refreshOverview();
        } catch (err) { showToast('更新规则失败: ' + err.message); }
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
          showToast(`已更新 ${id} 思考档位：${val || '默认（high）'}`);
          await refreshOverview();
        } catch (err) {
          showToast('保存思考档位失败: ' + err.message);
          sel.disabled = false;
        }
      };
    });

    // Sync alias target selector & quick-test model selector with currently eligible canonical models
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
      testSelect.innerHTML = baseModels.map((m) => `<option value="${escapeHtml(m.id)}">${escapeHtml(m.id)}（${escapeHtml(m.name || m.id)}）</option>`).join('');
      if (baseModels.some((m) => m.id === prevTest)) {
        testSelect.value = prevTest;
      }
    }

    // Render custom aliases
    const aliases = settings.model_aliases || {};
    const entries = Object.entries(aliases);
    const listEl = $('aliasList');
    if (entries.length === 0) {
      listEl.innerHTML = '<span class="key-meta">暂未配置自定义别名。</span>';
    } else {
      listEl.innerHTML = entries.map(([from, to]) => `
        <span class="alias-chip">
          <strong>${escapeHtml(from)}</strong> → ${escapeHtml(to)}
          <button data-del-alias="${escapeHtml(from)}" type="button" title="删除别名">×</button>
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
            showToast('已删除别名 ' + btn.dataset.delAlias);
            await refreshOverview();
          } catch (err) { showToast('删除失败: ' + err.message); }
        };
      });
    }
  }

  $('btnModelsGoAccounts').onclick = () => switchTab('accounts');
  const syncModelsBtn = $('btnSyncModels');
  if (syncModelsBtn) {
    syncModelsBtn.onclick = async () => {
      syncModelsBtn.disabled = true;
      showToast('正在从远程拉取最新 models.json...');
      try {
        const res = await api('/api/admin/models/sync', { method: 'POST' });
        if (res.catalog_status) renderCatalogStatus(res.catalog_status);
        if (res.ok) {
          showToast(`模型目录已同步（共 ${res.catalog_status?.model_count || (res.models || []).length} 个模型）`);
        } else {
          showToast('远程同步失败，已保留当前目录: ' + (res.error || '网络异常'));
        }
        await refreshOverview();
      } catch (err) {
        showToast('同步模型失败: ' + err.message);
      } finally {
        syncModelsBtn.disabled = false;
      }
    };
  }
  $('btnRefreshModels').onclick = async () => {
    showToast('正在刷新活跃模型目录...');
    try {
      const res = await api('/api/console/models/refresh', { method: 'POST' });
      showToast(`刷新完成，当前可用模型 ${(res.models || []).length} 个`);
      await refreshOverview();
    } catch (err) { showToast('刷新失败: ' + err.message); }
  };

  $('btnAddAlias').onclick = async () => {
    const from = $('aliasFromInput').value.trim();
    const to = $('aliasToSelect').value;
    if (!from) { showToast('请输入别名名称'); return; }
    const next = Object.assign({}, overview?.settings?.model_aliases || {});
    next[from] = to;
    try {
      await api('/api/console/models/rules', {
        method: 'PATCH',
        body: JSON.stringify({ model_aliases: next }),
      });
      $('aliasFromInput').value = '';
      showToast(`已添加别名 ${from} → ${to}`);
      await refreshOverview();
    } catch (err) { showToast('添加失败: ' + err.message); }
  };

  function renderKeys(keys) {
    const list = $('keysList');
    list.innerHTML = '';
    if (keys.length === 0) {
      list.innerHTML = '<div class="key-card"><div class="key-prefix">暂无客户端 API Key</div><div class="key-meta">在右上角输入备注并点击「签发新密钥 ↗」创建 vk-... 令牌。</div></div>';
      return;
    }
    for (const k of keys) {
      const el = document.createElement('div');
      el.className = 'key-card' + (k.revoked ? ' revoked' : '');
      const createdFmt = formatLocalTime(k.created_at);
      const lastUsedFmt = k.last_used_at ? formatLocalTime(k.last_used_at) : '尚未使用';
      el.innerHTML = `
        <div class="key-head">
          <strong>${escapeHtml(k.name)}</strong>
          <span class="pill ${k.revoked ? 'tier-badge' : 'tier-pro'}">${k.revoked ? '已停用' : '已启用'}</span>
        </div>
        <div class="key-prefix">${escapeHtml(k.prefix)}</div>
        <div class="key-meta">创建: ${escapeHtml(createdFmt)}</div>
        <div class="key-meta">最近使用: ${escapeHtml(lastUsedFmt)}</div>
        <div class="key-actions">
          ${k.kind === 'read_only' ? '' : `<button class="btn-mini-accent" data-copy-key="${escapeHtml(k.id)}" type="button">获取并复制密钥</button>`}
          <button class="btn-mini-outline" data-rename="${escapeHtml(k.id)}" type="button">改备注</button>
          <button class="btn-mini-outline" data-toggle="${escapeHtml(k.id)}" type="button">${k.revoked ? '重新启用' : '停用'}</button>
          <button class="btn-mini-badge" data-del="${escapeHtml(k.id)}" type="button">删除</button>
        </div>
      `;
      const copyBtn = el.querySelector('[data-copy-key]');
      if (copyBtn) copyBtn.onclick = async () => {
        if (!confirm('密钥将在当前设备显示并复制到剪贴板。请确认设备和环境可信，继续吗？')) return;
        try {
          const revealed = await api('/api/console/keys/' + encodeURIComponent(k.id) + '/reveal', { method: 'POST', body: '{}' });
          if (!revealed.secret) throw new Error('服务端未返回密钥');
          await copyText(revealed.secret, '已复制密钥，请妥善保管');
        } catch (err) {
          showToast(err.code === 'ROBIN_KEY_SECRET_UNAVAILABLE'
            ? '该密钥仅在签发时显示一次；请停用旧密钥并签发新密钥'
            : '无法获取密钥: ' + err.message);
        }
      };
      el.querySelector('[data-rename]').onclick = async () => {
        const nextName = prompt('输入新的密钥备注名：', k.name);
        if (!nextName || nextName.trim() === k.name) return;
        try {
          await api('/api/console/keys/' + encodeURIComponent(k.id), {
            method: 'PATCH',
            body: JSON.stringify({ name: nextName.trim() }),
          });
          showToast('密钥备注已更新');
          await refreshOverview();
        } catch (err) { showToast('更新失败: ' + err.message); }
      };
      el.querySelector('[data-toggle]').onclick = async () => {
        try {
          await api('/api/console/keys/' + encodeURIComponent(k.id), {
            method: 'PATCH',
            body: JSON.stringify({ enabled: Boolean(k.revoked) }),
          });
          showToast(k.revoked ? '密钥已重新启用' : '密钥已停用');
          await refreshOverview();
        } catch (err) { showToast('操作失败: ' + err.message); }
      };
      el.querySelector('[data-del]').onclick = async () => {
        if (!confirm(`确认永久删除密钥 "${k.name}"？`)) return;
        try {
          await api('/api/console/keys/' + encodeURIComponent(k.id), { method: 'DELETE' });
          showToast('密钥已删除');
          await refreshOverview();
        } catch (err) { showToast('删除失败: ' + err.message); }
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
    $('cacheStatsNote').textContent = `命中 ${pc.hits || 0} 次 · 缓存会话 ${pc.entries || 0}/${pc.max_entries || 160} 条 · 节省 ${savedKB} KB`;
  }

  // Logs Tab
  async function refreshLogs() {
    try {
      const q = encodeURIComponent($('logSearchInput').value.trim());
      const res = await api(`/api/console/logs?level=${encodeURIComponent(logLevelFilter)}&q=${q}&limit=250`);
      const entries = res.entries || [];
      const term = $('logTerminal');
      if (entries.length === 0) {
        term.innerHTML = '<div style="opacity:0.7">暂无符合条件的运行日志。</div>';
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
      showToast('运行日志已清空');
      await refreshLogs();
    } catch (err) { showToast('清空失败: ' + err.message); }
  };

  // Account Actions
  $('btnRefreshAllAccounts').onclick = async () => {
    const btn = $('btnRefreshAllAccounts');
    btn.disabled = true;
    btn.textContent = '刷新中...';
    showToast('正在并发刷新全部已启用账号的等级与额度...');
    try {
      const res = await api('/api/console/accounts/refresh-all', { method: 'POST' });
      showToast(`全部额度刷新完成：成功 ${res.success} / ${res.total}`);
      await refreshOverview();
    } catch (err) {
      showToast('刷新全部额度失败：' + err.message);
    } finally {
      btn.disabled = false;
      btn.textContent = '刷新全部额度 ↻';
    }
  };

  $('ultraWeight').onchange = async (event) => {
    const id = selectedAccountId;
    if (!id) return;
    const select = event.target;
    const prev = (overview?.accounts || []).find(a => a.id === id)?.ultra_multiplier || 0;
    select.disabled = true;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(id), {
        method: 'PATCH', body: JSON.stringify({ ultra_multiplier: Number(select.value) })
      });
      showToast('Ultra 用量档位已保存');
      await refreshOverview();
    } catch (err) {
      if (selectedAccountId === id) select.value = String(prev);
      showToast('请重新核对档位：' + err.message);
    } finally { select.disabled = false; }
  };

  $('btnSaveLabel').onclick = async () => {
    if (!selectedAccountId) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId), {
        method: 'PATCH',
        body: JSON.stringify({ label: $('editLabelInput').value }),
      });
      showToast('备注已更新');
      await refreshOverview();
    } catch (err) { showToast('保存失败: ' + err.message); }
  };

  $('btnToggleEnable').onclick = async () => {
    const acc = (overview?.accounts || []).find((a) => a.id === selectedAccountId);
    if (!acc) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(acc.id), {
        method: 'PATCH',
        body: JSON.stringify({ enabled: !acc.enabled }),
      });
      showToast(acc.enabled ? '账号已暂停' : '账号已启用');
      await refreshOverview();
    } catch (err) { showToast('切换失败: ' + err.message); }
  };

  $('btnRefreshAccount').onclick = async () => {
    if (!selectedAccountId) return;
    showToast('正在探测等级与配额...');
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId) + '/refresh', { method: 'POST' });
      showToast('单号探测完成');
      await refreshOverview();
    } catch (err) { showToast('探测失败: ' + err.message); }
  };

  $('btnAcceptTerms').onclick = async () => {
    if (!selectedAccountId) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId) + '/terms', { method: 'POST' });
      showToast('服务条款已确认');
      await refreshOverview();
    } catch (err) { showToast('条款确认失败: ' + err.message); }
  };

  $('btnRunTest').onclick = async () => {
    if (!selectedAccountId) return;
    const out = $('testOutput');
    out.hidden = false;
    out.textContent = '正在发送对话探测请求...';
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
    if (!confirm('确认永久删除该账号？')) return;
    try {
      await api('/api/console/accounts/' + encodeURIComponent(selectedAccountId), { method: 'DELETE' });
      selectedAccountId = null;
      showToast('账号已删除');
      await refreshOverview();
    } catch (err) { showToast('删除失败: ' + err.message); }
  };

  // API Key Ticket
  $('btnCreateKey').onclick = async () => {
    try {
      const data = await api('/api/console/keys', {
        method: 'POST',
        body: JSON.stringify({ name: $('newKeyName').value.trim() || '默认密钥' }),
      });
      $('newKeyName').value = '';
      $('keyTicketMeta').textContent = `标签: ${data.key.name} · 仅展示这一次，请立即复制保存。`;
      $('keyTicketValue').textContent = data.plaintext;
      $('keyTicketDialog').showModal();
      await refreshOverview();
    } catch (err) { showToast('签发失败: ' + err.message); }
  };
  $('btnCopyKey').onclick = () => copyText($('keyTicketValue').textContent, '已复制 API Key');
  $('btnCopyKeySnippet').onclick = () => {
    const base = window.location.origin;
    copyText(`set ANTHROPIC_BASE_URL=${base}\nset ANTHROPIC_AUTH_TOKEN=${$('keyTicketValue').textContent}\nset ANTHROPIC_MODEL=gemini-neon`, '已复制 Claude Code 配置');
  };
  $('btnCloseKeyTicket').onclick = () => $('keyTicketDialog').close();
  if ($('btnKeyDialogX')) $('btnKeyDialogX').onclick = () => $('keyTicketDialog').close();
  if ($('btnQuotaDialogX')) $('btnQuotaDialogX').onclick = () => $('quotaDetailDialog').close();

  // Settings Save + Proxy Test + Change Password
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
      if (hasUpd) navBadge.textContent = '发现新版 ' + st.latest_version;
    }
    if (mobBanner) {
      mobBanner.hidden = !hasUpd;
      if (hasUpd && $('mobileUpdateText')) {
        $('mobileUpdateText').textContent = `发现新版 ${st.latest_version}（当前 ${st.current_version || 'v1.2.4'}）`;
      }
    }
    if (openBtn) {
      openBtn.hidden = !hasUpd;
      if (hasUpd) openBtn.textContent = `查看 ${st.latest_version} ↗`;
    }
    if (metaEl) {
      if (!st.enabled) {
        metaEl.textContent = '已禁用在线更新检查';
      } else if (hasUpd) {
        metaEl.textContent = `发现新版本 ${st.latest_version}`;
      } else if (st.last_error) {
        metaEl.textContent = `检查失败：${st.last_error}`;
      } else if (st.checked_at) {
        metaEl.textContent = `已是最新版本（上次检查：${formatLocalTime(st.checked_at)}）`;
      } else {
        metaEl.textContent = '后台静默检查中...';
      }
    }

    // 发现新版本且当前无其他弹窗打开时，直接主动弹出更新详情弹窗（同一版本每会话仅自动弹一次）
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
    $('updateModalTitle').textContent = data.has_update ? `发现新版本 ${data.latest_version}` : '当前已是最新版本';
    $('updateCurVer').textContent = data.current_version || 'v1.2.4';
    $('updateLatestVer').textContent = data.latest_version || data.current_version || 'v1.2.4';
    const pubText = data.published_at ? `发布时间：${formatLocalTime(data.published_at)}` : '';
    const titleText = data.release_name ? `${data.release_name}` : '';
    $('updateReleaseMeta').textContent = [titleText, pubText].filter(Boolean).join(' · ') || (data.repo || '');
    $('updateReleaseNotes').textContent = (data.release_notes && data.release_notes.trim())
      ? data.release_notes.trim()
      : '请点击下方「前往下载」查看 GitHub Release 完整更新说明与安装包。';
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
      // 静默忽略，不影响主界面使用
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
      btn.textContent = '检查中...';
      try {
        const st = await api('/api/admin/update/check', { method: 'POST' });
        renderUpdateStatus(st);
        if (st.has_update) {
          openUpdateModal(st);
        } else if (st.throttled) {
          showToast('检查过于频繁，请 30 秒后再试');
        } else if (!st.enabled) {
          showToast('更新检查已通过环境变量关闭');
        } else if (st.last_error || !st.checked_at) {
          showToast(`检查更新失败：${st.last_error || '无法连接 GitHub'}`);
        } else {
          showToast(`当前 ${st.current_version} 已是最新版本`);
        }
      } catch (err) {
        showToast('检查更新失败: ' + err.message);
      } finally {
        btn.disabled = false;
        btn.textContent = '检查更新 ↻';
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
      toast.textContent = '✓ 系统设置已保存并立即生效。';
      toast.hidden = false;
      setTimeout(() => { toast.hidden = true; }, 3000);
      await refreshOverview();
    } catch (err) { showToast('保存失败: ' + err.message); }
  };

  $('btnTestProxy').onclick = async () => {
    const resEl = $('proxyTestResult');
    resEl.textContent = '正在测速连通性...';
    try {
      const res = await api('/api/console/proxy/test', {
        method: 'POST',
        body: JSON.stringify({ proxy_url: $('setProxy').value.trim() }),
      });
      if (res.ok) {
        resEl.textContent = `✓ 连通正常 (HTTP ${res.http_status} · ${res.latency_ms} ms)`;
      } else {
        resEl.textContent = `✗ 连通失败 (${res.latency_ms} ms): ${res.error}`;
      }
    } catch (err) {
      resEl.textContent = '✗ 测活请求异常: ' + err.message;
    }
  };

  $('changePwForm').onsubmit = async (e) => {
    e.preventDefault();
    const cur = $('curPwInput').value;
    const np = $('newPwInput').value;
    const cf = $('confirmPwInput').value;
    if (np !== cf) { showToast('两次输入的新密码不一致'); return; }
    try {
      await api('/api/console/auth/password', {
        method: 'POST',
        body: JSON.stringify({ current_password: cur, new_password: np }),
      });
      $('curPwInput').value = '';
      $('newPwInput').value = '';
      $('confirmPwInput').value = '';
      showToast('管理员密码已更新');
    } catch (err) { showToast('修改失败: ' + err.message); }
  };

  // 手动粘贴回调完成 Google 账号授权
  async function startOAuthFlow(targetAccountId = '') {
    activeFlowId = null;
    $('oauthTicketTitle').textContent = targetAccountId ? '重新授权 Google 账号' : 'Google 账号授权';
    $('oauthTicketStatus').textContent = '正在生成 Google 授权链接...';
    $('oauthAuthUrlDisplay').textContent = '生成中...';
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
      $('oauthTicketStatus').textContent = '步骤 1：点击下方「打开授权页 ↗」在浏览器登录 Google（跳转至本地地址提示无法访问属正常现象，直接复制地址栏粘贴到步骤 2 即可）。';
      if (window.innerWidth > 768 && !window.RobinAndroid) {
        $('oauthCallbackInput').focus();
      }
    } catch (err) {
      $('oauthTicketStatus').textContent = '启动授权失败: ' + err.message;
      $('oauthAuthUrlDisplay').textContent = '生成失败，请刷新或重试';
    }
  }

  $('btnStartOAuthMain').onclick = () => startOAuthFlow('');
  $('btnNewOAuthPanel').onclick = () => startOAuthFlow('');
  $('btnReconnect').onclick = () => { if (selectedAccountId) startOAuthFlow(selectedAccountId); };
  $('btnCopyOAuthUrl').onclick = () => copyText($('oauthAuthUrlDisplay').textContent, '已复制授权链接');
  $('oauthOpenLink').addEventListener('click', (ev) => {
    const href = $('oauthOpenLink').href;
    if (href && href !== '#' && window.RobinAndroid && typeof window.RobinAndroid.openExternalUrl === 'function') {
      ev.preventDefault();
      window.RobinAndroid.openExternalUrl(href);
    }
  });

  async function submitManualCallback() {
    if (!activeFlowId) {
      $('oauthCallbackErr').textContent = '授权链接尚未就绪，请关闭后重新点击授权';
      $('oauthCallbackErr').hidden = false;
      return;
    }
    $('oauthCallbackErr').hidden = true;
    const raw = $('oauthCallbackInput').value.trim();
    if (!raw) {
      $('oauthCallbackErr').textContent = '请先粘贴浏览器地址栏的完整回调 URL';
      $('oauthCallbackErr').hidden = false;
      return;
    }
    const submitBtn = $('btnSubmitCallback');
    submitBtn.disabled = true;
    submitBtn.textContent = '正在换取凭据并入池...';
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
        showToast('Google 账号授权成功: ' + (res.account?.email || ''));
        await refreshOverview();
      } else {
        $('oauthCallbackErr').textContent = '授权未完成，请重试';
        $('oauthCallbackErr').hidden = false;
      }
    } catch (err) {
      const msg = String(err.message || '');
      $('oauthCallbackErr').textContent = (err.code && !msg.startsWith(err.code)) ? `${err.code}：${msg}` : (msg || '授权失败，请重试');
      $('oauthCallbackErr').hidden = false;
    } finally {
      submitBtn.disabled = false;
      submitBtn.textContent = '提交回调完成授权';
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

  initTheme();
  checkAuth();
})();

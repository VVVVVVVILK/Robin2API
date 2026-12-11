(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);

  // 3 Craft Themes persisted in localStorage (default: cyber-dark, icon-only switcher)
  const THEMES = [
    { id: 'cyber-dark', icon: '☾', name: '暗夜赛博' },
    { id: 'paper-light', icon: '☀', name: '暖纸浅色' },
    { id: 'warm-retro', icon: '◐', name: '奶油复古' },
  ];
  const THEME_STORAGE_KEY = 'robin2api_theme';

  function applyTheme(themeId) {
    const found = THEMES.find((t) => t.id === themeId) || THEMES[0];
    document.documentElement.setAttribute('data-theme', found.id);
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
    let saved = 'cyber-dark';
    try { saved = localStorage.getItem(THEME_STORAGE_KEY) || 'cyber-dark'; } catch {}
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
      $('navVersion').textContent = 'v' + (status.version || '1.1.0');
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
    // The remote browser window belongs to a signed-in console; without a session it is closed.
    if (browserViewer) { const viewer = browserViewer; browserViewer = null; viewer.close(); }
    $('authView').hidden = false;
    $('authView').style.display = 'grid';
    $('appView').hidden = true;
    $('appView').style.display = 'none';
    $('tabBar').hidden = true;
    $('btnLogout').hidden = true;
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
    loadFingerprints();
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
    // An authorisation that is being watched ends with the session: cancel it first, while the request can
    // still be accepted.
    if (activeFlowId) { const fid = activeFlowId; activeFlowId = null; await cancelBrowserFlow(fid); }
    if (browserViewer) { const viewer = browserViewer; browserViewer = null; viewer.close(); }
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

  function quotaSummary(q) {
    if (!q || q.status === 'unqueried') return '未探测';
    if (q.status === 'error') return '探测异常：' + (q.error_code || '失败');
    if (Array.isArray(q.usage_rows) && q.usage_rows.length > 0) {
      const row = q.usage_rows[0];
      const pct = typeof row.provider_percent === 'number' ? `已用 ${row.provider_percent.toFixed(1)}%` : '已同步';
      return `${row.label || '用量'}：${pct}`;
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
            <strong>${escapeHtml(row.label || '配额窗口')}</strong>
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
      const stateLabel = (st) => st === 'verified' ? '可用' : (st === 'rejected' ? '受限' : '未验证');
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
            <span>出口：<strong>${acc.has_proxy ? '账号独立代理' : '全局出口'}</strong>${acc.has_proxy && acc.proxy ? ' <span class="acc-proxy-addr" title="' + escapeHtml(acc.proxy) + '">' + escapeHtml(acc.proxy) + '</span>' : ''}</span>
            <span>请求：<strong>${reqCnt}</strong> · 错误：<strong>${errCnt}</strong></span>
          </div>

          <div class="acc-actions">
            <button class="btn-mini-accent" data-act="refresh" type="button">刷新额度</button>
            <button class="btn-mini-outline" data-act="detail" type="button">额度详情</button>
            <button class="btn-mini-outline" data-act="egress" type="button">查看出口</button>
            <button class="btn-mini-outline" data-act="proxy" type="button">设置代理</button>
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

      card.querySelector('[data-act="egress"]').onclick = async (e) => {
        e.stopPropagation();
        const btn = e.currentTarget;
        btn.disabled = true;
        btn.textContent = '查询中...';
        try {
          const res = await api('/api/console/accounts/' + encodeURIComponent(acc.id) + '/egress', { method: 'POST' });
          const ex = res.exit || {};
          const place = [ex.city, ex.region, ex.country_name || ex.country].filter(Boolean).join(', ');
          showToast(`出口：${ex.ip || '未知'}${place ? ' · ' + place : ''}${ex.org ? ' · ' + ex.org : ''}`);
        } catch (err) {
          showToast('出口查询失败：' + err.message);
        }
        btn.disabled = false;
        btn.textContent = '查看出口';
      };

      card.querySelector('[data-act="proxy"]').onclick = async (e) => {
        e.stopPropagation();
        const next = prompt(
          '设置「' + (acc.email || acc.id) + '」的账号代理地址。\n留空：使用全局出口。\n支持 http:// https:// socks5:// ，可以带用户名和密码。',
          acc.proxy || ''
        );
        if (next === null) return;
        const value = next.trim();
        try {
          await api('/api/console/accounts/' + encodeURIComponent(acc.id), {
            method: 'PATCH',
            body: JSON.stringify({ proxy: value }),
          });
          showToast(value ? '账号代理已保存' : '已改为使用全局出口');
          await refreshOverview();
        } catch (err) {
          showToast('保存失败：' + err.message);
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

  // Strictly dynamic account-driven Models Tab (zero static models when no enabled accounts)
  function renderModels(models, settings) {
    const grid = $('modelGrid');
    const hasModels = Array.isArray(models) && models.length > 0;
    $('emptyModels').hidden = hasModels;
    $('aliasPanel').hidden = !hasModels;

    if (!hasModels) {
      grid.innerHTML = '';
      return;
    }

    const disabledSet = new Set(settings.disabled_models || []);
    grid.innerHTML = models.map((m) => `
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
          ${m.reasoning ? '<span class="pill">支持思考</span>' : ''}
          ${m.alias_of ? `<span class="pill tier-badge">别名 → ${escapeHtml(m.alias_of)}</span>` : ''}
          ${m.disabled ? '<span class="pill tier-badge">已禁用</span>' : ''}
        </div>
        <div class="key-meta">订阅门槛: ${escapeHtml(m.tier_requirement || '')}</div>
      </article>
    `).join('');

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
          <button class="btn-mini-accent" data-copy-key="${escapeHtml(k.id)}" type="button">复制密钥</button>
          <button class="btn-mini-outline" data-rename="${escapeHtml(k.id)}" type="button">改备注</button>
          <button class="btn-mini-outline" data-toggle="${escapeHtml(k.id)}" type="button">${k.revoked ? '重新启用' : '停用'}</button>
          <button class="btn-mini-badge" data-del="${escapeHtml(k.id)}" type="button">删除</button>
        </div>
      `;
      el.querySelector('[data-copy-key]').onclick = () => {
        if (k.secret) {
          copyText(k.secret, '已复制密钥');
        } else {
          showToast('该旧密钥签发时未保存明文，请重新签发一把新密钥');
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
    $('setQueueWait').value = s.queue_wait_ms ?? 0;
    $('setQueuePending').value = s.queue_max_pending ?? 16;
    $('setBackoff').value = s.downgrade_backoff_retries ?? 0;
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
  $('btnSaveSettings').onclick = async () => {
    try {
      await api('/api/console/settings', {
        method: 'PATCH',
        body: JSON.stringify({
          prefix_cache_enabled: $('setPrefixCache').checked,
          max_concurrent: Number($('setMaxConc').value),
          queue_wait_ms: Number($('setQueueWait').value),
          queue_max_pending: Number($('setQueuePending').value),
          downgrade_backoff_retries: Number($('setBackoff').value),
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
  let oauthTargetId = '';
  // Bumped every time the dialog opens, so an answer that arrives for a previous dialog is dropped.
  let oauthDialogSeq = 0;
  // Exits offered by the host's node bridge (one loopback port per exit); choosing one fills the proxy field.
  let egressNodesCache = null;
  let egressNodesReq = 0;
  const OAUTH_PROXY_HINT = $('oauthProxyInput').placeholder;
  // The node list follows the proxy field: a typed address that is not one of the listed exits shows the placeholder.
  function syncNodeSelect() {
    const sel = $('oauthNodeSelect');
    if (!sel || sel.hidden) return;
    const current = $('oauthProxyInput').value.trim();
    let found = false;
    for (const option of sel.options) { if (option.value && option.value === current) found = true; }
    sel.value = found ? current : '';
  }
  function fillNodeSelect(nodes, message) {
    const sel = $('oauthNodeSelect');
    if (!sel) return;
    sel.textContent = '';
    const placeholder = document.createElement('option');
    placeholder.value = '';
    placeholder.textContent = message;
    sel.appendChild(placeholder);
    nodes.forEach((node) => {
      // The address is built here from the port; a "proxy" field in the answer is not trusted.
      const port = Number(node && node.port);
      if (!Number.isInteger(port) || port < 1 || port > 65535) return;
      const address = 'http://127.0.0.1:' + port;
      const option = document.createElement('option');
      option.value = address;
      const name = (node.name && String(node.name)) || ('端口 ' + port);
      const place = node.place || node.country || '';
      option.textContent = name + (place ? ' · ' + place : '') + ' · 端口 ' + port
        + (node.google_ok ? '' : ' · 出口不通');
      option.disabled = !node.google_ok;
      sel.appendChild(option);
    });
    sel.hidden = nodes.length === 0;
    if (!sel.hidden) syncNodeSelect();
  }
  async function loadEgressNodes() {
    const sel = $('oauthNodeSelect');
    if (!sel) return;
    if (egressNodesCache && Date.now() - egressNodesCache.at < egressNodesCache.ttl) {
      fillNodeSelect(egressNodesCache.nodes, egressNodesCache.message);
      return;
    }
    // The previous list may be stale (the bridge can assign ports again): hide it until the new list is in.
    const req = ++egressNodesReq;
    sel.hidden = true;
    try {
      const res = await api('/api/console/egress/nodes');
      if (req !== egressNodesReq) return;
      const nodes = (res && Array.isArray(res.nodes)) ? res.nodes : [];
      egressNodesCache = {
        at: Date.now(), ttl: 60000, nodes,
        message: nodes.length ? '选择出口节点（也可以在下面手动填写）' : '没有可选的出口节点，请在下面手动填写',
      };
      fillNodeSelect(nodes, egressNodesCache.message);
    } catch (err) {
      if (req !== egressNodesReq) return;
      if (err && err.status === 401) { checkAuth(); return; }
      // A failed request is not kept as "no nodes": it is tried again the next time the dialog opens.
      egressNodesCache = { at: Date.now(), ttl: 5000, nodes: [], message: '' };
      sel.textContent = '';
      sel.hidden = true;
    }
  }
  function startOAuthFlow(targetAccountId = '') {
    oauthDialogSeq++;
    oauthTargetId = targetAccountId;
    activeFlowId = null;
    const target = targetAccountId ? (overview.accounts || []).find((a) => a.id === targetAccountId) : null;
    // Re-authorising an account that has its own exit keeps that exit when the field is left as shown or emptied.
    const keepsExit = Boolean(target && target.proxy);
    $('oauthTicketTitle').textContent = targetAccountId ? '重新授权 Google 账号' : 'Google 账号授权';
    $('oauthTicketStatus').textContent = keepsExit
      ? '步骤 1：这个账号继续使用它现在的出口（下面显示的是打码后的地址，原样保留即可）。要换出口，就选一个节点或填一个新的地址，然后生成授权链接。'
      : '步骤 1：先确认这个账号的出口，再生成授权链接。账号代理留空时使用全局出口。';
    // The stored address is shown with its password hidden; sending it back unchanged keeps the stored one
    // (the server recognises its own masked form when an existing account is re-authorised).
    $('oauthProxyInput').value = (target && target.proxy) || '';
    $('oauthProxyInput').placeholder = keepsExit
      ? '留空 = 保持这个账号现在的出口（要改回全局出口，请在这个账号的「设置代理」里留空保存）；填写后这个账号的登录和所有请求都从该代理出去'
      : OAUTH_PROXY_HINT;
    $('oauthProxyErr').hidden = true;
    // Every dialog starts from the default: reuse the AIStudio2API login state when the chosen fingerprint has it.
    $('oauthLoginReuseCheck').checked = true;
    $('btnOAuthBegin').disabled = false;
    $('btnOAuthBegin').textContent = '生成授权链接';
    const browserErr = $('oauthBrowserErr');
    if (browserErr) browserErr.hidden = true;
    // 每次打开弹窗，打开网页那里的网址和错误提示都从头开始（留空 = X 的注册页）。
    const webUrl = $('webLoginUrlInput');
    if (webUrl) webUrl.value = '';
    const webErr = $('webLoginErr');
    if (webErr) webErr.hidden = true;
    loadFingerprints();
    $('oauthAuthUrlDisplay').textContent = '尚未生成，请先点击上方「生成授权链接」';
    $('oauthOpenLink').href = '#';
    $('oauthCallbackInput').value = '';
    $('oauthCallbackErr').hidden = true;
    const nodeSelect = $('oauthNodeSelect');
    if (nodeSelect) {
      nodeSelect.value = '';
      loadEgressNodes();
    }
    $('oauthTicketDialog').showModal();
  }
  if ($('oauthNodeSelect')) {
    // Choosing an exit fills the proxy field with that exit's loopback address; the placeholder clears the field.
    $('oauthNodeSelect').onchange = () => { $('oauthProxyInput').value = $('oauthNodeSelect').value; };
    $('oauthProxyInput').addEventListener('input', syncNodeSelect);
  }

  // The authorization link is created only after the account's exit is known, so the OAuth exchange
  // itself already leaves through that exit.
  async function beginOAuthFlow() {
    const seq = oauthDialogSeq;
    const proxyValue = $('oauthProxyInput').value.trim();
    $('oauthProxyErr').hidden = true;
    $('btnOAuthBegin').disabled = true;
    $('btnOAuthBegin').textContent = '正在生成...';
    try {
      const data = await api('/api/console/accounts/oauth/begin', {
        method: 'POST',
        body: JSON.stringify({
          target_account_id: oauthTargetId,
          accept_terms: $('oauthAcceptTermsCheck').checked,
          proxy: proxyValue,
        }),
      });
      if (seq !== oauthDialogSeq) {   // the dialog was cancelled while the link was being created
        if (data && data.flow_id) api('/api/console/accounts/oauth/' + encodeURIComponent(data.flow_id), { method: 'DELETE' }).catch(() => {});
        return;
      }
      activeFlowId = data.flow_id;
      $('oauthAuthUrlDisplay').textContent = data.authorization_url;
      $('oauthOpenLink').href = data.authorization_url;
      const keepsExit = !proxyValue && oauthTargetId
        && Boolean(((overview.accounts || []).find((a) => a.id === oauthTargetId) || {}).proxy);
      $('oauthTicketStatus').textContent = (proxyValue || keepsExit)
        ? '步骤 2：点击下方「打开授权页 ↗」在浏览器登录 Google（跳转至本地地址提示无法访问属正常现象，直接复制地址栏粘贴到步骤 3 即可）。这个账号将通过它的账号代理访问 Google。'
        : '步骤 2：点击下方「打开授权页 ↗」在浏览器登录 Google（跳转至本地地址提示无法访问属正常现象，直接复制地址栏粘贴到步骤 3 即可）。';
      if (window.innerWidth > 768 && !window.RobinAndroid) {
        $('oauthCallbackInput').focus();
      }
    } catch (err) {
      if (seq !== oauthDialogSeq) return;
      const box = $('oauthProxyErr');
      box.textContent = (err.code === 'ROBIN_ACCOUNT_PROXY_UNREACHABLE' || err.code === 'ROBIN_ACCOUNT_PROXY_INVALID')
        ? '账号代理不可用，请改正后重新生成：' + err.message
        : '启动授权失败: ' + err.message;
      box.hidden = false;
      $('oauthAuthUrlDisplay').textContent = '生成失败，请检查账号代理后重试';
    }
    $('btnOAuthBegin').disabled = false;
    $('btnOAuthBegin').textContent = '重新生成授权链接';
  }
  $('btnOAuthBegin').onclick = () => beginOAuthFlow();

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
    // From here on an answer to a start request that is still in flight is outdated; its flow is cancelled when it arrives.
    oauthDialogSeq++;
    if (activeFlowId) {
      const fid = activeFlowId;
      activeFlowId = null;
      try { await api('/api/console/accounts/oauth/' + encodeURIComponent(fid), { method: 'DELETE' }); } catch {}
    }
    $('oauthTicketDialog').close();
  }
  // The Escape key closes the dialog the same way as its cancel button.
  $('oauthTicketDialog').addEventListener('cancel', (event) => { event.preventDefault(); cancelOAuthDialog(); });
  $('btnCancelOAuth').onclick = cancelOAuthDialog;
  if ($('btnOAuthDialogX')) $('btnOAuthDialogX').onclick = cancelOAuthDialog;

  // 在服务器上的浏览器里完成授权：那个浏览器使用选定的指纹（可以就是 AIStudio2API 为同一个 Google 账号
  // 保存的那一套）和这个账号的出口，页面跳到回调地址后自动完成，不用再复制粘贴地址。
  let fingerprintsCache = null;
  let browserViewer = null;
  function fingerprintOptions() {
    return (fingerprintsCache && Array.isArray(fingerprintsCache.ais)) ? fingerprintsCache.ais : [];
  }
  function fillFingerprintSelect() {
    const sel = $('oauthFingerprintSelect');
    if (!sel) return;
    sel.textContent = '';
    const target = oauthTargetId ? (overview.accounts || []).find((a) => a.id === oauthTargetId) : null;
    const mine = Boolean(target && target.has_fingerprint);
    if (mine) {
      const option = document.createElement('option');
      option.value = JSON.stringify({ source: 'account' });
      option.textContent = '继续使用这个账号上一次授权时的指纹';
      sel.appendChild(option);
      // Re-authorising an account: the fingerprint it used last time is taken from AIStudio2API when that copy has
      // a login state (it is the same fingerprint), so the account starts signed in; otherwise its own copy is used.
      const last = fingerprintOptions().find((item) => item.used_by === oauthTargetId && item.login_state);
      sel.value = last ? JSON.stringify({ source: 'ais', name: last.name }) : JSON.stringify({ source: 'account' });
    }
    fingerprintOptions().forEach((item) => {
      const option = document.createElement('option');
      option.value = JSON.stringify({ source: 'ais', name: item.name });
      option.textContent = 'AIStudio2API 里 ' + item.name + ' 的指纹'
        + (item.login_state ? '（带登录状态）' : '')
        + (item.used_by && item.used_by === oauthTargetId ? '（这个账号上一次授权用的就是它）' : '');
      sel.appendChild(option);
    });
    if (!mine) {
      const option = document.createElement('option');
      option.value = JSON.stringify({ source: 'new' });
      const any = fingerprintOptions().length > 0;
      option.textContent = any ? '为这个账号新建一套指纹（和 AIStudio2API 里的不一样）' : '为这个账号新建一套指纹';
      sel.appendChild(option);
      // A new account starts with the first fingerprint from AIStudio2API that no account here uses yet.
      const unused = fingerprintOptions().find((item) => !item.used_by);
      sel.value = unused ? JSON.stringify({ source: 'ais', name: unused.name }) : JSON.stringify({ source: 'new' });
    }
    updateLoginReuse();
  }
  // 选中的 AIStudio2API 指纹带着同一个账号的登录状态时，可以把它带进服务器浏览器：Google 应当已经认得这个账号。
  function pickedFingerprint() {
    try { return JSON.parse($('oauthFingerprintSelect').value) || {}; } catch { return {}; }
  }
  function updateLoginReuse() {
    const box = $('oauthLoginReuseBox');
    const hint = $('oauthBrowserHint');
    if (!box || !hint) return;
    const picked = pickedFingerprint();
    const item = fingerprintOptions().find((entry) => entry.name === picked.name);
    const reuse = picked.source === 'ais' && Boolean(item && item.login_state);
    box.hidden = !reuse;
    if (reuse) {
      const exit = item.login_exit
        ? 'AIStudio2API 里这个账号的出口是 ' + item.login_exit + '，第 1 步请选同一个。'
        : 'AIStudio2API 里这个账号没有单独设置出口（用的是那边公共的出口），第 1 步请选和那边一致的出口。';
      hint.textContent = exit + ($('oauthLoginReuseCheck').checked
        ? '授权时会带上它在 AIStudio2API 里的登录状态，一般只需点「同意」；如果仍然出现登录页，直接输入账号密码即可。'
        : '已取消勾选：授权时不带 AIStudio2API 里的登录状态，需要在窗口里重新登录。');
    } else if (fingerprintOptions().length) {
      hint.textContent = '同一个 Google 账号在两边用同一套指纹时，先在 AIStudio2API 里添加它，这里最多两分钟后就能选到它的指纹。';
    } else {
      hint.textContent = '还没有从 AIStudio2API 同步过来的指纹：同一个 Google 账号在两边使用时，先在 AIStudio2API 里用浏览器登录添加它。';
    }
  }
  async function loadFingerprints() {
    const seq = oauthDialogSeq;
    const button = $('btnOAuthBrowser');
    const box = $('oauthBrowserBox');
    const webBox = $('webLoginBox');
    try {
      const res = await api('/api/console/fingerprints');
      if (seq !== oauthDialogSeq) return;
      fingerprintsCache = res && typeof res === 'object' ? res : { ais: [] };
      const ready = Boolean(res && res.browser && res.browser.ready);
      if (button) button.hidden = !ready;
      if (box) box.hidden = !ready;
      if (webBox) webBox.hidden = !ready;
      if (ready) fillFingerprintSelect();
      resumeBrowserFlow(res && res.running);
      resumeWebLogin(res && res.web);
    } catch (err) {
      if (seq !== oauthDialogSeq) return;
      if (err && err.status === 401) { checkAuth(); return; }
      if (button) button.hidden = true;
      if (box) box.hidden = true;
      if (webBox) webBox.hidden = true;
    }
  }
  function browserViewURL(flowId) {
    return (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host
      + '/api/console/accounts/oauth/browser/' + encodeURIComponent(flowId) + '/view';
  }
  // A running authorisation outlives the page: after a refresh or a reopened tab its window is opened again.
  // The id of a window the operator closed just before is kept for this tab only, so it is not reopened.
  const CLOSED_WINDOW_KEY = 'robin.browser.closed';
  function attachBrowserFlow(flowId, seq) {
    activeFlowId = flowId;
    // The dialog uses the whole screen; the remote window is shown instead of it.
    if ($('oauthTicketDialog').open) $('oauthTicketDialog').close();
    browserViewer = window.RobinViewer.open({
      title: 'Google 账号授权（服务器上的浏览器）',
      url: browserViewURL(flowId),
      onStatus: (status, error) => {
        if (seq !== oauthDialogSeq) return;
        if (status === 'done' || status === 'failed') return;   // reported by pollBrowserFlow
        const node = $('oauthTicketStatus');
        if (node && error) node.textContent = error;
      },
      onClose: () => {
        browserViewer = null;
        // Closing the window cancels an authorisation that has not finished yet.
        if (activeFlowId === flowId) {
          activeFlowId = null;
          try { sessionStorage.setItem(CLOSED_WINDOW_KEY, flowId); } catch {}
          cancelBrowserFlow(flowId);
        }
      },
    });
    pollBrowserFlow(flowId, seq);
  }
  function resumeBrowserFlow(running) {
    if (!running || !running.flow_id) {
      try { sessionStorage.removeItem(CLOSED_WINDOW_KEY); } catch {}
      return;
    }
    if (browserViewer || activeFlowId === running.flowId) return;
    let closedBeforeReload = false;
    try { closedBeforeReload = sessionStorage.getItem(CLOSED_WINDOW_KEY) === running.flow_id; } catch {}
    if (closedBeforeReload) return;
    attachBrowserFlow(running.flow_id, oauthDialogSeq);
    showToast('有一个授权还没有结束，已重新打开它的窗口；不需要它就点「关闭」');
  }
  async function cancelBrowserFlow(flowId) {
    try { await api('/api/console/accounts/oauth/browser/' + encodeURIComponent(flowId), { method: 'DELETE' }); } catch {}
  }
  // pollBrowserFlow follows the authorisation on the server and reports how it ended.
  async function pollBrowserFlow(flowId, seq) {
    for (;;) {
      await new Promise((resolve) => setTimeout(resolve, 2000));
      if (seq !== oauthDialogSeq) return;
      let res;
      try {
        res = await api('/api/console/accounts/oauth/browser/' + encodeURIComponent(flowId));
      } catch (err) {
        if (err && err.status === 401) { checkAuth(); return; }
        if (err && err.status === 404) {
          // The authorisation is gone on the server (the service was restarted, or it expired): stop following it.
          activeFlowId = null;
          if (browserViewer) { const viewer = browserViewer; browserViewer = null; viewer.close(); }
          showToast('这个授权窗口已经结束（服务重启或授权超时），请重新开始');
          return;
        }
        continue;   // a failed poll is retried; the flow itself ends on the server after its timeout
      }
      if (seq !== oauthDialogSeq) return;
      if (res.status === 'done') {
        activeFlowId = null;
        if (browserViewer) { const viewer = browserViewer; browserViewer = null; viewer.close(); }
        showToast('Google 账号授权成功: ' + ((res.account && res.account.email) || ''));
        await refreshOverview();
        return;
      }
      if (res.status === 'failed') {
        const error = res.error || {};
        showToast('服务器浏览器里的授权没有完成：' + (error.message || '请重试'));
        // The window stays open so the operator can read what happened; closing it discards the flow.
        return;
      }
    }
  }
  async function beginBrowserOAuth() {
    const seq = oauthDialogSeq;
    const box = $('oauthBrowserErr');
    box.hidden = true;
    const button = $('btnOAuthBrowser');
    button.disabled = true;
    const label = button.textContent;
    button.textContent = '正在启动...';
    let picked = { source: 'new' };
    try { picked = JSON.parse($('oauthFingerprintSelect').value) || picked; } catch {}
    const reuseBox = $('oauthLoginReuseBox');
    const reuseLogin = Boolean(reuseBox && !reuseBox.hidden && $('oauthLoginReuseCheck').checked);
    try {
      const data = await api('/api/console/accounts/oauth/browser/begin', {
        method: 'POST',
        body: JSON.stringify({
          target_account_id: oauthTargetId,
          accept_terms: $('oauthAcceptTermsCheck').checked,
          proxy: $('oauthProxyInput').value.trim(),
          fingerprint: picked,
          reuse_login: reuseLogin,
        }),
      });
      if (seq !== oauthDialogSeq) {   // cancelled while the browser was being started
        cancelBrowserFlow(data.flow_id);
        return;
      }
      attachBrowserFlow(data.flow_id, seq);
      if (data.login_reused) showToast('已带上 AIStudio2API 的登录状态，一般只需点「同意」');
    } catch (err) {
      if (seq !== oauthDialogSeq) return;
      box.textContent = (err.code === 'ROBIN_ACCOUNT_PROXY_UNREACHABLE' || err.code === 'ROBIN_ACCOUNT_PROXY_INVALID')
        ? '账号代理不可用，请改正后重试：' + err.message
        : '启动失败：' + err.message;
      box.hidden = false;
    } finally {
      button.disabled = false;
      button.textContent = label;
    }
  }
  if ($('btnOAuthBrowser')) $('btnOAuthBrowser').onclick = () => beginBrowserOAuth();

  // 在服务器浏览器里打开别的网站（例如用 Google 账号注册 X）：浏览器带上上面选的出口、指纹和登录状态，
  // 所以网站看到的设备和网络与 AIStudio2API 里相同。操作者在窗口里完成注册或登录后点「保存登录状态」，
  // 服务器把这个网站的登录状态存下来；直接关闭窗口则什么都不保存。
  const WEB_LOGIN_DEFAULT_URL = 'https://x.com/i/flow/signup';
  let webLoginViewer = null;
  let activeWebLoginId = null;
  // The id of a window the operator closed just before is kept for this tab only, so it is not reopened.
  const WEB_LOGIN_CLOSED_KEY = 'robin.weblogin.closed';
  function webLoginViewURL(id) {
    return (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host
      + '/api/console/weblogin/' + encodeURIComponent(id) + '/view';
  }
  function closeWebLoginViewer() {
    if (!webLoginViewer) return;
    const viewer = webLoginViewer;
    webLoginViewer = null;
    viewer.close();
  }
  async function saveWebLogin(id) {
    try {
      await api('/api/console/weblogin/' + encodeURIComponent(id) + '/save', { method: 'POST', body: '{}' });
    } catch (err) {
      showToast('保存没有开始：' + (err.message || '请重新打开'));
    }
  }
  function attachWebLogin(id) {
    activeWebLoginId = id;
    // The dialog uses the whole screen; the remote window is shown instead of it.
    if ($('oauthTicketDialog').open) $('oauthTicketDialog').close();
    webLoginViewer = window.RobinViewer.open({
      title: '服务器上的浏览器（完成后点「保存登录状态」）',
      url: webLoginViewURL(id),
      actions: [{ label: '保存登录状态', onClick: () => saveWebLogin(id) }],
      onClose: () => {
        webLoginViewer = null;
        // Closing the window ends this opening; a login state that was not saved is not kept.
        if (activeWebLoginId === id) {
          activeWebLoginId = null;
          try { sessionStorage.setItem(WEB_LOGIN_CLOSED_KEY, id); } catch {}
          api('/api/console/weblogin/' + encodeURIComponent(id), { method: 'DELETE' }).catch(() => {});
        }
      },
    });
    pollWebLogin(id);
  }
  // pollWebLogin follows the opening on the server and reports how it ended.
  async function pollWebLogin(id) {
    for (;;) {
      await new Promise((resolve) => setTimeout(resolve, 2000));
      if (activeWebLoginId !== id) return;
      let res;
      try {
        res = await api('/api/console/weblogin/' + encodeURIComponent(id));
      } catch (err) {
        if (err && err.status === 401) { checkAuth(); return; }
        if (err && err.status === 404) {
          // The opening is gone on the server (the service was restarted, or it timed out): stop following it.
          activeWebLoginId = null;
          closeWebLoginViewer();
          showToast('这个窗口已经结束（服务重启或超时），请重新打开');
          return;
        }
        continue;   // a failed poll is retried; the opening itself ends on the server after its timeout
      }
      if (activeWebLoginId !== id) return;
      if (res.status === 'done') {
        activeWebLoginId = null;
        closeWebLoginViewer();
        showToast('登录状态已保存：' + (res.saved_to || '') + '（' + (res.cookies || 0) + ' 个 Cookie）');
        return;
      }
      if (res.status === 'failed') {
        const error = res.error || {};
        showToast('这个窗口没有完成：' + (error.message || res.message || '请重新打开'));
        // The window stays open so the operator can read what happened; closing it ends the opening.
        return;
      }
    }
  }
  function resumeWebLogin(running) {
    let id = running && running.id;
    if (!id) {
      try { sessionStorage.removeItem(WEB_LOGIN_CLOSED_KEY); } catch {}
      return;
    }
    if (webLoginViewer || activeWebLoginId === id) return;
    let closedBeforeReload = false;
    try { closedBeforeReload = sessionStorage.getItem(WEB_LOGIN_CLOSED_KEY) === id; } catch {}
    if (closedBeforeReload) return;
    attachWebLogin(id);
    showToast('有一个打开的窗口还没有结束，已重新打开它；不需要它就点「关闭」');
  }
  async function beginWebLogin() {
    const seq = oauthDialogSeq;
    const box = $('webLoginErr');
    const button = $('btnWebLoginOpen');
    box.hidden = true;
    let picked = { source: 'new' };
    try { picked = JSON.parse($('oauthFingerprintSelect').value) || picked; } catch {}
    const reuseBox = $('oauthLoginReuseBox');
    const reuseLogin = Boolean(reuseBox && !reuseBox.hidden && $('oauthLoginReuseCheck').checked);
    button.disabled = true;
    const label = button.textContent;
    button.textContent = '正在启动...';
    try {
      const data = await api('/api/console/weblogin/begin', {
        method: 'POST',
        body: JSON.stringify({
          url: $('webLoginUrlInput').value.trim() || WEB_LOGIN_DEFAULT_URL,
          target_account_id: oauthTargetId,
          proxy: $('oauthProxyInput').value.trim(),
          fingerprint: picked,
          reuse_login: reuseLogin,
        }),
      });
      if (seq !== oauthDialogSeq) {   // the dialog was cancelled while the browser was being started
        api('/api/console/weblogin/' + encodeURIComponent(data.id), { method: 'DELETE' }).catch(() => {});
        return;
      }
      attachWebLogin(data.id);
      if (data.login_reused) showToast('已带上 AIStudio2API 的登录状态');
    } catch (err) {
      if (seq !== oauthDialogSeq) return;
      box.textContent = (err.code === 'ROBIN_ACCOUNT_PROXY_UNREACHABLE' || err.code === 'ROBIN_ACCOUNT_PROXY_INVALID')
        ? '出口不可用，请改正后重试：' + err.message
        : '启动失败：' + err.message;
      box.hidden = false;
    } finally {
      button.disabled = false;
      button.textContent = label;
    }
  }
  if ($('btnWebLoginOpen')) $('btnWebLoginOpen').onclick = () => beginWebLogin();
  if ($('webLoginUrlInput')) $('webLoginUrlInput').onkeydown = (e) => {
    if (e.key === 'Enter') { e.preventDefault(); beginWebLogin(); }
  };
  if ($('oauthFingerprintSelect')) $('oauthFingerprintSelect').onchange = updateLoginReuse;
  // The hint below the checkbox says what will happen, so it follows the checkbox as well as the chosen fingerprint.
  if ($('oauthLoginReuseCheck')) $('oauthLoginReuseCheck').onchange = updateLoginReuse;

  initTheme();
  checkAuth();
})();

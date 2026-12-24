(function (global) {
  'use strict';

  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  function fmt(n) {
    var v = Number(n || 0);
    if (v >= 1000000) return (v / 1000000).toFixed(2) + 'M';
    if (v >= 10000) return (v / 1000).toFixed(1) + 'K';
    return v.toLocaleString('zh-CN');
  }

  function fmtTime(raw) {
    if (raw === null || raw === undefined) return '未知';
    var s = String(raw).trim();
    if (!s) return '未知';
    if (/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/.test(s)) return s;
    var d = new Date(s);
    if (Number.isNaN(d.getTime())) return '未知';
    var pad = function (n) { return String(n).padStart(2, '0'); };
    return d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate()) +
      ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
  }

  function hasValue(v) {
    return v !== null && v !== undefined && v !== '' && !Number.isNaN(Number(v));
  }

  function pct(v) {
    if (!hasValue(v)) return '未知';
    var n = Number(v);
    if (n < 0) n = 0;
    if (n > 100) n = 100;
    return n.toFixed(1) + '%';
  }

  function countsOf(source) {
    if (!source) return null;
    return source.counts && typeof source.counts === 'object' ? source.counts : source;
  }

  var FALSE_LITERALS = { 'false': 1, '0': 1, 'no': 1, 'off': 1, 'n': 1 };

  function isEstimateFlag(v) {
    if (v === false) return false;
    if (v === undefined || v === null) return false;
    var s = String(v).trim().toLowerCase();
    return !FALSE_LITERALS[s];
  }

  function usageModel(rep, filter) {
    rep = rep || {};
    filter = filter || {};
    var totals = countsOf(rep.totals) || {};
    var today = countsOf(rep.today) || null;
    var legacy = countsOf(rep.legacy_unassigned) || null;
    var persistence = rep.persistence || {};
    var state = String(persistence.state || rep.persistence_state || 'unknown');
    var hasData = !!(rep.tracking_since || rep.has_data || (Number(totals.requests || 0) > 0));
    var filtered = !!(filter.key_id || filter.account_id || filter.model);
    var byKey = Array.isArray(rep.by_key) ? rep.by_key : [];
    var byAccount = Array.isArray(rep.by_account) ? rep.by_account : [];
    var byModel = Array.isArray(rep.by_model) ? rep.by_model : [];
    var daily = Array.isArray(rep.daily) ? rep.daily : (Array.isArray(rep.history) ? rep.history : []);
    var rows = [];
    for (var i = 0; i < daily.length; i++) {
      var d = daily[i] || {};
      var status = d.status || 'observed';
      var c = countsOf(d);
      var date = d.date || ('第 ' + (i + 1) + ' 天');
      if (status === 'before_tracking') {
        rows.push({ date: date, status: status, text: '追踪起点前（无数据）', bar: 0 });
      } else if (status === 'zero') {
        rows.push({ date: date, status: status, counts: c, text: '0 次请求 · 0 Token（零值）', bar: 0 });
      } else if (!c) {
        rows.push({ date: date, status: status, text: '未观测（无数据）', bar: 0 });
      } else {
        rows.push({
          date: date,
          status: status,
          counts: c,
          text: fmt(c.requests) + ' 次 · 输入 ' + fmt(c.input_tokens) + ' / 输出 ' + fmt(c.output_tokens) +
            ' / 缓存 ' + fmt(c.cached_tokens) + ' / 总计 ' + fmt(c.total_tokens),
          bar: Number(c.total_tokens || 0),
        });
      }
    }
    var unhealthy = /unhealthy|corrupt|conflict|degraded|error|fail/i.test(state);
    var healthy = /^(healthy|ok|ready|normal)$/i.test(state);
    var labels = {
      before_tracking: '追踪起点前',
      zero: '零值',
      observed: '已观测',
    };
    return {
      days: rep.days || 7,
      timezone: rep.timezone || 'Asia/Shanghai',
      estimated: rep.estimated === true,
      estimated_text: rep.estimated === true ? '估算值（按 UTF-8 字节估算，非上游精确计数）' : '非估算值',
      tracking_since: rep.tracking_since || null,
      tracking_text: rep.tracking_since ? fmtTime(rep.tracking_since) : '未知（尚未建立追踪起点）',
      totals: totals,
      today: today,
      today_text: today
        ? (fmt(today.requests) + ' 次 · 输入 ' + fmt(today.input_tokens) + ' / 输出 ' + fmt(today.output_tokens) +
          ' / 缓存 ' + fmt(today.cached_tokens) + ' / 总计 ' + fmt(today.total_tokens))
        : '暂无',
      legacy_unassigned: legacy,
      legacy_text: legacy
        ? ('请求 ' + fmt(legacy.requests) + ' · 输入 ' + fmt(legacy.input_tokens) + ' / 输出 ' + fmt(legacy.output_tokens) +
          ' / 缓存 ' + fmt(legacy.cached_tokens) + ' / 总计 ' + fmt(legacy.total_tokens))
        : '无',
      has_data: hasData,
      no_data_text: hasData ? '' : '暂无用量数据（追踪尚未开始或未产生事件；这不是数值 0）',
      filtered: filtered,
      persistence: {
        state: state,
        unhealthy: unhealthy,
        healthy: healthy,
        label: healthy ? '正常' : (state === 'unknown' ? '未知' : ('异常（' + state + '）')),
        last_success_at: persistence.last_success_at || null,
        last_success_text: fmtTime(persistence.last_success_at),
        last_error_code: persistence.last_error_code || '',
        consecutive_failures: Number(persistence.consecutive_failures || 0),
        pending_events: Number(persistence.pending_events || 0),
        rejected_events: Number(persistence.rejected_events || 0),
      },
      by_key: byKey,
      by_account: byAccount,
      by_model: byModel,
      daily_rows: rows,
      by_key_html: byKey.map(function (k) {
        var cc = countsOf(k) || {};
        return esc(k.label || k.key_id || '-') + '：' + fmt(cc.requests) + ' 次 · 总计 ' + fmt(cc.total_tokens);
      }).join('<br>'),
      by_account_html: byAccount.map(function (a) {
        var cc = countsOf(a) || {};
        return esc(a.label || a.account_id || '-') + '：' + fmt(cc.requests) + ' 次 · 总计 ' + fmt(cc.total_tokens);
      }).join('<br>'),
      by_model_html: byModel.map(function (m) {
        var cc = countsOf(m) || {};
        return esc(m.model || '-') + '：' + fmt(cc.requests) + ' 次 · 总计 ' + fmt(cc.total_tokens);
      }).join('<br>'),
      daily_html: rows.map(function (r) {
        var cls = r.status === 'observed' ? 'dc-day-observed' : (r.status === 'zero' ? 'dc-day-zero' : 'dc-day-before');
        return '<div class="dc-day-row ' + cls + '" data-status="' + esc(r.status) + '">' +
          '<span class="dc-day-date">' + esc(r.date) + '</span>' +
          '<span class="dc-day-status">' + esc(labels[r.status] || r.status) + '</span>' +
          '<span class="dc-day-text">' + esc(r.text) + '</span></div>';
      }).join(''),
    };
  }

  function errText(err) {
    if (!err) return '未知错误';
    if (typeof err === 'string') return err;
    var code = err.code || 'REQUEST_FAILED';
    var msg = err.message || '';
    if (msg && msg.indexOf(code) === 0) return msg;
    return msg ? (code + '：' + msg) : code;
  }

  function sourceLabel(src) {
    if (src === 'provider') return '主动查询快照';
    if (src === 'passive') return '推理中被动观测';
    if (src === 'mixed') return '混合来源';
    return '来源未知';
  }

  function quotaModel(snapshot) {
    snapshot = snapshot || {};
    var state = String(snapshot.state || 'unknown');
    var stale = snapshot.stale === true || state === 'stale';
    var partial = snapshot.partial === true;
    var windows = Array.isArray(snapshot.windows) ? snapshot.windows : [];
    var disabled = snapshot.scope === 'none' || state === 'disabled';
    var mapped = windows.map(function (w, idx) {
      w = w || {};
      var hasRem = hasValue(w.remaining_percent);
      var hasUsed = hasValue(w.used_percent);
      var rem = hasRem ? Math.max(0, Math.min(100, Number(w.remaining_percent))) : null;
      var used = hasUsed ? Math.max(0, Math.min(100, Number(w.used_percent))) : null;
      if (used === null && rem !== null) used = Math.max(0, Math.min(100, 100 - rem));
      return {
        window_id: w.window_id || ('win_' + idx),
        label: w.label || ('窗口 ' + (idx + 1)),
        used_percent: used,
        remaining_percent: rem,
        used_text: pct(used),
        remaining_text: pct(rem),
        remaining_unknown: rem === null,
        used_unknown: used === null,
        reset_text: fmtTime(w.reset_at),
        source_label: sourceLabel(w.source),
        semantics: w.semantics || 'unknown',
        bar_width: rem === null ? 0 : rem,
      };
    });
    return {
      scope: snapshot.scope || 'unknown',
      state: state,
      source: snapshot.source || 'unknown',
      source_label: sourceLabel(snapshot.source),
      stale: stale,
      stale_text: stale ? '旧快照（保留上次成功值，未清零）' : '',
      partial: partial,
      partial_text: partial ? '部分数据不可用' : '',
      as_of_text: fmtTime(snapshot.as_of),
      observed_text: fmtTime(snapshot.observed_at),
      last_attempt_text: fmtTime(snapshot.last_attempt_at),
      last_success_text: fmtTime(snapshot.last_success_at),
      error_code: (snapshot.last_error && snapshot.last_error.code) || '',
      disabled: disabled,
      windows: mapped,
      windows_html: mapped.map(function (w) {
        return '<div class="dc-quota-win" data-window="' + esc(w.window_id) + '">' +
          '<div class="dc-quota-win-head"><strong>' + esc(w.label) + '</strong>' +
          '<span class="pill ' + (w.remaining_unknown ? 'tier-badge' : 'tier-pro') + '">剩余 ' + esc(w.remaining_text) + '</span></div>' +
          '<div class="dc-quota-win-metrics"><span>已用 <strong>' + esc(w.used_text) + '</strong></span>' +
          '<span>剩余 <strong>' + esc(w.remaining_text) + '</strong></span>' +
          '<span>重置时间 <strong>' + esc(w.reset_text) + '</strong></span></div>' +
          '<div class="acc-bar-track">' +
          (w.remaining_unknown
            ? ''
            : '<div class="acc-bar-fill' + (w.remaining_percent < 20 ? ' warn' : '') +
              '" style="width:' + w.bar_width + '%"></div>') +
          (w.remaining_unknown ? '<span class="dc-quota-unknown-bar">数值未知</span>' : '') + '</div>' +
          '<div class="dc-muted">来源：' + esc(w.source_label) + ' · 语义：' + esc(w.semantics) + '</div>' +
          '</div>';
      }).join(''),
      windows_text: mapped.map(function (w) {
        return w.label + '：剩余 ' + w.remaining_text + ' · 已用 ' + w.used_text + ' · 重置 ' + w.reset_text;
      }).join('；'),
    };
  }

  function quotaHtml(snapshot) {
    var m = quotaModel(snapshot);
    if (m.disabled) {
      return '<div class="dc-quota-disabled" role="status">共享池额度摘要未开启：当前无可见额度。个人用量仍可在「用量」页查询。</div>';
    }
    var stateLine = '<div class="dc-quota-state">状态：<strong>' + esc(m.state) + '</strong>' +
      ' · 来源：<strong>' + esc(m.source_label) + '</strong>' +
      ' · 快照时间：<strong>' + esc(m.as_of_text) + '</strong>' +
      (m.stale ? ' <span class="pill tier-badge">旧快照</span>' : '') +
      (m.partial ? ' <span class="pill tier-badge">部分数据不可用</span>' : '') +
      '</div>' +
      '<div class="dc-muted">最后尝试：' + esc(m.last_attempt_text) + ' · 最后成功：' + esc(m.last_success_text) +
      (m.error_code ? ' · 失败原因：<strong>' + esc(m.error_code) + '</strong>' : '') + '</div>';
    if (m.windows_html) return stateLine + m.windows_html;
    return stateLine + '<div class="dc-empty">暂无可见额度窗口（状态：' + esc(m.state) + '；未知数值一律显示“未知”，不得误读为数值零）</div>';
  }

  function makeQuotaRefresher(post) {
    var inflight = Object.create(null);
    var allInflight = null;

    function refreshOne(accountId) {
      if (!accountId) return Promise.reject(new Error('缺少账号 ID'));
      if (inflight[accountId]) return inflight[accountId];
      var p;
      try {
        p = Promise.resolve(post({ account_ids: [accountId], all_enabled: false }));
      } catch (e) {
        p = Promise.reject(e);
      }
      p = p.finally(function () {
        delete inflight[accountId];
      });
      inflight[accountId] = p;
      return p;
    }

    function refreshAll() {
      if (allInflight) return allInflight;
      var p;
      try {
        p = Promise.resolve(post({ account_ids: [], all_enabled: true }));
      } catch (e) {
        p = Promise.reject(e);
      }
      p = p.finally(function () {
        allInflight = null;
      });
      allInflight = p;
      return p;
    }

    return {
      refreshOne: refreshOne,
      refreshAll: refreshAll,
      isRefreshing: function (accountId) {
        return Boolean(accountId ? inflight[accountId] : allInflight);
      },
    };
  }

  var OFFICIAL_LINKS = {
    history: 'https://myactivity.google.com/product/gemini',
    help: 'https://support.google.com/gemini/answer/13278892?hl=zh-Hans',
    sharing: 'https://gemini.google.com/sharing',
  };

  function nextIdemKey(prefix) {
    var rand = '';
    try {
      if (typeof crypto !== 'undefined' && crypto.getRandomValues) {
        var arr = new Uint8Array(16);
        crypto.getRandomValues(arr);
        rand = Array.prototype.map.call(arr, function (x) { return x.toString(16).padStart(2, '0'); }).join('');
      }
    } catch (e) { rand = ''; }
    if (!rand) rand = Date.now().toString(36) + Math.random().toString(36).slice(2);
    return String(prefix || 'conv') + '_' + rand;
  }

  function routineAccepted(job) {
    const c = job.counts || {};
    return job.state === 'needs_review' && c.accepted_unconfirmed > 0 && !c.failed_retryable &&
      !c.failed_permanent && !c.unknown && (!job.error_class || job.error_class === 'accepted');
  }

  function matchesTask(job, filter) {
    if (filter === 'anomaly') return ['partial', 'failed', 'needs_review'].includes(job.state) && !routineAccepted(job);
    if (filter === 'scheduled') return job.principal_id === 'scheduler';
    if (filter === 'manual') return job.principal_id !== 'scheduler';
    return true;
  }

  function canEnableScheduled(cap, settings) {
    settings = settings || {};
    void cap;
    return Boolean(
      settings.conversation_cleanup_enabled === true &&
      settings.conversation_all_enabled !== true
    );
  }

  function ccSwitchExample(baseUrl, keyId) {
    var origin = String(baseUrl || '').replace(/\/+$/, '').replace(/\/v1$/, '');
    var js = [
      '({',
      '  request: {',
      '    url: "' + origin + '/v1/usage/quota",',
      '    method: "GET",',
      '    headers: { "Accept": "application/json", "Authorization": "Bearer {{apiKey}}" }',
      '  },',
      '  extractor: function (response) {',
      '    if (!response || !Array.isArray(response.windows)) throw new Error("额度响应缺少 windows 数组");',
      "    function fmtReset(ts) {",
      "      // Use UTC arithmetic for Beijing time, independent of the script host's local timezone.",
      "      var m = typeof ts === \"string\" && /^(\\d{4})-(\\d\\d)-(\\d\\d)T(\\d\\d):(\\d\\d):(\\d\\d)(?:\\.(\\d{1,9}))?(Z|([+-])(\\d\\d):(\\d\\d))$/.exec(ts.trim());",
      "      if (!m || +m[4] > 23 || +m[5] > 59 || +m[6] > 59 || +m[10] > 23 || +m[11] > 59) return \"未知\";",
      "      var base = Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +m[6], +((m[7] || \"\") + \"000\").slice(0, 3));",
      "      var check = new Date(base);",
      "      if (check.getUTCMonth() + 1 !== +m[2] || check.getUTCDate() !== +m[3]) return \"未知\";",
      "      var offset = m[8] === \"Z\" ? 0 : (m[9] === \"-\" ? -1 : 1) * (+m[10] * 60 + +m[11]);",
      "      var reset = base - offset * 60000;",
      "      if (reset <= Date.now()) return \"待刷新\";",
      "      var d = new Date(reset + 8 * 3600000);",
      "      function pad(n) { return (n < 10 ? \"0\" : \"\") + n; }",
      "      return pad(d.getUTCMonth() + 1) + \"-\" + pad(d.getUTCDate()) + \" \" + pad(d.getUTCHours()) + \":\" + pad(d.getUTCMinutes());",
      "    }",
      '    var notes = [];',
      '    if (response.scope === "shared_pool") notes.push("共享池");',
      '    else if (response.scope === "none") notes.push("共享池未开放");',
      '    if (response.stale === true) notes.push("旧快照");',
      '    if (response.partial === true) notes.push("部分缺失");',
      '    if (!response.windows.length) return { planName: "额度", extra: notes.concat(["无可见额度窗口"]).join(" · ") };',
      '    return response.windows.map(function (w, i) {',
      '      var ok = typeof w.remaining_percent === "number" && isFinite(w.remaining_percent) &&',
      '        w.remaining_percent >= 0 && w.remaining_percent <= 100;',
      '      var out = { planName: (w.label || ("窗口 " + (i + 1))) + (response.stale ? "（旧快照）" : ""), unit: "%",',
      '        extra: notes.concat(["重置 " + fmtReset(w.reset_at)]).join(" · ") };',
      '      if (ok) { out.remaining = w.remaining_percent; out.total = 100; out.used = 100 - w.remaining_percent; }',
      '      else { out.extra += " · 剩余未知"; }',
      '      return out;',
      '    });',
      '  }',
      '})',
    ].join('\n');
    return {
      origin: origin,
      endpoint: origin + '/v1/usage/quota',
      js: js,
      placeholder_note: keyId ? ('仅引用 ' + keyId + ' 的占位符 {{apiKey}}，不包含明文') : '仅含 {{apiKey}} 占位符，不含明文',
    };
  }

  var api = {
    esc: esc,
    fmt: fmt,
    fmtTime: fmtTime,
    hasValue: hasValue,
    pct: pct,
    isEstimateFlag: isEstimateFlag,
    usageModel: usageModel,
    quotaModel: quotaModel,
    quotaHtml: quotaHtml,
    errText: errText,
    makeQuotaRefresher: makeQuotaRefresher,
    OFFICIAL_LINKS: OFFICIAL_LINKS,
    nextIdemKey: nextIdemKey,
    routineAccepted, matchesTask, canEnableScheduled: canEnableScheduled,
    ccSwitchExample: ccSwitchExample,
  };
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = api;
  } else {
    global.RobinDC = api;
  }
})(typeof window !== 'undefined' ? window : globalThis);

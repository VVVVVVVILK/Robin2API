({
  request: {
    url: "{{baseUrl}}".replace(/\/+$/, "").replace(/\/v1$/, "") + "/v1/usage/quota",
    method: "GET",
    headers: {
      "Accept": "application/json",
      "Authorization": "Bearer {{apiKey}}"
    }
  },
  extractor: function (response) {
    if (!response || typeof response !== "object" || !Array.isArray(response.windows)) {
      throw new Error("额度响应缺少 windows 数组");
    }

    function fmtReset(ts) {
      // Use UTC arithmetic for Beijing time, independent of the script host's local timezone.
      var m = typeof ts === "string" && /^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d)(?:\.(\d{1,9}))?(Z|([+-])(\d\d):(\d\d))$/.exec(ts.trim());
      if (!m || +m[4] > 23 || +m[5] > 59 || +m[6] > 59 || +m[10] > 23 || +m[11] > 59) return "未知";
      var base = Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +m[6], +((m[7] || "") + "000").slice(0, 3));
      var check = new Date(base);
      if (check.getUTCMonth() + 1 !== +m[2] || check.getUTCDate() !== +m[3]) return "未知";
      var offset = m[8] === "Z" ? 0 : (m[9] === "-" ? -1 : 1) * (+m[10] * 60 + +m[11]);
      var reset = base - offset * 60000;
      if (reset <= Date.now()) return "待刷新";
      var d = new Date(reset + 8 * 3600000);
      function pad(n) { return (n < 10 ? "0" : "") + n; }
      return pad(d.getUTCMonth() + 1) + "-" + pad(d.getUTCDate()) + " " + pad(d.getUTCHours()) + ":" + pad(d.getUTCMinutes());
    }

    var notes = [];
    if (response.scope === "shared_pool") {
      notes.push("共享池");
    } else if (response.scope === "none") {
      notes.push("共享池未开放");
    } else if (typeof response.scope === "string" && response.scope) {
      notes.push(response.scope);
    }
    if (response.stale === true) {
      notes.push("旧快照");
    }
    if (response.partial === true) {
      notes.push("部分缺失");
    }

    if (response.windows.length === 0) {
      return {
        planName: response.stale === true ? "额度（旧快照）" : "额度",
        extra: notes.concat(["无可见额度窗口"]).join(" · ")
      };
    }

    return response.windows.map(function (window, index) {
      var item = window && typeof window === "object" ? window : {};
      var label =
        typeof item.label === "string" && item.label.trim()
          ? item.label
          : "窗口 " + (index + 1);
      var resetAt = fmtReset(item.reset_at);
      var remaining = item.remaining_percent;
      var result = {
        planName: label + (response.stale === true ? "（旧快照）" : ""),
        unit: "%",
        extra: notes.concat(["重置 " + resetAt]).join(" · ")
      };

      if (
        typeof remaining === "number" &&
        isFinite(remaining) &&
        remaining >= 0 &&
        remaining <= 100
      ) {
        result.remaining = remaining;
        result.total = 100;
        result.used = 100 - remaining;
      } else {
        result.extra += " · 剩余未知";
      }
      return result;
    });
  }
})

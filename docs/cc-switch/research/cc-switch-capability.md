# CC Switch 自定义用量查询公开能力与 ROBIN2API 契约草案

- 调研日期：2026-12-23
- 证据等级：**仅公开官方文档和公开源码核查，未运行目标客户端，未做实测兼容性认定**。
- 本阶段没有读取或修改当前 CC Switch 配置、客户端数据库、真实密钥或账号配置，未触及任何生产环境或外部配置。

## 1. 结论先行

1. 在官方发布版 **CC Switch v4.0.60**（标签源码 commit `4e9fb3075fa6bd495bbe9da040d85c5f4272f38b`）中，可以确认存在供应商卡片级“自定义 JavaScript 用量查询脚本”：可声明一个 HTTP 请求的 URL、方法、字符串请求头和可选字符串 Body，并用 `extractor(response)` 把 JSON 响应转换成一个或多个额度条目。
2. 该能力适合未被内置模板覆盖的中转服务、私有部署和特殊 API。ROBIN2API 应走普通自定义/第三方供应商卡片的“自定义”脚本路线，**不应冒充官方订阅、Token Plan 或 Sub2API 内置类型**。目标应用类型和供应商标识尚未提供，不能确认目标卡片是否有入口或其实际显示效果。
3. 可确认四个占位符：`{{apiKey}}`、`{{baseUrl}}`、`{{accessToken}}`、`{{userId}}`。本文草案只使用 `{{apiKey}}` 引用查询凭据，使用 `{{baseUrl}}` 引用测试时提供的地址，不包含任何真实配置。
4. HTTP 超时默认 10 秒，v4.0.60 后端实际钳制到 **2–30 秒**；自动查询可配置为 0–1440 分钟，0 关闭定时轮询，UI 常规默认 5 分钟。即使间隔为 0，启用查询的组件首次挂载仍会查询一次，手动刷新也可查询。
5. 多窗口可通过“对象数组”传入；卡片可显示“N 个套餐”并展开。通用自定义条目没有独立的 `reset_at`/`stale` 字段，重置时间、快照时间和 stale 只能经 `planName`/`extra` 附加文本表达，不能宣称拥有原生重置倒计时或完整 stale 状态展示。
6. 非 2xx 响应不会进入 `extractor`。401 会作为确定性错误立即显示并清除旧的 last-good；429 和 5xx 被视为瞬时错误，在最近一次成功后的 10 分钟内可继续显示旧值，之后显示失败。**自定义脚本路径没有读取或执行 `Retry-After` 的逻辑，响应头也不传给提取器。**
7. 一次脚本查询只发一个请求，只有一个 `request.url`；未发现自定义用量查询的主备 URL 列表、备用地址占位符或自动故障切换。供应商模型端点的“主地址/候选地址”不能等同于用量查询主备切换。
8. 用户尚未提供目标 CC Switch 版本、OS/架构、应用与供应商标识。因此本文结论只代表所核查公开版本，**不得写成“ROBIN2API 已兼容 CC Switch”**。自定义脚本最早引入版本也未在本次核查中确定，标记为未知。

## 2. 公开基线与可复核来源

### 2.1 版本基线

- 官方仓库：<https://github.com/farion1231/cc-switch>
- 本次检索时 GitHub 最新公开 release：**v4.0.60**，发布页：<https://github.com/farion1231/cc-switch/releases/tag/v4.0.60>
- release API（内容会随“latest”变化）：<https://api.github.com/repos/farion1231/cc-switch/releases/latest>
- 标签为 annotated tag；其对象 SHA 为 `5d6e2dbbeaa9d88795660ee64de2be3f52036119`，实际源码 commit 为 `4e9fb3075fa6bd495bbe9da040d85c5f4272f38b`。提交固定链接：<https://github.com/farion1231/cc-switch/commit/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b>
- 该 commit 的 `package.json` 和 `src-tauri/Cargo.toml` 均标为 `4.0.60`。这只是本次公开调研基线，不是用户目标版本。

### 2.2 证据索引

以下链接均固定到上述 commit，而不是浮动的 `main`：

| 编号 | 公开证据 | 支撑内容 |
|---|---|---|
| E1 | [中文用户手册：2.5 用量查询](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/docs/user-manual/zh/2-providers/2.5-usage-query.md) | 适用供应商、模板、占位符、超时、刷新、提取字段、多套餐与失败提示 |
| E2 | [官方 deep-link 集成指南：用量查询脚本](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/docs/guides/deeplink-site-integration-guide-zh.md#L308-L380) | 一次查询一个请求、QuickJS 沙箱、变量来源、JSON 响应及脚本限制 |
| E3 | [`src-tauri/src/usage_script.rs`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/src-tauri/src/usage_script.rs) | 请求结构、变量替换、URL 限制、超时钳制、非 2xx、2 MiB 上限、结果类型校验 |
| E4 | [`src-tauri/src/services/provider/usage.rs`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/src-tauri/src/services/provider/usage.rs#L45-L170) | 凭据回退、错误折叠、网络错误传播及日志脱敏 |
| E5 | [`src/lib/query/queries.ts`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/src/lib/query/queries.ts#L95-L300) | 自动轮询、一次重试、10 分钟 keep-last-good、401 与 429/5xx 分类 |
| E6 | [`src/components/UsageFooter.tsx`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/src/components/UsageFooter.tsx) | 数值/错误实际渲染、空行隐藏、多窗口展开内容 |
| E7 | [`src/components/providers/ProviderCard.tsx`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/src/components/providers/ProviderCard.tsx#L417-L448) | 多套餐判定；同文件 722–820 行是展开入口 |
| E8 | [`src/components/quota/quotaRules.ts`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/src/components/quota/quotaRules.ts#L695-L761) | “余额”“套餐已过期”“额度查询失败”的语义，避免滥用 `isValid:false` |
| E9 | [`tests/components/UsagePolling.test.tsx`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/tests/components/UsagePolling.test.tsx) | 公开测试明确覆盖非当前供应商轮询、0/未设间隔不轮询、禁用时完全不查询 |
| E10 | [`tests/lib/keepLastGoodUsage.test.ts`](https://github.com/farion1231/cc-switch/blob/4e9fb3075fa6bd495bbe9da040d85c5f4272f38b/tests/lib/keepLastGoodUsage.test.ts) | 401 清旧值、429/503 瞬时分类和 10 分钟边界的公开回归样本 |

说明：E9/E10 是上游公开测试源码，可证明上游设计意图，**不是在本机实际运行目标客户端所得的结果**。

## 3. v4.0.60 公开能力矩阵

| 项目 | 公开核查结论 | 边界/证据 |
|---|---|---|
| 已确认版本 | v4.0.60，commit `4e9fb3075fa6bd495bbe9da040d85c5f4272f38b` | 不代表其他版本，也不代表用户目标版本 |
| 最早支持版本 | **未知** | 本次没有完成全历史追溯，不从文档中的其他功能版本号反推 |
| 适用供应商 | 内置模板未覆盖的中转、私有部署、特殊 API；普通自定义/第三方卡片可手写 JS | E1。OAuth 自动显示卡及部分官方专用卡有不同入口/限制，目标供应商标识待确认 |
| 请求声明 | `request.url`、`request.method`、`request.headers`、`request.body`；Rust 请求体类型为 `Option<String>` | E3 的 `RequestConfig`，232–241 行 |
| 方法 | 代码按标准 HTTP method 解析，非法值报错，不静默回退 GET | E3，312–319 行；本契约只用 GET |
| 请求头 | 可配置多个字符串头并逐个加入请求 | E3，325–328 行 |
| 响应给提取器的内容 | 仅解析后的 JSON Body；不把 HTTP 状态或响应头对象传给 `extractor` | E3，103–132、335–364 行 |
| 占位符 | `apiKey`、`baseUrl`、`accessToken`、`userId` | E1；E3，499–541 行还显示替换前做了 JS 字符串转义 |
| 凭据回退 | 查询专用非空 API Key/Base URL 优先，否则回退到供应商自身配置 | E4，138–170、232–248 行 |
| HTTP 超时 | 默认 10 秒；后端钳制为 2–30 秒 | E1；E3，309–323 行 |
| 脚本资源限制 | QuickJS；单次脚本时间片 5 秒、内存 16 MiB；网络等待不占提取器 CPU 时间片 | E3，187–230 行 |
| 响应大小 | 最大 2 MiB，Content-Length 和流式读取均有约束 | E3，229–277 行 |
| 重定向 | 不跟随；避免跨主机/降级重定向泄露认证头或 Body | E3，299–308、347–362 行 |
| URL 安全 | 非 custom 模板要求 HTTPS（loopback 例外）及与 Base URL 同源；`templateType=custom` 放宽同源和非 loopback HTTP 限制，但仍只允许 HTTP/HTTPS | E3，544–720 行。ROBIN2API 正式使用仍应坚持 HTTPS |
| 自动查询间隔 | 0–1440 分钟；0 关闭定时查询；常规 UI 默认 5 分钟；前端有效轮询间隔最小 1 分钟 | E1；E5，241–273 行 |
| 手动/首次查询 | 点击额度可重查；间隔为 0 并不等于永不查询，启用后的首次挂载仍查询一次 | E1；E9，132–139 行 |
| 多窗口 | `extractor` 可返回对象数组；非空数组逐项校验；卡片可显示 N 个套餐并展开 | E1；E3，367–392 行；E6/E7 |
| 单条目字段 | `isValid`、`invalidMessage`、`remaining`、`unit`、`planName`、`total`、`used`、`extra`，均可选但有类型校验 | E1；E3，394–474 行 |
| 重置时间 | 通用 custom 条目没有一等 `reset_at` 字段；可在 `extra` 中展示文本。不要把 Token Plan 专用路径的倒计时能力套到 custom | E3/E6；E6 的 32–57 行表明 JSON `extra.resetsAt` 的转换只服务 Token Plan 分支 |
| 纯未知额度 | 若条目没有 `remaining` 或 `used`，`planLine` 返回 null；所有行都为空时 footer 不显示 | E6，59–99、213–216 行。不得用 0、-1 或“套餐已过期”伪造未知状态 |
| 401/其他确定性 4xx | 非 2xx 直接形成错误；401 立即透出并清 last-good | E3/E5/E10 |
| 429 | 分类为瞬时；10 分钟内可显示上次成功，之后显示失败 | E5/E10 |
| 503/其他 5xx | 同瞬时错误策略；没有旧成功时直接显示失败 | E5/E10 |
| 网络/超时 | invoke reject；React Query 重试 1 次，延迟 1500 ms；旧成功同样最多保留 10 分钟 | E4/E5 |
| `Retry-After` | **自定义脚本路径未见支持**：不读该响应头，不交给提取器，也未据此安排下一次请求 | E3 的响应处理及 E5 的固定轮询/重试逻辑；目标版本仍应实测 |
| 错误展示 | 卡片显示“额度查询失败”和原因；非 2xx 原因含 HTTP 状态及最多约 200 字节的响应正文预览 | E3，344–361 行；E6/E8 |
| 主备地址 | 每次查询一个 URL；`baseUrl` 默认取供应商主地址。未确认任何查询专用备用地址或自动切换 | E2，334–364 行；E3 的单请求结构 |
| 查询与推理隔离 | 脚本只描述一个指定 HTTP 请求；还禁止回打 CC Switch 自己的活动代理监听端口 | E2/E3，281–297 行。ROBIN2API 是否不计推理仍须由 D 实现和 B 实测共同保证 |

### 3.1 自动刷新文档与代码存在差异

v4.0.60 中文手册写“仅当供应商处于使用中状态时触发后台查询”，但同一版本的 `useUsageQuery` 不接收 `isCurrent`，`UsagePolling.test.tsx` 明确覆盖 `isCurrent:false` 仍按分钟轮询；托盘面板代码也会为未在使用中的脚本供应商补查。因此：

- **可确认**有按配置间隔自动查询的能力；
- **不能沿用旧文案断言只查当前供应商**；
- 目标版本的主界面、托盘、窗口后台和应用切换行为必须分别实测。

## 4. 建议 D 冻结的最薄通用响应

### 4.1 设计原则

通用接口保持 ROBIN2API 自己的领域语义，不直接返回 CC Switch 的 `UsageResult`。CC Switch 的 `planName`、`remaining`、`extra` 等由薄 JS 适配器生成。这样其他第三方客户端不必继承 CC Switch 的展示限制。

建议路径沿用计划的 `GET /v1/usage/quota`。首版响应只保留以下字段：

| 字段 | 类型 | 语义 |
|---|---|---|
| `scope` | string | 如 `shared_pool` 或 `current_key`；共享池不得称为个人余额 |
| `source` | string | 首版可为 `provider`；不能可靠识别时用明确未知值，不猜测 |
| `as_of` | RFC 3339 带偏移时间 string 或 null | **最后一次成功快照时间**，不是最近失败尝试时间；时间不可信时为 null |
| `stale` | boolean | 服务端按缓存策略判定；保留旧快照但刷新失败时为 true |
| `partial` | boolean | 可见范围内存在缺失账号、窗口或字段时为 true；不把部分数据伪装成完整 |
| `windows` | array | 各窗口独立返回，不跨量纲/周期求和；无可见窗口时为空数组 |
| `windows[].label` | string | 明确的窗口名和口径，如“5 小时”“每周”；不要只写“总额” |
| `windows[].remaining_percent` | number 或 null | 仅在值位于 0–100 且方向已核实时给数值；未知必须为 null，不得补 0 或 -1 |
| `windows[].reset_at` | RFC 3339 带偏移时间 string 或 null | 无可靠重置时间、空字符串或尚不可知统一归一为 null |

`remaining_percent` 未知时不得反推 `used=100`。如果上游只有已用量，只有同窗口、同单位且绝对总量也已知时才可换算剩余；否则保留未知。

### 4.2 合成 200 示例

```json
{
  "scope": "shared_pool",
  "source": "provider",
  "as_of": "2026-12-22T12:00:00+08:00",
  "stale": false,
  "partial": false,
  "windows": [
    {
      "label": "5 小时",
      "remaining_percent": 62.5,
      "reset_at": "2026-12-22T17:00:00+08:00"
    }
  ]
}
```

这是合成契约样例，不代表现有 ROBIN2API 已实现该接口，也不代表任何真实账号额度。

### 4.3 状态和错误契约

所有响应建议带 `Cache-Control: no-store`；成功响应为小型 JSON，远低于 CC Switch 的 2 MiB 上限。

| 场景 | 建议响应 | 必要行为 |
|---|---|---|
| 新鲜快照 | 200 + 上述 Body | `stale:false`，`as_of` 为最近成功时间 |
| 有用量但额度未知 | 200，`remaining_percent:null` | 窗口仍可返回；`partial:true`（若只是完整集合中的一项未知）；不得显示为 0% |
| 旧快照 | **200**，`stale:true`，保留最后成功值和原 `as_of` | 不把旧值覆盖为 0；适配器追加“旧快照”文本 |
| 凭据缺失/无效/撤销 | 401 + 小型稳定错误 Body | 不返回旧快照，不泄露是哪把 Key，不带管理细节 |
| 查询限流 | 429 + `Retry-After: <秒>` + 小型稳定错误 Body | D 仍需发标准头供其他客户端使用；不能声称 CC Switch 会自动遵守 |
| 无可用快照且刷新失败 | 503 + 小型稳定错误 Body | 不伪造全零快照；有旧快照时优先走 200 + stale |
| 多窗口 | 200，`windows` 多项 | 每项独立标签、剩余和重置；不相加 |
| 空/未知时间 | 对应时间字段为 null | 客户端显示“未知”，不得出现 1970、NaN 或 0% |

建议错误 Body 保持很小且稳定，例如：

```json
{
  "error": {
    "code": "quota_unavailable",
    "message": "暂无可用额度快照"
  }
}
```

401 使用 `unauthorized`，429 使用 `rate_limited`，503 使用 `quota_unavailable`。错误 Body 不得包含原始上游响应、邮箱、账号 ID、其他 Key、Cookie、SQL/堆栈、完整 URL 或内部错误详情。原因是 CC Switch 会把非 2xx 正文预览直接纳入可见错误文本。

### 4.4 刷新与权限约束

- 查询路由只读快照或触发受控的额度刷新，**不得调用任何模型推理端点**。
- 多次客户端轮询必须经服务端缓存、单账号合并和退避限制，不能直接放大成上游 RPC 风暴。
- 使用当前业务 Key 或专门绑定的只读查询凭据；优先最小权限的只读凭据。不得接受管理台 Cookie、CSRF Token 或管理员会话作为该接口认证方式。
- B 的本地假接口必须记录并断言：方法为 GET、无 Body、未带 Cookie/管理会话、未访问 `/v1/messages`、`/v1/responses`、Chat Completions 或其他推理路径。
- CC Switch 手册提醒用量查询本身可能消耗少量 API 请求配额。因此只能承诺“不触发模型推理、不计入本网关推理次数”，不能未经供应商确认承诺“完全零请求成本”。

## 5. 完全脱敏的 CC Switch 配置草案

### 5.1 使用方式与字段

这只是后续获授权测试时的**逐项填写草案**，不是已验证的可导入包，也不应现在写入当前客户端。

| 配置项 | 草案值/操作 |
|---|---|
| 供应商 | 获授权的隔离测试供应商；优先普通自定义/第三方类型，不选官方 OAuth 专用卡 |
| 用量模板 | **自定义**，保存后的 `templateType` 应为 `custom` |
| 启用开关 | 草案保持不启用；仅在后续隔离测试中由测试人手动启用 |
| Base URL | 不写入本文。留空则回退供应商主地址；假接口测试时由测试人填写动态测试地址 |
| API Key | 不写入本文。可留空回退供应商业务 Key，或由测试人填写专用只读查询凭据；脚本只通过 `{{apiKey}}` 引用 |
| Access Token / User ID | 不使用 |
| 超时 | 10 秒 |
| 自动查询间隔 | 初次契约测试设 0，避免后台轮询；主备和刷新测试后再评估 15 分钟，且不低于服务端允许频率 |
| 请求 | 仅 GET，无 Body，不带 Cookie、CSRF 或管理会话 |

注意：`{{apiKey}}` 等是 CC Switch 自己的脚本占位符，不是 OS 环境变量语法。本草案不使用 `${...}` 冒充通用 CC Switch 环境变量展开。

### 5.2 自定义脚本草案

```javascript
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

    var notes = [];
    if (response.scope === "shared_pool") {
      notes.push("共享池，非个人余额");
    } else if (typeof response.scope === "string" && response.scope) {
      notes.push("范围：" + response.scope);
    }
    if (response.source === "provider") {
      notes.push("上游提供方数据");
    }
    if (response.stale === true) {
      notes.push("旧快照");
    }
    if (response.partial === true) {
      notes.push("部分数据不可用");
    }
    notes.push(
      "快照时间：" +
        (typeof response.as_of === "string" && response.as_of.trim()
          ? response.as_of
          : "未知")
    );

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
      var resetAt =
        typeof item.reset_at === "string" && item.reset_at.trim()
          ? item.reset_at
          : "未知";
      var remaining = item.remaining_percent;
      var result = {
        planName: label + (response.stale === true ? "（旧快照）" : ""),
        unit: "%",
        extra: notes.concat(["重置时间：" + resetAt]).join(" · ")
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
        result.extra += " · 剩余额度未知";
      }
      return result;
    });
  }
})
```

### 5.3 适配器的已知限制（不能隐藏）

1. 非 2xx 不会运行上述提取器，401/429/503 只能依赖 CC Switch 自己的错误展示。
2. `stale`、`as_of`、`partial` 和 `reset_at` 被转为文本；通用 custom 路径没有可靠的一等字段可生成原生重置倒计时。
3. 纯未知窗口没有数值时，v4.0.60 的 `planLine` 可能把该行过滤掉；`windows:[]` 的适配结果也可能完全不显示。这是**公开展示能力缺口**，不能通过填 0 来“修复”。完整未知/无可见额度应由 ROBIN2API 管理台呈现，并在目标客户端实测记录。
4. 不把 stale 或未知映射为 `isValid:false`：该字段在卡片上会落入“套餐已过期”语义，会误导用户。
5. 若目标界面只能清楚显示一个指标，应由用户明确选择一个具名窗口（例如“5 小时剩余百分比”），其他窗口留在管理台；不得把多窗口相加或把共享池写成个人余额。
6. 该草案尚未在 QuickJS、目标 CC Switch 或目标 OS 上执行；它只是依据公开类型和运行约束准备的契约草案。

## 6. 建议的本地 fixture 与验收点

建议后续在独立测试目录建立 `fixtures/cc-switch/`，由本地假 HTTP 服务动态监听 loopback 端口。所有凭据由测试 harness 注入，fixture 不保存真实请求头值。

| 建议 fixture | 合成响应/行为 | 公开源码推导的检查点；目标 UI 仍需实测 |
|---|---|---|
| `200-fresh.json` | 第 4.2 节单个窗口，62.5% | 显示 62.50% 附近数值；标签、快照时间和重置文本可追溯；不变为已用 0 |
| `200-unknown-quota.json` | 一个窗口，`remaining_percent:null`、`reset_at:null`，`partial:true` | 不得出现 0%、-1、已用完或套餐已过期；若卡片空白，记录“纯未知不可显示”缺口 |
| `200-stale-partial.json` | 62.5% 的旧值，`stale:true`、`partial:true`，`as_of` 为过去时间 | 保留最后成功值，并在展开/悬停文本中出现旧快照、原快照时间和部分不可用；折叠态是否可见待实测 |
| `200-multi-window.json` | “5 小时”62.5% + “每周”80%，各自独立 `reset_at` | 出现 2 个套餐/可展开；逐项数值一致，不相加为 142.5%，不错误选窗口 |
| `200-null-times.json` | `as_of:null`、至少一个 `reset_at:null`，`stale:true` | 显示时间未知，不出现 1970、Invalid Date、NaN；不伪造倒计时 |
| `401-unauthorized.json` | 401，`error.code=unauthorized` | 显示额度查询失败和脱敏原因；已有旧成功时也立即透出并清 last-good |
| `429-rate-limited.json` + 响应头 fixture | 429，`Retry-After:120`，`error.code=rate_limited` | 10 分钟内可保留旧成功，之后失败；记录下一次真实请求时间，验证目标版本是否仍不遵守该头 |
| `503-no-snapshot.json` | 503，`error.code=quota_unavailable` | 无旧成功时直接失败；有旧成功时最多沿用 10 分钟；不得显示 0% |
| `timeout-delay` 假路由 | 延迟超过所设超时后返回合法 JSON | 超时错误可区分；公开版本的 reject 路径重试 1 次、间隔 1500 ms，实测请求数和时间 |
| `request-capture.jsonl` | 假服务记录脱敏的方法、路径、头名和 Body 长度 | 只有预期 GET 查询；无 Body、Cookie、CSRF/管理会话；授权值只与 harness 注入值比较，不写日志 |
| `primary-suite` / `backup-suite` | 两个隔离假服务地址复用同一组 fixture | 两个地址分别得到相同映射；不把“分别可用”写成“自动主备切换” |

### 6.1 主备地址的建议验证方式

公开能力只支持每次一个查询 URL。后续若获授权做目标实测，应在**隔离测试供应商条目**中：

1. 仅把查询 Base URL 指向主假服务，跑完 fixture 套件并保存脱敏结果；
2. 再把同一条目的查询 Base URL 改为备用假服务，重复同一套件；
3. 两次都不得改变模型协议、模型路由或代理设置；
4. 单独记录“没有证据表明查询失败会自动切备用地址”。如需自动切换，应由 ROBIN2API 对外提供同一稳定查询入口，而不是依赖这段 CC Switch 脚本。

## 7. 仍需用户提供或实测的项目

### 7.1 先补充目标信息

- CC Switch 精确版本/build（不能只写“最新版”）。
- OS、版本和 CPU 架构。
- 目标应用（Claude Code、Codex、Gemini CLI 或其他）及供应商标识/类别。
- 使用场景：只看共享池、当前 Key，还是两者；希望优先展示的窗口。
- 主地址与备用地址是否由同一凭据、同一作用域和同一数据口径提供服务。

### 7.2 目标环境实测清单

1. 目标卡片是否存在“配置用量查询”，选择自定义并保存后 `templateType` 是否确为 `custom`。
2. 200、纯未知、stale、401、429+Retry-After、503、多窗口、空时间的实际卡片、展开、悬停和托盘展示。
3. 多窗口折叠时实际选哪一项；若只允许单指标，确认用户选择的窗口与统计口径。
4. `extra` 文本是否被截断；stale/共享池警告在折叠态是否足够可见。
5. 自动查询在当前/非当前供应商、主窗口后台、托盘面板、应用切换和电脑休眠恢复后的真实触发条件。
6. 429 后是否仍按固定间隔轮询；不得仅凭界面旧值仍存在就判定遵守了 `Retry-After`。
7. 主备地址分别验证数值、作用域、窗口和错误展示是否一致；不假设自动故障切换。
8. 用假接口捕获实际出站请求，核对方法、路径、头名、Body 和重定向行为，确认没有管理 Cookie/会话。
9. 连续查询 10 次，ROBIN2API 推理请求数、推理 Token 和推理计量增量均应为 0；查询自身的限流/缓存计数可单列。
10. 保存目标版本的脱敏配置项清单、实际截图和 API 数值对照后，才能给出该目标环境的兼容性结论。

## 8. 给 B/D 的最小交接建议

- D 冻结第 4 节通用响应和错误码即可，不需要为 CC Switch 改造整个通用 API。
- B 只维护第 5 节薄脚本及第 6 节 fixture；如果目标版本显示能力不足，记录缺口并回退到管理台展示，不伪造数值。
- 429 的标准 `Retry-After` 仍应由 D 提供，但 CC Switch 适配验收必须把它标为“目标客户端是否遵守待实测”，不能列为已支持能力。
- 未知、空时间和 stale 是正常契约状态，不应通过 0、-1、当前时间或“套餐已过期”来消除 null。
- 当前第一阶段只完成公开能力调研与契约准备；真实客户端接入、配置写入和任何现场变更均需后续单独授权。

# CC Switch 契约与脱敏适配材料

状态：已在 Windows 11 x64、CC Switch v4.0.60 中完成自定义供应商条目的脚本保存与连接测试。测试使用现有 ROBIN2API 业务 Key 和真实 `/v1/usage/quota`，当时真实上游返回“部分数据不可用、无可见额度窗口”，客户端按该语义展示，未伪造 0% 或剩余值。

目标客户端未实测的部分包括多应用卡片的界面展示、托盘以及自动刷新成功后的数值回显。

## 1. 公开核查基线

- 公开版本：CC Switch v4.0.60。
- 固定源码 commit：`4e9fb3075fa6bd495bbe9da040d85c5f4272f38b`。
- 官方仓库：`https://github.com/farion1231/cc-switch`。
- 用户目标版本、OS/架构、目标应用及供应商标识均未提供；自定义脚本最早支持版本未知。

原始研究报告已复制到 `research/`，本目录的适配脚本和 fixture 是整理后的可执行契约材料，不是已导入客户端的配置。最终路由和错误码以 `../contracts/api.md` 为准；研究报告中的小写错误码仅是调研阶段建议。

## 2. 公开能力与限制

| 项目 | v4.0.60 公开代码/文档结论 | 实测状态 |
|---|---|---|
| 自定义请求 | 单个 URL、方法、字符串 Header、可选字符串 Body | 目标卡片入口待实测 |
| 占位符 | `{{apiKey}}`、`{{baseUrl}}`、`{{accessToken}}`、`{{userId}}` | 本草案只用前两个 |
| 超时 | 默认 10 秒，后端钳制 2–30 秒 | 目标版本待实测 |
| 自动查询 | 0 关闭定时轮询，但首次挂载和手动刷新仍可能查询 | 后台/托盘行为待实测 |
| 提取器输入 | 只有 JSON Body，HTTP 状态和响应头不进入 extractor | 非 2xx 不运行 extractor |
| 401 | 公开路径显示错误并清除 last-good | 目标 UI 待实测 |
| 429/503 | 公开路径可按瞬时错误保留 last-good 10 分钟 | 目标 UI 和请求时间待实测 |
| Retry-After | 公开自定义脚本路径未见读取或调度支持 | 不得标记为已支持 |
| 多窗口 | 对象数组可映射多个套餐并展开 | 折叠选择和文本截断待实测 |
| reset/stale | custom 无一等字段，只能写入 planName/extra 文本 | 不宣称原生倒计时 |
| unknown | 无数值条目可能不显示；不能补 0 或 -1 | 管理台保留完整展示 |
| 主备 URL | 一次查询只有一个 URL，未发现自动故障切换 | 只能分别配置假服务验证 |

上游公开测试源码只证明设计意图，不是本机运行结果。

## 3. 文件说明

- `robin2api-usage.js`：完全脱敏的自定义 JS 草案；只含 `{{baseUrl}}` 和 `{{apiKey}}` 占位符。
- `fixtures/cc-switch-cases.json`：200、401、429、503、unknown、stale、multi-window、null-time 合成 HTTP 样例。
- `adapter.test.cjs`：用 Node 内置测试运行器实际校验 extractor 映射；不证明 QuickJS 或目标客户端兼容。
- `research/cc-switch-capability.md`：公开能力、固定证据链接和完整限制。
- `research/gemini-capability.md`：Gemini 网页历史能力证据；当前 C2 必须禁用。

脚本不会读取环境变量、本地数据库或真实配置，不包含密钥、邮箱、Cookie、实际上游响应或固定服务地址。它只供后续获授权的隔离测试逐项填写，不能现在写入当前客户端。

## 4. 使用约束

1. 仅在普通自定义/第三方供应商的隔离测试条目中评估，不冒充官方订阅、Token Plan 或 Sub2API 内置类型。
2. 初始自动查询间隔设 0，使用本地假 HTTP 服务；凭据由测试 harness 注入，不写日志。
3. 请求只允许 GET `/v1/usage/quota`，无 Body、Cookie、CSRF 或管理会话。
4. stale、as_of、partial 和 reset_at 以文本展示；纯 unknown 不得用 0、已过期或已用完伪装。
5. 主备地址分别运行同一 fixture 套件；分别可用不等于自动主备切换。
6. 连续查询 10 次，推理请求、推理 Token 和推理计量增量应为 0；额度 RPC 成本另列。
7. 目标版本/build、OS、应用和供应商标识补齐后，仍需验证实际卡片、展开、悬停、托盘、Retry-After 和出站请求。

## 5. C2 关联边界

Gemini 研究报告没有找到可供本网关使用的公开受支持网页历史分页枚举、删除及复查 API。当前服务端和 UI 的 `all` 模式必须保持禁用，原因码为 `GEMINI_WEB_HISTORY_API_UNAVAILABLE`。

官方手动入口：

- `https://myactivity.google.com/product/gemini`
- `https://support.google.com/gemini/answer/13278892?hl=zh-Hans`
- 公开链接：`https://gemini.google.com/sharing`

模拟 fixture 不得被引用为真实全量清理能力或客户端实测兼容性证据。


## 6. 客户端脚本接入验证记录

- 客户端：Windows 11 x64，CC Switch v4.0.60；验证目标为自定义供应商条目下的 ROBIN2API 用量卡片。
- 通过客户端“配置用量查询”界面识别并保存 `robin2api-usage.js`；`templateType=custom`、`language=javascript`、`enabled=true`、`timeout=10`。脚本 SHA-256 为 `3a89a7cea1e1e17a2f2332c90a90b0fb373d7517f501d2c4f985c6fd37e0308a`。
- 先在“自动查询间隔=0”下点击客户端“测试脚本”，成功得到：`共享池，非个人余额 · 主动查询快照 · 部分数据不可用 · 快照时间：2026-12-23T09:48:53.384961569Z · 无可见额度窗口`。这证明客户端实际请求、占位符替换与 extractor 执行成功；它不代表上游有可展示的数值额度。
- 真实响应为 `scope=shared_pool`、`state=fresh`、`source=provider`、`partial=true`、`windows=[]`。管理台和客户端都不能据此显示剩余额度为 0。
- 实测后三张卡配置为每 5 分钟自动查询；配置写入前已用 SQLite 备份 API 保存客户端数据库。未改动其他供应商，未把本机数据库或任何 Key 写入仓库。
- 仍需在以后有数值窗口时确认卡片折叠/展开、悬停、托盘及旧快照样式；本次真实上游没有数值窗口，不能声明这些视觉细节已验收。
## Gemini Apps 套餐加权估算

[Gemini 使用限额](https://support.google.com/gemini/answer/16275805?hl=en) 与 [Google One 套餐比较](https://one.google.com/about/google-ai-plans/) 将标准、Plus、Pro、Ultra 5x、Ultra 20x 的相对额度列为 1、2、4、20、80。Pro 作为基准时分别为 0.25、0.5、1、5、20。此比例仅用于 Gemini Apps 的额度显示，不更改调度、路由、收费或模型权限。

每个窗口分别计算 Σ(账号权重 × 该账号剩余百分比) / Σ账号权重。仅接受主动 GetUsageInfo 返回且类型与标题匹配的 Current usage 和 Weekly limit。依据 [GxuPool 协议观察](https://github.com/ShawTim/gemini-app2api/blob/main/docs/ACCOUNT_LIFECYCLE.md) 将字段 2 按已用比例解析。Google 未承诺每个窗口严格遵循套餐比例，故标为估算。未知时间不作为重置时间。部分账号缺失或同类窗口无法可靠匹配时，保留 partial 和空窗口。单账号不需要跨账号权重。

管理员在账号详情为已确认的 Ultra 账号选 5x 或 20x。修改保存到该账号的 ultra_multiplier 字段，并记录审计。0 表示未确认。原生档位码 3/5 未证实与倍数一一对应。账号切换套餐后请核对该设置，尤其是在同一 Ultra 类别内换档时。共享查询只输出标为 plan_weighted 的百分比与脱敏标签，不输出各账号档位和权重。旧缓存需要刷新才能得到新数据。

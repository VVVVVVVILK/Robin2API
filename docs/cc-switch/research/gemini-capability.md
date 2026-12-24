# Gemini 网页历史能力调研与模拟契约

- 调研日期：2026-12-22。
- 范围：公开官方资料、只读源码审查、模拟适配层契约设计。
- 边界：未使用真实账号或 Cookie，未导出登录状态，未发起真实删除，未修改生产环境，未执行业务部署。本报告中的“已验证”只表示所列代码或公开文档可以核验，不表示已经过真实上游账号验证。

## 一、核心结论

1. **C2 自动全量清理当前不可交付，必须保持禁用。** 已审查的官方资料确认了登录用户可在 Gemini 网页应用和“My Activity”中手动查看、按条目/时间段/所有时间删除历史，也确认了 Takeout 手动导出；但没有找到可供本网关使用的、公开受支持的 Gemini 网页历史分页枚举与删除复核 API。
2. **现有代码只证明“对已知 conversation ID 发出一次删除 RPC”，不证明全量清理。** 既有源码中没有历史列表、分页游标或逐项删除后复查实现。现有模拟测试只统计删除 RPC 被调用一次，不验证真实网页对话被删除，更不验证完整历史为空。
3. **Gemini Developer API 的 Interaction 删除不能当作网页历史删除。** 官方目录中的 `DELETE /v1beta/interactions/{id}` 操作对象是开发者 API 的 `Interaction.id`，不是 Gemini 消费者网页应用的对话 ID；官方方法目录也未提供 Interaction 全量分页列表。两种资源平面不得混用。
4. **Data Portability API 也不能补齐该缺口。** 其公开 OAuth scope 全量清单没有 Gemini/Gemini Apps activity；其 v1 REST 方法是导出归档的发起、状态、重试、取消及授权重置，不是历史删除 API。手动 Takeout 能导出 Gemini 应用活动，不意味着 Data Portability API 支持同一资源。
5. **可以交付的部分**是：能力矩阵、默认禁用及官方入口行为、模拟适配层 Go 接口草案、fixture 需求。C1 可继续独立设计，但只能处理有本地创建证据的已知 ID，不能命名为“清空全部”。

C2 禁用态应展示以下官方入口，而不是提供可点击的自动全量删除：

- Gemini 历史管理：<https://myactivity.google.com/product/gemini>
- 官方历史管理说明：<https://support.google.com/gemini/answer/13278892?hl=zh-Hans>
- 公开链接单独管理：<https://gemini.google.com/sharing>

## 二、证据和状态口径

- **代码证据**：直接从仓库实际文件读取到的数据流、分支或测试代码。
- **公开文档证据**：下列 Google 官方页面在本次检索时公开展示的内容。
- **模拟证据**：现有 `httptest` 测试代码能证明的模拟行为；本次没有重新运行 Go 测试，也没有把模拟结果当作真实账号证据。
- **授权实测待确认**：必须另行使用明确授权的测试账号和专门创建的合成测试对话，本阶段未做。

状态含义：

- **已验证**：在明确标注的证据层面成立；若是“官方手动产品能力”，不代表自动 API 能力成立。
- **受限**：只有部分入口、账号类型、元数据或结果语义成立。
- **未知**：现有证据不足，必须真实授权测试或新的官方文档才能确认。
- **不支持**：在当前代码或已审查的官方受支持 API 范围内没有该能力，或该 API 的资源类型不适用于 C2；不声称未来或其他未审查产品永远不存在该能力。

## 三、官方公开来源、版本、认证和范围

除明确写出 API 版本者外，以下页面均未在抓取正文中标注发布日期或最后更新日期；因此统一记录“日期未标注，2026-12-22 检索”。页脚 `©2026` 不作为文档更新日期。

| 编号 | 官方 URL | 日期/版本 | 认证与适用范围 | 本报告采用的内容 |
|---|---|---|---|---|
| D1 | <https://support.google.com/gemini/answer/13278892?hl=zh-Hans> | 日期未标注；桌面端帮助 | 必须登录；个人账号需历史记录开启；受管账号由 Workspace 管理员控制 | 可查看历史；可删单条、日期、自定义范围、过去一小时/一天、所有时间；关闭历史后仍有约两个月的服务留存且不显示在历史中 |
| D2 | <https://support.google.com/gemini/answer/13666746?hl=zh-Hans> | 日期未标注；桌面端帮助 | 必须登录；个人账号需历史记录开启；页面说明工作/学校账号无法删除对话 | 侧边栏固定和近期对话可手动删除；相关 Gemini 历史及对话中创建的内容会一并删除；原对话和分支对话互不级联删除 |
| D3 | <https://support.google.com/gemini/answer/13743730?hl=zh-Hans> | 日期未标注；桌面端帮助 | 必须登录；Workspace 管理员可禁用分享 | 公开链接有独立管理入口，可删单个或全部链接；删公开链接不删 Gemini 历史；公开链接与历史删除的相互影响存在下述文档歧义 |
| D4 | <https://support.google.com/gemini/answer/16920332?hl=zh-Hans> | 日期未标注 | Takeout 必须登录同一 Google 账号；可能要求安全验证 | 可手动导出 Gemini 应用活动；导出不删除服务器数据；归档可能缺少申请至生成期间的变化，耗时数小时到数天 |
| D5 | <https://support.google.com/gemini/answer/14620100?hl=zh-Hans> | 日期未标注；商务/企业版帮助 | 工作/学校账号；受 Workspace 许可和管理员策略控制 | 默认保留 18 个月，管理员可改为 3/18/36 个月或关闭；清理 Workspace 应用里的 Gemini 历史不影响 Gemini 应用历史；移动应用还有删除/分享限制 |
| D6 | <https://developers.google.com/data-portability/user-guide/scopes> | 日期未标注；页面声称为全部 OAuth scopes | OAuth 用户授权；敏感/受限 scope 需应用验证，适用地区和年龄另有限制 | 全部清单没有 Gemini 或 Gemini Apps activity；`myactivity.search` 等 scope 只对应其名称所列产品，不能推定覆盖 Gemini |
| D7 | <https://developers.google.com/data-portability/reference/rest> | Data Portability API **v1**；日期未标注 | `dataportability.googleapis.com`，OAuth 用户授权 | 资源只有 accessType、archiveJobs、authorization、portabilityArchive；没有 Gemini 历史枚举或删除方法 |
| D8 | <https://ai.google.dev/api>；<https://aistudio.google.com/docs/oauth> | Gemini Developer API **v1/v1beta**；日期未标注 | `generativelanguage.googleapis.com`；API key 或 Google Cloud 项目 OAuth/ADC | 这是开发者 API 的端点与认证体系，不是消费者 Gemini 网页应用的历史管理 API；OAuth 示例也没有网页历史专用 scope |
| D9 | <https://aistudio.google.com/api-reference/all-methods>；<https://aistudio.google.com/api-reference/interactions-api>；<https://aistudio.google.com/api-reference/interactions-api?api-version=v1> | **v1beta 与 v1 分别核验**；页面日期未标注 | 开发者 API 的 Interaction 资源 | 两个版本均只列创建、取消、按 Interaction.id 获取和删除；没有网页历史资源，也没有 Interaction 历史分页列表 |
| D10 | <https://support.google.com/accounts/answer/7028918?hl=zh-Hans> | 日期未标注 | Google 账号登录；可要求额外验证 | My Activity 可要求额外验证；多账号浏览器环境可能把活动保存到默认账号，账号核对不能依赖显示名称 |
| D11 | <https://aistudio.google.com/docs/interactions-overview> | 页面说明 **2026 年 6 月 GA**；页面本身未标最后更新日期 | 开发者 API；`store=true` 的 Interaction 项目存储 | Interaction 是一轮对话/任务的记录；付费/免费层默认保留 55 天/1 天；可按已知 ID 删除或在 AI Studio 日志管理。该存储和日志页不是 Gemini 应用网页历史 |

### 分享范围的文档歧义

D1 写有“删除分享的对话并不会删除相关公开链接”，D3 又写有“如果公开链接中的对话有任何部分被提前删除，公开链接也会一并删除”。在未获官方澄清或授权测试前，不能选择其中一句来承诺自动删除后的公开链接状态。可以确认的只有：**公开链接有独立官方管理入口，且删除公开链接本身不会删除 Gemini 历史。** C2 必须把分享链接列为未保证范围。

## 四、能力矩阵

| 能力/范围 | 状态 | 已有证据 | 结论与必须补足的验证 |
|---|---|---|---|
| 已知 ID 单删：现有 Robin RPC | **受限** | **代码**：`robin_rpc.go:669–677`、`wire/robin.go:25–26,638–644`；**模拟代码**：`turn_test.go:515–600` | 能构造并发送单 ID 请求；真实 ID 是否对应用户所见同一网页对话、真实成功/不存在语义均待授权实测。该 RPC 的公开受支持地位也未由官方文档证明 |
| 已知 ID 单删：官方手动产品能力 | **已验证** | **公开文档**：D1、D2 | 只验证登录用户手动删除特定历史/对话；不能反推现有 RPC 或第三方自动 API 已受支持 |
| Interaction 按 ID 删除用于 C2 | **不支持** | **公开文档**：D8、D9、D11 | 操作对象是开发者 API Interaction，不是 Gemini 网页对话；禁止把 Robin conversation ID 传给该端点或宣称它清理网页历史 |
| 历史分页枚举：现有代码 | **不支持** | **代码**：`RobinRPCClient` 公开方法及全部 RPC 常量无列表/分页；全仓 Go 检索无 page token、ListConversations 等实现 | 只能处理执行过程中已拿到的 ID；无法发现手动聊天、旧聊天、缺页或其他未知 ID |
| 历史分页枚举：公开受支持程序 API | **不支持（本次已审查范围）** | **公开文档**：D6–D9 | Gemini Developer API 目录没有网页历史列表；Data Portability v1 没有 Gemini scope 且只导出副本。若未来出现新官方 API，必须重新记录 URL、版本、scope 并复审 |
| 官方手动历史查看/导出 | **受限** | **公开文档**：D1、D4 | 可由用户操作，但 Takeout 不是低延迟分页接口，不是删除接口，也不是删除后完整性证明 |
| 元数据：创建时间、最近活动、来源 | **未知** | **公开文档**：D1 只确认可查看提示词/条目及日期；D4 只确认可导出；**代码**无列表元数据 | 尚无受支持的自动元数据契约。不能按标题、时间或模型猜测 gateway/manual；无可信来源时必须为 unknown |
| 账号隔离 | **受限** | **代码**：账号保存 `Subject`（`store.go:31–38`），OAuth userinfo 校验 `sub`（`pkce.go:495–529`），RPC 使用 Bearer token（`robin_rpc.go:154–178`）；**公开文档**：D4、D10 | 有本地身份基础，但删除函数本身不复核远端 subject，也没有跨账号同 ID 实测。每个分页、删除、复查响应都应绑定并复核稳定 subject；邮箱不能作为唯一键 |
| 个人与工作/学校账号一致性 | **受限** | **公开文档**：D1、D2、D5 | 能力明确不一致，受管账号受管理员控制且有删除限制。默认对受管账号禁用 C2；不能因个人账号可用就推定受管账号可用 |
| 删除受理与删除确认 | **未知（现有自动路径）** | **代码**：`unaryRPC` 在 HTTP 200/gRPC 0 时只解帧，`DeleteConversation` 丢弃响应；**模拟代码**仅回空 gRPC 成功帧 | 现有 `nil` 最多表示调用未观测到错误，不能等同于网页历史已不可见或后端已彻底删除。需真实授权测试确认响应及延迟一致性 |
| 已不存在、暂时失败、超时未知 | **未知（真实上游）** | **代码**：gRPC/HTTP 错误被通用映射；删除路径没有专门 not-found 或 in-doubt 结果 | 模拟层必须先覆盖这些状态；真实映射必须另行验证，超时后不得盲目重删 |
| 删除后复查与完整性核对 | **未知（现有自动路径）** | **代码**：无 get/list/read-after-delete；引擎忽略删除错误；**公开文档**：D1 只说明启动清除流程 | 需要权威 get 或完整列表复查。“某页没看到”不能证明不存在；界面确认也只代表相应可见范围，不证明物理擦除 |
| 侧边栏近期对话 | **受限** | **公开文档**：D2；**代码**无对应枚举/复查 | 官方手动删除行为已验证，现有 RPC 是否产生完全相同效果未知 |
| Gemini 活动历史 | **受限** | **公开文档**：D1、D2；**代码**无活动历史枚举/复查 | 官方手动删除能力已验证；历史关闭时仍有不显示的约两个月留存，因此“列表为空”不等于账号无任何留存 |
| 固定对话 | **受限** | **公开文档**：D2 | 手动删除固定对话会删除相关历史；自动路径是否覆盖固定项、是否需要单独权限/复查仍待授权实测 |
| 分享/公开链接 | **未知** | **公开文档**：D1 与 D3 存在上述歧义，D3 提供独立管理入口 | 不得承诺删除对话会同时撤销全部公开链接；C2 若未来启用，应把公开链接作为独立范围、独立能力和独立复查 |
| 分支对话 | **受限** | **公开文档**：D2 | 删除原对话不会删除分支，反向也不级联；完整清单必须能单独发现分支，否则不能宣称全量 |
| 其他产品记录 | **未知** | **公开文档**：D5 明确 Workspace 应用历史与 Gemini 应用历史不是同一清理范围 | 不得把 Gemini 网页历史清理描述为所有 Google/Workspace/Gemini 数据清理 |

## 五、现有源码能证明什么、不能证明什么

### 5.1 已知 ID 删除调用链

- `internal/wire/robin.go:13–26` 定义 RobinService 地址和 `DeleteConversation` 路径；`RobinCompatVersion` 是 `1.135.1.1291`（`robin.go:28–31`）。这些字符串是项目代码事实，**不是官方公开 API 支持证明**。
- `BuildDeleteConversationRequest` 只把 conversation ID 编进字段 1（`robin.go:638–644`）。没有账号、标题、创建时间或来源清单。
- `RobinRPCClient.DeleteConversation` 使用 5 秒超时并返回 `error`（`internal/oauth/robin_rpc.go:669–677`）；底层 `unaryRPC` 用 Bearer access token（`154–178`），将限流、鉴权及其他 gRPC 错误归入通用类别（`200–214`）。
- 对 HTTP 200/gRPC 0，`unaryRPC` 只返回首个帧，空帧也可返回 `nil` 错误（`216–227`）；删除方法不解析任何删除回执。因此现有接口不能表达“已受理”“已确认”“已不存在”“超时但可能已执行”。

### 5.2 引擎即时清理边界

`internal/engine/turn.go:1277–1332` 表明：

1. 只有未保留前缀缓存、已经获得 `lastConvID` 且 RPC 非空时，才在回合末尾异步清理。
2. 删除使用后台 context 和 5 秒超时，错误被 `_ =` 丢弃；没有持久化任务、重试、复核或完成审计。
3. 清理并发信号量已满时直接放弃本次清理（`1322–1324`）。
4. 因而它连“每个网关创建的非缓存会话最终都已删除”都不能保证，更不能证明账号全量历史为空。

`internal/engine/turn_test.go:515–600` 的模拟服务在删除路径返回空 gRPC 成功帧，并断言一次性回合调用删除一次、缓存回合不调用。这是**调用调度模拟证据**，不是实际删除、历史枚举、结果复核或账号隔离证据。

### 5.3 没有历史枚举能力

对 `RobinRPCClient` 方法、RPC 常量及 Go 源码分页符号的检索只发现 ProcessQuery、用户状态、额度、条款和 DeleteConversation，没有 List/Get history、分页 token 或全量遍历器。结论应写为：**当前代码不具备历史枚举能力；已知 ID 的循环调用仍只是已知集合批删。**

## 六、C2 产品契约与启用门槛

### 当前必须实现的禁用态

- 能力查询返回 `enumeration=unsupported`、`full_clean=unsupported`，原因代码建议为 `GEMINI_WEB_HISTORY_API_UNAVAILABLE`。
- 全量预览和全量执行入口均禁用；服务端仍拒绝执行，不能只靠前端置灰。
- 显示 D1 的官方历史入口，并明确“请前往 Google 官方页面手动管理；ROBIN2API 未执行全量清理”。分享链接另给 D3 的管理入口。
- 不自动退回现有 Robin 单删 RPC，不扫描浏览器存储，不采集 Cookie，不使用私有猜测接口。
- C1 只使用本地可证明归属的已知 ID，结果按受理/确认/不存在/未知分列；不得把 C1 的成功数量解释为远端历史总量。

### 未来允许启用 C2 的最低条件

1. 有官方公开且受支持的网页历史 API，记录稳定 URL、文档日期/版本、OAuth scope、账号类型和条款适用范围。
2. 能稳定验证当前授权 subject，并在每一页、每次删除及复查时防止跨账号游标或 token 混用。
3. 能完整分页并标识清单完整性；缺页、游标失效、身份变化、清单快照变化必须阻止基于旧预览执行。
4. 能区分删除受理、删除确认、已不存在、暂时失败和超时未知，并有权威复查。
5. 用获授权的个人及受管测试账号分别验证手动、固定、分支、分享和混合来源对话；任何未覆盖范围都在 UI 中明确列出。
6. 上述任一条件不满足，C2 继续禁用；真实授权测试不得由模拟 fixture 代替。

## 七、模拟适配层 Go 接口草案

以下仅为契约草案，不是业务实现，也不要求现在接入现有 `RobinRPCClient`。接口刻意不暴露 access token、Cookie、标题或正文；凭据解析留在适配器内部。`AccountRef.ExpectedSubject` 来自本地已验证的 OIDC `sub`，不是邮箱。

```go
package geminihistory

import (
    "context"
    "time"
)

type SupportState string

const (
    SupportSupported   SupportState = "supported"
    SupportRestricted  SupportState = "restricted"
    SupportUnsupported SupportState = "unsupported"
    SupportUnknown     SupportState = "unknown"
)

type AccountKind string

const (
    AccountPersonal AccountKind = "personal"
    AccountManaged  AccountKind = "managed"
    AccountUnknown  AccountKind = "unknown"
)

type Surface string

const (
    SurfaceSidebar       Surface = "sidebar"
    SurfaceActivity      Surface = "activity"
    SurfacePinned        Surface = "pinned"
    SurfacePublicLinks   Surface = "public_links"
    SurfaceBranches      Surface = "branches"
    SurfaceOtherProducts Surface = "other_products"
)

type Origin string

const (
    OriginGateway Origin = "gateway"
    OriginManual  Origin = "manual"
    OriginUnknown Origin = "unknown"
)

type TriState string

const (
    TriUnknown TriState = "unknown"
    TriYes     TriState = "yes"
    TriNo      TriState = "no"
)

type Integrity string

const (
    IntegrityComplete   Integrity = "complete"
    IntegrityIncomplete Integrity = "incomplete"
    IntegrityUnknown    Integrity = "unknown"
)

type AccountRef struct {
    LocalAccountID  string
    ExpectedSubject string
}

type AccountIdentity struct {
    LocalAccountID string
    Subject        string
    Kind           AccountKind
    VerifiedAt     time.Time
}

type FeatureSupport struct {
    State       SupportState
    ReasonCode  string
    EvidenceURL string
}

type SurfaceSupport struct {
    Surface Surface
    Support FeatureSupport
}

type CapabilitySet struct {
    Account              AccountIdentity
    Enumerate            FeatureSupport
    DeleteKnownID        FeatureSupport
    Recheck              FeatureSupport
    OriginClassification FeatureSupport
    FullClean            FeatureSupport
    Surfaces             []SurfaceSupport
    OfficialManageURL    string
    CheckedAt            time.Time
}

type ConversationMeta struct {
    ID             string
    Origin         Origin
    CreatedAt      *time.Time
    LastActivityAt *time.Time
    Pinned         TriState
    Shared         TriState
    Surfaces       []Surface
}

type ListRequest struct {
    Account   AccountRef
    ListingID string // 同一完整枚举快照内保持不变
    PageToken string // 首页为空；后续原样传入不透明游标
    Limit     int
}

type ListPage struct {
    Account          AccountIdentity
    ListingID        string
    Items            []ConversationMeta
    NextPageToken    string
    Integrity        Integrity // 只描述本页；完整枚举要求每页 complete 且正常到末页
    IncompleteReason string
    ObservedAt       time.Time
}

type DeleteStatus string

const (
    DeleteAccepted      DeleteStatus = "accepted"
    DeleteConfirmed     DeleteStatus = "confirmed"
    DeleteAlreadyAbsent DeleteStatus = "already_absent"
    DeleteUnknown       DeleteStatus = "unknown"
)

type DeleteRequest struct {
    Account        AccountRef
    ConversationID string
    ListingID      string // 绑定冻结清单，防止跨清单/跨账号重用
    IdempotencyKey string
}

type DeleteResult struct {
    Account        AccountIdentity
    ConversationID string
    Status         DeleteStatus
    Receipt        string // 不透明、脱敏；accepted 不是 confirmed
    ObservedAt     time.Time
}

type RecheckRef struct {
    ConversationID string
    Receipt        string
}

type RecheckRequest struct {
    Account   AccountRef
    ListingID string
    Items     []RecheckRef
}

type Presence string

const (
    PresencePresent Presence = "present"
    PresenceAbsent  Presence = "absent"
    PresenceUnknown Presence = "unknown"
)

type EvidenceBasis string

const (
    BasisDirectLookup        EvidenceBasis = "direct_lookup"
    BasisCompleteListing     EvidenceBasis = "complete_listing"
    BasisProviderConfirmation EvidenceBasis = "provider_confirmation"
    BasisNone                EvidenceBasis = "none"
)

type PresenceResult struct {
    ConversationID string
    Presence       Presence
    Basis          EvidenceBasis
    Integrity      Integrity
}

type RecheckResult struct {
    Account    AccountIdentity
    Items      []PresenceResult
    ObservedAt time.Time
}

type ErrorKind string

const (
    ErrUnsupported      ErrorKind = "unsupported"
    ErrPermission       ErrorKind = "permission_denied"
    ErrIdentityMismatch ErrorKind = "identity_mismatch"
    ErrInvalidCursor    ErrorKind = "invalid_cursor"
    ErrIncompletePage   ErrorKind = "incomplete_page"
    ErrTemporary        ErrorKind = "temporary"
    ErrRateLimited      ErrorKind = "rate_limited"
    ErrTimeoutUnknown   ErrorKind = "timeout_unknown"
)

type AdapterError interface {
    error
    Kind() ErrorKind
    Retryable() bool
    RetryAfter() time.Duration
}

type Adapter interface {
    Capabilities(ctx context.Context, account AccountRef) (CapabilitySet, error)
    List(ctx context.Context, req ListRequest) (ListPage, error)
    Delete(ctx context.Context, req DeleteRequest) (DeleteResult, error)
    Recheck(ctx context.Context, req RecheckRequest) (RecheckResult, error)
}
```

### 契约不变量

1. `Capabilities` 不得通过试删来探测能力。`Enumerate`、`DeleteKnownID`、`Recheck` 或必要 Surface 任一为 restricted/unknown/unsupported 时，`FullClean` 不得为 supported。
2. 每次返回的 `AccountIdentity` 必须与 `LocalAccountID` 和 `ExpectedSubject` 同时匹配；不匹配返回 `ErrIdentityMismatch`，该账号停止处理。
3. `ListingID + PageToken` 必须绑定账号和快照。跨账号、跨快照、过期或重复异常游标返回 `ErrInvalidCursor`，不得悄悄从首页重列。
4. 只有所有页均为 `IntegrityComplete` 且按正常末页结束，调用方才可将清单标为完整。`ErrIncompletePage`、空中间页、页大小异常或游标回环均使完整性失败。
5. 上游没有可信来源字段时一律 `OriginUnknown`。C1 只接受另有本地创建证据的 `OriginGateway`，不得从标题/时间/模型推断。
6. `DeleteAccepted` 仅表示受理；`DeleteConfirmed` 才计为确认删除；`DeleteAlreadyAbsent` 单独计数；`DeleteUnknown` 进入待复查。
7. 已派发请求后超时，应同时返回 `DeleteResult{Status: DeleteUnknown}` 和 `ErrTimeoutUnknown` 类错误；调用方保留 result 和 error，先复查，不直接重试。
8. 只有 `BasisDirectLookup`、`BasisCompleteListing` 或明确的 `BasisProviderConfirmation` 可支持 absent/confirmed；“未出现在某一页”必须返回 unknown。
9. 暂时失败与超时未知分开；429 可带 Retry-After。重试必须沿用幂等键，且不得扩大冻结清单。
10. 预览调用 `List` 时删除调用数必须为零；该适配器不自行创建任务或自动调度全量删除。

## 八、fixture 需求

建议后续在统一基线的模拟模块中使用 `testdata/gemini_history/*.json`，全部使用 `acct-a/sub-a`、`conv-*` 等合成值。fixture 不包含真实邮箱、token、Cookie、标题、正文或完整上游响应。每个场景同时断言错误分类、账号身份、完整性和删除调用次数。

| fixture | 必备数据/脚本 | 必须断言 |
|---|---|---|
| `capabilities_disabled.json` | enumeration/full_clean=unsupported，带官方入口和原因码 | C2 服务端与 UI 均禁用；List/Delete 调用数为零；C1 不被误标全量 |
| `capabilities_account_types.json` | 个人账号 supported/restricted 示例与受管账号 restricted；另一账号能力 unknown | 能力按账号隔离，不用全局布尔值；受管/未知账号不能启用 C2 |
| `list_two_pages_complete.json` | 两页三记录：gateway、manual、unknown；缺 created_at；pinned/shared 含 unknown；不透明 next token；末页为空 token | 顺序和 listing_id 保持；unknown 不进入 C1；时间缺失不进入时间过滤；只有正常末页才 complete |
| `list_cross_account_same_id.json` | acct-a/sub-a 与 acct-b/sub-b 都含 `conv-same` | 联合键隔离，不去重、不串页；B 的 token 不能读取/删除 A 的项 |
| `list_identity_changed.json` | 第二页或删除前返回不同 subject | 返回 identity_mismatch；该账号停止，旧预览失效，不发删除 |
| `list_missing_page.json` | 第二页返回 incomplete_page，或中间页为空但声称有 next token | 清单不完整；C2 预览不可执行；不得把已取得第一页称为全量 |
| `list_cursor_conflict.json` | 游标跨账号、跨 listing、过期、回环各一例 | 均拒绝并需重新预览；不得自动从首页继续或扩大范围 |
| `list_new_item_during_pagination.json` | 固定清单后出现新对话，后续快照信号变化 | 新项不进入旧批次；清单版本变化使预览失效，不宣称“截至当前全部” |
| `delete_accepted_then_confirmed.json` | Delete 返回 accepted+receipt；第一次复查 unknown/present，第二次 absent+权威 basis | accepted 不计确认成功；只有后续确认才进入 confirmed；任务中间为 needs_review |
| `delete_already_absent.json` | 删除返回 already_absent，或权威复查确认事先不存在 | 与 confirmed 分列计数；不伪报“本次实际删除”，也不当作暂时失败 |
| `delete_temporary_failure.json` | 先 503 temporary，再 429 rate_limited+Retry-After，最后可脚本化成功 | 未成功项不计完成；退避有界；幂等键不变；不处理其他项的范围扩大 |
| `delete_timeout_unknown.json` | 请求已派发后无响应；复查分别脚本化为 present、absent、unknown | Delete 保留 unknown result+timeout_unknown error；禁止盲目重删；absent 需权威 basis |
| `recheck_delayed_consistency.json` | 受理后仍 present，随后 absent；另有永久 unknown | 不将第一次受理或仍 visible 当完成；unknown 保持 needs_review；完成数可逐项对账 |
| `scope_pinned_shared_branch.json` | 固定项、公开链接状态 unknown、独立分支、其他产品范围 unknown | 不因主对话删除而假定公开链接/分支消失；范围不支持时 C2 禁用或明确缩小，不能称全部范围清空 |
| `preview_has_no_side_effect.json` | 完整两页预览及禁用能力各一例 | 预览阶段 Delete 调用数严格为零；切换账号/筛选使旧 ListingID 不可用 |

另应有结构性断言：任何响应缺 `AccountIdentity`、subject 不匹配、状态枚举未知、页完整性缺失、accepted 却无 receipt、absent 却无可信 basis，都按契约错误处理，不使用 Go 零值猜测。

## 九、仍需真实授权测试账号确认的项目

本阶段未做以下验证，也不得用模拟结果替代：

1. 现有 Robin conversation ID 与用户网页所见对话的一一对应关系，以及该私有 RPC 的真实支持/条款状态。
2. 删除真实响应的受理、成功、已不存在、权限拒绝、限流和暂时失败语义；5 秒超时后请求是否可能已生效。
3. 删除后侧边栏、My Activity、固定项、Canvas/应用等内容、公开链接和分支的实际一致性及延迟。
4. 多账号下同 ID、游标跨账号、token 重新绑定到不同 subject、账号切换期间的隔离。
5. 工作/学校账号在不同 Workspace 管理员策略下的可见和可删范围。
6. 若未来找到官方受支持枚举 API：其分页去重、快照语义、缺页检测、创建/最近活动字段、来源字段及新增记录处理。

在这些证据出现前，**C2 只能交付“禁用并引导官方入口”，不能交付自动全量清理。**

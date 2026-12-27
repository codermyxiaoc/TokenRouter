# Antigravity 上游

本文描述 Antigravity 账号接入、专用 Claude/Gemini 端点、协议转换、混合调度与上游失败语义。它用于修改 Antigravity 适配器时保持平台隔离，不记录终端用户的 Claude Code 操作技巧，也不承诺上游未验证的模型能力。

## 章节导航

- [账号与凭据](#账号与凭据)：修改 OAuth 导入、刷新或账号资格时读取。
- [专用端点](#专用端点)：修改强制平台路由时读取。
- [协议适配](#antigravity_protocol_dispatch)：修改 Claude/Gemini/OpenAI 转换时读取。
- [混合调度](#混合调度)：修改与 Anthropic/Gemini 分组共用账号时读取。
- [模型与额度](#模型与额度)：修改可见模型、配额或价格归属时读取。
- [失败与恢复](#失败与恢复)：修改限流、重试、切换或凭据错误时读取。

<a id="antigravity_account_contract"></a>
## 账号与凭据

Antigravity 账号的 `platform` 为 `antigravity`。管理端通过 `/api/v1/admin/antigravity/oauth/*` 生成授权 URL、交换 code 或验证/刷新 refresh token，再使用通用账号创建/更新路径保存凭据。OAuth access token 由 token provider 在使用前刷新；project ID、subscription/tier、privacy mode、额度和上游 user agent 等属于账号/运行时元数据。

管理端还提供“静态上游”表单，但当前把它保存为 `type=apikey`；Antigravity Claude 直连和 token provider 的历史静态分支只识别 `type=upstream`。这两种类型目前不能视为等价，新的静态账号不构成完整正式支持。历史 `upstream` 账号仅用于 Claude 直连兼容。

原生兼容转发要求 `type=oauth` 的 Antigravity 账号。setup token、upstream 或 API-key 类型不能被当成原生 OAuth 兼容账号；服务应返回可操作错误而不是把不匹配凭据发送给上游。standard-tier 账号缺少必要 project ID 时也要显式拒绝。完整平台/账号分类和已知冲突见[上游账号能力矩阵](upstream_account_matrix.md)。

默认上游 User-Agent 使用 `antigravity/hub/2.42.0`，包含运行系统和架构，流式 `streamGenerateContent` 请求体按 gzip 压缩，已有环境变量/系统配置覆盖仍生效。Google AI 付费 tier 同时识别既有计划和 `g1-ultra-*-tier`、`g1-pro-*-tier`、`g1-plus-tier` 及 `g1-plus-*-tier`；模型同步选择与生成相同的有效端点，不在目录失败时切换另一个端点伪造该账号能力。

账号导入、凭据刷新和批量导入后会检查/设置适用的隐私状态。凭据、refresh token、project ID 和上游响应中的内部标识不得出现在客户端错误或模型列表中。

通用账号刷新接口可能已成功更新 token，但后续账号元数据补全失败。此时仍返回刷新后的账号，并附带可选 `warning`；后台显示警告并照常失效上游用量缓存，不能把部分成功显示为完全成功或撤销已保存凭据。

访问 token 的缓存键和刷新锁统一使用 `ag:account:<账号ID>`，同 project 的不同账号不能共用 token。失效操作同时清理当前账号键和历史 `ag:<project>` 键；project 不再作为凭据身份。多实例须全部升级才能完成隔离，旧实例仍可能按 project 写旧缓存；不需要清空整个 Redis。

## 专用端点

专用路由在 API Key 鉴权前写入 `ForcePlatform=antigravity`，因此只选择 Antigravity 账号，不受混合调度开关影响：

| 入口 | 客户端协议 | 处理 |
| --- | --- | --- |
| `GET /antigravity/models` | Claude 风格模型列表 | 返回当前 Key/分组可请求的 Antigravity 模型 |
| `POST /antigravity/v1/messages` | Anthropic Messages | 转换并转发 Claude 请求 |
| `POST /antigravity/v1/messages/count_tokens` | Anthropic token count | 路由入口保留；当前明确返回 `404`，客户端应回退本地估算 |
| `GET /antigravity/v1/models`、`/usage` | Claude 风格自省 | 模型与 Key 用量 |
| `/antigravity/v1beta/models/*` | Gemini v1beta | list/get/generate/stream/countTokens 等 Gemini 形状 |

Claude Code 可把 base URL 指向部署地址的 `/antigravity`，认证值仍是 TokenRouter API Key。Gemini 入口中的 `x-goog-api-key` 同样接收 TokenRouter Key，不是 Google 上游 key。

专用路由仍执行请求体限制、client request ID、Ops error logger、endpoint 归一化、分组和订阅/余额准入。强制平台只限制候选账号，不能绕过 Key、团队、分组或模型权限。

<a id="antigravity_protocol_dispatch"></a>
## 协议适配

原生 Gemini 的函数调用及对应返回结果缺少 ID 时，按本次对话中工具调用的顺序补齐。分组的 Gemini 原生入口仅选择最终映射为 Gemini 的 Antigravity 账号，换号时同样生效。底层适配器在接到明确的 Claude 目标时保留原始思考签名，不写入 Gemini 的占位签名。只有最终映射为 Gemini 的 Chat 请求允许输入音频。

Gemini 4 裸名显式请求 `XHIGH` 或兼容协议指定 `xhigh/max` 时，优先匹配账号已配置的 `-xhigh` 档位。没有该变体时回落至可用的 `-high`。已带档位后缀的型号仍按明确型号处理。流式分片的累计用量与末尾 `message_delta`、服务端结算共用同一份计量，避免重复累加或末帧缺项造成少计。

Antigravity 分组支持 Messages、Responses、Chat 和 Gemini GenerateContent，新建时默认启用 Messages 与 Gemini GenerateContent；四项都可关闭，迁移前已有分组启用四项。通用入口和 `/antigravity/*` 别名都按最终分组执行对应协议门禁；Gemini 模型列表 GET 不受生成协议开关影响。

Anthropic Messages 经过 Antigravity request transformer 生成上游 Gemini/内部请求形状，响应和 SSE 再恢复为 Anthropic 协议。工具定义、tool choice、thinking、缓存断点、图片输入、token 用量和停止原因都需要双向转换；schema cleaner 会移除上游不接受的 JSON Schema 表达。

转换 system 指令时，字符串或文本块开头的 `x-anthropic-billing-header:` 元数据行会被移除，后续真实指令继续保留；正文中间的同名文本不作为元数据清理。该规则只作用于 Antigravity 转换，原生 Anthropic 的计费指纹同步仍遵守其独立契约。

Antigravity 只规范化系统文本块开头固定的 Claude Agent SDK、Claude Code 或无版本号的 `You are Codex, a coding agent.` 身份句。Chat 与 Responses 在合并 `instructions`、`system` 和 `developer` 文本之前逐块处理，后续指令、用户正文及工具描述不受影响。

Claude Messages 转换会把首次模型回复前的 `system` 消息合入 `systemInstruction`。后续系统通知以 `<system-reminder>` 留在所在用户轮次，出现在工具调用与结果之间的通知等到结果之后再追加，末尾未配对的通知另起用户轮次。这样新增通知不会改写历史前缀。同一消息中的并行工具结果连续排列，目标为 Gemini 3 及以上时，工具返回的 base64 媒体附在对应 `functionResponse.parts` 内，其它目标把媒体放在整批结果之后。转换器仅在分组开启 `mcp_xml_inject` 且存在 MCP 工具时附加 XML 调用说明。

通用 OpenAI Chat Completions 和 Responses 在选到原生 Antigravity OAuth 账号时走兼容适配器：

```text
Chat Completions / Responses
  -> OpenAI-compatible normalized form
  -> Anthropic request
  -> Antigravity/Gemini upstream
  -> Anthropic response/stream
  -> original OpenAI protocol
```

管理员显式图片测试支持原生 Antigravity 账号，按实际映射后的图片模型发送 TEXT/IMAGE 输出配置，并以现有图片事件展示内联结果。成功响应使用全局有界正文限额，不用错误摘要上限截断 base64；超过正文上限明确失败。文本测试及自定义提示词保持原合同，不因新功能自动触发图片生成。文本与 Claude 形状的连接测试输出上限为 256 token（原为 1），使 gemini-4-argon、gemini-3.8-flash 等思考模型在思考之后仍能返回回答，而不是空文本。

Gemini 原生请求的结构化输出：Antigravity 上游接受 `generationConfig.responseJsonSchema`（含 snake_case 写法）但静默忽略，只有 `responseSchema` 生效；@ai-sdk/google 等客户端只发送前者。清理请求时把它改写为经过 Schema 清洗的 `responseSchema`，已有 `responseSchema` 时以其为准，未携带任何 Schema 的请求原样转发。

Chat 和 Responses 映射到 Gemini 的流式请求默认按思考配置请求摘要。将 `gateway.antigravity_gemini_omit_include_thoughts` 设为 `true` 后省略 `includeThoughts`，由上游决定是否提供摘要，不改变模型档位。Gemini 非流聚合保留每一类 part，包括 functionCall 和 thoughtSignature，末尾空文本不能覆盖已有工具调用或签名。函数后续轮次补齐所需签名时仍保留函数响应中的图片。

每次 failover attempt 都必须从原始请求重新转换，并刷新工具名回程映射。流开始后遵守共同不可切换边界。Gemini v1beta 专用入口保持 Google 错误/流形状，不经过 OpenAI envelope。

Gemini 原生 SSE 转发会拆开上游包装并重新写出 data 帧分隔，LF 和 CRLF 输入都只生成一次帧分隔。网关从 `User-Agent` 或 `X-Goog-Api-Client` 识别 `google-genai-sdk`，对 Go、Python 和低于 1.32.0 的 Node.js SDK 关闭本地注释心跳并过滤上游注释行。新版或无法判断版本的 Node.js SDK 和普通客户端保持原有心跳行为。该兼容处理不改写正常 data 事件。

兼容层把 Chat 请求中的正数 `max_completion_tokens`（缺省时使用 `max_tokens`）在转换为 Anthropic 请求前封顶为 64000；零、负数或缺省值不会覆盖转换器已有的默认上限，避免超大客户端参数被上游拒绝。

## 混合调度

Antigravity 账号 `extra.mixed_scheduling` 为布尔 `true` 时，可以作为 Anthropic 或 Gemini 原生分组的候选账号。缺失、`false` 或字符串 `"true"` 都视为未启用。候选账号还必须属于目标分组、状态 active/schedulable，并满足模型、额度、并发、资格和 endpoint 能力。

混合调度只扩大账号候选集，不改变请求平台的产品语义：

- Anthropic 分组的请求仍按 Anthropic 入口、分组倍率和错误形状处理。
- Gemini 分组的请求仍按 Gemini 入口和模型 URL 处理。
- 粘性会话命中已关闭混合调度的 Antigravity 账号时，必须丢弃旧绑定并重新选择原生或合格混合账号。
- 专用 `/antigravity/*` 入口永远强制平台；普通 Antigravity 分组也不因该开关混入其它平台账号。

账号的混合调度状态或分组关系变化后要重建原生平台和 Antigravity 相关调度快照，清理旧粘性状态。Anthropic 与 Antigravity Claude 不能在同一显式会话里无约束切换；会话隔离、粘性和缓存计费规则用于防止上下文跨账号语义漂移。

Gemini 混合分组的账号目录纳入开启混合调度的 Antigravity 账号，但只展示其 Gemini 模型，不混入 Claude 模型。tuple schema 的 `prefixItems` 被转换为 Gemini 支持的 `items`，并递归规范化对象属性、联合类型和数组。

客户端函数工具与内置搜索/执行工具混合时，只保留客户端函数，移除不兼容的内置工具；纯搜索请求仍保留搜索能力。兼容入口不因已经移除的搜索工具再切换搜索 fallback 模型。本次工具清理步骤保留收到的未知字段和数字精度；没有混合冲突时该步骤原样返回。这不是整条原生转换链均不重新编码的承诺。

## 模型与额度

账号配额读取、模型同步与实际转发使用相同端点。环境变量覆盖优先，未配置时 Free、Plus、Pro、Ultra 走 daily 端点，套餐信息未知或缺失的旧账号保留生产端点。一次请求连续从多个账号收到缺少原因和重置时间的 429 时，仅第一个账号进入冷却。含明确限流详情的响应仍按账号处理。

Compose 的默认、local、standalone 和 dev 变体都透传 `GATEWAY_ANTIGRAVITY_FORWARD_BASE_URL` 与 `GATEWAY_ANTIGRAVITY_FALLBACK_COOLDOWN_SECONDS`。前者覆盖上游地址，后者为正数时按秒覆盖无重置时间的 429 兜底冷却。

管理端渠道定价同步在 Anthropic 目录基础上，额外列出价格目录和 Antigravity 默认映射同时收录的 `gemini-*` 型号。此补充只用于 Antigravity 渠道，不会扩大普通 Anthropic 渠道范围。模型配额和汇总窗口的利用率保留小数。

后台批量编辑继续用 `model_mapping` 同时保存 Antigravity 白名单自映射和显式别名。保存合并两个编辑页的内容，不因当前选中的页签丢失另一类规则；精确白名单与同来源的非自映射冲突时拒绝保存，要求管理员先处理冲突。普通账号继续使用独立 `model_whitelist`，不套用该同名限制。

Antigravity 同时提供 Claude 与 Gemini 模型族。Gemini 3.6、3.7、3.8 Flash 的基础、high、low、medium 与 tiered 五种模型 ID 均进入默认模型目录和身份映射；账号存在自定义映射时，只要没有覆盖它们的通配符，这些精确直通映射仍会自动保留。

裸 Gemini 模型通过统一最终模型解析器处理：原生请求使用 `generationConfig.thinkingConfig.thinkingLevel` 或 `thinkingBudget` 选择账号映射中存在的思考变体；Messages/OpenAI 兼容请求根据转换后的 `thinking.budget_tokens` 使用同一档位规则，缺省配置按 `high` 选择。调度上下文和重试冷却键保存相同档位，避免实际请求与限流 scope 不一致。首选档位不可用时依次尝试 `high`、`medium`、`low`、`tiered`，不重复尝试首选项。管理员配置的精确映射和命中的通配符映射始终优先，包括显式原样透传；运行时自动补齐的裸名自映射不视为管理员的显式选择。请求已有思考后缀时保持常规模型映射，找不到任何变体也回到既有映射流程。

Argon 及 Claude 5.5 high/medium/low 档位加入本地目录。Claude 5.5 档位价格先查精确型号，缺失才回退其准确的 Opus/Sonnet 基础型号，避免按旧家族模糊匹配；已有独立价卡不被覆盖。裸模型显式自映射继续作为本 fork 管理员合同保留，不采用上游 v0.2.17 把所有裸名自映射重新选档的行为。

管理员同步目录在既有模型 ID 列表之外提供可选能力快照：仅存 `display_name`、`reasoning`、可选档位、输入模态、上下文与输出上限，按键更新 `extra.upstream_model_metadata`（source=upstream、UTC 更新时间）。能力只采用同一生成端点直接声明，不查询其它目录或从价格推断；未声明图片支持不添加图片能力。声明的 false 保留，固定档位只显示本档，动态档位按预算投影默认值。原始上游响应、凭据和额度不写入快照；快照仅供管理员展示，不能替代实时路由、授权或计费。已配置但上游目录不存在的型号以警告提示；运行时补齐项不当作管理员明确配置。快照写入失败返回同步失败，不影响旧列表接口。

可见模型来自默认映射、分组/渠道限制、账号资格和当前可请求解析；API Key 精确别名可投影到列表，目标不可请求时不展示。模型能力不能只由名称前缀推断，thinking/image 等能力由适配器与账号详情共同约束。

额度查询按账号和模型 scope 保存上游 reset/remaining 状态，并可包含 AI Credits。429/503 分类区分模型限流、credits 耗尽和共享容量不足；请求结算的 `QuotaPlatform` 必须保留 Antigravity，即使客户端从 Anthropic/OpenAI 兼容入口进入。账号成本和用户扣费仍遵守渠道计价与分组倍率边界。

## 失败与恢复

响应解包按 `response` 字段判断包装与直接格式；包装响应没有 `candidates` 时仍保留其缓存/Token 用量，直接 Gemini SSE 同样保留正文及计量。

流式计量遇到空 `usageMetadata` 或只有总计的心跳时保留此前的输入、输出与缓存累计值；有明确分项的快照（包括显式零值）按最新值替换，不逐帧累加。


- 短 `RetryInfo` 可以在同账号做一次受限等待。429 同时提供有效 `Retry-After` 和正文重置时间时取较晚值，重试后按末次限流响应决定冷却。明确 `QUOTA_EXHAUSTED` 且未由积分路径接管时直接冷却并换号，不继续同号退避。签名或预算修正重试遇到换号信号也交给调度层处理。
- 单账号模式允许有总等待上限的退避重试，多账号模式优先切换；Context 取消立即停止。
- `MODEL_CAPACITY_EXHAUSTED` 被视为共享模型容量，使用全局去重和有界重试，不能通过快速轮换账号放大上游压力。
- 粘性会话切换账号时可把普通输入按 cache-read 计费，反映缓存失效；该标志必须进入结算输入。
- OAuth credential 被刷新后仍遭拒绝时返回要求重新授权并检查 project ID 的脱敏提示，同时把账号标记为可恢复错误。
- 只有白名单中的安全上游提示可以透传；响应体日志受开关、字节上限和脱敏约束。

配额查询将访问令牌已过期标为 `access_token_expired`，上游 401 标为 `unauthenticated`。判断过期时计入 OAuth 凭据预留的五分钟刷新时间。只有缺少刷新令牌或已有明确刷新授权失效等证据时才提示重新授权，单次 401 不足以判定刷新授权失效。凭据更新后可重新读取配额，403 验证限制和 429 限流单独处理。

Gemini 原生错误响应统一构造 `application/json` 的 code/status/message，移除 details 等内部结构。message 会清理 GCP 项目标识、服务账号邮箱、敏感查询参数等身份信息；原始上游正文只留给受控的内部错误策略与诊断，不直接返回客户端。

修改适配器时应覆盖非流/流、Claude/Gemini/OpenAI 三种客户端形状、工具/thinking、单/多账号限流、混合调度关闭后的快照失效和用量归属测试。

相关文档：[上游账号能力矩阵](upstream_account_matrix.md)、[网关请求生命周期](../architecture/gateway_request_lifecycle.md)、[路由与结算](../domains/routing_and_billing.md)、[HTTP 接口边界](http_api.md)、[接口目录](index.md)。


Gemini/Antigravity 生图请求在账号映射完成、确定最终图片模型或 IMAGE 输出模态后挂载[图片执行策略](openai_upstream.md#image_attempt_routing)。同组至多两个不同账号，每账号一次生成发送，共享首次截止时间；普通文本、countTokens 与管理员指定账号探测保留原行为。带参考图使用 edit 健康范围，纯文生图使用 generate。已有图片策略的请求不进入文本同账号退避、容量循环或跨组重放；已获得 HTTP 成功后即使正文读取失败也不能换号重新生成。冷却候选只影响选择，不计真实生成发送次数。

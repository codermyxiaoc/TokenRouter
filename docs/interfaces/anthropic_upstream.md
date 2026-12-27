# Anthropic 上游

本文描述 Anthropic 平台账号、认证、协议转换、模型与缓存策略、额度限制和失败恢复边界。它不固化上游动态模型清单，也不替代公共网关请求生命周期或用户接入教程。

自适应 API Key 账号的 `/v1/messages` 和 `/v1/messages/count_tokens` 统一选用 Anthropic 协议的 Base URL；没有协议覆盖时沿用平台默认或账号普通地址，仍执行既有 URL 安全检查。其它平台的 OAuth/Setup Token 不得进入 Anthropic 原生请求构建器：消息请求返回可换号的本地协议不匹配错误，不处罚凭据；计数请求在取 token 前返回不支持。Gemini、Antigravity 和 OpenAI 的专用兼容转换继续走各自认证链路。

## 章节导航

- [账号与认证](#账号与认证)：修改 OAuth、Setup Token、API Key、Bedrock 或 Vertex 凭据时读取。
- [协议分派](#协议分派)：修改 Messages、Responses 或 Chat 转换时读取。
- [模型与请求策略](#模型与请求策略)：修改模型映射、thinking、beta 或缓存行为时读取。
- [配额与调度](#配额与调度)：修改账号资格、粘性、等待或配额信号时读取。
- [错误与诊断](#错误与诊断)：修改刷新、重试、故障转移或错误响应时读取。

<a id="anthropic_account_and_transport"></a>
## 账号与认证

目标为官方 Ollama Cloud 的 API Key 账号使用 Bearer 认证，构造 Messages、计数和管理员测试请求时只保留一层 `/v1`。过大的 Messages 输出预算遵守账号的 `ollama_max_tokens_cap`，默认 65,535。其它中转继续遵守原有地址和账号认证配置。

Anthropic 管理端正式支持以下账号：

| 类型 | 上游认证和边界 |
| --- | --- |
| `oauth` | 使用 access/refresh token；后台刷新服务和请求路径 token provider 都可刷新临近过期凭据 |
| `setup-token` | 使用推理范围的 setup token；按保存的 access token 转发，不等同于可刷新完整 OAuth 账号 |
| `apikey` | 使用 Anthropic API Key 或配置的 Bearer 方案，可配 base URL 和 Header override |
| `bedrock` | `sigv4` 使用 AWS 凭据和区域签名；`apikey` 使用 Bedrock API Key；可配置全局端点和模型映射 |
| `service_account` | 使用 Google Service Account 换取 Vertex AI token，并携带 project/location 等 Vertex 上下文 |

Claude 浏览器 OAuth 固定从 `https://claude.com/cai/oauth/authorize` 发起授权，token 交换仍使用 `https://platform.claude.com/v1/oauth/token`，回调仍是 `https://platform.claude.com/oauth/code/callback`。三者分别承担授权、换取凭据和接收授权码，不能因域名相近而互相替换。

`upstream` 和其它历史类型即使能被通用导入器保存，也没有 Anthropic 平台的正式 token provider 契约。完整分类见[上游账号能力矩阵](upstream_account_matrix.md)。所有 base URL、代理和自定义 Header 仍受[上游传输安全](../operations/upstream_transport_security.md)约束。

API Key 账号的 Messages 地址由 `buildAnthropicMessagesURL` 统一构造，正式转发、透传与管理员账号测试共用：默认追加 `/v1/messages?beta=true`；只有 base URL 精确是 Cloudflare 账号级 REST 端点（`https://api.cloudflare.com/client/v4/accounts/<id>/ai`）时省略 `?beta=true`，因为该端点会拒绝 beta 查询参数。Cloudflare 原生 AI Gateway 等其它地址保持原样。

Bedrock EventStream 解码在分配内存前校验帧长度：头部不超过 128 KiB、负载不超过 16 MiB，且头部长度不能超过帧总长。伪造的帧头不能让单个连接申请约 4 GiB 内存。

<a id="anthropic_protocol_dispatch"></a>
## 协议分派

Anthropic 的 Chat/Responses 兼容流在客户端断开后继续有界读取上游，合并累计用量后交给原账本结算；没有配置读超时时，断连后的读间隔上限为 180 秒。上游未给合法终态就结束、读取失败或闲置超时，不再伪装为正常完成，在线客户端收到协议内错误事件；已有实际用量仍按观测结果处理。显式上游流错误只在尚无业务输出和可计费用量时具备重试资格，不能因下游断开而重放生成。显式 `event:error` 优先于先前的停止标记与断连状态，不能被记录为成功；在线错误沿用原不计费合同，但已观测用量仍会阻止重放。断连后的排水错误保留用量和失败事实，只交原账本结算一次，不再补写客户端响应。

兼容流按 SSE 事件读取，接受注释、`id` 字段、多行 `data` 与 CRLF；完整 JSON 仍及时交付，兼容省略事件间空行的历史格式。`event:error` 是权威错误标签，载荷缺少或写入冲突的 `type` 不能把它变成成功。聚合后的单个事件同样受 `MaxLineSize` 与 4096 行上限约束，不能用多行绕过大小限制；读错误在尾部事件分派后仍保留。

Anthropic 原生入口是 `POST /v1/messages` 和 `POST /v1/messages/count_tokens`。同一 Anthropic 分组还可从 OpenAI Chat Completions 和 Responses 入口进入：处理器先把客户端形状归一化为 Anthropic 请求，按 attempt 选账号并转发，再把非流或 SSE 结果恢复成原协议。

Anthropic 分组支持 Messages、Responses 和 Chat，新建时默认只启用 Messages；三项都可关闭，迁移前已有分组按旧行为启用三项。被关闭的协议会在读取正文和账号调度前返回对应客户端形状的 `403`，不会产生上游 attempt 或结算。

Claude Code-only 分组的 Chat/Responses 入口可使用配置的传统 fallback，但仅限普通 Key 或前缀复合 Key；智能路由继续拒绝该降级，不能跳出有序候选。降级链中的目标必须启用、允许该用户及当前客户端协议，并位于指定订阅的覆盖范围内；当前兼容处理器只接受 Anthropic/Antigravity 目标，其它平台仍返回 `403`。账号选择与渠道准入使用服务解析出的降级组，原 Key 的计费主体及资金检查保持不变；没有合法目标或链路循环时在选号前拒绝。

API Key 和 OAuth/Setup Token 使用 Anthropic HTTP 路径；Bedrock 走独立签名与响应适配；Service Account 走 Vertex Claude 路径。协议转换不能抹平这些传输差异，尤其是 beta header、模型名称、错误结构和 token usage 的来源。

流式请求只在首个客户端分块写出前允许重试或换账号。每次 attempt 都从原始请求重建转换状态，工具名、停止原因、thinking block、usage 和错误事件必须与客户端协议一致。

Anthropic 转 Chat 的普通桥和国产供应商原生桥在实际收到上游 usage 时发送一次末尾用量块，不因客户端省略或关闭 `stream_options.include_usage` 丢弃该事实；显式零用量仍发送，缺失或 `null` 不合成用量。OpenCode 专用响应处理和其它平台保留各自协议契约。Chat/Responses 流的外发用量与内部计费共用归一化缓存桶：权威 `prompt_tokens` 或命中/未命中字段可拆出未缓存输入；只有较晚的缓存桶而无权威总量时，不推测扣减原 `input_tokens`。重复累计用量事件不重复累加，供应商速度字段与客户端断连后的既有排水计费保持原语义。

Anthropic 转 Chat 的普通桥仅把实际收到的上游 `ping` 转为 SSE 注释 `: ping` 并刷新，不凭空生成业务分块，也不计入首个正文延迟。该兼容不新增 Antigravity 首内容之前的定时心跳，不改变其它桥的流开始及故障转移边界。

Responses 请求转换为 Anthropic Messages 时，只发送 Anthropic 入站协议可识别的内容块。OpenAI `reasoning`、`reasoning_text`、未知专有分片、空内容消息和纯空白文本块会被过滤；空白文本与合法图片并存时仅删除坏文本，保留图片。`function_call` / `function_call_output` 仍按调用 ID 转为相邻的 `tool_use` / `tool_result`，过滤过程不能破坏工具配对、角色交替或历史顺序。

Responses 工具参数转换为 Anthropic `input_schema` 时，会把根节点的 `oneOf`、`anyOf`、`allOf` 归一为单一 object，避免上游拒绝顶层联合。对象分支的属性合并保留；`oneOf`/`anyOf` 的必填字段取分支交集，`allOf` 和原根节点的必填字段取并集。同名属性的备选约束使用嵌套 `anyOf`，必须同时满足的根约束或 `allOf` 分支使用嵌套 `allOf`；本就位于属性内部的 schema 联合保持原有结构。该步骤是目标协议的兼容归一化，不承诺完整保留根 `oneOf` 的互斥性或所有跨属性分支约束；原生 Anthropic 请求不经过此转换。

<a id="anthropic_model_policy"></a>
## 模型与请求策略

Chat 和旧版 Responses 的 `messages` 在目标为 Claude 时移除历史消息中外显的推理内容。Chat 对支持签名思考的实际目标通过 `reasoning_details` 返回和回放 Claude 签名块，流式和非流式均适用。只接受本网关支持的封装，签名仍由上游验证。若签名整流总开关及对应账号子开关均启用，且签名被明确拒绝、没有已观测用量，可去掉回放思考块重试一次。改写工具引用及清理空块时保留大整数精度。

Responses 与 Messages 互转时保留拒答说明，Anthropic 的 `refusal` 终止原因映射为 `incomplete/content_filter`。不同的推理摘要段落之间补换行。SSE 心跳不计作首包。

Claude Opus 和 Sonnet 5.6 支持 `low/medium/high/xhigh/max` 五档推理，沿用各自 5.5 的基础价和缓存价。原生请求可省略思考模式或使用 `adaptive`，仅允许单独指定 `temperature=1` 或 `top_p=0.99`，不能同时指定两者，也不能携带 `budget_tokens`、`top_k` 或强制工具选择。Responses 协议桥默认使用 `adaptive/medium`，保留合法历史思考签名。稳定版 computer/browser 工具集移除旧的流式 beta。Bedrock 的标准别名和显式推理 ID 按[来源区域及账号开关](#bedrock_region_routing)解析。

原生 Messages 和 count_tokens 在选出账号后比较客户端选择的模型与最终目标。Key、渠道或账号映射将模型切换到 Claude Opus、Sonnet 5.6 或 Opus、Sonnet、Haiku 5.5 时，旧式 `thinking.type=enabled` 转为 `adaptive` 并移除 `budget_tokens`，Sonnet 5.5 还将 `disabled` 转为 `between_tools`。多协议账号实际将 Messages 转发至原生 Anthropic 端点时，同样检查最终型号。其余字段继续执行目标模型校验。仅剥离复合 Key 分组前缀、选择智能路由分组或规范化同一模型名时，沿用客户端原参数。Bedrock 继续由其 CC 兼容开关控制转换。每次换账号均按本次目标重新判断。

强制 1 小时的 OAuth 缓存策略遇到 Claude Code 摘要压缩请求时，将已有临时缓存块设为 5 分钟。管理员连接测试向 Opus 4.7、4.8、5.5、Fable 5.2 和 Mythos 5.2 发送的请求省略 `temperature`，Bedrock 探测同样处理。

Haiku 5.5 纳入默认模型、思考参数、Responses 桥和定价路径，支持 `none/low/medium/high/xhigh/max`；只允许默认采样边界，拒绝 `top_k`、同时设置 `temperature/top_p` 以及旧式 `enabled/between_tools` 思考。显式关闭思考不能再使用 `xhigh/max`。默认价超过 100K 输入上下文时使用该模型自己的阶梯，渠道显式价格与免费配置继续优先。

Haiku/Sonnet/Opus 5.5 在 Responses 往返中使用带格式标识的 Anthropic 思考信封保留原生签名或遮蔽数据，流式和非流式一致。仅识别本桥的合法结构，不把任意 OpenAI `encrypted_content` 当成 Claude 签名，不替换上游本身的签名验证；工具调用配对与历史顺序仍遵守原转换规则。

模型依次经过 Key 重定向、渠道映射和账号映射；可请求列表是分组策略、渠道和当前账号能力的交集，不是默认模型常量的直接输出。Bedrock/Vertex 的供应商模型标识可与客户端 Anthropic 名称不同，计费模型也可以由渠道单独指定。

原生 Anthropic 目录新增 `claude-opus-5-5`（Claude Opus 5.5），不替换 Opus 5 或其他旧模型，也不推断 Antigravity、OpenCode 或 Bedrock 地域路由可用性。该型号始终启用 adaptive thinking、默认 effort 为 `medium`；兼容入口为最终映射目标生成 thinking 时使用 adaptive，缺省 thinking 不能被当成关闭思考而删掉合法历史块。客户端直接指定 Opus 5.5 时，显式 `thinking=disabled/enabled` 由上游校验。强制工具选择等字段继续沿用原生校验。旧思考签名与模型、对话绑定，跨模型历史不能凭模型目录扩展保证复用。官方迁移约束见 [Opus 5.5 迁移指南](https://platform.claude.com/docs/zh-CN/models/opus-5-5/migration-guide)，价格与缓存独立条目见[模型目录与市场](model_catalog_and_marketplace.md)。

Sonnet 5.5 原生与协议桥按最终账号映射型号校验，原生映射场景先执行上述旧模式转换。随后拒绝 `thinking=enabled/disabled`、强制工具选择、非默认采样参数（只接受 temperature 1、top_p 0.99 至 1，不接受 top_k）。Responses/Chat 转换缺省使用 adaptive/high，`reasoning.effort=none` 转为 between_tools/low；between_tools 仅支持 low/medium/high 且不接受 display、budget_tokens、block_binding。合法原生思考签名可回传，任一历史签名非法则移除该次请求全部历史思考块，重试仍保留显式 between_tools。旧 Opus 的参数及局部历史清理策略不变；Responses 的不透明 encrypted_content 仍不重放为 Claude 签名。

Sonnet 5.5 的稳定 computer/browser toolset 会移除旧 fine-grained-tool-streaming beta，工具自身 eager_input_streaming 保留；此约束覆盖最终 Header override、计数、Vertex 和 Bedrock。Bedrock CC 兼容开启时才将 enabled/disabled 转为 adaptive/between_tools；Sonnet 5.5 的 output_config.effort 保留，结构化 format 沿用内联 schema 转换。区域路由仍要求已核实规则，本轮不新增未经核实的 Sonnet 5.5 默认区域映射；显式完整供应商 ID 继续按现有边界透传。

Anthropic 请求策略包括：

- beta header 过滤、补充或阻断，避免把账号不允许的实验能力直接发往上游。
- thinking、tool use、图片和长上下文的协议保真；三个入口对显式推理档位执行分组映射、上限或拒绝。`xhigh` 与 `max` 在协议转换后仍保持独立，原始和实际转发档位分别记入用量；计价口径见[路由与结算](../domains/routing_and_billing.md)。
- prompt caching、cache TTL 注入和消息缓存重写；缓存读写 token 进入用量与定价，而不是仅作为诊断字段。
- 可选 web search emulation、Claude Code 客户端约束、metadata/header 策略和长上下文计价。

<a id="anthropic_cache_and_output_config"></a>
### 缓存断点与消息级输出配置

Chat Completions 经 Anthropic 协议转发到 Claude API Key 账号时，默认补充顶层 `cache_control: {"type":"ephemeral"}`。显式传入 `false` 或 `null` 可关闭自动补充，已有 `ephemeral` 对象及其 TTL 会保留。该规则同样适用于多协议账号选用原生 Anthropic 端点的 Chat 请求，OAuth、Setup Token、Vertex 和 Bedrock 不自动添加这一断点。

OAuth 请求保留客户端 system 中的 cache_control 与 TTL。Messages 和 CountTokens 都在最终出站前执行最多四个缓存块的兜底。顶层对象也占用一个名额且优先保留，超限依次移除 tools、messages，最后才移除 system 断点。原有消息缓存重写、TTL 注入和价格口径继续按设置生效。

缓存数量收敛后按 tools、system、messages、顶层自动断点的顺序校验 TTL。最后一个 1h 断点之前的 5m 或缺省断点提升为 1h，避免伪装自动添加的短断点使用户合法请求变成上游 400。原本合法的顺序保持不变。

Claude Code 伪装 Messages 仅额外保留客户端显式请求的 structured outputs、mid-conversation-tool-changes 和 inline-tools 三个兼容 beta，仍经过现有禁用集合与模型级过滤。不能把此规则理解为转发任意 beta，也不扩张 Vertex/Bedrock 的白名单。

Claude Code 伪装链路补充中途 output_config 对应 beta；最终过滤后的 beta 与 messages[].output_config 必须一致。上游不允许该 beta 时删除消息级配置，配置移除后完全空的 system 控制消息可删除，其它正文和未知块保留。顶层 output_config.effort、原 Fast/Fallback 规则以及 Bedrock/Vertex beta 白名单保持原有边界。

<a id="bedrock_region_routing"></a>
### Bedrock 模型与来源区域

Bedrock 先将请求型号按账号映射一次，再对映射结果执行账号最终模型白名单检查，最后才解析 AWS 默认别名和地域推理 ID。白名单应填写账号映射的目标名。没有映射时按请求名检查。完整 Global ID、其它供应商型号和 ARN 同样需要通过检查。显式空白名单不限制型号，缺少该字段的旧账号仍按精确自映射项恢复白名单。普通选号、已有粘性、调度缓存、模型广场、管理员测试与正式转发遵循同一检查。拒绝时不会发起上游请求或将账号标记为故障。

Bedrock 的账号模型映射先于区域解析执行。已登记的 Claude 基础模型或完整推理 ID，由统一解析器按该型号自身的精确推理 ID、请求来源区域和 `aws_force_global` 选择最终目标；不能仅凭 `ap-`、`us-` 等区域名拼接前缀，也不能从相邻型号推断支持能力。大阪与墨尔本在支持日本、澳大利亚地域推理的型号上分别使用 `jp.`、`au.`；旧型号仍可能使用有独立来源区域限制的 `apac.`。

未开启强制全局时，默认别名和地域预设只使用当前来源区域已核实的地域推理；显式裸基础 ID 在已确认支持单区域调用的来源区域保留原样。缺少有效目标不会自动切换全球或其它地域。开启后仅选择支持该来源区域的 `global.` ID。HTTP 端点和 SigV4 签名继续使用账号原有 `aws_region`（空值默认 `us-east-1`），不把推理范围当作签名区域。GovCloud 的精确 ID 和来源区域独立核对，不能套用商业区域或推断全局支持。

Claude Opus 5.6、Sonnet 5.6 的 Bedrock 预设保存 `anthropic.claude-opus-5-6` 或 `anthropic.claude-sonnet-5-6`。账号页的“强制使用 Global 跨区域推理”默认关闭。北美支持的来源按地域使用 `us.`，印度的 `ap-south-1` 和 `ap-south-2` 仅为 Sonnet 5.6 使用 `in.`。欧洲等没有适用地域 ID 的来源如需自动选择全球配置，须显式启用该开关。已指定的两款 5.6 完整 `global.` ID 在支持的来源保留原样，开关关闭不会把普通别名自动改到全球。GovCloud 不使用全球推理，也不按商业区域推断地域 ID。调度快照保留账号来源区域和开关，避免预选与转发采用不同地域。

2026-12-24 核对 [AWS Opus 5.6 型号卡](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-opus-5-6.html)和 [AWS Sonnet 5.6 型号卡](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-sonnet-5-6.html)。使用 Opus 5.6 时，管理员还需核对 AWS 账号的数据保留要求与模型访问资格，网关不自动修改这些设置。

区域规则在 `bedrock_model_routing.go` 集中维护，并逐型号保留来源 URL 和核对日期。已确认不支持、来源区域未收录、文档未给出精确地域 ID 分别保留相应诊断，不将未核实信息表述为官方不支持。未核实组合不自动生成 ID；未知完整供应商 ID、其它平台模型及自定义 ARN 保持显式值透传，由上游验证。解析不会迁移账号数据或兼容历史错误的 `-v1` 写法，也不改变合法版本和日期后缀。

调度、可请求模型列表、正式 Bedrock 转发和管理员账号测试共用同一解析结果。无有效路由的账号在模型筛选阶段被排除，同组其它有效账号仍可使用；管理员测试给出具体模型和来源区域诊断，仅在此区域已支持全局时提示启用该选项。请求路径中的二次校验失败不会调用上游、写入凭据失效状态或发起无意义重试。普通客户端沿用既有错误格式，不暴露账号区域细节。该静态判定不代替 AWS IAM、SCP 或账号模型权限校验。

<a id="claude_billing_fingerprint"></a>
### Claude 请求指纹

Claude Code-only 约束会在 CLI UA 之后校验必需 Header、metadata 与官方 system 特征。OAuth 账号级客户端指纹只接受稳定的 `<product>/<major>.<minor>.<patch>` User-Agent，拒绝本地构建后缀、超长值和远超当前内置版本的 Claude CLI 哨兵主版本；首次创建与版本升级共用该校验，历史非法缓存会在读取时用合法客户端 UA 或默认指纹自愈，并保留原 `ClientID`。Auto mode 安全分类请求可在监视器提示词前后携带独立会话上下文块；校验器会遍历所有文本 system 块查找同时满足固定前缀、长度下限和全部结构标记的提示词，不会因附加上下文误拒，也不会仅凭上下文块放行。

Messages 和 CountTokens 的 OAuth 出站请求中，`x-anthropic-billing-header` 的 `cc_version` 必须匹配最终 User-Agent。启用 Claude Code 伪装时使用运行时 CLI 默认头（包括合法的 CLI 版本环境覆盖），即使没有账号指纹服务或指纹统一被关闭也要同步；普通指纹转发使用账号缓存 UA。三位十六进制指纹后缀包含版本和用户消息信息，版本同步时必须重算，并保持重复处理幂等、用户消息不变；该步骤在最终出站请求体构造前完成。

运行时版本依次使用后台固定版本、有效的启动环境固定值、官方自动同步结果及内置版本。每次请求只获取一次伪装 UA，计费标记与最终出站头复用同一快照，避免并发同步时版本不一致。账号默认指纹在使用时生成，存量低版本指纹会抬升至当前有效版本，保留更高版本及原 ClientID。设置语义见[数据库运行时设置](configuration.md#数据库运行时设置)。

具体启用条件可能来自全局运行设置、分组/渠道和账号 extra。层级边界见[网关策略控制](../domains/gateway_policy_controls.md)。

## 配额与调度

Chat Completions 和 Responses 转发到 Anthropic OAuth 或 Setup Token 账号时，在收到上游 2xx 响应后用响应头更新订阅用量窗口。流式和非流式共用这一采样时机，不依赖客户端是否请求用量分片。

账号必须通过状态、分组、模型、endpoint、凭据、限流和并发筛选。粘性会话尽量复用同一账号；账号失效、模型限流或策略变化会丢弃旧绑定并重新选择。等待队列只等待可能恢复的并发/限流条件，不会把永久凭据错误变成无限等待。

API Key/Bedrock 可配置本地账号配额和亲和策略。可用的上游用量/配额状态、账号优先级与近期错误可以参与资格判断或调度，但不替代用户余额、订阅和用户平台额度。Anthropic API Key 可显式启用[上游声明倍率探测](upstream_billing_probe.md)和账号倍率同步，Bedrock 不适用；声明不参与排序或评分，账号 `rate_multiplier` 只作用于账号成本统计与账号额度。Antigravity 账号只有显式启用 mixed scheduling 后才能加入 Anthropic 候选，并继续遵守 Anthropic 分组语义。

## 错误与诊断

OAuth 和 Setup Token 收到 401 时会比对本次实际凭证与数据库中的最新凭证。仅当账号仍启用且令牌已轮换，才在重试预算内用新令牌重发一次，覆盖 Messages、Chat、Responses 和 `count_tokens`。主动拉取的 OAuth 新鲜用量显示五小时及七日窗口均已恢复，且数据库中的限流时间与重置时间均未变更时，只清除该账号级限流，保留模型级限流。

`count_tokens` 的参数错误优先执行既有错误策略。普通 400 返回脱敏后的参数校验消息，不回显完整上游响应。已触发故障转移或账号隔离的请求仍按对应策略处理。

凭据临近过期优先刷新；刷新失败会更新账号错误状态并同步调度快照。401/403 需要区分 token 失效、权限或 beta/模型拒绝；429 需要区分账号、模型和共享容量；可重试 5xx/网络错误只在响应未开始时换账号。

Baseten 兼容上游明确返回“启用 reasoning 时必须为最终答案预留超过 1024 token”的特定约束时，复用现有 thinking 预算修复和有界重试。仅识别完整供应商错误特征，普通额度、上下文或泛化的 1024 错误不触发；adaptive thinking 和已满足预算的请求保持原样。

最终错误先经过平台分类，再应用管理员配置的[网关错误响应策略](gateway_error_policy.md)。错误正文、凭据、内部 project/region 和上游标识不得无条件返回客户端。排障应关联 request ID、requested/upstream model、账号 attempt、token refresh、代理/TLS 路由、限流恢复时间和结算记录。

相关文档：[网关请求生命周期](../architecture/gateway_request_lifecycle.md)、[账号调度与缓存一致性](../architecture/account_scheduling_and_cache.md)、[账号维护](../operations/account_maintenance.md)。

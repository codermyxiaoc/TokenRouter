# 接口文档目录

> 上级目录：[工程文档](../index.md)

## 范围

本分类拥有对外 HTTP 表面、配置来源以及第三方上游适配契约。内部领域不变量由领域文档拥有，部署和维护步骤由运维文档拥有。

## 文档

- [AI 网关 API 参考](api_reference.md)：当前网关方法、请求与响应，以及 `/docs` 站内文档的内容来源与页面契约，覆盖各上游平台和独立视频接口。读取时机：编写客户端集成、维护站内 API 文档、调试网关请求或核对 AI 端点时读取。
- [Seedance / 火山方舟原生视频任务](seedance_upstream.md)：显式账号能力、原生异步任务、归属隔离和完成后 token 计费。读取时机：修改方舟视频路由、任务查询/删除、模型映射或异步结算时读取。
- [独立 Video 上游](video_upstream.md)：统一入口 `/v1/videos` 与统一请求格式、账号“模型 → 协议”绑定及旧配置迁移、声明式协议模板（创建/查询路径、请求体映射、任务 ID 与状态解析、版本与快照、调试器）、厂商格式预置模板与旧方案自动改绑、模板编辑与 AI 生成、内置官方协议适配、已下线入口的 410 行为、内容下载与管理员视频测试。读取时机：修改视频入口、账号协议绑定、模板引擎、预置模板、协议转换、参数提取、内容读取或新旧视频分流时读取。
- [本地插件与宿主服务](local_plugins.md)：插件安装运行、能力授权、命名空间 KV、账号目录和只读状态 UI。读取时机：修改插件生命周期、HostService、传输绑定、插件页面或部署兼容性时读取。

- [HTTP 接口边界](http_api.md)：公共、用户、管理员、支付和网关路由族及认证/错误边界。读取时机：新增或移动路由、调整中间件、认证方式或公共响应语义时读取。
- [云端无限画布接口](cloud_canvas.md)：画布、私有素材、图片/文本/Video 与 Grok 视频/音频模型目录和执行接口，以及幂等、参考素材上限（模板推导）与参考图/参考视频短期交付边界。读取时机：修改无限画布 API、模型候选与端点、参考素材数量、执行结算或素材清理时读取。
- [配置边界](configuration.md)：默认值、YAML、环境变量、数据库运行时设置、断连等待、图片结果保留时间与首次初始化的边界。读取时机：新增配置项、修改加载优先级、设置页面或部署变量时读取。
- [tf CLI 网页导入](tf_cli_web_import.md)：Keys 页、本机回环协议、会话证明、双重确认和浏览器安全头。读取时机：修改 Keys 导入入口、URL fragment、localhost fetch、CSP 或 tf-cli 协议时读取。
- [CC Switch 导入](cc_switch_import.md)：Keys 页导入配置弹窗、全站模型搜索选择、Codex 传输和应用/模型深链接映射。读取时机：修改 CCS 导入入口、模型选择、客户端应用或深链接参数时读取。
- [上游账号能力矩阵](upstream_account_matrix.md)：十五个平台、七类账号和全部公开网关协议的正式支持、兼容保留与不支持边界。读取时机：新增平台/账号类型、修改创建导入校验、路由分派或能力承诺时读取。
- [TypeSafe、Cline 与 Command Code 上游](aggregator_upstreams.md)：独立 API Key 平台、SystemOne、旧模型清单兼容、模型协议目录、钱包隔离与冷却。读取时机：修改三个平台账号、分组、目录、用量或错误策略时读取。
- [API Key 上游用量查询](upstream_usage.md)：API Key 账号的适配器、管理员查询接口、归一化结果和浏览器缓存边界。读取时机：修改 API Key 用量查询、适配器协议、账号用量展示或查询安全策略时读取。
- [上游声明倍率探测](upstream_billing_probe.md)：API Key 账号的声明倍率查询、自动周期、可选账号倍率与上游分组文案同步。读取时机：修改倍率探测、账号同步开关、快照条件写回或全局探测周期时读取。
- [Anthropic 上游](anthropic_upstream.md)：OAuth、Setup Token、API Key、Bedrock 模型区域路由、Vertex，以及 Messages/OpenAI 兼容转换和缓存/限流契约。读取时机：修改 Anthropic 认证、协议、模型区域、beta、thinking、缓存或错误分类时读取。
- [OpenAI 上游](openai_upstream.md)：OAuth/API Key、Responses、Chat、Messages、Embeddings、Images、Realtime、首字超时、拒答与故障转移、搜索并发、Codex 指令与自动使用重置卡。读取时机：修改 OpenAI 认证、endpoint capability、WebSocket、模型或配额调度时读取。
- [Gemini 上游](gemini_upstream.md)：OAuth 变体、API Key、Vertex 双认证、模型同步、显式缓存资源与搜索计费、v1beta 原生生成与 Interactions 及兼容协议契约。读取时机：修改 Gemini 认证、project/tier、模型同步、协议转换、缓存资源及预扣、thought signature 或配额时读取。
- [Antigravity 上游](antigravity_upstream.md)：Antigravity 专用端点、混合调度及模型协议边界。读取时机：修改 Antigravity 账号、OAuth、Claude/Gemini 转换或调度隔离时读取。
- [Grok / xAI 上游](grok_upstream.md)：Grok OAuth/API Key、媒体资格、原视频任务与画布关联、管理员多模式测试和 OpenAI 兼容转发契约。读取时机：修改 Grok 登录、聊天、图片、视频及画布恢复、语音测试、计费探测或模型配置时读取。
- [Qoder 原生上游](qoder_upstream.md)：Qoder 站点、模型别名、思考能力、上下文、计费和刷新契约。读取时机：修改 Qoder 账号、模型能力、请求转换、定价或运维探测时读取。
- [OpenCode Zen / GO 上游](opencode_upstream.md)：模型协议路由、缓存会话、GO 用量和现有计费/智能路由边界。读取时机：修改 OpenCode 账号模式、三协议、会话头、模型目录或额度监控时读取。
- [MiniMax 上游](minimax_upstream.md)：MiniMax API Key、按量/Coding 模式、原生与兼容文本协议、模型和额度边界。读取时机：修改 MiniMax 账号、分组、端点、调度或上游用量时读取。
- [网关错误响应策略](gateway_error_policy.md)：最终错误规则的优先级、匹配、状态/消息改写、监控跳过和缓存一致性。读取时机：修改错误透传规则、平台错误封装或 Ops 跳过语义时读取。
- [模型目录与市场](model_catalog_and_marketplace.md)：可请求模型解析、名称别名、Codex 共有服务档位、上下文窗口与图片能力、公开分组可见性、多语言名称、品牌、渠道定价、按次与图片尺寸报价、容量和未知价格。读取时机：修改模型列表、目录查表、能力标记、市场接口、显示价格、品牌或可用性探测时读取。

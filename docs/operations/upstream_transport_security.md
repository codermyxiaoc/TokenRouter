# 上游传输安全

本文描述 TokenRouter 到模型上游的代理、连接池、TLS 指纹、目标校验和直连回退边界。入站 HTTP 限制与可信代理解析由边缘安全专题拥有，本文只覆盖出站请求。

## 章节导航

- [代理生命周期](#代理生命周期)：修改代理协议、健康、过期或回退时读取。
- [连接池隔离](#连接池隔离)：修改 client cache、HTTP/2 或账号隔离时读取。
- [TLS 指纹路由](#tls-指纹路由)：修改 profile、router 或采集器时读取。
- [目标与重定向校验](#目标与重定向校验)：修改 base URL、DNS 或 SSRF 防护时读取。
- [Header 与凭据边界](#header-与凭据边界)：修改 override 或认证传递时读取。
- [诊断与降级](#诊断与降级)：排查代理、TLS、直连和上游失败时读取。

<a id="upstream_proxy_lifecycle"></a>
## 代理生命周期

代理支持 `http`、`https`、`socks5` 和 `socks5h`，可保存过期时间、健康状态和延迟结果。管理端测试与周期健康检查使用真实代理链，但不得把代理密码写入日志或响应。

代理列表支持按名称和主机地址（含 IP）搜索，可查看最近检测所得的出口 IP、地区与时间。配置的代理主机与探测到的出口 IP 是不同字段。账号新建、编辑和批量编辑弹窗打开时刷新代理关联账号数，刷新失败时保留上次成功结果。

管理员更新代理的 `username`/`password` 使用字段存在性区分操作：省略或 JSON `null` 保留原值，显式空字符串清空；HTTP 入口继续移除首尾空白，因此全空白输入也表示清空。前端只有实际编辑过密码才提交该字段，未编辑不覆盖；账号或代理导入在复用既有代理、仅补充状态或到期元数据时省略凭据，避免旧读取值覆盖并发更新的新密码。更新继续经过现有仓储失效边界，到期、备份代理和直连回退配置沿用原契约。

代理到期后，维护服务按配置选择：

- `none`：保持账号原绑定，调度仍按不可用代理处理。
- `proxy`：沿显式 fallback proxy 链寻找启用且未过期的目标。
- `direct`：允许账号解除代理并转为直连。

fallback 链循环、全部过期或目标缺失时保留可诊断失败，不能无限递归。代理替换或解绑后必须失效受影响账号的调度快照和 HTTP client 缓存；`direct` 是明确配置的降级，不是任意代理错误后的自动绕过。

备用代理是单向多对一关系：多个主代理可以共用备用出口，也可以配置 A→B→C；创建、更新或清空 A 的备用配置不得反写 B 的备用字段。Ent 使用显式 `fallback_sources` 反向边表达该关系，数据库沿用已有 nullable 外键和普通索引，不增加迁移，也不自动改写历史链路。旧版本曾形成的循环继续按循环保护拒绝回退，应由管理员修正配置。

到期扫描的快照不是最终决策：落库前原子核对代理仍启用、仍过期，且到期时间、回退模式和目标与扫描快照一致。管理员续期或修改回退策略后，旧扫描不能覆盖新设置。多级回退继续移动当前绑定账号，同时保留最初的 `proxy_fallback_origin_id`；恢复原代理的归属不会被中间跳点覆盖。调度快照与 fork 的 Ollama 用量快照仍通过原失效路径更新。

## 连接池隔离

HTTP client 池可按 `proxy`、`account` 或 `account_proxy` 隔离，并有最大条目、空闲过期和逐出策略。隔离键还包含 TLS profile 等传输身份，防止不同账号或指纹错误复用连接。池配置变化要关闭/逐出旧 transport，不能只修改后续 key。

响应体生命周期使用独立的上游子 context。提前关闭响应体时先取消阻塞读，再串行关闭解压器和连接，避免压缩流读取与 Close 相互等待；完整读取后仍允许 keep-alive 复用。该取消只终止当前 transport 请求，不能取消父级计费 context 或已经取得的用量收尾。

普通与 TLS 指纹上游传输都显式限制 DNS/TCP 建连和 TLS 握手阶段，当前默认各为 10 秒；TCP keepalive 探测间隔为 30 秒。HTTP 代理保留调用方的建连拨号器，SOCKS5/SOCKS5H 因会覆盖 `Transport.DialContext`，其 forward dialer 必须自行携带同等上限并响应请求 context。`ResponseHeaderTimeout` 只约束建连后的响应头等待，不能替代这些阶段超时。

直连、HTTP 和 SOCKS 可以使用 TLS profile。HTTPS 代理存在单独 transport 限制；OpenAI 等路径可在代理不支持 HTTP/2 时使用受控的 HTTP/1 回退。任何回退都只改变传输协商，不改变目标 allowlist、认证和账号归属。

<a id="upstream_tls_routing"></a>
## TLS 指纹路由

TLS fingerprint profile 描述 ClientHello/HTTP 行为，账号可以直接绑定 profile，也可以绑定 router。Router 依据平台、请求和配置选择 profile、User-Agent 或 originator；结果进入连接池隔离键。配置缓存更新后需要跨实例失效，不能让同一账号长期使用不同规则版本。

TLS collector 可采集受控会话以建立或检查 profile。采集入口是管理员诊断面，不允许接收任意公网目标或把捕获的 Authorization/Cookie 作为普通样本保存。OAuth token/reset 等特殊请求可以使用专用 profile/UA，但仍遵守目标和代理校验。

OpenAI 隐私设置和 `chatgpt.com` 账号/套餐检查使用独立的 Firefox 指纹客户端，与普通推理传输分离。指纹不保证绕过站点质询；`cf-mitigated: challenge` 及兼容正文特征用于记录失败原因，辅助元数据查询失败仍遵守原有尽力补全语义。

## 目标与重定向校验

自定义 base URL 在转发和账号测试等使用入口至少经过格式与 scheme 校验。启用 `security.url_allowlist` 后，入口还要求目标命中对应 host allowlist，并按 `allow_private_hosts` 决定是否允许本地或私网字面量地址；关闭 allowlist 时只保留最小格式校验，HTTP 还必须由 `allow_insecure_http` 显式放行，启动日志会提示 SSRF 检查已关闭。

常规上游请求在 allowlist 已启用且 `allow_private_hosts=false` 时，由 HTTP client 在发起请求前和每次跳转时校验目标域名的解析结果。Images URL 回填等携带 `WithHTTPUpstreamPublicHostsOnly` 的请求始终执行同样的校验。普通直连和指纹直连还会在建立 TCP 连接前校验实际目标 IP。经代理转发时由代理控制最终连接，代理出口需要执行相应的目标限制。[出站请求的拨号校验](edge_security.md#outbound_ssrf_dial_guard)

以 HTTPS 发起的 TLS 指纹请求只接受后续 HTTPS 跳转，直连、HTTP(S) 和 SOCKS 代理使用同一规则。同主机和跨主机 HTTPS 跳转都遵守原有公网限制及十跳上限。业务明确禁止跟随跳转时直接返回上游 3xx。显式配置的初始 HTTP 请求继续进入普通传输并沿用配置的代理。

平台默认端点、管理员允许的兼容上游和对象/媒体下载可能使用不同 allowlist，但都不能直接信任上游返回的任意 URL。默认上游 host 包含 Kimi/Moonshot、Zhipu/Z.ai、DeepSeek 和 MiniMax 官方域名；MiniMax 包括 `api.minimax.io`、`api.minimax.cn` 与旧 `api.minimaxi.com`。CN 周期监控只对这些官方 host 直接运行，自定义中继即使可用于手动请求，也必须在 allowlist 已启用且显式命中时才能被后台周期访问。Grok 视频 content 等下载通过服务端凭据代理时仍需验证任务归属和最终目标。

## Header 与凭据边界

仅 API Key 账号支持管理员在覆写值中配置 `{{user_id}}`、`{{api_key_id}}`、`{{group_id}}` 或 `{{request_id}}`。`{{group_id}}` 表示认证时 Key 绑定的分组，借用备用账号池或请求内临时切组时不覆盖这个身份，排查实际执行路径应核对调度记录。这些变量会向指定上游披露对应标识，配置前需确认接收方。认证上下文缺失、变量无值或不允许解析时，整条头都不发送，同时移除客户端提供的同名头。请求 ID 会限制长度和字符范围，连接级握手不使用请求 ID。WebSocket 复用还要匹配上报身份，运维记录会遮蔽模板中的固定文字。

Header override 只对 Anthropic/OpenAI/Kimi/Zhipu/DeepSeek/MiniMax 的 API Key 账号，以及 Grok 的 API Key/OAuth 账号生效。保存时会规范化名称和值并拒绝重复或非法条目，读取旧数据时还会再次过滤。Authorization、API Key、Proxy-Authorization、Host、Cookie、会话隔离头、hop-by-hop 和 transport 控制头都在禁止名单中，不能通过账号字段覆盖。OpenAI 的 `x-codex-routing-hint` 也属于网关自有控制头：出站构造会先删除调用方与账号覆盖提供的所有大小写变体，再仅为 OAuth 请求按最终模型和有效服务层级生成，API Key 路径不得透传。

构建器通常先写入平台认证、客户端身份和会话头，再在末尾应用允许的 override；因此允许项可以有意覆盖 User-Agent 等内置头，而禁止项不会遮蔽真实凭据或固定会话身份。新增转发路径时必须复用同一套过滤与应用函数，不能直接遍历原始 credentials。

进入 Go 标准 Transport 的 `Accept-Encoding` 必须保持规范 Header 键名，避免小写 map 键与 Transport 自动追加的 gzip 头同时出现在 HTTP/1.1 或 HTTP/2 请求中。显式 identity、多编码取值与未指定时的自动压缩行为仍遵循原有传输规则。

代理 URL、API Key、OAuth token、AWS/Google 凭据和 TLS 采集内容不得进入普通错误、Ops body 或前端公开设置。错误日志只记录代理/TLS/profile ID、目标 host、阶段和脱敏分类。

## 诊断与降级

Cloudflare 1010 的明确 HTML/结构化 JSON 拦截被归为边缘访问限制，跨平台均不按账号凭据失效写入处罚；其它普通 403、真实认证失败与管理员错误策略仍按原规则处理。客户端纯取消的 499 只有在上下文明确取消、没有已观测上游错误或流错误时才跳过 Ops 故障采集；先前真实上游故障不能被随后取消掩盖。

排障顺序应区分 DNS/目标拒绝、代理连接、代理认证、TLS 握手、HTTP 协商、上游状态码和响应解析。代理健康测试成功不证明特定 TLS profile/目标可用；账号测试失败也不应立刻把共享代理永久判死。

直连回退只在代理策略允许时发生。发生回退时记录原代理、选择结果和调度失效；如果安全目标校验失败，不得通过换代理或关闭指纹绕过。

相关文档：[边缘与 HTTP 入口安全](edge_security.md)、[账号维护](account_maintenance.md)、[网关错误响应策略](../interfaces/gateway_error_policy.md)。


显式图片执行策略的生成 POST 使用请求级客户端副本禁止重定向，清空 GetBody 防止底层自动重放，并跳过 Grok CLI 的隐藏同号回退。共享客户端、普通文本、视频和下载请求的原有规则不变；只有上层明确的未受理决策可以授权备用账号发送。

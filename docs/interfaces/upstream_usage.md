# API Key 上游用量查询

本文定义 `type=apikey` 账号的上游用量查询，以及国产供应商、OpenCode GO、Cline 与 Command Code 可选的周期监控。管理员手动查询是纯展示能力，不参与 TokenRouter 调度、自动暂停、账号倍率、本地配额或结算；只有显式开启的原生周期监控可以写统一快照并按余额形成临时停调。`type=bedrock` 不在范围内，OAuth/Setup Token 的官方用量窗口仍由 `AccountUsageService` 独立维护。

## 配置

账号 `extra.upstream_usage_query` 只保存非敏感配置：

```json
{
  "enabled": true,
  "adapter": "sub2api",
  "base_url": "https://gateway.example.com"
}
```

普通 API Key 账号缺少对象时按 `enabled=true`、`adapter=sub2api` 处理，根地址复用账号现有 API Base URL。只有显式 `enabled=false` 才关闭查询。管理员可选的 `adapter` 只有 `sub2api`、`new_api` 或 `zivv`。OpenCode Zen、Zhipu payg、MiniMax payg 使用与 OpenAI API Key 相同的配置；已有原生查询的 Kimi、DeepSeek、Coding Plan 和 OpenCode GO 则忽略该字段，按平台与 `account_mode` 固定适配器。`base_url` 只能覆盖查询根地址，不能携带用户信息、查询串或片段。后端继续使用现有 HTTPS、allowlist、私网地址和 URL 格式校验。

通用协议要求上游站点实际实现对应余额/用量接口，不代表新增厂商官方余额 API。三个新增按量模式缺少配置时使用 `sub2api`；历史 Zen 若保存了 `adapter=opencode_go`，运行时兼容为 `sub2api`，不查询 GO 套餐窗口、不迁移存量数据。创建及编辑表单允许选择通用协议、覆盖查询地址和配置 New API 钱包认证；修改查询配置不改变转发端点。

API Key 永远从账号 `credentials` 读取。它不能写进 `extra`、接口响应、审计请求体、浏览器缓存或日志；用户也不能配置任意路径、方法、Header 模板或脚本。

New API 钱包若需要用户级认证，可在 `credentials` 中保存
`new_api_user_access_token`（敏感字段，只写入不回显）和可选的
`new_api_user_id`。前者只用于钱包查询，不能参与账号转发；后端响应只返回
`credentials_status.has_new_api_user_access_token`。

Cline 和 Command Code 的官方 HTTPS 账号自动使用原生 `cline` / `command_code` 适配器，自定义中继继续使用通用查询配置；TypeSafe 没有原生钱包端点。`wallets` 结果同时携带 USD 总余额、以 `balances[].kind` 区分的钱包和可选订阅窗口；`limits[].unit` 表示本窗口单位，不能把 Cline 百分比与美元混算。详情见[聚合平台钱包与冷却](aggregator_upstreams.md#provider_wallets)。

## 适配器

### Sub2API

严格请求 `GET /v1/usage`，携带 `Authorization: Bearer <api_key>`。`quota_limited` 归一化为 Key 总限额和 `rate_limits`；`unrestricted` 归一化为钱包余额或订阅。订阅的日、周、月使用量、限额、重置时间、套餐和到期时间会进入 `subscription.limits`。上游 `remaining=-1` 只在适配器内部识别为 `unlimited=true`，不会传给前端。钱包出现负余额时保留真实负数；周期限额的使用量和限额必须是有限非负数，且响应内的剩余值一致。

### New API

严格请求 API Key 专用的 `/api/usage/token/`，把 `total_granted`、`total_used` 和 `total_available` 归一化为当前 Key 的 `limits` 与 `subscription`，不写入结果的 `balance`。再读取 `/api/status` 的 `quota_display_type`、`quota_per_unit` 和可选 `usd_exchange_rate` 换算为 `USD`、`CNY` 或 `TOKENS`。`expires_at` 转为 UTC 到期时间，`unlimited_quota=true` 归一化为 `subscription.unlimited=true`，即使上游同时返回整数溢出的负额度也忽略这些字段，不向前端传递哨兵值。

钱包余额按以下固定顺序查询：若 token 响应包含 fork 扩展的 `user_balance_display`/`user_balance`，直接使用；否则优先使用配置的用户访问令牌请求 `/api/user/self`（可带固定的 `New-Api-User` 用户 ID），只把当前 `quota` 归一化为钱包 `remaining`，不把生命周期 `used_quota` 拼成虚构的钱包总额；最后尝试允许 API Key 访问的 `/user/balance`，解析 `balance_infos[].total_balance`。钱包余额才进入结果的 `balance`，因此即使 Key 是无限量，也不会把 `100000000` 或整数溢出值显示成余额。官方 New API 未开放 API Key 钱包端点且未配置用户访问令牌时，返回 `UPSTREAM_USAGE_WALLET_UNAVAILABLE`，不降级为 token quota。

不再请求用户级 `/v1/dashboard/billing/subscription` 或 `/v1/dashboard/billing/usage`，避免把全局额度或无限量哨兵误当作钱包；`/api/status` 失败时使用 New API 默认的 `500000` quota/单位，仅影响内部 quota 换算，不阻断钱包/Token 查询。

### Zivv

严格请求 `GET /v1/user/balance`，携带 `Authorization: Bearer <api_key>`。响应中的 `balance` 是钱包剩余余额，`total_used` 是累计已用金额；`key_limit`/`key_used` 归一化为 Key 限额，`key_limit=0` 表示不限量，`plan_name` 进入订阅计划展示。`currency` 目前支持 `USD`、`CNY` 和 `TOKENS`。Zivv 的公开开发者文档说明余额位于控制台钱包页面，适配器使用其前端生成的固定余额接口，不请求任意路径或脚本。参见 [Zivv 计费说明](https://docs.zivv.pro/billing/overview) 与 [API 端点](https://docs.zivv.pro/reference/endpoints)。

### 国产供应商

已接入的国产供应商原生适配器由账号身份自动选择，不能在管理表单中改成其它协议：

| 平台与模式 | 内部适配器 | 固定只读端点 | 归一化结果 |
| --- | --- | --- | --- |
| Kimi payg | `kimi_balance` | `/v1/users/me/balance` | CNY `balance` |
| Kimi coding | `kimi_coding` | `/v1/usages` | `PERCENT` 周期限额 |
| Zhipu coding | `zhipu_coding` | `/api/monitor/usage/quota/limit` | `PERCENT` 周期限额 |
| DeepSeek payg | `deepseek_balance` | `/user/balance` | 多币种 `balances[]`、主 `balance` 和 `available` |
| MiniMax coding | `minimax_coding` | `/v1/api/openplatform/coding_plan/remains` | `PERCENT` 五小时与每周限额 |

Zhipu payg、MiniMax payg 可显式使用上述通用站点协议手动查询，但不具备原生周期监控资格；不能配置为其它供应商的原生适配器。DeepSeek coding 不是合法账号组合，查询仍返回不支持且不发送请求。Kimi/Zhipu/MiniMax 的 coding 周期把使用百分比归一化为上限 `100`、已用百分比和剩余百分比；DeepSeek 保留全部合法币种余额，任何一个币种仍高于监控阈值时都不会因另一个低余额币种停调。五个原生适配器只解析供应商固定 JSON 响应，不执行脚本、不接受自定义方法/路径，也不直接写数据库。MiniMax 使用 Bearer API Key，HTTP 200 中的业务错误、缺少窗口或无效百分比均不能写成成功快照，详情见 [MiniMax 上游](minimax_upstream.md#minimax_usage_and_limits)。

Zhipu Coding 窗口优先解析 `TOKENS_LIMIT`；仅缺少该类型时使用 `CREDIT_LIMIT`。窗口按上游 `unit` 识别五小时（3）与每周（6），只有未知单位才根据期限排序兜底，避免周窗口先重置时被误标成五小时。两类额度不会重复相加。

适配器拒绝 HTTP 非成功、认证失败、限流、超时、重定向、超大响应体、缺字段或不一致数值。选择的适配器失败时不会自动回退到另一个协议，也不会修改账号配置。

### OpenCode GO

GO 自动选择 `opencode_go` 适配器，按账号配置的 API 根地址归一化为 `/v1/usage`，不重复已有 `/v1` 且保留中继路径前缀，归一化五小时、周、月窗口；Zen 仅使用管理员选择的通用站点协议。手动查询不改变调度；已有的显式周期监控开关可包含 GO，并使用同一身份绑定快照供 GO 阈值和 429 恢复判断，详见 [OpenCode 用量与调度](opencode_upstream.md#opencode_usage_and_scheduling)。

## 管理员接口

- `POST /api/v1/admin/accounts/:id/upstream-usage/query`
- `POST /api/v1/admin/accounts/upstream-usage/query/batch`，请求体为 `{ "account_ids": [1, 2] }`，最多 100 个正整数 ID。

成功结果在顶层包含 `account_id`、`adapter`、`provider`、UTC `observed_at`、`mode`、`unit`、`balance`、`balances`、`available`、`limits`、`subscription` 和 `expires_at`；未适用字段省略。New API 的 `balance` 是钱包余额，`limits`/`subscription` 是当前 Key 的配额信息；DeepSeek 的 `balances` 保存多币种钱包，coding 周期使用 `unit=PERCENT`。`mode` 为 `balance`、`quota`、`limits` 或 `subscription`。批量响应将成功结果和每个账号的结构化错误分开，单个账号失败不取消其它账号。

每次操作使用约 60 秒总超时、512 KiB 响应体上限、禁止重定向，并复用账号代理、TLS 指纹、Header Override 和 `HTTPUpstream`。查询前后重新读取账号；凭据、代理、Base URL、TLS 连接设置或规范化配置改变时返回 `UPSTREAM_USAGE_IDENTITY_CHANGED`。同一账号和配置指纹使用 singleflight，等待方可以独立取消。官方 GO 额外允许身份完全相同的账号共享并发及 30 秒成功观测，返回结果保持各账号 ID 与原观测时间；凭据、代理、TLS、认证头与查询配置仍隔离，Zen 和中继不参与。

## 前端生命周期

API Key 账号（含 Kimi、Zhipu、DeepSeek、MiniMax、OpenCode 和 Video）统一按上游余额/周期用量、本地今日统计、本地配额、查询按钮的顺序展示。本地统计与配额只在具有相应数据或配置时显示；上游查询失败、关闭或不支持不隐藏本地数据。内容组件隐藏内部查询按钮，由用量栏底部提供唯一入口，查询中禁用，失败后仍可通过该按钮重试；OAuth/Setup Token 的专属窗口和重置入口保持原有规则。

展示、按钮以及列表单次/批量查询共用资格：仅 API Key 支持，包含 Zhipu/MiniMax payg 和 OpenCode Zen；DeepSeek coding 非法组合仍不支持。显式 `extra.upstream_usage_query.enabled=false` 时关闭，缺少配置时默认启用；关闭后隐藏旧结果和查询按钮，批量操作跳过关闭或不支持的账号。这一展示同步不改变本地统计、额度或实际计费计算。查询失败展示结构化错误并可重试，不把上游缺少接口或认证失败伪装成零余额。

列表加载、滚动进入视口和自动刷新不会请求上游。管理员只能通过行内刷新按钮或批量操作触发手动查询；成功结果按管理员身份、账号 ID、`updated_at`、代理/Base URL、适配器和规范化配置写入 `sessionStorage` 五分钟，失败结果不缓存。强制刷新绕过缓存；账号保存、凭据/代理/Base URL/配置变化立即失效。该缓存只保存归一化结果，不保存任何凭据。仅账号当前模式具有原生适配器且 `extra.cn_usage_monitor_snapshot.adapter` 匹配时，列表可展示最近监控结果；通用按量模式不消费遗留的 Coding/GO 快照。

## 国产供应商周期监控

`gateway.cn_providers.monitor_enabled` 默认 `false`；启用后，后台只扫描 active、`type=apikey`、用量查询未关闭且具有固定适配器的 Kimi/Zhipu/DeepSeek/MiniMax 及 OpenCode GO 账号。Zhipu payg、MiniMax payg、OpenCode Zen 的通用手动查询不授予监控或调度快照资格。首次探测等待一个完整周期，多实例通过共享 leader lock 保证同轮只有一个执行者；整轮有总预算，每个请求有独立超时，并发受配置限制，服务关闭会取消当前轮并等待退出。

成功或失败状态统一保存到 `extra.cn_usage_monitor_snapshot`。快照包含版本、适配器、完整查询身份 hash、最近成功的归一化数据、最近尝试时间和脱敏错误码；失败只更新尝试/错误，不抹掉最近成功数据。Repository 用账号 `updated_at` 做 CAS，并在同一 SQL 中写 scheduler outbox；凭据、平台、模式、协议、代理、Base URL、TLS 或查询配置变化会清理旧快照，读取方也必须重新计算身份 hash，不能消费旧身份数据。

余额模式低于 `balance_threshold` 时，监控写入带身份 hash 的临时不可调度原因；恢复到阈值以上时只清除同一身份创建的状态。coding 的百分比窗口快照用于已有额度阈值与重置时间判断，不把百分比伪装成货币余额。官方域名可直接监控；自定义中继只有在启用 URL allowlist 且 host 命中 `security.url_allowlist.upstream_hosts` 时才允许后台自动访问。监控复用账号代理、TLS 指纹、受保护 Header Override 和 `UpstreamUsageService`，不新增 CN 专用 HTTP 管理接口。

国产 Coding Plan 账号（包括 Kimi）在转发中返回带 `usage limit`、`quota will reset` 或 `error.type=access_terminated_error` 的 403 时，按可恢复的额度耗尽处理。有效监控快照提供未来重置点时复用现有窗口选择规则写入限流截止；没有有效重置点或写入限流失败时回退短期临时停调，不将这类业务限制累计为永久凭据错误。Kimi 精确并发限制文案继续走独立临时冷却；普通按量账号的 403 不适用额度识别。管理员显式配置的自定义错误码处理仍先执行，自动恢复分类不覆盖管理员策略；请求失败记录和既有切号/智能路由边界保持不变。

<a id="cn_frequency_429"></a>
Coding Plan 的 429 默认按有效快照中最早的未来重置点冷却。响应文案命中“速率限制”“请求频率”“too many requests”或智谱过载提示“访问量过大”等特征、且不含“额度”“quota”“usage limit”“balance”等额度字样时，若快照中所有未过期窗口用量都低于 90%，判定为与额度无关的频控，改走默认 429 兜底的秒级冷却（管理端可配，默认 5 秒），避免一次并发突发把账号停到 5h 窗口结束。快照缺失、身份不符或任一窗口达到 90% 时仍按窗口冷却；快照最多滞后一个监控周期，真实耗尽被短暂当作频控时，下一次 429 或监控刷新后纠正。

`upstream_billing_probe` 由独立的[上游声明倍率探测](upstream_billing_probe.md)维护。用量查询不写倍率快照、不修改账号倍率或调度状态，也不根据余额接口结果推断上游倍率。

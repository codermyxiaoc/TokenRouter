# 上游声明倍率探测

本文定义 API Key 账号的上游倍率声明查询、自动刷新、可选账号倍率同步和分组文案同步。它与[上游用量查询](upstream_usage.md)独立，不查询钱包余额，不调用模型生成，也不改变用户价格或账号调度排序。

<a id="upstream_billing_probe_contract"></a>
## 上游协议与账号资格

仅具体平台的 `type=apikey` 账号可使用该能力；OAuth、Setup Token、Bedrock 和 Service Account 不适用。平台支持 API Key 不等于其厂商支持倍率声明：目标站点必须实现 Sub2API 的 `GET /v1/sub2api/billing`，请求使用账号自己的 `Authorization: Bearer <api_key>`。探测基于账号已有 Base URL，保留中继部署路径，不根据响应寻找新地址，也不回退到模型调用或余额接口。

只接收已知版本的账单声明结构，并校验分组倍率、用户覆盖倍率、基准倍率、高峰规则、有效倍率和观测时间的类型与一致性。快照只保存白名单字段及脱敏错误分类，不保存 API Key、原始上游正文或代理凭据。404/405 表示上游不支持，HTTP 错误、非法内容或网络失败不能被当作成功倍率。

传输复用账号的代理、TLS 指纹、受保护 Header Override 与现有 URL 安全策略；配置代理不可用时不静默直连。请求禁止重定向，使用超时及响应体上限，避免将凭据转发到上游返回的另一地址。相关安全边界见[上游传输安全](../operations/upstream_transport_security.md)。

<a id="upstream_billing_probe_settings"></a>
## 开关与展示

新建、编辑账号提供三项配置，缺失时均为关闭。

- `extra.upstream_billing_probe_enabled`：自动探测上游声明倍率。只定时维护展示快照，本身不改账号倍率。
- `extra.upstream_billing_rate_sync_enabled`：同步上游声明倍率。启用时同时开启自动探测；关闭自动探测时同步也必须关闭。
- `extra.upstream_billing_group_sync_enabled` 开启后，定时探测和管理员手动探测均在同一次请求中附带 `?include=group`。账单声明校验成功后，将上游的 `group_name`、`group_description` 分别写入本地账号名称、备注，不改变本地分组及账号归属。文案同步与倍率同步相互独立，开启文案同步同时开启探测，关闭探测时文案同步一并关闭。若同一请求明确关闭探测并开启文案同步，接口返回 HTTP 400 和 `UPSTREAM_BILLING_GROUP_SYNC_REQUIRES_PROBE`。

账号创建和编辑 API 使用同名顶层布尔字段管理开关，忽略整份 `extra` 中回传的旧状态。创建和导入为兼容历史数据可以从 `extra` 读取探测和倍率开关。文案同步会替换本地名称和备注，只接受管理员通过顶层字段明确开启，批量更新、导入 `extra` 或复制账号均不能代为开启。客户端不能通过伪造 `extra.upstream_billing_probe` 写入可信快照，复制账号也不能继承观测结果。凭据、Base URL、代理或相关身份变化使旧快照失效；已发出请求的结果不得覆盖修改后的账号。

全局配置保存在 `settings.upstream_billing_probe_settings`，内容为 `enabled` 和 `interval_minutes`。周期默认 30 分钟，允许 5–1440 分钟；全局启用只扫描显式开启自动探测的账号，不会为历史账号补开关。全局暂停周期扫描不改变账号配置，管理员仍可手动探测。

账号列表增加“上游声明倍率”列，区分未探测、成功、不支持、失败与过期快照，提供手动刷新及安全错误说明。列表刷新只读取已保存状态，不因打开页面、排序或滚动而请求上游。管理员通过账号工具菜单调整全局周期。

<a id="upstream_billing_rate_sync"></a>
## 同步与并发不变量

只有成功声明且账号明确开启同步时，才允许原子更新 `accounts.rate_multiplier`。同步值取 `resolved_rate_multiplier`，不使用探测时混入高峰因子的 `effective_rate_multiplier`。自动同步四舍五入保留四位小数，只接受规范化后 `0 < 倍率 <= 100`；零值、负数、非有限值或超界声明不改原倍率。手动设置账号零倍率的既有能力不因此取消。

探测失败保留最近成功数据并标明当前失败状态，不把旧数据描述为实时成功。同步失败、声明不受支持或数值不符合自动写回范围时，原账号倍率保持不变；快照中的 `synced_rate_multiplier` 仅记录该次实际同步值。

预览和自动同步逐字段校验文案。只接受有效 UTF-8 字符串，去掉首尾空白后忽略空值和带控制字符的值，备注允许换行、回车和制表符。名称上限为 100 字节。缺少或不合格的字段保留本地值，不影响另一个字段或倍率。文案不存入倍率快照。

自动写回在同一条 SQL 中重新检查探测与文案同步开关，并分别比对账号名称和备注的原值，保留发出请求后被管理员修改的字段。账号编辑未提交名称或备注时保留锁定行中的最新值。

后台探测通过多实例锁控制同轮执行，账号并发合并及有界批量限制避免重复查询；刷新周期带随机抖动并遵守有界 `Retry-After`，不支持的上游采用更长周期。写回使用账号身份和观测版本的原子条件校验，再次检查开关及账号倍率：人工修改、关闭同步、换凭据/代理或更晚的探测完成后，旧结果不能重新打开配置或覆盖新值。最近使用时间等无关热字段不参与探测冲突判断，避免正常转发持续阻断同步。成功写回沿用账号缓存与调度投影失效通道。

`rate_multiplier` 仍只影响账号成本统计和账号额度累计。用户余额、订阅、API Key 配额及渠道/分组定价规则保持原语义，也不重算历史使用记录。声明倍率及高峰信息不进入低倍率优先、候选排序或高级调度评分。详见[路由与结算](../domains/routing_and_billing.md)。

## 管理 API 与兼容边界

以下接口只接受管理员认证：

- `GET /api/v1/admin/accounts/upstream-billing-probe-settings`：读取全局配置。
- `PUT /api/v1/admin/accounts/upstream-billing-probe-settings`：校验并保存全局配置。
- `POST /api/v1/admin/accounts/:id/upstream-billing-probe`：主动探测单个账号，返回 `account_id` 与 `snapshot`。
- `POST /api/v1/admin/accounts/upstream-billing-probe/group-preview` 只预览上游分组文案，无需打开自动探测。返回 `group_name` 和 `group_description`，不写账号、倍率或快照。

预览请求只接受已保存的 `account_id`，或完整草稿 `platform`、`base_url`、`api_key` 和可选的 `proxy_id`。两种来源混用返回 HTTP 400。按 ID 预览沿用原账号的地址、凭据、请求头与代理。编辑时若更换地址或代理，须重新输入密钥才能预览草稿。

预览向上游发出请求时始终附带 `include=group`，只校验声明标识 `object=sub2api.key_billing`、`schema_version=1`、`billing_scope=token` 及文案。上游不支持探测（含 404/405）或两个字段均无有效文案时，成功返回两个空字符串。向上游请求失败返回 HTTP 502 和 `UPSTREAM_GROUP_PREVIEW_FAILED`，响应格式或声明标识错误返回 HTTP 502 和 `UPSTREAM_GROUP_PREVIEW_INVALID`。

创建、编辑弹窗只回填请求期间未被修改的字段，切换预览来源后忽略旧结果，提交表单才保存。列表中的“同步并保存”按账号 ID 预览后，通过普通账号更新接口直接保存与当前行不同的非空字段，不会开启自动同步。

账号开关随原创建、编辑接口保存。探测和设置操作写管理员审计，但审计内容不得包含凭据或原始上游响应。

TokenRouter 只向上游请求 `GET /v1/sub2api/billing`。本地网关不注册此路由，不通过该接口公开账单或分组文案。探测使用现有账号 JSONB 与 settings，历史迁移 `236_remove_upstream_billing_probe.sql` 在已升级数据库不重跑。旧进程仍可能清理探测字段，应完成全部实例升级后再启用新开关。

相关文档：[账号维护](../operations/account_maintenance.md)、[账号调度与缓存一致性](../architecture/account_scheduling_and_cache.md)、[配置边界](configuration.md)。

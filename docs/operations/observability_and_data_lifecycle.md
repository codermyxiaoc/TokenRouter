# 可观测性与数据生命周期

本文总览 TokenRouter 的进程日志、Ops 数据、用量记录、计费事实、审计、聚合、清理和备份如何产生、保存和失效。具体监控告警和预聚合机制由独立专题拥有；修改采集队列、运维查询、保留策略或备份范围前应先由本文路由。

## 章节导航

- [数据面的职责](#数据面的职责)：判断一条记录是否可以丢弃或清理时读取。
- [专题路由](#专题路由)：进入监控、聚合或账号维护详细文档。
- [关联与脱敏](#关联与脱敏)：修改日志字段、错误透传或查询筛选时读取。
- [后台运行时](#后台运行时)：修改队列、worker、leader lock 或心跳时读取。
- [聚合与查询](#聚合与查询)：修改仪表盘和 Ops 读取路径时读取。
- [清理与留存](#清理与留存)：删除历史数据或修改 retention 时读取。
- [请求数据缓存](#请求数据缓存)覆盖请求快照采集、时长和用户端查看缓存。[定时清空全部缓存](#request_cache_scheduled_clear)说明整表清理的触发条件和影响。
- [创作台数据生命周期](#创作台数据生命周期)：判断创作台素材与任务元数据何时失效时读取。
- [备份与恢复范围](#备份与恢复范围)：修改 dump 内容或恢复流程时读取。

## 数据面的职责

| 数据面 | 主要持久化 | 作用 | 关键边界 |
| --- | --- | --- | --- |
| 进程日志 | stdout/stderr | 启动、运行和异常诊断 | 由部署日志系统负责最终留存 |
| Ops 系统日志 | `ops_system_logs` | 索引 warning/error、HTTP access、audit 类事件 | 有界异步队列，拥塞时允许丢弃并累计健康计数 |
| Ops 错误与指标 | `ops_error_logs`、metrics/alert/heartbeat 表 | 上游错误、窗口指标、告警、任务状态 | 可关闭监控；是观测数据，不是资金账本 |
| 用量日志 | `usage_logs` 及分区/聚合表 | 用户查询、成本分析、模型/端点/时延统计 | 分析记录可异步写入并受清理策略影响 |
| 计费事实 | `billing_usage_entries`、`usage_billing_dedup`、余额/订阅/额度相关表 | 幂等扣费、配额和资金效果 | 事务性领域事实；不能通过删除用量日志撤销 |
| 操作审计 | `audit_logs`、支付/迁移专项审计表 | 记录管理员或敏感业务动作 | 与普通系统日志的保留和访问范围分开 |

用户管理按用量排序时，服务端按照筛选范围先聚合成功用量的 `actual_cost`，再排序分页。今日按站点时区自然日统计，总计采用最近 30 天。平台用量与用户列表的分平台统计使用相同归属规则，零用量用户保留，相同金额按用户 ID 排序。管理员用量表和导出将用户名与邮箱分列，图片输入、输出费用以独立数值列导出。

用量日志不是扣费账本，Ops 事件也不是请求成功的唯一证据。结算失败时保留的用量日志仍包含计算成本，但以 `actual_cost=0` 标识未成功扣费；这类记录必须与结算表对账，不能作为扣费成功的证据。排查金额时以结算事务和账单分配为准，再用 `request_id`、用户、Key、账号和时间窗口关联用量/Ops 数据。清理分析记录不会退款，也不能修复一笔错误结算。

## 专题路由

| 主题 | 规范文档 |
| --- | --- |
| Ops 指标、实时流量、错误、告警和邮件报告 | [运维监控与告警](ops_monitoring_and_alerting.md) |
| Usage/Ops 小时日聚合、水位、回填和查询降级 | [使用记录与运维预聚合](pre_aggregation.md) |
| 上游账号刷新、测试、配额探测和自动恢复 | [账号维护](account_maintenance.md) |
| 内容审核日志、风险命中和自动处置 | [内容审核与风险处置](../domains/content_moderation.md) |
| 用户平台额度的事务累计、去重与数据库准入 | [用户平台额度](../domains/platform_quotas.md) |

## 关联与脱敏

网关为每次请求生成内部 client request ID，并把归一化 endpoint、platform、requested/upstream model、用户、API Key、账号和团队等维度带入允许的用量/Ops 记录。入站 `X-Client-Request-ID` 仅作为受限的 `parent_client_request_id` 保存，用于跨 TokenRouter/Sub2API 链路排障，不参与权限、路由或结算幂等；服务生成的内部 ID 通过 `X-Sub2API-Request-ID` 暴露给下游诊断。客户端提供的 session ID 只作为显式关联字段，不从 prompt 或缓存键推导。

网关入口只接受字符受限的 `X-Client-Request-ID` 作为父级关联值；缺失或不安全时，响应回退使用服务生成的内部 ID，服务不会把生成的关联 ID加入上游请求。内部 ID 通过 `X-Sub2API-Request-ID` 响应头标识，调用方 ID 与内部 ID 均会进入访问日志，但只有内部 ID 能作为结算幂等来源。流式网关的 `http.access` 记录还会尽力写入 `request_content_length`、`account_slot_acquired_ms`、`upstream_get_conn_ms`、`upstream_got_conn_ms`、`upstream_wrote_request_ms`、`upstream_first_response_byte_ms`、`upstream_first_sse_data_ms`、`first_visible_output_ms` 和 `first_downstream_flush_ms`；`upstream_attempt_count`、各阶段计数、连接复用和写入错误字段用于识别连接池等待、重试与传输异常。阶段字段只包含时间、计数和连接复用状态，不包含请求体或凭据。

凭据、Authorization、Cookie、refresh token、支付密钥、对象存储 secret、完整上游 body 和用户提示不能直接写入日志。Gemini 的传统 `AIza` 与新 `AQ.Ab` API Key 都属于脱敏凭据，错误详情和日志不得回显完整值。上游错误只透传允许的安全字段；系统日志 sink 在落库前再次整理字段并限制长度。新增日志字段时要同时检查：结构化 logger、Ops sink 的字段白名单/脱敏、管理端 DTO、导出和测试夹具。

独立 Video 创建请求收尾时输出一次脱敏传输统计，记录账号 ID、端点类型、目标主机名、请求/响应字节数、耗时、HTTP 状态、故障分类，以及连接取得、请求写入和响应首字节的观测。它用于区分大参考图上传等待与上游响应等待，不记录完整 URL、请求头、正文或原始异常文本，也不改变重试、超时、预扣或受理核对规则。缺少传输回调时不能据此断言上游未收到请求。

多实例中每条系统日志带 host，便于区分进程来源。关联 ID 不是授权凭据；管理端详情、实时流和 WebSocket 仍必须经过管理员鉴权与相应 step-up 门禁。

## 后台运行时

多数观测和维护能力在依赖注入时启动，在应用 cleanup 中停止。它们不是一个统一队列，故障和交付保证各不相同：

- Usage record worker 使用有界队列；默认拥塞策略可同步降级，也支持 sample/drop。队列深度、成功、失败、丢弃和同步降级计数必须进入运行时诊断。显式 drop/sample 溢出仍按运维配置丢弃；池已停止的关停窗口则使用独立提交状态，计费任务在调用侧内联同步兜底。
- Ops system log sink 只索引选定等级/组件，按批写 PostgreSQL；队列满时不阻塞主请求，而是增加 dropped counter。落库连续失败后从 2 秒开始指数退避，最长 60 秒；退避期间直接丢弃观测批次并计入 dropped，避免日志链路持续占用数据库连接，任意一次成功会立即恢复正常写入。停止时会尽力排空。
- 运维指标采集器、小时/日聚合器、告警评估器、计划报告和清理任务各自维护周期、开关、leader lock 与 job heartbeat。
- Usage cleanup 任务持久化为 pending/running/succeeded/failed/canceled，分批删除；进程中断后 stale running 任务可以重新抢占继续执行。
- Audit、scheduler snapshot outbox、幂等记录和批量图片清理有各自 worker。不能用某一 worker 健康推断整个后台体系健康。

需要全局唯一执行的任务优先使用 Redis leader lock，部分服务在 Redis 不可用时回退 PostgreSQL advisory lock。锁失败通常应跳过本轮而非并发执行；管理恢复时应先确认 heartbeat、锁 TTL 和数据库维护状态，不能直接启动第二套清理任务。

关闭 Ops hard switch 会禁止其采集/查询能力，但不应关闭网关核心转发和计费。数据库运行时设置通过原子快照供热路径读取，并由后台刷新在多实例间最终同步；设置读取失败时要遵守各服务定义的 fail-open/fail-closed 语义。

## 聚合与查询

原始 `usage_logs`、Ops 原始事件和系统指标是聚合来源，hourly/daily rollup 及缓存是读取优化。仪表盘、趋势、直方图、SLA 和排名查询可以按配置选择预聚合或原始表，并在覆盖不足时回退；任何聚合结果都不参与余额或订阅扣减。

聚合作业按闭合时间桶推进 watermark，避免把仍变化的当前桶当作完整历史。回填、重算或清理后要使受影响的 dashboard/查询缓存失效，并检查覆盖区间；不能只看“任务成功”就假设所有时间范围都已可由 rollup 回答。

实时 Ops 视图来自短窗口查询、运行时计数器和 WebSocket 推送。它适合排障而非长期审计；页面显示空数据时要区分监控关闭、过滤条件、聚合覆盖、采集丢弃、查询超时和确实没有流量。

管理员用量列表跳过完整计数时，`total_is_lower_bound` 表明当前总量只是已确认的下限。预读的额外一行计入下限，列表不重复显示该行。清理对话框只展示后端支持的范围，保留团队、分组、请求类型和计费类型。列表的压缩状态与计费模式不作为清理条件，提交前应核对预览范围。

## 清理与留存

Ops cleanup 按运行时设置清理错误日志、系统日志、指标/聚合、告警、心跳及清理审计等表，并以批处理和暂停降低数据库压力。多实例只由 leader 执行，数据库维护任务运行时跳过。保留天数为 `0` 的具体含义由目标计划决定，修改默认值前必须覆盖 truncate/delete 计划测试。

运行时系统日志设置中的 `request_retention_days` 独立控制普通 `usage_logs` 自动留存：`0` 为永久，正数范围为 1–3650 天；旧客户端未提交该字段时保留当前值，旧配置缺失时沿用部署端 usage retention，原聚合关闭的部署默认继续永久保留。独立定时触发器每分钟检查、实际清理至少间隔 6 小时，因此关闭预聚合不妨碍显式设置的留存生效。配置读取失败或非法时跳过删除，不能回退成更短期限。

自动清理不会修改完整错误详情的保存/清理链路。计费幂等去重保留窗口至少覆盖普通用量留存，永久用量也跳过去重删除；已有更长去重配置仍优先。分区表先回收完整过期分区，再按时间条件清理边界分区，批次用 `(tableoid, ctid)` 定位，避免不同分区相同 `ctid` 误删。余额、套餐和结算事实不受这一设置更改。

Usage cleanup 是管理员显式创建的持久任务，必须提供时间范围，可再按用户、团队、Key、账号、分组、模型、请求类型、流式或计费类型收窄。删除按批推进并记录操作人、进度、取消和错误；完成后刷新受影响聚合。对大范围清理应先备份并估算分区、索引、vacuum 和查询影响。

清理前按数据所有权判断：

- 可观测/分析记录可按合规和容量策略清理，但会降低历史排障和报表完整性。
- 余额流水、订单、订阅和结算事实不随 usage/Ops retention 自动删除；计费去重记录由独立配置约束且不得早于关联用量留存期。
- Redis 中的限流、并发、粘性、任务和缓存键各自依赖 TTL 或专用清理器，不能用数据库清理替代。
- 对象存储产物与数据库元数据必须协调删除；先删元数据会失去对象定位，先删对象会留下不可下载记录。

## 请求数据缓存

“数据缓存设置”（系统设置 → 数据缓存，设置键 `request_data_cache_settings`）复用错误请求的快照表 `ops_request_details`，普通请求与错误请求分开配置：开关、缓存时长（1 分钟–365 天）、全部分组或指定分组，以及指定分组时是否包含未绑定分组的请求。

- 默认值保持上线前行为：错误请求对全部分组缓存 30 天，普通请求关闭（默认缓存时长 1 天）。设置缺失或损坏时回退默认值，不会因此停止错误快照。
- 网关中间件在响应结束后按内存快照判定，不访问数据库。保存设置立即刷新本实例，其它实例在运行时设置刷新周期内同步。普通请求开启后每个成功请求多一次异步写入，按分组收窄范围可控制写入量。
- 每条快照记录 `kind`（normal/error）、请求归属（user/api_key/group）和 `expires_at`。`expires_at` 为空的历史行沿用错误日志保留天数；非空行到期后不再返回，并由 Ops cleanup 按 `expires_at` 额外删除。
- 手动清除普通或错误类别时分批 `DELETE`，空间留给后续写入复用；“清除全部”直接 `TRUNCATE TABLE ops_request_details`，立即释放磁盘，会短暂独占锁表，并一并清空管理员排障用的错误快照，返回条数为表统计估算值。统计只计未过期条数。清除不影响 `usage_logs`、`ops_error_logs` 与计费事实，也不会降低 PostgreSQL 的运行内存。
- 用户在使用记录和错误详情中只能看到本人请求的端点元数据（方法、入站/上游端点、路径、平台、模型、状态码、流式），接口为 `GET /api/v1/usage/:id/request-data` 与 `GET /api/v1/usage/errors/:id/request-data`。非本人、未缓存或已过期统一返回 404，请求头与正文只在管理端 Ops 快照中可见。

<a id="request_cache_scheduled_clear"></a>
### 定时清空全部缓存

“系统设置 → 数据缓存 → 定时清空全部缓存”对应 `request_data_cache_settings.scheduled_clear_all`，默认关闭。启用前请检查“运维监控 → 数据保留策略”已启用数据清理，并将清理计划安排在低峰期。保存设置不会立即执行。该开关沿用现有 Ops 清理时间、时区、主实例选举和数据库维护互斥机制，不会自行启动额外的定时任务。

每次清理时重新读取开关。开启后优先调用手动“清除全部缓存”使用的同一仓库方法，仅执行一次 `TRUNCATE TABLE ops_request_details`，清除全部分组的普通、错误和历史请求快照，包括未到期记录。清空需要短暂独占表锁，释放快照占用的磁盘空间。清空后可继续写入，当前任务不会再对该表分批删除。心跳中 `request_details_truncated=true` 表示已执行整表清空，`request_details` 是估算行数，可能为零。手动和定时全清均在短事务内将锁等待限制为 2 秒。定时全清失败会记录告警，跳过该表的逐行删除，继续清理其余表，最后通过任务心跳报告失败。

关闭、缺少开关或配置读取失败时沿用按到期时间及历史行保留天数清理的策略。操作仅针对请求快照，其他表仍遵循各自原有的留存规则。关闭开关不能恢复已清空的快照。

## 创作台数据生命周期

创作台（Creative Studio）把“任务事实”和“用户素材”显式分开，排查丢失或合规问题前先读[创作台](../domains/creative_studio.md)：

- 素材不进入 PostgreSQL、备份或普通日志：原图、mask、生成图和 prompt 明文只存于 Redis 临时键（`creative:payload:`/`creative:input:`/`creative:mask:`/`creative:output:`），默认 TTL 30 分钟；PostgreSQL 存 `creative_runs`/`creative_run_outputs` 元数据和 `creative_run_outbox` 动作，备份因此不包含素材本体，恢复数据库也不会恢复图片。
- ack 即删：客户端确认保存后服务端先落 `acked` 元数据再删除对应临时输出键；删除失败由 transient cleanup reconciler 周期重试，取消与失败路径同样保留 `release_pending` 直到补偿完成。
- 重点指标包括 `provider_succeeded`/`settlement_pending`/`release_pending` 数量、outbox lag、lease lost、结算/释放重试次数、`result_lost` 和 transient cleanup 失败；这些状态不能只依赖普通日志判断。
- 结果丢失按 `result_lost` 处理：临时输出过期或缺失时任务从 `succeeded` 降级为 `result_lost`，绝不明示成功，也没有服务端恢复；上游已成功的丢失任务仍保留计费捕获和 `usage_logs`（`creative_settle:{run_id}`），未执行的丢失路径释放预占。
- 计费与用量事实（hold/capture/release 幂等记录、`usage_logs`）属于普通资金与统计数据面，按本文其余章节的留存和清理规则处理，不随临时素材的 TTL 消失。

## 备份与恢复范围

BackupService 使用 PostgreSQL dump，并把产物流式写入本地或 S3 兼容存储；配置、记录、定时调度和恢复受维护锁保护。默认内容策略会排除 `backupContentTableDataGroups` 归类的 usage records、Ops logs、专项 audit history 和 runtime data，四类都必须显式选择。备份显示 completed 只证明已写出所选内容，不代表这些类别全部存在于文件中。

S3 的 `multipart` 上传模式把 gzip 流作为一个对象低内存上传，适合兼容标准 multipart 签名的存储；`spooled_put` 面向只能可靠接受已知长度 `PutObject` 的兼容服务。后者超过 4 GiB 时边压缩边封装独立分卷，临时磁盘只保留当前一卷；备份记录保存每卷顺序、对象键、大小和 SHA-256。任一卷上传失败、服务重启或删除失败时，必须尝试清理全部已登记对象，并在清理不完整时保留可诊断记录。

`usage_records` 备份组不只包含 `usage_logs` 和聚合表，还包含 `billing_usage_entries`、`usage_billing_dedup` 及其 archive。若恢复目标需要保留历史结算明细或请求去重证据，必须启用该组并评估体积；当前余额/订阅状态被恢复不等于这些历史证据也被恢复。

`ops_logs` 组包含请求快照表 `ops_request_details`，普通请求与错误请求快照共用一表、不按 `kind` 分拆。`audit_logs` 组同时包含 `content_moderation_logs`、`content_moderation_media` 和 `content_moderation_cyber_warnings`：审核图片快照通过外键挂在审核日志与 Cyber 警告下，三张表必须同进同出，否则恢复后会出现缺父记录的子行。未选中的组只通过 `--exclude-table-data` 排除数据，表结构、约束和索引仍会导出，恢复后为空表。这些分组只决定新备份的导出范围，不删除业务数据，也不改变请求数据缓存、审核和素材的保存及清理策略。

恢复前读取备份记录中的 storage type/key，而不是仅使用当前存储配置；这允许切换本地/S3 后仍恢复旧记录。分卷备份会先按序下载到权限受限的临时归档并校验每卷大小和 SHA-256，只有全部校验通过后才解压进入数据库，避免缺卷或坏卷造成部分恢复；旧单文件记录继续流式恢复。恢复数据库不会自动恢复 Redis 或对象存储文件。完整灾备需要分别定义 PostgreSQL、Redis、`DATA_DIR` 和外部对象的恢复点，并验证它们在同一业务时间窗口内一致。

<a id="backup_monthly_archives"></a>
### 月度归档与恢复状态

定时备份可选择每月日期、月末和独立归档数量；当月不存在的日期归并到月末。按 cron 时区和备份开始日期计算到期归档日，当月首次成功覆盖未处理日期的定时备份进入归档池并持久推进水位；手动备份不自动占用归档日期，删除记录不会回退水位。有限归档与普通保留数量分别清理，永久归档不被后续改小的配置降级。手动删除归档必须显式提交 `delete_archived=true`。

备份记录和归档水位在同一跨实例写锁内保存；优先使用 Redis，同一部署不能在 Redis 错误时静默换数据库锁。恢复中的记录受删除与清理保护；恢复操作以开始时间区分，迟到的失败回调不能覆盖新操作或复活已删除记录。周期恢复扫描对超过 35 分钟的挂起任务标记失败，旧记录首次发现没有恢复时间戳时先补时间并给予完整宽限。保留原本地、S3、分卷校验和数据库维护锁，不改变备份内容默认排除规则。

敏感 S3 配置入库前依赖稳定的加密密钥；临时生成的密钥不能用于保存新 secret。备份保留清理必须同时删除产物和记录，并在删除失败时保留可诊断状态。

相关文档：[运维监控与告警](ops_monitoring_and_alerting.md)、[路由与计费](../domains/routing_and_billing.md)、[部署与数据库迁移](deployment_and_migrations.md)、[配置边界](../interfaces/configuration.md)、[运维目录](index.md)。

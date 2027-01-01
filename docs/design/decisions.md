# 决策账本

> 状态：已确认（2026-12-30 汇总，后续新决策追加）

## 定位与边界

- 独立 Go 服务 **Pactum（执约）**，不属于 Redshift；单实例 + 外部 MySQL；HTTP + JSON，下游轮询状态与事件。
- 只接东财账户：EMTL 实盘 + 妙想模拟盘；第一版两者都接；EMTL 用 Go 重写。
- 契约 = 协议内置固定类型 + 参数（无 DSL）；下游提交契约实例 + 信号。
- 不做：生成信号、人工确认、账户级急停、自维护持仓账本、自动重挂/补单、自建行情。
- 凭据 AES-256-GCM 加密持久化（多版本 `key_id` 文件密钥环，密钥与密文分离保管；身份指纹独立 HMAC 密钥环）；券商会话只在内存；不明文落盘/写日志/回显。
- 每个调用方一个 API Key；账户/契约/订单/事件按调用方隔离；越权 404。
- 协议层：EMTL 接口/数据结构/错误分类与 `emtl-rs` 完全一致（仅 Go 生态适配）；妙想对齐 `miaoxiang.rs`；统一券商协议层 + EMTL/妙想两实现；不迁移 emtl-rs 的 server/CLI/文件会话，不搬 Redshift 业务逻辑。

## 契约模型

- 基础契约 `buy` / `sell`（一次性）：一次信号 → 一笔委托；受理提交结果确定后 `completed`。
- 派生契约 `repeat_buy` / `repeat_sell`：多次触发；类型专属参数位于 `params` 对象：`max_count`、`daily_max_count`、`max_days`、`inflight_policy`（`reject` 默认 / `queue`）；基础契约 `buy`/`sell` 无 `params`（省略或 `{}`）。
- 契约类型版本：每类型内置 `type_version`（第一版均为 1）；创建时由服务固定并落库/返回（请求不传）；加法式变更不升版本、破坏性语义变化升版本；旧版冻结不迁移，新创建用最新版本；响应与 `contract.*` 事件带 `type_version`；旧版处理器保留到无活动旧版契约；`internal/contract` 按 `(type, type_version)` 维护 schema/校验/状态机。
- 公共字段：`client_contract_id`、`type`、`account_key`、`symbol`、`quantity`（`shares`/`amount`，amount 单位分）、`valid_until`、`price`、`cancel_after_seconds`。
- `price.mode`：`limit`（`limit_price` 元，最多 2 位小数）/ `opponent`（`slippage: none|bps 1-2000|amount_cents 1-1,000,000`）/ `market_protection`（涨跌停保护价，无参数）。
- 信号字段：`signal_id`、`kind`（`buy`/`sell`）、`occurred_at`、可选 `expires_at`；信号带原语方向，契约类型 + 状态决定是否接受；第一版 `buy`/`repeat_buy` 只收 `buy`，`sell`/`repeat_sell` 只收 `sell`。
- 次数消耗点：受理信号并创建委托（`pending_submit`）即扣次数（发送前被终止/到期撤销、提交后被拒/撤单/部分成交都不退）；提交前校验不过不消耗。
- 方向占用：每类型声明 `directions`（v1 单方向；做 T 等 `{buy,sell}`）；同账户+同标的进行中（`active`/`paused`，含 `unknown` 暂停）契约方向集合不重叠；创建冲突 `409 DIRECTION_CONFLICT`；终态同事务释放；幂等重放先于冲突检查；创建不查券商委托；靠数据库唯一约束 `(account_key, symbol, direction)`。
- 创建幂等：`client_contract_id` 调用方内永久唯一；有效契约规范化 + RFC 8785 JCS + `SHA-256("pactum.contract.v1\x00" || canonical)` 指纹（仅客户端提交字段：公共信封 + `params`，不含服务端解析的 `type_version`）；同指纹重放返回原契约，不同 `409 CONTRACT_ID_CONFLICT`；实现库：validator/v10（校验）、gowebpki/jcs（规范化）。
- 字段校验严格：拒绝未知字段/类型不符/缺失/null/非法枚举；错误含字段路径+原因+错误码；`symbol ^[0-9]{6}\.(SH|SZ|BJ)$`；时间 RFC3339；`valid_until` 晚于创建时间；`expires_at` 晚于 `occurred_at` 且不晚于 `valid_until`；`daily_max_count ≤ max_count`。
- 仅 `buy`/`sell` 是交易原语；方向与阶段由契约配置 + 服务端状态推导；多腿契约须匹配当前期望腿，非期望腿拒绝且不入队。

## 状态机与事件

- 契约状态：`active` / `paused` / `completed` / `expired` / `terminated`（英文全名 enum）。
- 委托状态：`pending_submit` / `submitted` / `partially_filled` / `filled` / `canceled` / `rejected` / `unknown`。
- 暂停由 `paused_by_user`（bool）与存在 `unknown` 委托两种原因叠加（`unknown` 优先）：用户暂停停收新信号、在途继续盯到终态、排队保留、恢复继续、终止撤在途/清排队不可恢复、暂停期间 `valid_until` 到点也 `expired`。
- `unknown`：提交超时/断连或重启无法判定；不重发、不退回次数；契约先 `paused`（存在 `unknown` 委托）；不随 `valid_until`/`max_days` 自动结束；恢复时先复查（查无此单仍无法判定则拒绝恢复）；能判定则按 `valid_until` → `expired`，额度/`max_days` → `completed`，否则 `active`。
- 额度用尽/提交结果确定（券商受理或拒绝）→ `completed`（在途继续跟踪）；`completed` 后 `valid_until` 不再影响；到期 `expired`（除存在 `unknown` 委托）撤在途清排队；终止 `terminated`。
- `unknown` 优先于额度用尽（先 `paused` 不 `completed`）；`completed`/`expired`/`terminated` 清空排队信号并记 `signal.dropped`；有队列且无在途、`active` 时优先出队（委托终态/恢复/启动/扫描触发检查），新信号不插队。
- `signal_id` 去重：`(调用方, signal_id)` 持久化；重复返回原回执；被拒信号也占 id（重试须换新 id）；并发靠唯一约束。
- 事件：`contract.created/paused/resumed/completed/expired/terminated`；`signal.accepted/rejected/queued/dropped`；`order.submitted/partially_filled/filled/canceled/rejected/unknown`；与状态同事务写入。
- 事件/回执与状态：`signal.accepted` 在受理+扣次数事务内；成交量变化写 `order.partially_filled`；直接到终态可跳过中间态写终态事件。
- 信号队列（仅 `repeat_*`）：入队只做契约级/结构检查；出队 FIFO 一次一笔并重新完整校验（失败 `queue_status=rejected`/`signal.rejected`，过期 `dropped`）；次数/执行日按创建订单时的北京交易日计。
- 多腿契约（未来）：一个 `contract_id`，腿/轮次由类型状态机维护；全契约任一时刻最多一笔在途。

## 执行与价格

- 连续竞价时段：`[09:30,11:30)`、`[13:00,14:57)`（北京时间）；集合竞价、收盘集合竞价（14:57–15:00）、非交易时段拒绝。
- 交易日历：`fuyao /api/a-share/calendar/trading-days`（`X-api-key`，`start_date`/`end_date` YYYYMMDD，`data.item[].date`）；持久化 MySQL；启动 + 每日开盘前刷新（失败退避重试）；拉取范围覆盖当年+次年；缺失/失败 fail-closed；每日次数北京时间 0:00 重置。
- 行情：`tdx`；报价须当前交易日；已核实 TDX 协议不提供涨跌停/停牌字段 → 本地按 `pre_close` + 板块/ST 规则计算涨跌停、按行情状态判定停牌；缺价拒绝。
- 保护限价（沿用现有 `sizing.rs` /《成交保障与滑点》，整数分）：`opponent` 锚买 `ask1`/卖 `bid1`，偏移 `none`/`bps`（ceil，≥1 分）/`amount_cents`，板块价格笼子（688/689/300/301 ±2%），涨跌停封顶；`limit` 直接用 `limit_price`（仅校验涨跌停范围，交易所笼子/拒单落 `rejected`）；`market_protection` 用涨停/跌停保护价，并按板块价格笼子取交集（参考价取卖一/买一或最新价）；最终 `limit_price` 用于所有模式的资金校验与 amount 折算。
- 涨跌停不追买 / 跌停不卖：第一版固定启用，无契约开关；买入现价 ≥ 涨停价或卖出现价 ≤ 跌停价 → 拒绝信号。
- 数量：`shares` 按板块申报规则校验（主板/创业板 100 股整数倍；科创板 ≥200 股、1 股递增；北交所 ≥100 股、1 股递增；零股卖出按券商规则，妙想 `odd_lot_sell_allowed=false` 拒绝零股）；`amount` 单位为分，按最终保护限价折算并按板块规则取整，不足最小数量拒绝；买入资金校验 `股数 × 保护限价`（费用由券商侧校验）。
- 券商校验：实时查询资产/总持仓/可卖数量/现有委托；不维护持仓账本；同账户+同标的+同方向存在任何非终态委托（含本服务遗留与服务外）→ 拒绝信号；查询失败/不完整 fail-closed。
- 委托：保护限价提交；`cancel_after_seconds` 委托提交后累计交易时段秒数（不含午休/夜间/周末/收盘集合竞价），到点未全部成交发撤单，不填挂到券商当日有效期；不自动重挂/补单；部分成交保留。
- 撤单：`cancel_is_async=true`，撤单成功只代表请求已提交，轮询到终态；无幂等键，重试前先查状态，仍非终态才再发撤单。
- 委托号绑定：EMTL `broker_order_id=Wtrq_Wtbh`（`Wtbh` 仅当日唯一；只拿到 `Wtbh` 先记 `broker_order_no`、回查补 `Wtrq`）；妙想 `id`（撤单 `orderId`+`stockCode`）；查询/撤单/终态只按委托号；成交 EMTL 按 `(order_id, Cjbh)` 去重累加，妙想无逐笔成交按委托行累计量价覆盖；禁止按标的/方向/价格推断委托号。
- `unknown` 认领：候选须标的/方向/数量/价格全等 + 时间窗 `[submit_started_at−5s, submit_ended_at+5s]` + 未被绑定；0/多候选保持 `unknown`（多候选记审计）；唯一候选自动认领并记事件/审计；跨日按 `trade_date`/`broker_order_date` 查历史委托。
- 收盘核对：每交易日 15:00 后有非终态委托核对一次；已撤/失效 → `canceled`（`Cjsl` 取成交量）；查无/无法判定 → `unknown`；`Wtbh` 未补 `Wtrq` 收盘前补齐否则 `unknown`。
- 重登与重试：EMTL 请求带会话凭证，明确 `Status=-2`（会话过期）→ 单飞重登一次+重试一次（下单同样：明确会话过期可重登重发一次；其他超时/断连 `unknown` 不重发）；网络/超时/断连不判会话失效；`check_session` 可选；`offline` 时任何券商操作先尝试单飞重登；暂时失败退避重试、认证失败停止重试；妙想无会话、每请求 API Key、限频退避 2s→30s。
- 盯单默认 1s 可配；`paused` 不暂停盯单与撤单计时；终止/到期时未发出的 `pending_submit` 取消不提交（置 `canceled`，仍计次），已发出的继续跟踪/撤单。
- 开盘前/启动/定期扫描：`valid_until` 过期、`max_days` 日终结算（停机跨日启动补结算）、过期排队信号丢弃。
- 审计：每次拒绝/委托/`unknown`/撤单记录行情快照、计算输入输出、券商校验快照、券商拒因、提交/撤单请求与响应摘要；永久保留；不含凭据/密文/会话。
- 已绑定 `broker_order_id` 的 `unknown` 可定期只读核对（不解除 `paused`）；未绑定的只在启动/恢复按认领规则复查；`submit_started_at` 未落库的 `pending_submit` 在终止/到期/启动时直接 `canceled`。

## 账户与会话

- 下游显式开户/重开（含登录）→ 返回 `account_key`；同调用方同账户身份重复开户幂等返回原 `account_key`；不同调用方同身份 → 409；同调用方同别名不同身份 → 409；不做登出/注销。
- 身份键 `(caller_id, broker_type, 身份指纹)`：EMTL=用户名；妙想=API Key 带密钥不可逆指纹；`client_account_id` 仅别名；妙想同账户换 API Key 无法跨调用方识别（限制）。
- 开户成功才创建/返回；妙想开户必须实际查询校验 Key；EMTL 自动 OCR 验证码，无人工/短信挑战；登录成功 → 写/更新密文凭据 → 替换内存会话；失败不动旧凭据/会话。
- 账户：每个调用方多账户；账户级互斥/单飞；账户 `online`/`offline`。
- 重启：所有账户先 `offline`；解密凭据自动登录（下游无需在线）；登录失败保持 `offline`、委托保持原状态不立即 `unknown`；登录成功后按 `05` 核对/认领在途委托；核对置 `unknown` 时同事务把 `active → paused`；自动核对不自动解除 `paused`；无在途 `active` 契约登录成功后可继续接信号。
- 凭据密文带 `key_id` 版本，支持多密钥解密/轮换重加密，密文与 `account_key` 绑定；密钥不可用则账户 `offline`。

## 持久化

- 表：`pctm_callers`（`api_key_hash`、`last_event_seq`）、`pctm_trading_calendar`+`meta`、`pctm_accounts`（身份指纹 + 指纹密钥版本）、`pctm_account_secrets`（密文/key_id）、`pctm_contracts`（含 `paused_by_user`、`valid_until`、`params_json`、`fingerprint`/`fingerprint_version`）、`pctm_contract_directions`、`pctm_orders`（含 `trade_date`、`submit_started_at/ended_at`、券商号字段）、`pctm_fills`、`pctm_signals`（含 `queue_seq`/`queue_status`）、`pctm_events`、`pctm_audit_logs`。
- 全部永久保留；计数不存冗余，从 `pctm_orders` 推导（行锁 + 当前读）。
- 唯一键：`contracts(caller_id, client_contract_id)`；`contract_directions(account_key, symbol, direction)`；`orders(contract_id, seq)`、`(account_key, broker_order_id)`、`(account_key, broker_order_date, broker_order_no)`；`fills(order_id, trade_id)`；`signals(caller_id, signal_id)`、`(contract_id, queue_seq)`；`events(caller_id, seq)`；`accounts(broker_type, identity_fingerprint)`、`(caller_id, client_account_id)`。
- 锁顺序：`pctm_callers`（事件序号行）→ `pctm_contracts` → `pctm_orders`/`pctm_signals`；事件 `seq` 在锁 `pctm_callers` 行事务内递增，保证调用方内分配顺序 = 提交可见顺序、按 `after` 轮询不漏事件。
- 标识列与唯一键使用二进制排序规则（大小写敏感）。
- 事务边界：见 `08-persistence.md`（创建契约+占用+事件；信号受理/去重+扣次数+建单+事件；出队；提交开始/结束落库；提交结果+契约推进同事务；成交/盯单；契约状态变化+释放占用/清队列；账户密文/会话替换；核对触发）。
- 启动顺序：读回 → 全部 offline → 解密登录（失败保持 offline 不立即 unknown）→ 核对/认领（置 unknown 同事务 active→paused）→ 到期/日终扫描；运行中定期扫描过期队列/valid_until/max_days。

## API

- `/v1` REST；`Authorization: Bearer <api_key>`；成功直接对象，错误 `{error:{code,message,details}}` + HTTP 状态码；严格 JSON（拒绝未知字段/类型不符）。
- 账户：`POST /v1/accounts`（201 新/200 重开）、`GET /v1/accounts/{account_key}`。
- 契约：`POST /v1/contracts`（201 新/200 幂等重放；`client_contract_id` 幂等，409 `CONTRACT_ID_CONFLICT` / `DIRECTION_CONFLICT`）、`GET /v1/contracts`（过滤+分页）、`GET /v1/contracts/{id}`、`GET /v1/contracts/{id}/orders`、`POST /v1/contracts/{id}/pause|resume|terminate`。
- 信号：`POST /v1/contracts/{id}/signals`；领域结果一律 200 + 回执（`accepted` 带 `order_id` / `rejected` 带 `reason_code`+`reason` / `queued` 带 `expires_at`）；重复 `signal_id` 返回原回执；请求格式错误 400、越权/不存在 404。
- 事件：`GET /v1/events?after=&limit=&contract_id=&account_key=` 调用方级单调游标；响应 `{items, next_cursor}`；且事件对象含 `account_key`/`contract_id`；过滤参数越权 404。
- 错误码：`VALIDATION_ERROR`(400)、`INVALID_CURSOR`(400)、`UNAUTHENTICATED`(401)、`NOT_FOUND`(404)、`CONTRACT_ID_CONFLICT`/`DIRECTION_CONFLICT`/`ACCOUNT_CONFLICT`/`INVALID_CONTRACT_STATE`/`RESUME_BLOCKED`(409)、`ACCOUNT_LOGIN_FAILED`(422)、`BROKER_UNAVAILABLE`(503)、`INTERNAL_ERROR`(500)。

## 数据源与能力采用

- 行情 `tdx`；日历 `fuyao`；东财只负责交易账户协议。
- 采纳：`has_client_order_id=false`、`odd_lot_sell_allowed`（妙想 `false` 拒绝零股卖出）、`cancel_is_async=true`、妙想 `order_reports_complete=false`。
- 不采用：`price_modes` 限制（引擎算保护限价统一按限价提交，三模式都支持）、`requires_interactive_login`/`ManualOnly`（自动 OCR、无人值守）、Redshift 默认只读开关（账户类型决定真实下单）。
- 验证码 OCR 技术实现已定稿（2027-01-01 修订，取代 sidecar 方案）：`CaptchaSolver` 接口不变，采用进程内纯 Go OCR（嵌入 ddddocr 旧模型的裁剪权重，`ocr.mode: off|internal`，无 sidecar/CGO/ONNX Runtime/Python 依赖）；后续扩展只扩展 Go 实现并遵守同一适配器接口；未配置走 `config_error`，运行中不可用走 `solver_unavailable` 暂态退避，均不耗券商登录预算；只有真实提交到券商的尝试计数（详见 `tech/10-ocr.md`）。

## 验证

- 层次：单测 + 集成（假券商/行情/日历 + 测试 MySQL）+ 回放 + 妙想模拟盘 e2e。
- 回归基线：redshift-x 现有交易场景/回放全量映射 + pactum 新场景全量重写（两套都做）。
- **EMTL 实盘不碰**：只验证协议层/假适配器。
- 必测故障/异常：提交/认领/崩溃窗口、未发出 pending_submit、撤单异步/失败、行情/日历缺失、账户重登/限频/密钥轮换、并发幂等/唯一约束/事件游标、跨调用方隔离、控制竞态、持久化约束。
- 验收：需求追溯矩阵 + P0 全过（下单安全含不超买/超卖、状态机、幂等并发、重启恢复、凭据安全、审计）+ 两套基线全量跑完 + 有意差异记录 + 结果留档。

## 实现审查取舍（第 1-2 轮）

- **容器优先 + age 整文件加密 + Taskfile（2027-01-01）**：运行唯一形态为 Docker Compose 容器（bridge 网络，仅发布 `127.0.0.1:18080`；外部反代终止 HTTPS）；镜像只含静态二进制和出站 CA 证书，不内嵌配置/密钥；明文 `configs/pactum.toml` 仅本地编辑（0600、gitignored），经 `task seal` 用 age X25519 公钥整文件加密为 `configs/pactum.toml.age` 只读挂载到容器，私钥仅存操作机 `~/.config/pactum/age/active.key`（0600，仓库/镜像/服务端配置不入）并以 Compose secret 只读挂载；`task rotate` 保留旧 key/旧密文归档并轮换重加密配置后重建容器，**不重建镜像**；不采用付费云 KMS。

- **共享 MySQL TLS**：按用户要求复用 `redshift-z` 的共享 MySQL 账号；该实例当前未开启服务端 TLS（连接测试返回 server does not support TLS）。实现默认对跨主机非 TLS DSN fail-closed `配置校验失败`；仅当显式设置 `db.allow_plaintext_remote: true`（共享生产库配置使用该审计开关）才允许。始终拒绝 `skip-verify`/`false`/`preferred`，保留 DSN 严格参数校验（`parseTime=true&loc=UTC&clientFoundRows=true`、禁用多语句）；待基础设施启用 TLS 后应移除开关并在 `db.dsn`/`db.migrate_dsn` 添加 `tls=true`。
- **测试数据库隔离**：测试复用共享实例的同一库并串行（`-p 1`），每个测试动态清理 `pctm_*` 表（保留 `pctm_schema_migrations`），因为 DDL 账号权限仅限该库；CI 每次运行使用独立 MySQL service 容器。
- **TDX 行情日期**：TDX `SecurityQuotes` 响应无交易日期字段，行情日期由北京时间时钟与 `ObservedAt` 表达；引擎仍按当前北京时间交易日校验并使用，部署需保证 NTP 与网络延迟可控。
- **回放与崩溃注入**：`testdata/replay/` 使用强类型判别式步骤 DSL（`create_account/create_contract/signal/pause/resume/terminate/advance_clock/set_quote/broker_script/cancel/restart/crash/assert`），严格解码拒绝未知字段/重复键；manifest 含 16 个 P0 场景（含 unknown 认领/暂停、14:57 边界、超时撤单、方向释放、fill/terminal/pending_submit/合约创建/信号提交崩溃窗口）。`engine` 与 `store` 提供 nil-默认的 Hooks（经 context 注入，生产零开销）；`crash` 步骤通过测试二进制子进程 re-exec 在钩子点写快照后 `os.Exit(86)` 真实中止，父进程恢复 clock/券商调用日志后继续 `restart/assert`；CI 的 MySQL job 显式执行回放门禁，nightly 全量 `-count=2` 复跑。
- **妙想 e2e**：nightly e2e job 增加 MySQL service；`TestMiaoxiangFullFlowAPIServer` 使用真实 API handler、真实 MySQL、真实妙想适配器对接确定性 stub 券商，覆盖开户/重开、契约、信号 accepted/rejected/queued、下单、成交、撤单确认、事件游标、跨调用方隔离、重启自动恢复、错误 API Key 与日志 canary；真实网络读取验证仍需 environment secrets，缺少凭据时 nightly 硬失败。

- **测试库隔离/覆盖率/基线门禁**：CI/nightly 设置 `PACTUM_TEST_ADMIN_DSN` 与 `PACTUM_TEST_RUN_ID` 时，testkit 建模板库并复制全表到每个测试进程独立 `pactum_test_<runid>_w<pid>` 库，校验表数量并清理超 TTL 残留库；共享生产实例无 CREATE DATABASE 权限，联调/测试直接复用 `rz` 生产库并串行 `-p 1`（由 `decisions` 显式记录；CI 使用独立 MySQL 容器）。CI MySQL job 生成核心包覆盖率报告（<80% warning），static job 运行 `TestRedshiftBaselineMappingGate` 并上传 `traceability-matrix.md`。
- **redshift-x 基线映射**：`testdata/replay/redshift_baseline.json` 固定 `redshift-x@841e0f71b549d0c053e6ed6dec1ec8d30f525af6` 的 153 条 `任务场景/执行进度.md` 清单：6 条 mapped 到 replay 场景、147 条 intentional_difference 均附差异说明，0 pending；CI gate 强制 153 条完整且 pending 为 0。
- **真实妙想 e2e 参数化**：`TestMiaoxiangRealSimulatedFlow` 通过环境变量接收受控模拟账户凭据、标的、限价与数量，走真实 API/MySQL/适配器全流程并验证订单提交/成交或撤单、事件、跨调用方隔离、重启恢复；nightly 已配置对应 secrets 接线，未提供凭据时按“缺凭据不得报通过”失败。

- **EMTL Rust 逻辑对齐（2027-01-01 最终定稿）**：Go 版 EMTL 核心（登录端点 `/Login/Authentication?validatekey=`、`duration=180`、固定 Host/Origin/Referer、仅 `LoginFailed` 重试、验证码输出原样提交、`check_resp` 仅处理 `Status`、`OrderOutcome`/`CancelOutcome` 规则、`query_something_with_retry` + epoch 锁重登、`CheckSession`、`UnifiedAssetsAndPositions`、`IntLike`/`FormatFloat` 等）已逐项对齐 `emtl-rs`（2027-01-01 实盘只读登录实测该端点与 `duration=180` 成功）。此前 `AuthenticationSec`/`duration=1800` 的临时改动已撤销；`serializer`/`ClientManager`/`QueryAbbrs` 按设计文档不迁移（会话由 account/MySQL 管理）。

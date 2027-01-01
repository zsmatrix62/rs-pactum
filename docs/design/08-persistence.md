# 持久化（MySQL）

> 状态：已确认（2026-12-30，经团队审查修订）

## 总则

- 外部 **MySQL**；单实例；数据库只负责持久化，同账户串行靠进程内锁/单飞。
- **计数不存冗余**：`max_count` / `daily_max_count` / `max_days` 的消耗全部从 `pctm_orders` 推导——一笔委托记录创建（含 `pending_submit`）即代表消耗一次（发送前被终止/到期撤销也不退）；提交前校验失败不创建订单、不消耗。在契约行锁事务内用**当前读**统计 `pctm_orders`：总次数、当日次数（`trade_date`）、不同执行日数（避免 MySQL 默认 RR 快照读漏算并发订单）；**所有状态、去重、额度、条件判断在同一行锁事务内用当前读/锁定读（或事务隔离级别用 READ COMMITTED）**。
- **全部永久保留**：`pctm_callers` / `pctm_accounts` / `pctm_account_secrets` / `pctm_trading_calendar` / `pctm_tdx_servers` / `pctm_contracts` / `pctm_contract_directions` / `pctm_orders` / `pctm_fills` / `pctm_signals` / `pctm_events` / `pctm_audit_logs` 不清理；已处理 `signal_id` 去重永久有效；审计永久保留。
- 状态变化与对应的事件、审计在**同一事务**写入；状态落盘后再对外返回/提交券商（提交券商在事务外，见 `05`）。
- **锁顺序**：写事件的事务统一按 `pctm_callers`（事件序号行）→ `pctm_contracts` → `pctm_orders` / `pctm_signals` 顺序加锁，避免死锁。
- **标识列排序规则**：`caller_id` / `signal_id` / `client_contract_id` / `broker_order_id` 等标识列与唯一键使用**二进制排序规则**（如实现用 `utf8mb4_0900_bin`，要求 MySQL ≥8.0.17），保证大小写敏感（见 `03`）。
- 妙想的资产/持仓/委托查询沿用 Rust 适配器的 2s 成功回复缓存，按 API Key 隔离，提交前后与撤单前失效；查询/提交/撤单在同一账户串行锁内。
- 不落盘：券商会话、账户在线/离线运行态、行情报价缓存、进程内锁；TDX 仅持久化节点池与可用性标记（`pctm_tdx_servers`），不缓存行情报价。凭据只以密文存储（见 `06`）。

## 表结构

- 所有表统一使用 `pctm_` 前缀（含 `pctm_schema_migrations`），允许与其他项目共享同一 MySQL 数据库；配置复用同库账号，凭据不入库/不提交。

### `pctm_callers`（调用方与 API Key）

| 字段 | 说明 |
|---|---|
| `caller_id` PK | 调用方 ID |
| `api_key_hash` UNIQUE | API Key 的哈希（只存哈希，不存明文；带哈希算法版本，默认 SHA-256） |
| `last_event_seq` | 调用方事件序号计数（事件游标分配用，见 `pctm_events`） |
| `created_at` / `updated_at` | 时间 |

- API Key 的发放/轮换由运维/配置管理，第一版不提供对外管理接口。

### `pctm_trading_calendar` 与 `pctm_trading_calendar_meta`

| 表 | 字段 | 说明 |
|---|---|---|
| `pctm_trading_calendar` | `trade_date` PK（DATE） | 仅存交易日；存在即交易日（数据来自 `fuyao`，见 `05`/`09`） |
| `pctm_trading_calendar_meta` | `id` PK、`range_start`、`range_end`、`refreshed_at` | 当前已覆盖的日期范围与最近刷新时间（启动/重启读回，用于 fail-closed 判断与跨日结算） |

### `pctm_tdx_servers`（TDX 行情节点池与可用性）

| 字段 | 说明 |
|---|---|
| `address` PK | 规范化 `host:port`（默认 7709）；唯一标识候选节点 |
| `name` | 节点显示名（默认节点池取 `tdxfeed` 名称；手工添加可为空） |
| `enabled` | 运维开关；`FALSE` 时永不参与轮询 |
| `status` | 运行时可用性标记：`unknown` / `available` / `unavailable` |
| `consecutive_failures` / `cooldown_until` | 连续失败计数与冷却截止时间；失败后 30s 内优先跳过该节点（全部冷却时兜底重试） |
| `last_checked_at` / `last_success_at` / `last_failure_at` | 最近探测/成功/失败时间（UTC） |
| `last_latency_ms` / `last_error` | 最近成功延迟（ms）与脱敏失败摘要（≤240 字符） |
| `priority` | 初始轮询顺序（默认池主池在前、备池在后）；新增节点默认 0 |
| `created_at` / `updated_at` | 创建/更新时间（UTC） |

- 表为空时首次启动/首次 TDX 调用按配置 `addresses`（或兼容 `base_url`，均未配置则使用内置 `redshift-x/tdxfeed` 40 个默认候选）插入种子；表非空后以数据库为维护源（服务不会覆盖运维修改或已删除节点）。
- 适配器按行优先顺序做 **IP 轮询**：每个请求从游标选择下一个可用节点（跳过 `enabled=FALSE` 与冷却中的 `unavailable` 节点），成功后标记 `available` 并清空失败；失败后标记 `unavailable`、递增失败计数、写入冷却与错误摘要并尝试下一个候选。
- 客户端每 30s（可注入 `Clock`）从表重载 `enabled/priority/status`；数据库不可用时回退到静态配置/默认候选继续行情请求，并尽力记录可用性。

### `pctm_accounts`（账户映射，非敏感）

| 字段 | 说明 |
|---|---|
| `account_key` PK | 服务生成的不透明 ID |
| `caller_id` | 所属调用方 |
| `broker_type` | `emtl` / `miaoxiang` |
| `identity_fingerprint` | 账户身份指纹：EMTL=用户名；妙想=API Key 的带密钥不可逆指纹 |
| `identity_fingerprint_key_id` | 指纹密钥版本（与加密密钥分开；轮换不得改变已有账户身份，或指纹密钥固定专用） |
| `client_account_id` | 下游别名（调用方内唯一，可更新） |
| `login_failed_attempts` | 连续真实登录尝试失败计数（每次验证码换图/密码尝试均计 1；登录成功清零） |
| `login_locked_at` | 登录失败硬上限命中时间（非空即停止自动重试；重开凭据成功清零解除） |
| `created_at` / `updated_at` | 时间 |

- 唯一约束：`(broker_type, identity_fingerprint)`（全局，跨调用方冲突检测）；`(caller_id, client_account_id)`（同调用方别名唯一）。
- 账户 `online/offline` 运行态不落库：重启后一律 `offline`，自动登录成功后为 `online`；但**登录失败硬锁持久化**（`login_failed_attempts`/`login_locked_at`），重启后 `login_locked_at` 非空账户保持 `offline/auth_failed`、不自动重登。

### `pctm_account_secrets`（凭据密文，独立表）

| 字段 | 说明 |
|---|---|
| `account_key` PK/FK | 对应账户 |
| `ciphertext` | 加密后的凭据（EMTL 用户名+密码 / 妙想 API Key）；密文与 `account_key` 绑定（如 AAD），防止整段替换到其他账户 |
| `key_id` | 加密密钥版本（支持多密钥解密与轮换重加密） |
| `created_at` / `updated_at` | 时间 |

- 不存明文凭据/券商会话；仅在需要登录/重登时解密到内存，不写日志、不进事件/审计。
- 密钥轮换：服务可同时持有多个密钥；逐行解密 → 用新 `key_id` 重加密 → 原子 UPDATE；旧密钥在仍有行引用期间保留；某行 `key_id` 不可解密 → 该账户 `offline`。

### `pctm_contracts`

| 字段 | 说明 |
|---|---|
| `contract_id` PK | 服务生成的不透明 ID |
| `caller_id` | 所属调用方 |
| `client_contract_id` | 下游幂等键 / 外部关联号 |
| `type` | `buy` / `sell` / `repeat_buy` / `repeat_sell`（未来扩展） |
| `type_version` | 创建时固定的契约类型语义版本（旧版冻结；请求不传） |
| `account_key` / `symbol` | 账户引用、标的 |
| `status` | `active` / `paused` / `completed` / `expired` / `terminated` |
| `paused_by_user` | bool：下游是否主动暂停（进入 `paused` 写 true，恢复清 false）；是否存在 `unknown` 委托由 `orders.status='unknown'` 推导，`unknown` 暂停规则优先（存在 `unknown` 委托时不随 `valid_until`/`max_days` 自动结束） |
| `params_json` | 归一化后的有效契约（canonical JSON：公共字段 + `params` 对象 + 服务端解析的 `type_version`） |
| `fingerprint` / `fingerprint_version` | 内容指纹与版本（幂等冲突判断） |
| `valid_until` | 截止时间（冗余列，供到期扫描/索引；与 `params_json` 一致） |
| `created_at` / `updated_at` / `ended_at` | 时间（`ended_at` 进入终态时写入） |

- 唯一约束：`(caller_id, client_contract_id)`（永久唯一）。
- 索引：`(caller_id, status)`、`(account_key, symbol, status)`、`(caller_id, created_at, contract_id)`（列表分页）、`(status, valid_until)`（到期扫描）。

### `pctm_contract_directions`（方向占用）

| 字段 | 说明 |
|---|---|
| `account_key` / `symbol` / `direction` | 占用键（`direction` ∈ `buy` / `sell`） |
| `contract_id` | 占用方 |
| `created_at` | 时间 |

- 唯一约束：`(account_key, symbol, direction)`（并发创建互斥）；索引 `contract_id`。
- 与契约创建同事务写入；契约进入 `completed` / `expired` / `terminated` 时同事务删除（`paused` 保留）。

### `pctm_orders`

| 字段 | 说明 |
|---|---|
| `order_id` PK | 内部委托 ID |
| `contract_id` / `seq` | 所属契约、契约内第几笔（从 1 递增） |
| `account_key` / `symbol` / `side` | 账户、标的、方向 |
| `qty` | 委托股数（已按保护限价/数量规则折算） |
| `limit_price_cents` | 保护限价（整数分；API 输出 `limit_price` 元 = /100） |
| `price_mode` | 价格模式 |
| `params_json` | 委托参数快照（行情/计算输入输出摘要等审计引用） |
| `trade_date` | 订单创建（受理）时的北京交易日（`YYYY-MM-DD`，服务时钟计算，不依赖 DB 时区；用于每日次数/执行日统计） |
| `status` | `pending_submit` / `submitted` / `partially_filled` / `filled` / `canceled` / `rejected` / `unknown` |
| `filled_qty` | 累计成交股数 |
| `broker_order_id` | 券商委托号（EMTL `Wtrq_Wtbh`；妙想 `id`），可为 `null` |
| `broker_order_no` / `broker_order_date` | 拆分的 `Wtbh` / `Wtrq`（EMTL） |
| `broker_raw_status` / `reject_reason` | 券商原始状态、拒绝原因 |
| `cancel_last_attempt_at` | 最近一次发送撤单请求的时间（判重/冷却；撤单无幂等键） |
| `submit_started_at` / `submit_ended_at` | 提交尝试时间窗（`unknown` 认领候选匹配）：提交券商前写开始、返回/超时后写结束；崩溃缺失结束时上界按 `submit_started_at + 提交超时上限` 计算；**是否已提交券商以 `submit_started_at` 非空判定**，未落库的 `pending_submit` 在终止/到期/启动时直接 `canceled`、不认领 |
| `created_at` / `submitted_at` / `updated_at` | 时间 |

- 唯一约束：`(contract_id, seq)`；`(account_key, broker_order_id)`（空值不参与，防止两个内部委托绑定同一笔券商委托）；`(account_key, broker_order_date, broker_order_no)`（空值不参与，EMTL 拆字段补充）。
- 索引：`(contract_id, status)`、`(contract_id, trade_date)`、`(account_key, status)`。
- 计数推导：总消耗 = 该契约的 `pctm_orders` 行数；当日次数 = `trade_date` 为当日的行数；执行天数 = `distinct trade_date` 数（均在契约行锁 + 当前读下统计）。
- 条件更新按合法来源状态执行（见「事务边界」）；绑定券商委托号用 `pending_submit` 且 `broker_order_id IS NULL`，之后更新须匹配 `broker_order_id`。
- 已绑定 `broker_order_id` 的 `unknown` 委托可定期只读核对并更新委托/成交（不解除契约 `paused`）；未绑定的只在恢复/启动按 `05` 认领规则复查。

### `pctm_fills`（成交明细）

| 字段 | 说明 |
|---|---|
| `id` PK | 自增 |
| `order_id` | 内部委托 |
| `broker_order_id` | 券商委托号（EMTL NOT NULL） |
| `trade_id` | 券商成交编号（EMTL `Cjbh`，NOT NULL） |
| `qty` / `price_cents` | 成交量、成交价（分） |
| `traded_at` / `created_at` | 成交时间、落库时间 |

- 唯一约束：`(order_id, trade_id)`（EMTL 按 `Cjbh` 去重；按订单隔离，避免不同账户同号相撞）；索引 `order_id`。
- 妙想 `order_reports_complete=false` 无逐笔成交，不写 `pctm_fills`；由 `orders.filled_qty` 按委托行累计成交量/成交价覆盖更新（见 `05`）。
- 写成交事务先锁 `pctm_orders` 行，再插入 `pctm_fills` 并校验 `sum(fills.qty) ≤ orders.qty`，同步更新 `filled_qty`。

### `pctm_signals`

| 字段 | 说明 |
|---|---|
| `id` PK | 自增（内部记录 ID） |
| `caller_id` / `signal_id` | 去重键（`(caller_id, signal_id)` 唯一，永久保留） |
| `contract_id` | 所属契约 |
| `kind` / `occurred_at` / `expires_at` | 信号内容 |
| `result` | 原始回执：`accepted` / `rejected` / `queued`（幂等重放原样返回） |
| `reason_code` / `reason` | 拒绝原因 |
| `order_id` | 受理/出队成功创建的委托（可为空） |
| `queue_seq` | 排队序号（契约行锁内取 max+1，FIFO 排序） |
| `queue_status` | `queued` / `processed`（出队成功，`order_id` 非空）/ `rejected`（出队复核失败，写 `signal.rejected`，`order_id` 为空）/ `dropped`（过期/契约结束） |
| `created_at` / `updated_at` | 时间 |

- 唯一约束：`(caller_id, signal_id)`；`(contract_id, queue_seq)`（空值不参与）。
- 索引：`(contract_id, queue_status, queue_seq)`（取队首）、`(contract_id, created_at)`。
- 排队信号复用本表：入队写 `result=queued, queue_status=queued, queue_seq`；出队按 `queue_status` 更新；原始 `result` 不变，重复请求仍返回原回执。
- 被拒信号同样落库占用 `signal_id`（重试须换新 id）。

### `pctm_events`（对外轮询事件流）

| 字段 | 说明 |
|---|---|
| `caller_id` / `seq` PK | 调用方内单调序号（游标） |
| `type` | `04` 事件清单：`contract.*` / `signal.*` / `order.*` |
| `account_key` / `contract_id` | 归属 |
| `data_json` | 事件数据（`signal_id` / `order_id` / `status` / 原因等，见 `07`） |
| `created_at` | 时间 |

- 索引：`(caller_id, contract_id, seq)`、`(caller_id, account_key, seq)`。
- **序号分配**：写 `pctm_events` 的事务必须先 `SELECT ... FOR UPDATE` 锁 `pctm_callers` 行，在同一事务内递增 `last_event_seq` 取号并写事件，持锁到提交；保证同一调用方 `seq` 分配顺序 = 提交可见顺序，按 `after` 轮询不漏事件。
- 与状态变化同事务写入；永久保留。

### `pctm_audit_logs`（内部审计，永久）

| 字段 | 说明 |
|---|---|
| `id` PK | 自增 |
| `caller_id` / `account_key` | 归属 |
| `contract_id` / `order_id` | 内部 ID（可空） |
| `signal_id` | 外部 `signal_id` 字符串（可空） |
| `kind` | 审计类型（如信号拒绝、委托提交/核对、撤单、恢复等） |
| `data_json` | 行情快照（最新价、买卖一、涨跌停、停牌、时间戳）、各模式计算输入输出、券商资金/持仓校验快照、券商拒因、提交/撤单请求与响应摘要等 |
| `created_at` | 时间 |

- 索引：`(contract_id, created_at)`、`(order_id, created_at)`、`(account_key, created_at)`。
- 仅内部使用，不通过对外 API 暴露；不写凭据/密文/会话。

## 事务边界

| 操作 | 同一事务内 |
|---|---|
| 创建契约 | 锁 `pctm_callers` 行取事件序号 → 解析当前 `type_version` → 插入 `pctm_contracts`（写 `type_version`、`params_json`）+ 插入 `pctm_contract_directions` + `contract.created` 事件 + 审计；幂等重放只读比对客户端字段指纹（不含 `type_version`），不写 |
| 信号受理 | 锁 `pctm_callers` 行取事件序号 → 锁契约行 → 当前读校验状态/方向/额度 → 插入 `pctm_signals` 回执 → 受理则插入 `pctm_orders`(`pending_submit`，写 `trade_date`) → 写事件/审计；拒绝/排队同样写 `pctm_signals` + 事件/审计 |
| 排队出队 | 锁 `pctm_callers` 行取事件序号 → 锁契约行 → 取队首 `signals(queue_seq)` → 复核状态/额度/有效期 → 成功：插入订单、`queue_status=processed`、`order_id`、写 `signal.accepted` 等事件；失败：`queue_status=rejected`（或 `dropped`）；写事件/审计 |
| 提交尝试 | 提交券商前：更新 `orders.submit_started_at` + 审计（落库后再发请求）；返回/超时后：更新 `submit_ended_at`（与结果更新同事务） |
| 委托提交结果 | 锁 `pctm_callers` 行取事件序号 → 锁契约行 → 按合法来源状态条件更新 `pctm_orders`（绑定 `broker_order_id` / `submitted` / `rejected` / `unknown`）→ 若额度耗尽转 `completed`（删方向占用、丢弃排队）；若 `unknown` 则 `active → paused`（存在 `unknown` 委托，`paused_by_user` 不变）→ 事件/审计；提交券商在事务外 |
| 盯单/成交 | 锁 `pctm_callers` 行取事件序号 → 锁契约行（可能置 `unknown→paused`/释放方向/清队列）→ 锁 `pctm_orders` 行 → 插入 `pctm_fills`（去重）+ 条件更新 `pctm_orders` 状态/成交量 + 事件/审计 |
| 契约状态变化 | 锁 `pctm_callers` 行取事件序号 → 锁契约行 → 更新 `pctm_contracts` 状态（用户暂停写/清 `paused_by_user`；`unknown` 暂停由存在 `unknown` 委托推导；终态写 `ended_at`、删 `pctm_contract_directions`）+ 清队列（`queue_status=dropped`）+ 事件/审计 |
| 账户开户/重开 | 插入/更新 `pctm_accounts` + `pctm_account_secrets`（密文/key_id）+ 审计；登录成功后才写；写库失败不替换内存会话；凭据/会话不进事件 |
| 账户核对触发 | 账户重开/重登成功：按 `05` 核对/认领该账户在途委托；置 `unknown` 时同事务把契约 `active → paused`；不自动解除 `paused` |

### 幂等与唯一键冲突路径

- 并发创建撞 `(caller_id, client_contract_id)`：回滚当前事务 → 回读已有契约 → 按原 `fingerprint_version` 比对指纹：相同返回原契约（200），不同 `409 CONTRACT_ID_CONFLICT`。
- 方向占用撞 `(account_key, symbol, direction)`：回滚 → 回读现有占用契约 → `409 DIRECTION_CONFLICT`（`details.contract_id`）。
- 并发信号撞 `(caller_id, signal_id)`：回滚 → 回读原 `pctm_signals` 记录 → 返回原回执。
- 条件更新影响 0 行：记录审计/告警，不覆盖；必达迁移（如提交结果）影响 0 行需报警。

## 启动、扫描与到期

- **启动顺序**：
  1. 启动读取运行所需状态（按账户/扫描查询 `pctm_callers`、`pctm_accounts`、`pctm_account_secrets`、`pctm_trading_calendar`、`pctm_contracts`、`pctm_contract_directions`、非终态委托、排队信号；不常驻内存，`pctm_events`/`pctm_audit_logs`/`pctm_fills` 历史按需查询）；所有账户标 `offline`；
  2. 解密凭据自动登录（失败保持 `offline` 退避重试，**不立即把委托改 `unknown`**）；
  3. 登录成功后按 `05` 核对/认领在途委托（已写 `submit_started_at` 的 `pending_submit` / 未绑定 / `unknown`）；未写 `submit_started_at` 的直接置 `canceled`、不认领；能判定更新委托；无法判定 → `unknown`，同事务把契约 `active → paused`；不自动解除 `paused`；
  4. 到期/日终扫描：无 `unknown` 委托且 `valid_until` 已过 → `expired`；达到 `max_days` 且最后执行日已收盘 → `completed`；过期排队信号 → `dropped`；均写事件/审计并释放方向占用。账户 `offline` 或存在未核对的已发出委托时延后到核对之后。
  - 第 3 步先于第 4 步，避免把本可认领的 `pending_submit` 误判或让 `unknown` 豁免到期。
- **运行中定期扫描**：处理 `valid_until` 到期、`max_days` 日终结算、排队信号 `expires_at` 过期（含 `paused` 契约里的队列）、已绑定 `broker_order_id` 的 `unknown` 只读核对（不解除 `paused`），并触发队列出队检查（无在途、`active`、额度允许时取队首），写事件/审计。
- 跨日认领按 `orders.trade_date` / `broker_order_date` 查询历史委托（EMTL 当前委托只返回当日数据）。

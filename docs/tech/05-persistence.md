# MySQL 持久化实现（`internal/store` + `migrations/`）

> 状态：已确认（2026-12-31，经团队审查修订）
>
> 经团队讨论按最佳实践定稿的选项：READ COMMITTED + 显式锁定读；独立 `migrate` 子命令 + 启动版本校验；不建外键；`VARCHAR + CHECK` 枚举 + JSON 仅作载荷；快照 + 纯判定回调（decider）+ 类型化写计划；真实 MySQL 测试库。

## 定位与边界

- `internal/store`：具体 `*store.Store`（不抽 store 接口），`database/sql` + `go-sql-driver/mysql`，不引 ORM；手写 SQL + 强类型行结构 + 命名类型 `Scanner/Valuer`（`sql.Null*` 仅 store 内转指针/可空值）。
- 事务与锁顺序全部封装在 store 领域方法内；**engine 不接触 `*sql.Tx`/SQL**；store 不复制状态机/额度/方向规则——通过「锁定快照 + 纯判定回调 + 类型化写计划」让 `contract` 纯函数 + `engine` 参与判定。
- 行结构用 `contract` 的枚举/ID/值类型（`ContractStatus`/`OrderStatus`/`SignalResult`/`QueueStatus`/`Direction`/`BrokerType`/`ReasonCode`/`CallerID`/`ContractID` 等）；`params_json`/`data_json` 用 `json.RawMessage`，写入前由 Go 严格编码，读取时按具体 struct + `DisallowUnknownFields` 解码，**不落 `map[string]any` 到业务层**。
- 强类型、禁 `any`（`json.RawMessage` 边界除外）、不建通用 Repository 接口/port 层。
- MySQL **≥ 8.0.17**（`utf8mb4_0900_bin`/CHECK 生效；启动断言版本）；全库 `InnoDB`、`utf8mb4`、`utf8mb4_0900_bin`（标识列/唯一键大小写敏感）。
- **表名前缀**：全部业务表与迁移记录表统一使用 `pctm_` 前缀（如 `pctm_contracts`、`pctm_schema_migrations`），可与其他项目共用同一 MySQL 数据库而不冲突；配置中的 `db.dsn`/`db.migrate_dsn` 复用运维/Python 后端提供的同库账号（最小权限按 09 约束），凭据不入库、不提交。
- 时间统一 `DATETIME(3)` 存 **UTC**（由注入 Clock 赋值）；`trade_date`/`broker_order_date` 用 `DATE` 存北京交易日；金额/数量整数（分、股）；自增只用于内部流水（`fills.id`/`signals.id`/`audit_logs.id`）。

## 表结构（`migrations/0001_init.sql` 为准）

以下为 DDL 草案（各表统一 `ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin`；不建外键）：

```sql
CREATE TABLE pctm_callers (
 caller_id VARCHAR(32) PRIMARY KEY,
 api_key_hash BINARY(32) NOT NULL,
 api_key_hash_algo VARCHAR(16) NOT NULL DEFAULT 'sha256',
 last_event_seq BIGINT UNSIGNED NOT NULL DEFAULT 0,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_callers_api_key (api_key_hash),
 CONSTRAINT ck_callers_hash_algo CHECK (api_key_hash_algo IN ('sha256'))
);
CREATE TABLE pctm_trading_calendar (
 trade_date DATE PRIMARY KEY
);
CREATE TABLE pctm_trading_calendar_meta (
 id TINYINT UNSIGNED PRIMARY KEY,
 range_start DATE NOT NULL, range_end DATE NOT NULL,
 refreshed_at DATETIME(3) NOT NULL,
 CONSTRAINT ck_meta_single CHECK (id=1),
 CONSTRAINT ck_meta_range CHECK (range_start<=range_end)
);
CREATE TABLE pctm_accounts (
 account_key VARCHAR(32) PRIMARY KEY,
 caller_id VARCHAR(32) NOT NULL,
 broker_type VARCHAR(16) NOT NULL,
 identity_fingerprint BINARY(32) NOT NULL,
 identity_fingerprint_key_id VARCHAR(32) NOT NULL,
 client_account_id VARCHAR(64) NOT NULL,
 login_failed_attempts INT UNSIGNED NOT NULL DEFAULT 0,
 login_locked_at DATETIME(3) NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_accounts_identity (broker_type, identity_fingerprint),
 UNIQUE KEY uk_accounts_alias (caller_id, client_account_id),
 CONSTRAINT ck_accounts_broker CHECK (broker_type IN ('emtl','miaoxiang'))
);
CREATE TABLE pctm_account_secrets (
 account_key VARCHAR(32) PRIMARY KEY,
 ciphertext MEDIUMBLOB NOT NULL,
 key_id VARCHAR(32) NOT NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL
);
CREATE TABLE pctm_contracts (
 contract_id VARCHAR(32) PRIMARY KEY,
 caller_id VARCHAR(32) NOT NULL,
 client_contract_id VARCHAR(64) NOT NULL,
 type VARCHAR(16) NOT NULL, type_version SMALLINT UNSIGNED NOT NULL,
 account_key VARCHAR(32) NOT NULL, symbol VARCHAR(32) NOT NULL,
 status VARCHAR(16) NOT NULL,
 paused_by_user BOOLEAN NOT NULL DEFAULT FALSE,
 params_json JSON NOT NULL,
 fingerprint BINARY(32) NOT NULL, fingerprint_version SMALLINT UNSIGNED NOT NULL,
 valid_until DATETIME(3) NOT NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 ended_at DATETIME(3) NULL,
 UNIQUE KEY uk_contracts_client (caller_id, client_contract_id),
 KEY ix_contracts_status (caller_id, status, created_at, contract_id),
 KEY ix_contracts_acct (account_key, symbol, status, created_at, contract_id),
 KEY ix_contracts_list (caller_id, created_at, contract_id),
 KEY ix_contracts_expiry (status, valid_until),
 CONSTRAINT ck_contracts_type CHECK (type IN ('buy','sell','repeat_buy','repeat_sell')),
 CONSTRAINT ck_contracts_status CHECK (status IN ('active','paused','completed','expired','terminated'))
);
CREATE TABLE pctm_contract_directions (
 account_key VARCHAR(32) NOT NULL, symbol VARCHAR(32) NOT NULL,
 direction VARCHAR(4) NOT NULL, contract_id VARCHAR(32) NOT NULL,
 created_at DATETIME(3) NOT NULL,
 PRIMARY KEY (account_key, symbol, direction),
 KEY ix_directions_contract (contract_id),
 CONSTRAINT ck_directions_side CHECK (direction IN ('buy','sell'))
);
CREATE TABLE pctm_orders (
 order_id VARCHAR(32) PRIMARY KEY,
 contract_id VARCHAR(32) NOT NULL, seq INT UNSIGNED NOT NULL,
 account_key VARCHAR(32) NOT NULL, symbol VARCHAR(32) NOT NULL,
 side VARCHAR(4) NOT NULL, qty BIGINT UNSIGNED NOT NULL,
 limit_price_cents BIGINT UNSIGNED NOT NULL,
 price_mode VARCHAR(24) NOT NULL,
 params_json JSON NOT NULL, trade_date DATE NOT NULL,
 status VARCHAR(20) NOT NULL,
 filled_qty BIGINT UNSIGNED NOT NULL DEFAULT 0,
 broker_order_id VARCHAR(128) NULL,
 broker_order_no VARCHAR(64) NULL, broker_order_date DATE NULL,
 broker_raw_status VARCHAR(64) NULL, reject_reason VARCHAR(255) NULL,
 cancel_last_attempt_at DATETIME(3) NULL,
 submit_started_at DATETIME(3) NULL, submit_ended_at DATETIME(3) NULL,
 created_at DATETIME(3) NOT NULL, submitted_at DATETIME(3) NULL,
 updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_orders_contract_seq (contract_id, seq),
 UNIQUE KEY uk_orders_broker_id (account_key, broker_order_id),
 UNIQUE KEY uk_orders_emtl_ref (account_key, broker_order_date, broker_order_no),
 KEY ix_orders_contract_status (contract_id, status),
 KEY ix_orders_contract_date (contract_id, trade_date),
 KEY ix_orders_account_status (account_key, status),
 KEY ix_orders_close (account_key, trade_date, status),
 CONSTRAINT ck_orders_seq_pos CHECK (seq>0),
 CONSTRAINT ck_orders_side CHECK (side IN ('buy','sell')),
 CONSTRAINT ck_orders_status CHECK (status IN ('pending_submit','submitted','partially_filled','filled','canceled','rejected','unknown')),
 CONSTRAINT ck_orders_values CHECK (qty>0 AND limit_price_cents>0 AND filled_qty<=qty),
 CONSTRAINT ck_orders_filled CHECK (status<>'filled' OR filled_qty=qty),
 CONSTRAINT ck_orders_emtl_pair CHECK ((broker_order_date IS NULL) = (broker_order_no IS NULL)),
 CONSTRAINT ck_orders_price_mode CHECK (price_mode IN ('limit','opponent','market_protection')),
 CONSTRAINT ck_orders_broker_nonempty CHECK (broker_order_id IS NULL OR broker_order_id<>''),
 CONSTRAINT ck_orders_no_nonempty CHECK (broker_order_no IS NULL OR broker_order_no<>'')
);
CREATE TABLE pctm_fills (
 id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
 order_id VARCHAR(32) NOT NULL, broker_order_id VARCHAR(128) NOT NULL,
 trade_id VARCHAR(64) NOT NULL, qty BIGINT UNSIGNED NOT NULL,
 price_cents BIGINT UNSIGNED NOT NULL,
 traded_at DATETIME(3) NOT NULL, created_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_fills_order_trade (order_id, trade_id),
 CONSTRAINT ck_fills_values CHECK (qty>0 AND price_cents>0)
);
CREATE TABLE pctm_signals (
 id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
 caller_id VARCHAR(32) NOT NULL, signal_id VARCHAR(64) NOT NULL,
 contract_id VARCHAR(32) NOT NULL, kind VARCHAR(4) NOT NULL,
 occurred_at DATETIME(3) NOT NULL, expires_at DATETIME(3) NULL,
 result VARCHAR(16) NOT NULL,
 reason_code VARCHAR(64) NULL, reason VARCHAR(255) NULL,
 order_id VARCHAR(32) NULL,
 queue_seq BIGINT UNSIGNED NULL, queue_status VARCHAR(16) NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_signals_caller_signal (caller_id, signal_id),
 UNIQUE KEY uk_signals_contract_queue (contract_id, queue_seq),
 KEY ix_signals_queue (contract_id, queue_status, queue_seq),
 KEY ix_signals_expiry (queue_status, expires_at),
 KEY ix_signals_contract_created (contract_id, created_at),
 CONSTRAINT ck_signals_kind CHECK (kind IN ('buy','sell')),
 CONSTRAINT ck_signals_result CHECK (result IN ('accepted','rejected','queued')),
 CONSTRAINT ck_signals_queue CHECK (queue_status IS NULL OR queue_status IN ('queued','processed','rejected','dropped')),
 CONSTRAINT ck_signals_queue_pair CHECK ((queue_seq IS NULL) = (queue_status IS NULL)),
 CONSTRAINT ck_signals_queue_seq_pos CHECK (queue_seq IS NULL OR queue_seq>0),
 CONSTRAINT ck_signals_result_queue CHECK (
   (result='queued' AND queue_status IS NOT NULL) OR
   (result<>'queued' AND queue_status IS NULL)),
 CONSTRAINT ck_signals_order CHECK (
   (result='accepted' AND order_id IS NOT NULL) OR
   (result='rejected' AND order_id IS NULL) OR
   (result='queued' AND (queue_status='processed' OR order_id IS NULL)))
);
CREATE TABLE pctm_events (
 caller_id VARCHAR(32) NOT NULL, seq BIGINT UNSIGNED NOT NULL,
 type VARCHAR(32) NOT NULL,
 account_key VARCHAR(32) NOT NULL, contract_id VARCHAR(32) NOT NULL,
 data_json JSON NOT NULL, created_at DATETIME(3) NOT NULL,
 PRIMARY KEY (caller_id, seq),
 KEY ix_events_contract (caller_id, contract_id, seq),
 KEY ix_events_account (caller_id, account_key, seq),
 CONSTRAINT ck_events_type CHECK (type IN (
  'contract.created','contract.paused','contract.resumed','contract.completed',
  'contract.expired','contract.terminated','signal.accepted','signal.rejected',
  'signal.queued','signal.dropped','order.submitted','order.partially_filled',
  'order.filled','order.canceled','order.rejected','order.unknown'))
);
CREATE TABLE pctm_audit_logs (
 id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
 caller_id VARCHAR(32) NULL, account_key VARCHAR(32) NULL,
 contract_id VARCHAR(32) NULL, order_id VARCHAR(32) NULL,
 signal_id VARCHAR(64) NULL, kind VARCHAR(32) NOT NULL,
 data_json JSON NOT NULL, truncated BOOLEAN NOT NULL DEFAULT FALSE,
 created_at DATETIME(3) NOT NULL,
 KEY ix_audit_contract (contract_id, created_at),
 KEY ix_audit_order (order_id, created_at),
 KEY ix_audit_account (account_key, created_at),
 KEY ix_audit_caller (caller_id, created_at)
);
```

- **枚举/JSON 取舍**：枚举用 `VARCHAR + CHECK`（不用 MySQL `ENUM`，便于演进；新增枚举需迁移 CHECK）；`params_json`/`data_json` 仅作快照/审计载荷，业务代码用强类型 struct 编解码；**幂等指纹必须对 Go canonical bytes 计算后存 `fingerprint`，不能比较 MySQL 规范化后的 JSON 文本**。投影列（`type/status/valid_until` 等）与 JSON 同步校验，JSON 不建索引/不用于唯一键。
- **外键**：不建 FK（避免父行共享锁干扰锁序/迁移；引用由事务校验+唯一键保证；测试覆盖孤儿引用）。
- **NULL 语义**：可空券商号/`queue_seq` 存 `NULL`、禁止 `''`； `uk_orders_broker_id`、`uk_orders_emtl_ref`、`uk_signals_contract_queue` 允许多条 NULL，仅非空值互斥。EMTL 第二唯一键仅在日期+短号都非空时生效，绑定后必须补齐（靠应用校验与后续唯一键兜底）。
- `orders.filled_qty <= qty`（CHECK）；妙想覆盖 `filled_qty` 同样遵守；`pctm_fills` 累计校验在事务内锁订单行后校验。

## 迁移（`migrations/`）

- 根目录 `migrations/0001_init.sql…` 编号 SQL + `embed.go`（`//go:embed *.sql`）；**不引迁移框架**。
- 同二进制提供 `pactum migrate` 子命令；`serve` 启动校验**所有已应用记录的 checksum** 且版本必须等于嵌入最新版本，落后/超前/校验和不符都**拒绝启动**（不自动迁移）；`migrate` 也校验所有已应用 checksum，拒绝 DB 版本超前于二进制；不提供 down。
- runner 首次创建 `pctm_schema_migrations(version INT UNSIGNED PK, name VARCHAR(128), checksum BINARY(32), applied_at DATETIME(3))`（`CREATE TABLE IF NOT EXISTS`）；使用专用 `*sql.Conn` 执行 `GET_LOCK('pactum_migrate:<sha256(@@server_uuid||':'||DATABASE())[:16]>', 10)`（锁名含 server_uuid+库名 hash，≤64 字符且避免并发临时库互锁；返回值必须=1；超时/0 行失败退出），执行前检查 `pactum_serve` 锁未被占用（serve 运行中拒绝迁移），完成后 `RELEASE_LOCK`；按版本执行未应用文件、记录校验和；**启动/迁移时校验所有已应用记录的 checksum**（不只最大版本）；不提供 down。
- MySQL DDL 隐式提交：`0001` 用 `CREATE TABLE IF NOT EXISTS`（多表例外），后续每个文件只放一个 DDL（expand/contract，失败即停）；`pctm_schema_migrations` 记录与 DDL 非原子是已知限制，半迁移按人工修复步骤处理并文档化。
- DSN/连接初始化：`parseTime=true&loc=UTC&clientFoundRows=true`，每条连接执行并启动校验会话参数：`transaction_isolation='READ-COMMITTED'`、`time_zone='+00:00'`、`innodb_lock_wait_timeout=5`、严格 `sql_mode`（`STRICT_TRANS_TABLES,NO_ZERO_DATE,NO_ZERO_IN_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION`）；`@@version` < 8.0.17 或参数不符 → **拒绝启动**。`clientFoundRows=true` 让 `RowsAffected` 表示匹配行数（避免无变化 UPDATE 误判 0 行）；条件 UPDATE 的 WHERE 必须排除目标态，无变化更新不算成功。参数化查询、禁用多语句、最小权限账号。事务 context 超时 10s（严格大于锁等待 5s，避免连接错误先于 1205/1213）。

## 事务模式：锁定快照 + 纯判定回调 + 类型化写计划

不导出 `*sql.Tx`；每个领域方法内部：

1. 开事务（`READ COMMITTED`），按固定锁序加锁/当前读加载快照（`SELECT … FOR UPDATE` / 条件 UPDATE）；
2. 调用注入的**纯回调** `decide(Snapshot) (Plan, error)`（由 `engine` + `contract` 纯函数实现；持锁期间必须纯、无 IO、不阻塞、不调 store/broker/market）；
3. store 按返回的**封闭强类型计划**执行条件更新/插入/事件/审计并提交；store 不自己判断状态机/额度/方向合法性（落库仍用条件更新防编程错误/并发）。

```go
type SignalDecider func(contract.SignalFacts) (contract.SignalPlan, error)
// SignalFacts（全部事务外预取，持锁期间纯计算）：
//   锁定后的契约状态/paused_by_user/当前读额度计数/在途数/队首/交易日；
//   时钟 now、交易日历范围/交易时段结论、pricing 配置、行情 Quote/SecurityMeta 快照；
//   券商可用性/快照校验结论、账户能力（OddLotSellAllowed 等）
// SignalPlan: Action(Accept|Reject|Queue|Keep) + ReasonCode + OrderDraft + EventDrafts + AuditDrafts
```

- **decider 纯约束**：所有外部输入（行情、日历、时段、券商校验、`now`）必须在事务外预取并放进 `Facts`；持锁期间不调用 broker/market/store/clock（`now` 由 engine 从注入 Clock 取一次传入，但在账户锁内/券商校验后及提交决策前刷新并重跑时段/过期校验）。store 写入统一使用同一 `now`；内部 ID（order_id/event 等）在事务内或重试前预生成一次并复用；`1213` 整事务重试必须复用同一 `Facts`/`now`/`行情`（不重新取价）。
- 锁序固定：**`pctm_callers`（事件序号行）→ `pctm_contracts` 行 → `orders/signals` 行**；进程内账户锁在 store 事务外（`account` 持有）；禁止持 DB 锁/事务调用券商；禁止反向锁。所有可能改契约或插入订单/信号/写事件的事务必须先锁 `pctm_contracts`（如 `ApplyOrderUpdate` 可能置 `unknown→paused`）；`StartSubmit` 需锁 `pctm_callers→pctm_contracts→pctm_orders` 并校验契约非终态；`RecordCancelAttempt` 只改 `pctm_orders`（无事件）可只锁订单行。
- 当前读/隔离：全库 **READ COMMITTED**（每连接会话设置+启动断言）+ 显式 `FOR UPDATE`/条件更新；契约行锁内统计额度/取 `MAX(queue_seq)+1`/校验状态；事务 context 超时 10s > `innodb_lock_wait_timeout=5`。
- 写事件的事务先 `SELECT last_event_seq FROM callers WHERE caller_id=? FOR UPDATE`，同事务递增 + 写事件/审计/状态，持锁到提交；同一调用方序号分配顺序 = 提交可见顺序，回滚不消耗序号。
- 连接池：`MaxOpenConns=20`、`MaxIdleConns=10`、`ConnMaxLifetime=5m`、`ConnMaxIdleTime=1m`；提交券商请求期间不占连接。
- **1062 唯一冲突分流**（`*UniqueConflict{Constraint ConstraintName; Contract *ContractRow; SignalID ...; OrderID ...}` 等强类型字段，无 `any`）：
  - `contracts(caller_id, client_contract_id)`：整事务回滚后新事务回读原契约，按原 `fingerprint_version` 重算/比对 fingerprint，相同返回原契约、不同 `409 CONTRACT_ID_CONFLICT`。
  - `contract_directions(account_key,symbol,direction)`：回滚后回读现有占用；若占用已被其它事务释放则重试创建（有界）或返回当前结论。
  - `signals(caller_id, signal_id)`：回滚后回读原回执返回（幂等）。
  - `fills(order_id, trade_id)`：**不视为整个事务冲突**——锁订单行后先查/用 `INSERT IGNORE`/`ON DUPLICATE KEY` 幂等跳过重复成交，继续本批状态/事件。
  - `orders(account_key, broker_order_id)` / `orders(account_key, broker_order_date, broker_order_no)`：绑定/补齐冲突时回滚回读已绑定订单；若绑定到另一订单 → 记审计/告警并返回冲突，不覆盖（认领候选必须排除已绑定订单）。
- `1213` 死锁整事务重试最多 3 次 + 抖动（复用 Facts/now）；`1205` 锁等待超时不重试记录告警；context 取消/提交结果不明的连接错误不盲重试：回读后按幂等路径处理；**外部已提交券商的请求绝不因 DB 重试而重发**。
- 条件更新：预期可败的返回 `bool`（如 `StartSubmit` 0 行=正常竞态）；必达迁移 0 行 → `ErrStaleTransition`（engine 告警/审计）；条件 UPDATE 的 WHERE 必须排除目标态（避免 `clientFoundRows` 把无变化更新算成功）。绑定条件按场景：
  - 提交结果：`status='pending_submit' AND broker_order_id IS NULL`；
  - EMTL 仅 `Wtbh` 回填 `Wtrq/ID`：`status='submitted' AND broker_order_no=? AND broker_order_date IS NULL AND broker_order_id IS NULL`；
  - `unknown` 认领：`status='unknown' AND broker_order_id IS NULL` 且唯一候选中标（见下）。
- **`unknown` 认领事务**：候选匹配（标的/方向/数量/价格全等 + 时间窗 + 未绑定，`05` 规则）在锁定订单/契约后由 decider 完成；唯一候选→绑定 `broker_order_id`/更新状态/事件/审计；0 或多候选→保持 `unknown`、不绑定（多候选列表写审计）；认领不自动解除契约 `paused`。
- 不把驱动原始错误暴露给 engine/api；`ErrInvalidCursor`/`ErrStaleTransition`/typed `UniqueConflict` 可映射。

## Store API（领域方法，强类型）

```go
type Store struct { db *sql.DB }
```

- **契约**：`CreateContract(ctx, NewContract, now) (CreateResult{Created bool; Contract ContractRow}, error)`：先按 `(caller_id, client_contract_id)` 只读查重（命中→只读比对 fingerprint，不写）；未命中则锁 callers→插 `pctm_contracts`（`params_json` = 归一化有效契约含 `type_version`）+ `pctm_contract_directions` + 事件 + 审计；1062 回滚回读再比对。`GetContract`、`ListContracts(ctx, caller, filter, cursor, limit)`：支持 `status`/`client_contract_id`/`account_key`/`symbol` 过滤；游标不透明版本化，编码 `(created_at, contract_id)`，keyset 倒序无 OFFSET，非法游标→`ErrInvalidCursor`；limit 默认 50、最大 200；`next_cursor` 仅还有更多时返回。
- **内容指纹（权威口径，同 03）**：有效契约 = 公共信封 + `params` 归一化；客户端字段 canonical JSON 按 **RFC 8785（JCS）** 生成字节，指纹 = `SHA-256("pactum.contract.v1\x00" || canonicalJSON)`（前缀 `pactum.contract.v<fingerprint_version>`）；指纹**不含服务端解析的 `type_version`**；重放比对用原契约存储的 `fingerprint_version` 重算/比对（当前仅 v1）；`params_json` 存归一化有效契约（含 `type_version`）。
- **信号**：`AcceptSignal(ctx, SignalInput, decide SignalDecider) (SignalResult, error)`（锁 callers→contract→当前读计数/在途/队首→decider→写 signals(+orders 若受理)+事件+审计；1062 回滚回读原回执）；`Dequeue(ctx, caller, contractID, decide) (DequeueResult)`（取队首；Plan=Accept|Reject|Drop|Keep；Keep 瞬态不写）。
- **委托**：`StartSubmit(ctx, orderID, now) (bool, error)`（锁 `callers→contracts→orders`，契约终态或条件更新 `WHERE status='pending_submit' AND submit_started_at IS NULL` 0 行均返回 `(false,nil)`；同事务写提交开始审计）；`FinishSubmit(ctx, SubmitObservation, decide) error`（锁 callers→contract→orders；计划含订单新状态/券商号、契约转移、释放方向、清队列、事件/审计；必达 0 行→ErrStaleTransition）；`ApplyOrderUpdate(ctx, OrderUpdateInput, decide) error`（锁 callers→contract→orders；盯单/成交/unknown 只读核对/收盘核对/认领共用；EMTL 成交按 `(order_id,trade_id)` 幂等去重累加并锁订单校验 `sum≤qty`、收盘核对 `Cjsl` 更新成交量；妙想按委托行覆盖 `filled_qty`；可置 `unknown→paused`/释放方向/清队列；只读核对不解除 paused）；`RecordCancelAttempt(ctx, orderID, now) (bool, error)`（条件更新 `cancel_last_attempt_at` + 审计，只锁订单行）；撤单结果/拒绝/确认走 `ApplyOrderUpdate` + 审计。
- **控制/扫描（均走 decider 计划，不复制状态机规则）**：
  - `ControlContract(ctx, callerID, contractID, ControlOp, decide) error`（pause/resume/terminate；resume 复查结论由计划返回 `RESUME_BLOCKED`；带 caller 隔离校验）。
  - `ExpireContract`/`SettleMaxDays`：存储方法接收 decider/写计划（engine 提供到期/日终判定；排除存在 `unknown` 委托的契约；离线账户由 engine 不派发；启动核对先于到期/日终）；同事务更新契约/释放方向/清队列/事件/审计。
  - `DropExpiredSignals(ctx, now, decide)`：不依赖券商、含 paused 队列；分批/索引 `(queue_status, expires_at)`。
  - `ReclaimStuckPendingSubmit(ctx, callerID, contractID/account, cutoff, decide)`：锁 callers→contract→order；条件 `status='pending_submit' AND submit_started_at IS NULL AND created_at<=cutoff`；置 `canceled` + `order.canceled` 事件 + 审计 + 契约推进计划（计数已消耗不退）。
  - `ListDueOrders/ListUnknownOrders/ListDueClosingReconcile` 等扫描查询（带 caller/account 过滤与索引 `ix_orders_close`）。
- **账户**：`UpsertAccountSecret(ctx, AccountUpsert{…密文/keyID/AAD…}, now) (AccountRow, error)`：**同调用方同身份（broker_type+fingerprint）重开 → 返回原 account_key 并更新别名/密文，不是冲突**；仅跨调用方同身份、或同调用方别名被不同身份占用才返回 typed `UniqueConflict`；`pctm_accounts`+`pctm_account_secrets`+`审计`同事务；密文 AAD 绑定 `account_key`；`GetAccount`/`GetAccountByFingerprint`；`RecordLoginFailure(ctx, accountKey, attempts, hardLimit, now)` 短事务原子累加 `login_failed_attempts` 并在达 `hardLimit` 时置 `login_locked_at`（不持 DB 事务调券商；每次真实尝试由 adapter 回报计数），登录成功（`UpsertAccountSecret`）清零两列；`ReencryptSecret(ctx, accountKey, oldCiphertext, newCiphertext, oldKeyID, newKeyID, now)` 用**密文 CAS**：`WHERE account_key=? AND ciphertext=? AND key_id=?` 条件 UPDATE（防与并发重开/并发 rekey 丢失更新；0 行跳过并重读）；`key_id` 列与密文头不一致的行跳过报告；旧密钥保留到无行引用且超过备份保留窗口；某行 `key_id` 不可解密→该账户 `offline`（engine/account 判定）。
- **日历**：`ReplaceCalendar(ctx, dates, meta, now)`：先校验范围合法、日期唯一/升序且非空；**同事务全量替换**（删除旧日期 + 插入新日期 + 更新 meta；日历数据量小）；`CalendarMeta`/`IsTradingDay` 读取；超出 meta 范围/缺 meta → engine 按 `CALENDAR_UNAVAILABLE` fail-closed。
- **调用方/鉴权**：`CallerByAPIKeyHash(ctx, hash)`；`pctm_callers` 行锁由事件序号分配使用。
- **事件/列表**：`ListEvents(ctx, caller, after, limit, EventFilter) (EventPage, error)`：`after` 格式 `ev_<十进制 uint64>`（输出至少 6 位零填充如 `ev_000123`；解析接受前导零，非数字/负数/溢出/空→`ErrInvalidCursor`）；`WHERE caller_id=? AND seq>? [AND contract_id/account_key] ORDER BY seq LIMIT n+1`；**无 `after` 时不查事件、单条标量读 `last_event_seq`，返回空 `items` + `next_cursor=ev_<last_event_seq>`（不重放历史、无竞态）**；无匹配返回原游标；`next_cursor`=最后返回事件游标；`ListOrders(ctx, contractID)` 按 `(contract_id,seq)` 升序，调用方隔离由上层/参数校验。
- **审计**：强类型 `contract.AuditKind` + payload struct（不用 `any`）：必记内容含行情快照（最新价/买卖一/涨跌停/停牌/时间戳）、计算输入输出、券商资金/持仓校验快照、拒因、提交/撤单请求与响应摘要；`data_json` `json.RawMessage` + `truncated` 列，单条大小上限 **16 KB**；超限按字段白名单优先级截断（**必保** reason_code/reason/证券/券商状态/关键 ID；大摘要可截断，仍保持合法 JSON）并置 `truncated=true`；请求/响应摘要剔除 `validate_key`/Cookie/API Key/Authorization；严禁凭据/密文/会话；仅内部 `AppendAudit`/`AuditQuery`，不对外暴露。
- **启动/认领方法**：启动核对/认领/绑定 `broker_order_id`/置 `unknown`/暂停契约统一走 `ApplyOrderUpdate` + decider 计划（锁 callers→contract→orders）；另提供 `ListStartupAccounts`、`ListNonTerminalOrdersByAccount`、`ListQueuedSignals`、`ListOrdersForClosing`；`events/audit_logs/fills` 历史不常驻（按需查询）。

## 保留、备份与容量

- **永久保留**：除终态删除 `pctm_contract_directions` 外，所有表不清理/不物理删除（`pctm_contracts`/`pctm_orders`/`pctm_fills`/`pctm_signals`/`pctm_events`/`pctm_audit_logs`/`pctm_accounts`/`pctm_account_secrets` 永久）；枚举只增不改（保留旧值、旧 `type_version` 不迁移），新增枚举/事件类型需迁移 CHECK（大表 CHECK 变更风险写入迁移评审）。
- **备份/恢复**：`mysqldump --single-transaction`（或物理备份）+ binlog PITR；备份包含 `pctm_schema_migrations`；密文与加密密钥**分开备份**（密钥不随库备份）；定期恢复演练并记录 RPO/RTO。
- **容量/监控**：永久表（events/audit_logs/fills/signals）按周期估算增长与保留容量，磁盘/索引/连接数/`max_allowed_packet`/慢查询告警；磁盘不足时先告警人工扩容（不自动删历史）。

## 测试策略

- **真实 MySQL 8.0（≥8.0.17）**（容器/CI service，固定小版本）：每测试临时库建库并跑迁移、结束 DROP（可一次性迁移模板库 + 每测试唯一键/清表提速，并发/锁用例用独立库）；**不用 SQLite/sqlmock**（需测 InnoDB 锁/隔离/1062/唯一约束）。
- 普通用例：随机 caller_id/唯一键或小事务回滚夹具；**并发/锁用例必须真实提交**（回滚会隐藏行锁）：双 goroutine/独立连接+屏障覆盖重复创建、信号去重、队列唯一出队、额度计数当前读、事件提交顺序/不漏读/无 after 竞态、条件更新 0 行、1062 各约束回读、fills 重复幂等、券商号绑定冲突、方向占用回读时已释放、1213 重试、`clientFoundRows`、NULL 唯一键、二进制排序大小写敏感。
- 另测：连接参数/版本启动断言（隔离级别/时区/lock timeout/sql_mode）、迁移锁并发（server_uuid+库名 hash）/全部已应用 checksum 不符/版本超前、日历全量替换与范围外 fail-closed、审计脱敏/16KB 截断、启动认领与事件、`ReclaimStuckPendingSubmit` 事件/契约推进、store 层只测持久化语义不重测状态机（规则单测在 contract）。
- 配 `-race`、假 Clock 与 broker/market fake；store 层错误映射断言（UniqueConflict/ErrStaleTransition/ErrInvalidCursor）。

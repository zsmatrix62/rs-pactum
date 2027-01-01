# 价格、执行与调度（`internal/pricing` + `internal/engine`）

> 状态：已确认（2026-12-31，经团队审查修订）

## 定位与边界

- **`internal/pricing`**：纯函数包，只依赖 `contract` 值类型；无 IO、无时钟、无日志、无 panic；报价/证券元数据/券商限值由 engine 转成值类型传入。
- **`internal/engine`**：用例编排与调度触发；纯状态/额度/方向判定在 `contract`，事务与锁顺序在 `store`，券商调用只经 `account` 受锁入口，行情/日历/时段纯函数在 `market`。
- 强类型、禁 `any`/`map[string]any`；拒绝统一用 `contract.ReasonCode`（与 `07` 枚举对应，只增不改、不靠文案控制流）。

## `internal/pricing`

### 文件划分

```
internal/pricing/
  types.go        # Board、SecurityMeta、Quote、AccountLimits、Slippage(tagged)、PlanInput/OrderPlan、Reject
  rules.go        # 板块规则表：申报数量规则、笼子、涨跌停系数与 half-up 计算
  price.go        # 保护限价三模式：参考价/偏移/笼子/封顶（整数分）
  quantity.go     # shares/amount/零股/资金可卖校验
  plan.go         # 单一导出入口 Plan(PlanInput) (OrderPlan, *Reject)
  pricing_test.go # 表驱动 + 性质断言 + 整数边界
```

### 类型与字段所有权

- `Board`：`Main` / `GEM` / `STAR` / `BSE`（BSE 保留纯规则，当前两个适配器不支持 `.BJ`，引擎前置拒绝，见下）。
- `SecurityMeta{Board, TickCents, IsST, PreCloseCents}`（由 `market` 提供）：`PreCloseCents > 0` 必填；`TickCents == 1`（0.01 元）否则 `UNSUPPORTED_TICK_SIZE`。
- **涨跌停价由 `pricing/rules.go` 单点计算，`Quote` 不再携带**：
  `LimitUp = (PreCloseCents × (10000 + LimitBps) + 5000) / 10000`（half-up 到分），`LimitDown = (PreCloseCents × (10000 - LimitBps) + 5000) / 10000`；`LimitBps` 系数表集中 `rules.go`（主板/创业板/科创板/ST 按交易所现行规则，北交 BSE 保留；实现前用交易所样例校准并测试）。校验 `PreCloseCents > 0`、`LimitDown ≤ LimitUp`；无法计算/缺 `PreClose` → `QUOTE_UNAVAILABLE`。无涨跌停特殊标的（新股等）当前无法表达 → 缺数据按 `QUOTE_UNAVAILABLE` fail-closed（记为已知限制）。
- `Quote{Last, Ask1, Bid1 contract.PriceCents, Suspended *bool}`：engine 已校验行情属于当前交易日。
  - `Last ≤ 0`/缺失 → `QUOTE_UNAVAILABLE`；
  - `Suspended == nil` → `QUOTE_UNAVAILABLE`；`true` → `SUSPENDED`；仅明确 `false` 放行。
- `Slippage` 用 tagged union 值类型（`Type: None|Bps|AmountCents; Value`；非法组合在校验阶段拒绝）。
- `AccountLimits{CashCents contract.MoneyCents, Sellable contract.Shares, OddLotSellAllowed bool}`：**必填（不允许 nil）**；engine 始终由券商快照+账户能力构造（缺持仓按 0 计）；`CashCents` 是券商**可用资金**（非总资产/冻结）、`Sellable` 是**可卖数量**（不是总持仓）；`OddLotSellAllowed` 来自券商能力（EMTL true / 妙想 false）。`CashCents < 0` → `INSUFFICIENT_FUNDS`。
- `Reject{Code contract.ReasonCode, Detail string}`（`Detail` 仅审计）。
- `OrderPlan` 显式字段：`Qty, LimitPrice, ReferencePrice, DeltaCents, CageLower/CageUpper *PriceCents, LimitUp, LimitDown, EstAmountCents`（审计不重算）。

### 保护限价算法（全程整数分）

1. 校验 `TickCents==1`、`Suspended`（nil→QUOTE_UNAVAILABLE，true→SUSPENDED）、`Last>0`、由 `PreClose` 算出 `LimitUp/LimitDown`。
2. **涨停不追买 / 跌停不卖**（固定启用，所有模式）：买 `Last ≥ LimitUp` → `LIMIT_UP_NO_CHASE`；卖 `Last ≤ LimitDown` → `LIMIT_DOWN_NO_SELL`。
3. **`limit`**：直接使用 `limit_price`（元→整数分校验，>0）；要求 `LimitDown ≤ p ≤ LimitUp` 否则 `PRICE_OUT_OF_LIMIT`；不套滑点/笼子/封顶；不需要盘口。
4. **`opponent`**：按方向只取所需一侧盘口——
   - 参考价：买 `Ask1` / 卖 `Bid1`，缺失/≤0 → `QUOTE_UNAVAILABLE`；另一侧不需要；
   - 偏移：`none`=0；`bps`=`max(1, ceil(anchor×bps/10000))`（`(anchor×bps+9999)/10000`，乘前检查溢出）；`amount_cents`=固定值；
   - 原始价：买 `anchor+delta`（溢出→`PRICE_OUT_OF_LIMIT`）；卖 `max(1, anchor-delta)`；
   - 板块价格笼子（**只认 `Board=STAR|GEM`**，不再按代码前缀双源）：买 `min(raw, floor(anchor×10200/10000))`；卖 `max(raw, ceil(anchor×9800/10000))`；
   - 涨跌停封顶（按方向只需相应一侧）：买 `min(上式, LimitUp)`；卖 `max(上式, LimitDown)`。
5. **`market_protection`**（套笼子）：
   - 不套滑点；买 `min(LimitUp, cageUpper)`、卖 `max(LimitDown, cageLower)`；
   - 仅 `Board=STAR|GEM` 需要笼子参考价：买 `Ask1`/卖 `Bid1`，缺失/≤0 回退 `Last`；非 STAR/GEM 不需要盘口；
   - `PreClose` 无法算涨跌停 → `QUOTE_UNAVAILABLE`。
6. 最终价格区间检查：`LimitDown ≤ 最终价 ≤ LimitUp` 且 ≥1 分；写入 `OrderPlan.LimitPrice`，用于所有模式（含 `market_protection`）的资金校验与 amount 折算。

### 数量与资金校验

- `shares`：
  - 买入：主板/创业板 100 股整数倍（≥100）；科创板 ≥200 股、1 股递增；北交所 ≥100 股、1 股递增；
  - 卖出：符合上述板块规则的正整数，或**非整手（不满足板块申报数量规则）且 `OddLotSellAllowed && Sellable == shares`（一次性卖完全部可卖余额）**；否则 `INVALID_QUANTITY`；不做自动缩减/最小量调整。
- `amount`：`raw = floor(valueCents / limitPriceCents)`；主板/创业板向下取整到 100 股；科创板 `<200`→拒绝、否则 raw（1 股递增）；北交所 `<100`→拒绝、否则 raw；结果 0 或不足最小申报量 → `INVALID_QUANTITY`；**始终用最终保护限价**。
- 整数边界：`shares`/`valueCents`/`est` 用 int64 + 乘前检查（`math/bits` 或先除）；资金判断用 `shares > CashCents / LimitPrice` 避免乘法溢出；任何溢出/超界 → `INVALID_QUANTITY`（非 `INSUFFICIENT_FUNDS`）。
- 资金/可卖：买 `CashCents < shares×LimitPrice` → `INSUFFICIENT_FUNDS`；卖 `Sellable < shares` → `INSUFFICIENT_SELLABLE`；佣金/印花税不在此校验（券商侧）。
- 零股能力与动态快照分离：`OddLotSellAllowed` 来自账户能力（不随快照有无而变）。

### 板块规则（`rules.go` 单一来源）

- 申报数量规则（主板/GEM 100 股整数倍；STAR ≥200、1 股递增；BSE ≥100、1 股递增）、笼子（STAR/GEM，200bps）、涨跌停系数（`LimitBps` 表，half-up 公式）全部集中 `rules.go`；`market` 只给 `Board/TickCents/PreClose/IsST`，不重复判断。
- 当前两个适配器仅支持 `.SH/.SZ`；`.BJ` 在创建/信号校验阶段由 engine 前置拒绝 `UNSUPPORTED_SYMBOL`（BSE 规则保留供未来适配器/测试，不走当前路径）。

### 单一入口

```go
func Plan(in PlanInput) (OrderPlan, *Reject)
```

内部依次 校验/价格 → 数量 → 资金可卖；`ProtectedPrice`/`ResolveQuantity` 不导出；`PlanInput` 必带 `AccountLimits`（无 nil 跳过校验）。

### 与 `sizing.rs` 的显式差异

无比例数量族/自动缩减、无 Market 回退最新价作为价格锚、`market_protection` 套笼子且全模式资金/amount 用最终保护限价、数量按板块规则、零股依赖能力、涨跌停本地计算（TDX 无字段）、无单边缺失放行（缺 `PreClose` 直接拒绝）。

### 测试

- 表驱动：每板块 × 三模式 × 滑点三型；边界（bps 最小 1 分、卖价钳 1 分、笼子 floor/ceil、涨停/跌停/PreClose 缺失、tick 非 0.01、零股/非整手卖出、amount 取整不足、int64 溢出、`LimitUp`/`LimitDown` 交叉、`Cash<0`）。
- 性质断言：`LimitDown ≤ limitPrice ≤ LimitUp` 且 ≥1；仅在 STAR/GEM 检查 cage；卖价 ≥ `LimitDown`；买价 ≤ `LimitUp`；`amount` 股数×限价 ≤ 金额；与 `sizing.rs` 用例对照（差异显式记录）。
- 整数 fuzz/边界（笼子乘法、amount 上限、`limit_price=0`、极大 shares/value）。

## `internal/engine`

### 文件划分

```
internal/engine/
  engine.go    # 装配依赖/用例结构体/错误码映射/就绪状态
  signal.go    # 信号去重回执、校验、构造计划、提交、写结果
  order.go     # 提交结果迁移、盯单、撤单、成交、终态推进、unknown 复查
  queue.go     # 入队、出队、瞬态保留/业务拒绝、丢弃
  scan.go      # 到期/日终/队列过期/unknown 只读核对/收盘核对/统一触发
  recover.go   # 启动加载、账号登录后核对/认领、补结算
  control.go   # 暂停/恢复/终止、恢复时复查 unknown
  calendar.go  # fuyao 刷新、每日开盘前定时、退避、fail-closed
  sched.go     # 调度循环/触发器（不写库）
```

### 一次信号的执行流程

1. **去重与快速读（事务外）**：`(caller, signal_id)` 命中已有回执直接返回；`.BJ`/不支持标的 → 拒单 `UNSUPPORTED_SYMBOL`。
2. **事务外校验**：契约状态/方向/额度初判、交易日历可用、连续竞价时段（`[09:30,11:30)`、`[13:00,14:57)`）、`tdx` 当前交易日 `Quote` + `SecurityMeta`。
3. **账户锁内（`account.WithBroker`）**：账户 offline 时先单飞重登；失败 → 拒绝信号 `ACCOUNT_OFFLINE`（不建单、不扣次）。成功后券商 `Snapshot` + `Orders`（同标的同向 `OpenOnly`；行级 `unknown` 视为非终态阻断；`Complete=false`/查询失败 → `BROKER_UNAVAILABLE` fail-closed）。随后调用 `pricing.Plan`（传 `AccountLimits{Cash=可用资金, Sellable=可卖数量, OddLotSellAllowed=券商能力}`）得到 `OrderPlan` 或 `*Reject`（`SUSPENDED`/`LIMIT_UP_NO_CHASE`/`LIMIT_DOWN_NO_SELL`/`QUOTE_UNAVAILABLE`/`PRICE_OUT_OF_LIMIT`/`INVALID_QUANTITY`/`INSUFFICIENT_FUNDS`/`INSUFFICIENT_SELLABLE`/`QUOTE_UNAVAILABLE` 等）。
4. **队列优先检查**：若该契约队列非空（`queue_status=queued`）：新信号按 `05` 处理（有在途且 `queue` → 入队尾；无在途但队列非空 → 新信号入队尾并触发队首出队，不插队；`reject` 且有在途 → 拒绝）。
5. **受理事务（账户锁内短事务）**：锁序 `pctm_callers`（事件序号）→ `pctm_contracts` 行 → `orders/signals`；当前读重校验状态/方向/额度（`max_count`/`daily_max_count`/`max_days`，从 `pctm_orders` 当前读统计）/在途策略/队列状态；通过则插入 `signals(result=accepted)`、`orders(pending_submit, trade_date)`、`signal.accepted`、审计；入队则 `result=queued, queue_status=queued, queue_seq` + 事件；拒绝写 `signals(rejected, reason_code)` + 事件/审计，不建单不扣次。唯一键冲突回滚后回读原回执。
6. **提交券商（仍持账户锁、事务外）**：
   - **提交开始条件更新（短事务）**：锁序 `pctm_callers` → `pctm_contracts` → `pctm_orders`，校验契约非终态后 `UPDATE orders SET submit_started_at=now WHERE order_id=? AND status='pending_submit' AND submit_started_at IS NULL`；契约已终态或影响 0 行 → 立即中止，不向券商发单。
   - 调用 `broker.Submit`：**在同一账户锁内使用独立 context（`context.WithoutCancel` + 提交超时默认 20s，不继承请求取消）**，校验→受理→提交→结果事务全程不释放账户锁（避免另一契约用旧快照通过校验双双下单）；结果事务写 `submit_ended_at` 并按下表推进：

| Submit 结果 | 订单/契约推进 |
|---|---|
| `Accepted` 完整 Ref | `orders.status=submitted`、写 `broker_order_id`、`submitted_at`（撤单计时起点） |
| `Accepted` 仅 `ShortID`（EMTL） | `submitted` + 写 `broker_order_no`；由 1s 轮询/回查补齐 `Wtrq`（仅唯一命中）；**15:00 收盘前未补齐 → `unknown`** |
| `Accepted` 但无委托号 / `Decode MaybeSent=true` | `unknown` → 契约 `paused`（unknown 优先于额度用尽），不重发 |
| `Rejected` | `orders.status=rejected`，不重试、不 unknown；契约按 04 推进（额度用尽→`completed`） |
| error `MaybeSent=true`（Transport/Decode/非 200/429/5xx） | `unknown` → 契约 `paused`，不重发 |
| error `MaybeSent=false`（`InvalidInput`/会话过期重登后仍失败等明确未受理） | `rejected`；契约按 04 推进 |
| 成交类推进 | EMTL fills 按 `(order_id,trade_id)` 去重累加；妙想 `OrderReportsComplete=false` 不调 `Trades`，按委托行累计量/价覆盖 |

   - **结果事务同时完成契约推进**：基础契约提交结果确定即 `completed`（不等成交）；`repeat_*` 第 `max_count` 次结果确定→`completed`；额度用尽终态同事务删方向占用、清队列（`dropped`）并写事件/审计；`unknown` 时 `active→paused`（存在 unknown 委托，不因额度用尽 completed）；`expired/terminated` 时已发出的在途按规则撤单、未写 `submit_started_at` 的 `pending_submit` 置 `canceled`；撤单失败/崩溃窗口由周期扫描对 `terminated/expired` 合约的非终态订单按 `cancel_retry_cooldown` 重试收敛（`completed` 合约的在途单继续跟踪，不自动撤）；终态/控制路径同样遵守先账户锁再短 DB 事务、锁序 `callers→contracts→orders/signals`。
7. **失败路径**：2–3 步失败写 `signals(rejected)` + 事件/审计，不建单不扣次；订单创建后的失败按上表 MaybeSent 语义处理。
8. **出队独立流程**（不重新插入信号）：
   - 触发：委托终态、契约恢复、控制操作、启动、扫描/提交后提示；
   - 账户锁内读队首（`queue_status=queued ORDER BY queue_seq`）；重新执行第 2–3、5 步完整校验；
   - **瞬态故障**（`ACCOUNT_OFFLINE`/`BROKER_UNAVAILABLE`/`QUOTE_UNAVAILABLE`（行情暂不可用）/`CALENDAR_UNAVAILABLE`/限频/传输解码）→ **保留队首**、退避重试，不拒绝、不扣次；
   - **业务拒绝**（停牌/`LIMIT_UP_NO_CHASE`/`LIMIT_DOWN_NO_SELL`/`PRICE_OUT_OF_LIMIT`/`INVALID_QUANTITY`/`INSUFFICIENT_FUNDS`/`INSUFFICIENT_SELLABLE`/`ORDER_CONFLICT`）→ 契约行锁内条件更新 `queue_status=rejected` + `signal.rejected` 事件，继续下一队首；
   - 已过 `expires_at`/契约结束 → `queue_status=dropped` + `signal.dropped`；
   - 通过 → 契约行锁内 `queued→processed`、写 `order_id`、插入订单（`pending_submit`）、写 `signal.accepted`/审计，进入提交流程；`queue_seq` 在契约行锁内取 max+1。

### 其他用例编排

- **创建契约**：日历可用性 fail-closed（缺失/刷新失败拒绝创建，`CALENDAR_UNAVAILABLE`）；校验参数/幂等指纹/方向占用事务（`pctm_callers` 事件序号 + `pctm_contracts` + `pctm_contract_directions`）；`.BJ` 不支持 → 拒单。
- **控制/恢复/终止/到期**：暂停/恢复/终止按 `04`；恢复时先复查 `unknown`（券商不可用返回 `BROKER_UNAVAILABLE`、契约不变）；到期/终止/日终按同一账户锁→短事务顺序。

### 调度与定时任务（单调度 goroutine + 有界 worker；分层节拍；DB 即事实）

- 调度器只按时间产生触发事件、不直接写库；`worker_count` 已校验保留（当前实现为单调度 goroutine 顺序处理，并发 worker 池为后续优化项）；按账户/订单键合并重复触发；**错过 tick 丢弃不堆积**；事务提交后才异步投递到期提示（`next_due` 仅内存提示，重启重建）；定期扫描兜底。
- **1s 盯单 tick**（可配置）：交易时段内对 `submitted/partially_filled` 按账户派发查询（`next_poll_at` 单飞）；受 `RateLimited.RetryAfter` 推迟；**不包含 `unknown` 只读核对**。
- **`cancel_after_seconds`**：即时计算——以 `orders.submitted_at`（券商受理/记 `submitted` 时写入，含 EMTL 仅 `Wtbh`）起始，调 `market.TradeSecondsBetween` 只计当日 `trade_date` 的 `[09:30,11:30)` 与 `[13:00,14:57)`，午休/夜间/周末/收盘集合竞价不计、跨日不累加；`paused` 不停表。到点且未全部成交发撤单：
  - 撤单无幂等键：所有撤单只经账户锁/订单条件串行，下单记录 `orders.cancel_last_attempt_at`；重试前先查询委托状态（仍非终态才再发），同一冷却窗口内不重复发；
  - 到点落在 14:57–15:00 收盘集合竞价或非交易时段：不在该时段发撤单，等 15:00 后/下一可用时段按券商规则处理，若当日不可撤则交收盘核对/券商日终收敛。
- **15:00 收盘核对**：改为**幂等可扫描条件**——北京时间 ≥15:00 时，对每个账户查 `trade_date=今日` 且已写 `submit_started_at` 的非终态委托，用当日委托列表核对一次（已撤/失效→`canceled`；查无/无法判定→`unknown`；成交量取 `Cjsl`）；每次扫描可重复执行，终态迁移幂等；账户 offline 时按账户延后。启动时对 `trade_date<今日` 的非终态补做；`pending_submit` 且 `submit_started_at` 为空不参与核对（直接 `canceled`）。`Wtrq` 回查补齐由 1s 轮询在 15:00 前驱动，仍未补齐→`unknown`。
- **定期扫描（默认 5s，可配置）**：`valid_until` 到期（无 `unknown` 委托的契约）、`max_days` 日终结算（同样排除存在 `unknown` 委托的契约）、排队 `expires_at` 丢弃（含 `paused` 契约队列，**不依赖券商、不延后**）、触发队列出队检查（活跃契约按键集分页，避免暂停契约占满窗口）、**回收卡住的 `pending_submit`**（`submit_started_at` 为空且超过默认 60s 阈值/可配置 → 账户锁→契约行锁内条件置 `canceled`，不提交、计次不退，写事件/审计并按 04 推进契约）、**终态合约撤单/未启动回收收敛**、唯一命中补齐 `Wtrq`。
- **已绑定 `broker_order_id` 的 `unknown` 只读核对**：独立节拍默认 15s（可配置），不自动解除契约 `paused`。
- **日历刷新**：每日开盘前（默认 08:30，可配置）刷新 `fuyao`；启动时覆盖不足立即拉取；失败默认 5 分钟退避重试；缺当日/下一交易日或刷新失败 → fail-closed（拒绝创建契约/信号；在途盯单/撤单不受影响）；覆盖范围当年+次年。
- **启动与就绪**：按 `recover.go`——读取运行所需状态（不常驻内存）→ 全部账户 `offline` → 逐账户解密自动登录（有界并发/失败退避）→ 登录成功即时核对/认领在途委托（置 `unknown` 同事务 `active→paused`）→ 到期/日终/队列扫描（**按账户 gating**：某账户登录成功并完成在途核对前，不参与该账户的出队/到期/日终扫描；offline 时仅该账户的到期/日终延后到核对后，其他账户不受影响）；HTTP `/readyz` 在**初始状态加载 + 恢复任务已启动**前为 false（不等待离线账户登录重试完成；登录/核对在后台重试）；未就绪/账户离线期间信号按 `ACCOUNT_OFFLINE` 等拒绝，不扣次。
- 不持 DB 行锁/事务调用券商或行情；账户锁内只做券商 IO 与短 DB 事务。

### 并发、幂等与崩溃一致性

- 单实例 + MySQL 唯一约束/条件更新为最终防线；进程内不保存业务队列/定时状态为事实来源（DB 唯一事实，启动重建提示/按需查询）。
- **锁序**：账户锁（`account`）→ `pctm_callers` 行（事件序号）→ `pctm_contracts` 行 → `orders/signals`；禁止持 DB 锁再等账户锁；提交开始在事务内锁契约并校验非终态 + 条件更新（`status=pending_submit AND submit_started_at IS NULL`）防止终止/到期后仍发单；结果事务与契约推进同事务。
- 防重复：唯一键、队列条件更新、订单合法来源状态条件更新、`pctm_callers` 行锁分配事件序号；影响 0 行记审计/告警；提交开始/结果必达迁移影响 0 行告警。
- 防丢失：每个终态/恢复/控制/启动/扫描结束触发一次出队检查；定期扫描兜底；轮询单飞 + 退避；崩溃窗口由 DB 状态 + 启动恢复覆盖；worker 失败/panic 遗留的 `pending_submit` 由定期扫描回收 `canceled`。

### 拒绝原因码映射（与 07 对齐）

- 复用 `contract.ReasonCode`：`NON_TRADING_TIME`/`CALENDAR_UNAVAILABLE`/`ACCOUNT_OFFLINE`/`BROKER_UNAVAILABLE`/`QUOTE_UNAVAILABLE`/`SUSPENDED`/`LIMIT_UP_NO_CHASE`/`LIMIT_DOWN_NO_SELL`/`PRICE_OUT_OF_LIMIT`/`UNSUPPORTED_TICK_SIZE`/`UNSUPPORTED_SYMBOL`/`INVALID_QUANTITY`/`INSUFFICIENT_FUNDS`/`INSUFFICIENT_SELLABLE`/`ORDER_CONFLICT`/`CONTRACT_NOT_ACTIVE`/`DIRECTION_MISMATCH`/`INFLIGHT_EXISTS`/`DAILY_LIMIT_REACHED`/`QUOTA_EXHAUSTED` 等（`07` 只增不改）。
- 新增 `UNSUPPORTED_SYMBOL` 已补入 `07`；`.BJ` 在第一版两个适配器均拒绝（创建/信号阶段前置拒绝）；pricing 保留 BSE 规则但不启用。

### 可测试性（对接 `10-verification`）

- 注入 `clock.Clock/Ticker`：假时钟推进 08:30/09:30/11:30/13:00/14:57/15:00 直接驱动调度器。
- `broker/fake` 脚本化 Submit/Cancel/Orders/Snapshot 结果与错误（`MaybeSent`/`Complete=false`/限频/会话过期/行级 `unknown`），记录调用序列断言不重复下单；`market/fake` 行情/停牌/涨跌停/日历；store 用隔离 MySQL 测试库。
- 场景夹具放根 `testdata/replay/`，覆盖崩溃窗口、终止 vs 提交开始竞态、重复撤单、出队瞬态保留、同日 15:00 后启动、离线账户隔离、worker 遗留 `pending_submit` 回收、跨日结算、队列触发、交易时段秒计时、`/readyz`；模拟盘 e2e 仅替换 adapter。
- 预留**仅测试可见**的注入点：确定性 `IDGen` 与事务内/提交后崩溃 `Hooks`（包内测试经 `export_test.go` 设置，生产构建恒为 nil、零开销）；真实崩溃窗口用子进程 re-exec 后 `os.Exit`/SIGKILL 验证，避免同进程 panic/error 只测到回滚。

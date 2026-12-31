# 契约与委托状态机、事件

> 状态：已确认（2026-12-30）
>
> 状态值统一用 enum 英文名（JSON 字符串，Go 中用类型化字符串常量定义）。

## 契约状态（公共）

| 状态 | 含义 | 终态 |
|---|---|---|
| `active` 进行中 | 可接收信号 | 否 |
| `paused` 暂停 | 停收新信号；在途委托继续盯到终态；排队信号保留（仅 `repeat_*`） | 否 |
| `completed` 完成 | 契约生命周期正常结束，不再接收信号：基础契约 = 唯一一次执行已消耗（提交结果确定）；`repeat_*` = 次数用尽；在途委托继续跟踪到终态 | 是 |
| `expired` 到期 | `valid_until` 到点；停收信号、撤在途、清排队 | 是 |
| `terminated` 终止 | 下游终止；撤在途、清排队；不可恢复 | 是 |

`completed` 只表示契约不再接收信号，不表示成交成功；实际结果看委托状态与事件。

## 契约转移（公共）

| 从 | 触发 | 到 | 动作 |
|---|---|---|---|
| （创建） | 参数校验通过且交易日历可用 | `active` | 落库契约 |
| `active` | 下游暂停 | `paused` | 停收新信号（`paused_by_user=true`） |
| `active` | 在途委托进入 `unknown`（含提交超时/断连） | `paused` | 不重发，等待下游处理 |
| `paused` | 下游恢复 | `active` | 清除 `paused_by_user`，恢复接信号、处理排队（若存在 `unknown` 委托，先向券商复查，见下方规则） |
| `active` | 受理信号提交结果确定（券商受理或拒绝）且额度用尽（基础契约：唯一一次；`repeat_*`：第 `max_count` 次） | `completed` | 后续信号拒绝、排队丢弃；在途委托继续跟踪到终态 |
| `active` / `paused`（无 `unknown` 委托） | 第 `max_days` 个执行日结束（该交易日收盘） | `completed` | 后续信号拒绝、排队丢弃；在途委托继续跟踪到终态 |
| `active` / `paused`（无 `unknown` 委托） | 到达 `valid_until` | `expired` | 停收信号、撤在途、清排队 |
| `active` / `paused` | 下游终止 | `terminated` | 撤在途、清排队、不可恢复 |

- 基础契约只有一次执行：`active` 等待同方向信号；唯一一次执行提交且提交结果确定（券商受理或拒绝）后进入 `completed`（不等待委托终态），在途委托继续跟踪到终态；若提交结果 `unknown` 则先进入 `paused`。
- `repeat_*` 在每次受理信号并提交时扣次数并计入当日次数；第 `max_count` 次提交结果确定后进入 `completed`（提交结果 `unknown` 时先进入 `paused`）。
- 跨日：每日次数按北京时间自然日 0:00 切换重置（是否为交易日看 `fuyao` 交易日历，已持久化到 MySQL）；`max_days` 只统计有订单创建（受理）的交易日，当天第一笔订单创建计 1 天、同日多笔算一天；达到 `max_days` 的最后一个执行日仍可按 `daily_max_count` 执行，日终进入 `completed`（停机跨日时启动补结算）。
- 暂停模型：`paused` 可由 `paused_by_user`（bool）与存在 `unknown` 委托两种原因叠加；**只要契约存在 `unknown` 委托就按 `unknown` 暂停规则处理（优先于用户暂停）**，结算/扫描/恢复按此判定。
- `valid_until` 到期对 `paused` 同样生效（`paused` 到期也进入 `expired`）；但**存在 `unknown` 委托的契约例外**：`unknown` 未解决前保持 `paused`，不自动进入 `expired` / `completed`，等下游恢复复查或终止。
- `completed` 是终态：其后的 `valid_until` 不再影响契约；尚未到终态的在途委托继续跟踪到终态（按自身 `cancel_after_seconds` 或券商当日有效期结束）。
- `unknown` 优先于额度用尽：在途委托进入 `unknown` 且恰好是最后一次额度时，契约先进入 `paused`，不进入 `completed`；恢复并复查后再按额度决定是否进入 `completed`。
- `unknown` 后的恢复：若契约存在 `unknown` 委托，下游调用恢复时先向券商复查该笔委托；能判定（终态/未终态）则按顺序判断：`valid_until` 已过 → `expired`；否则额度已用尽或 `max_days` 已到且最后执行日已结束 → `completed`；否则回 `active`（在途委托仍占在途名额）。仍无法判定（含券商查无此单）则拒绝恢复并返回原因，契约保持 `paused`，下游只能等待或终止。
- `unknown` 委托不退回已扣次数（按「受理创建即扣」保守处理）。
- 提交前回收的 `pending_submit`（未写 `submit_started_at`）置 `canceled`：不提交、计次不退，写 `order.canceled` 事件/审计；契约按提交结果确定同等推进（额度用尽→`completed`，否则保持 `active`）。
- 启动自动登录/自动核对只更新委托状态与审计；若核对置 `unknown`，同事务把契约 `active → paused`（进入暂停）；不自动解除 `paused`，契约恢复仍由下游调用触发（见 `06`）。
- 已绑定 `broker_order_id` 的 `unknown` 委托可定期只读查询更新委托/成交（不自动解除契约 `paused`）；未绑定的 `unknown` 只在重启核对或下游恢复时按 `05` 认领规则复查。
- 基础契约与 `repeat_*` 都保留契约级暂停 / 恢复 / 终止。
- 方向占用：`active` / `paused`（含因 `unknown` 暂停）期间占用契约声明的 `directions`；进入 `completed` / `expired` / `terminated` 即释放（遗留未终态委托由 `05` 的同向委托校验拦截）。

## 委托状态

| 状态 | 含义 | 终态 |
|---|---|---|
| `pending_submit` 待提交 | 校验通过、已扣次数，准备提交券商 | 否 |
| `submitted` 挂单中 | 券商已受理，盯单中 | 否 |
| `partially_filled` 部分成交 | 已成交一部分，剩余仍挂单 | 否 |
| `filled` 已成交 | 全部成交 | 是 |
| `canceled` 已撤 | 超时撤单 / 到期 / 终止 / 其他撤单；已成交部分保留 | 是 |
| `rejected` 被拒 | 券商拒绝 | 是 |
| `unknown` 状态不明 | 提交超时/断连，或重启核对无法判断；不重发，契约暂停 | 否 |

### 委托转移

| 从 | 触发 | 到 |
|---|---|---|
| （创建） | 信号受理、扣次数 | `pending_submit` |
| `pending_submit` | 券商受理 | `submitted` |
| `pending_submit` | 券商拒绝 | `rejected` |
| `pending_submit` | 提交超时/断连 | `unknown` |
| `pending_submit` | 终止/到期且尚未提交券商（`submit_started_at` 为空） | `canceled` |
| `pending_submit` | 提交前回收（崩溃/worker 失败，`submit_started_at` 为空且超过阈值，扫描回收） | `canceled` |
| `submitted` | 部分成交 | `partially_filled` |
| `submitted` / `partially_filled` | 全部成交 | `filled` |
| `submitted` / `partially_filled` | 撤单成功（含超时/到期/终止） | `canceled` |
| `submitted` | 券商拒绝 | `rejected` |
| `unknown` | 向券商核对确认真实状态 | 实际的终态或未终态（核对规则见契约恢复） |

约定：
- 同一契约任一时刻最多一笔在途委托。
- 部分成交后撤单：最终状态为 `canceled`，已成交数量记录在委托上并产生对应事件。
- 撤单请求不单列状态：等待券商确认期间保持原状态（`submitted` / `partially_filled`），确认后直接落到 `canceled` 或 `filled`。
- 每笔委托提交成功后记录券商委托号 `broker_order_id`（EMTL 需带委托日期 `Wtrq_Wtbh`，当日唯一；妙想按委托 `id` 定位、撤单传 `orderId` + `stockCode`）；查询、撤单、成交回报只按该号绑定，识别与 `unknown` 核对规则见 `05`。
- 仅 `repeat_*` 可能有排队信号：一笔委托到达终态后，若契约仍 `active` 且额度未用尽，按队列继续处理（FIFO，一次一笔）；过期或契约结束时丢弃并记事件。

## 信号处理结果

| 结果 | 条件 |
|---|---|
| 拒绝（`signal.rejected`） | 契约非 `active`；`kind` 与契约当前可接受方向不符（`buy`/`repeat_buy` 只收 `buy`，`sell`/`repeat_sell` 只收 `sell`；多腿契约须匹配当前期望腿，非期望腿拒绝且不入队）；非交易时段；校验失败或取不到行情；额度已用尽（含 `repeat_*` 当日次数用尽）；`repeat_*` 且 `inflight_policy=reject` 时已有在途委托 |
| 受理并执行 | 方向匹配当前期望腿、校验通过、有额度 → 扣次数、创建委托 |
| 排队（`signal.queued`） | 仅 `repeat_*`：`inflight_policy=queue` 且已有在途委托 |
| 丢弃（`signal.dropped`） | 仅 `repeat_*`：排队信号到 `expires_at`（未填随 `valid_until`）、契约完成（额度用尽）、到期或终止 |
| 重复 | 同 `signal_id` 返回原回执，不重复执行、不产生新动作 |

## 事件清单

- 契约：`contract.created`、`contract.paused`、`contract.resumed`、`contract.completed`、`contract.expired`、`contract.terminated`
- 信号：`signal.accepted`、`signal.rejected`、`signal.queued`（仅 `repeat_*`）、`signal.dropped`（仅 `repeat_*`）
- 委托：`order.submitted`、`order.partially_filled`、`order.filled`、`order.canceled`、`order.rejected`、`order.unknown`


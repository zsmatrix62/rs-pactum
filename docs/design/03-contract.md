# 契约模型

> 状态：已确认（2026-12-30）

## 概念：两层

**1. 契约类型（定义层，写死在服务里）**

不是纯文本，也不是脚本/DSL；是协议的一部分，以服务代码与类型定义表达：参数 schema、信号语汇、状态机、执行规则。由服务维护、随服务发版；下游只能选类型、填参数，不能改规则。

**2. 契约实例（运行层，下游提交的 JSON）**

下游（Redshift 或未来其他 App）提交的是一份**契约实例**：选择类型 + 填写参数。服务校验后落库并进入状态机。它是数据记录，不是文本也不是代码。

> 契约 = 按类型固定的规则模板 + 调用方填的参数值。
> 下游不能把做 T 逻辑写进契约；做 T 以后作为协议新增的契约类型（改服务发版），或由下游拆成多条契约与信号组合。

## 基础契约与派生契约

交易原语只有两个：`buy`、`sell`。

```
契约
├─ 公共信封（所有类型共用）
│    client_contract_id, type, account_key, symbol, quantity,
│    price, valid_until, cancel_after_seconds, params（类型专属）
├─ 基础契约（原子，一次执行）
│    ├─ buy   ：一次买入
│    └─ sell  ：一次卖出
└─ 派生契约（需要跨多次执行的累计状态）
     ├─ repeat_buy  ：多次买入
     └─ repeat_sell ：多次卖出
```

- **基础契约** `buy` / `sell`：一个信号触发一笔委托，唯一一次执行结束后契约结束；只落库契约记录、那一笔委托状态和事件/审计，没有次数、队列、轮次等跨多次执行的累计状态。
- **派生契约** `repeat_buy` / `repeat_sell`：继承公共信封，在 `params` 中增加重复触发与累计状态规则（`max_count`、`inflight_policy`、排队过期、次数消耗等）；第一版的多次买卖由这两个类型承载。
- 以后新增做 T、分阶段建仓/止盈等，同样作为派生契约类型（写服务代码 + 发版），不改 `buy`/`sell` 的基础语义。
- 每个契约类型在 `internal/contract` 元数据里声明自己使用的原语方向集合 `directions`：`buy` / `repeat_buy` = `{buy}`，`sell` / `repeat_sell` = `{sell}`；未来做 T 等组合契约声明 `{buy, sell}`。组合契约仍是一个 `contract_id`，内部腿/轮次由该类型状态机维护（全契约任一时刻最多一笔在途；信号须匹配当前期望腿）。
- 「派生」是概念上的具体类型，不是 Go 继承。实现为：公共字段 + `type` 判别 + 按类型分派规则。
- **所有契约都会落库**（契约记录、委托、事件/审计）；基础契约与派生契约的区别是有没有跨多次执行的累计状态，不是要不要持久化。

## 公共字段（所有契约）

| 字段 | 必填 | 说明 |
|---|---|---|
| `client_contract_id` | 是 | 下游生成、调用方内唯一；创建契约的幂等键，并用作外部关联号 |
| `type` | 是 | `buy` / `sell` / `repeat_buy` / `repeat_sell` |
| `account_key` | 是 | 下游开户后拿到的账户引用 |
| `symbol` | 是 | 交易所后缀格式 `^[0-9]{6}\.(SH\|SZ\|BJ)$`，如 `600519.SH`；语法严格校验，存在性/停牌/涨跌停在执行前校验 |
| `quantity` | 是 | `{unit: shares \| amount, value}`，每次执行（每笔委托）的固定数量；`amount` 的 `value` 单位为分（正整数） |
| `valid_until` | 是 | 绝对截止时间（北京时间）；到期停收信号、撤在途、清排队、结束 |
| `price` | 是 | `mode: limit \| opponent \| market_protection`：限价带 `limit_price`；对手价带 `slippage: {type: none \| bps \| amount_cents, value?}`（`bps` 1–2000；`amount_cents` 1–1,000,000 分）；市价保护限价用涨停/跌停保护价（第一版涨跌停不追保护固定启用，缺所需涨跌停价即拒绝信号；回退最新价仅理论定义），无参数；价格精度 0.01 元（整数分），非 0.01 最小价位的证券第一版拒绝信号 |
| `cancel_after_seconds` | 否 | 每笔委托的超时撤单时限；不填 = 不自动撤单，挂到券商当日有效期结束 |

## 类型专属字段（`params`）

- `params` 是公共信封同一层的对象，承载类型专属参数，按 `(type, type_version)` 的 schema 严格校验（未知字段拒绝）。
- 基础契约 `buy` / `sell`：无专属参数（`params` 省略或 `{}`；出现任何字段即校验失败）。
- `repeat_buy` / `repeat_sell` 的 `params`：

| 字段 | 必填 | 说明 |
|---|---|---|
| `max_count` | 是 | 总次数上限；总量 = 单次量 × 次数（不再单列总量上限） |
| `daily_max_count` | 否 | 每个交易日最多受理并提交的次数；每日最多数量 = `daily_max_count × quantity`；不填 = 每日不限 |
| `max_days` | 否 | 最多可执行的交易日数（有订单创建/受理的交易日计数，同日多笔算一天）；不填 = 不限天数，仅受 `valid_until` 约束 |
| `inflight_policy` | 否 | 上一笔委托在途时又来信号：`reject`（默认）/ `queue` |

## 各类型语义

### 基础契约 `buy` / `sell`

- `buy` 只接受 `kind: buy` 的信号；`sell` 只接受 `kind: sell` 的信号。
- 一个信号触发一笔委托；提交结果确定（券商受理或拒绝）后进入 `completed`（不等待委托终态），在途委托继续跟踪到终态；提交结果 `unknown` 则先 `paused`。
- 提交前校验失败（非交易时段、方向不符、取不到行情、资金/可卖不足等）：拒绝该信号并返回原因，不产生委托，契约继续等待下一个信号。
- 无次数上限、无在途策略、无排队。
- 仍受 `valid_until` 与契约级暂停/恢复/终止约束。

### 派生契约 `repeat_buy` / `repeat_sell`

- `repeat_buy` 只接受 `kind: buy`；`repeat_sell` 只接受 `kind: sell`。
- 有效期内可被多次触发，每次被受理的信号执行一笔委托。
- 次数消耗点在「受理信号并创建委托（`pending_submit`）」：创建即扣次数（同时计入当日次数与执行日）；发送前被终止/到期撤销也不退；提交后被拒、撤单、部分成交不退；提交前校验不过不消耗、不计数。
- 上限有四个：`max_count`（总次数）、`daily_max_count`（每日次数）、`max_days`（执行天数）、`valid_until`（绝对截止），哪个先到就按哪个结束规则走。
- `max_count` 用尽（第 `max_count` 次订单创建且提交结果确定后）→ 自动进入 `completed`（提交结果 `unknown` 时先 `paused`）；后续信号拒绝、排队信号丢弃，在途委托继续跟踪到终态。
- 跨日规则：
  - 「交易日」按 `fuyao` 交易日历 + 北京时间；每日次数按北京时间自然日 0:00 切换重置（是否为交易日看交易日历）。
  - 当日 `daily_max_count` 用尽后，当日新信号直接拒绝并返回原因，不消耗额度。
  - 「执行日」：当天第一笔订单创建（受理）所在交易日计 1 天，同日多笔只算一天；未创建订单的信号不计。
  - 达到 `max_days` 的最后一个执行日仍可按 `daily_max_count` 正常执行；该交易日结束后契约自动进入 `completed`，后续信号拒绝、排队丢弃，在途委托继续跟踪到终态。
- 同一契约任一时刻最多一笔在途委托；`inflight_policy=reject`（默认）时在途期间新信号直接拒绝，`queue` 时排队。
- 排队信号可带 `expires_at`（不填随契约 `valid_until`）；到期丢弃并记录事件。

> 这套跨日规则让 `repeat_buy` / `repeat_sell` 初步覆盖分批建仓 / 分批止盈的节奏（例：每天卖 1 次、最多卖 3 天）；触发时机仍由下游信号决定。

## 方向占用与创建冲突

- 同账户 + 同标的下，所有 `active` / `paused`（含因 `unknown` 暂停）契约声明的 `directions` 两两不得有交集；`completed` / `expired` / `terminated` 即释放占用（遗留未终态委托由 `05` 的同向委托校验拦截）。
- 创建新契约时按方向集合检查：冲突 → HTTP 409 `DIRECTION_CONFLICT`（带冲突方向与现有 `contract_id`），不落库。
- 幂等重放（`client_contract_id` 指纹相同）先于冲突检查，重放不重新占用方向。
- 方向占用与契约落库在同一事务写入（每个方向一行，数据库唯一约束 `(account_key, symbol, direction)` 保证并发创建互斥，不靠进程内锁）；创建时不查询券商委托。
- 第一版只有单方向类型，行为等价于原来的「同方向唯一、买卖可并存」。

## 契约类型版本（`type_version`）

- 每个契约类型有内置语义版本 `type_version`（第一版 `buy` / `sell` / `repeat_buy` / `repeat_sell` 均为 `1`）；创建时由服务固定当前最新版本并落库/返回，**请求体不传 `type_version`**。
- 加法式变更（新增可选字段/默认值）可不升版本；破坏性语义变化（参数含义、状态机、执行规则改变）必须升 `type_version`。
- 旧版冻结：已有契约按创建时的 `type_version` 执行，不自动升级/迁移；新创建使用最新版本；响应与 `contract.*` 事件带 `type_version`。
- 旧版本 schema/校验/状态机处理器保留到没有非终态旧版本契约在使用；历史 `params_json` 快照永久保留。
- `internal/contract` 按 `(type, type_version)` 维护 schema、校验与状态机分派。

## 信号字段

| 字段 | 必填 | 说明 |
|---|---|---|
| `signal_id` | 是 | 下游生成的唯一 id，用于去重 |
| `kind` | 是 | 信号要触发的交易原语：`buy` / `sell`。契约类型 + 当前状态决定是否接受 |
| `occurred_at` | 是 | 信号发生时间 |
| `expires_at` | 否 | 排队信号的过期时间；不填随契约 `valid_until`（排队仅 `repeat_*` 有） |

信号带「要触发买还是卖」这一原语方向 + 契约实例引用；数量、价格、阶段仍由服务按契约参数与当前状态推导。

- 交易原语只有 `buy` / `sell` 两个；以后组合契约（做 T、分阶段等）也是由买/卖信号驱动，服务按契约配置和已存状态判断当前是否允许该方向。
- 第一版：`buy` / `repeat_buy` 只接受 `buy` 信号，`sell` / `repeat_sell` 只接受 `sell` 信号；不匹配则拒绝并返回原因。多腿契约由状态机限定当前期望腿，非期望腿信号直接拒绝且不入队。
- 信号必须带契约实例引用（如 `POST /contracts/{contract_id}/signals`）。

示例（`repeat_sell` 契约）：

```json
POST /contracts/{repeat_sell_contract_id}/signals
{ "signal_id": "sig-001", "kind": "sell", "occurred_at": "2026-12-30T10:15:00+08:00" }
```

## `internal/contract` 包内容

- 契约类型枚举：基础 `buy` / `sell`；派生 `repeat_buy` / `repeat_sell`
- 每类型的方向集合元数据 `directions`（`{buy}` / `{sell}`；组合类型可为 `{buy, sell}`）
- 公共信封结构体 + 各类型 `params` 结构体与 JSON 字段名（按 `(type, type_version)` 维护 schema）
- 每类型当前 `type_version` 与历史版本 schema/校验/状态机分派（旧版冻结）
- 严格 JSON 解码与参数校验（拒绝未知字段/类型不符/缺失/枚举错误，错误含字段路径）
- 信号结构体（`kind`: `buy` / `sell`）
- 契约/委托状态与事件常量
- （可选）每类契约的纯状态转移函数，不碰 IO

## 字段校验（代码层严格校验）

所有契约与信号字段都在 `internal/contract` 里做严格解析与校验，HTTP 层只做映射与鉴权。

- **严格解码**：拒绝未知字段、**重复键**、字段类型不匹配、缺必填字段、**请求中的 `null`**（可选字段用省略表达，不接受 null；响应可空字段可输出 null）；不做静默类型转换；字段名区分大小写精确匹配（不依赖 `encoding/json` 大小写不敏感映射）；枚举区分大小写、精确匹配；嵌套判别式（`params`/`price`/`slippage`）按 `(type,type_version)`/`mode`/`type` 逐层校验并给精确字段路径。
- **错误可定位**：校验失败返回字段路径 + 原因 + 错误码；校验不过时不落库、不产生任何动作。
- **单处定义**：类型与校验只在 `internal/contract` 定义，其他包不重复定义、不放松校验。
- 创建契约与发信号均以交易日历可用为前提（缺失/刷新失败时拒绝，见 `05`）。
- **实现建议**：用 `github.com/go-playground/validator/v10` 的 struct tag 做基础规则（如 `validate:"required,oneof=buy sell repeat_buy repeat_sell"`、`required,min=1`、可选字段用指针 + `omitempty,min=1`），少量自定义校验（symbol 正则、RFC3339 时间、类型相关必填与跨字段关系）注册到同一个 validator；JSON 用 `encoding/json` 的 `DisallowUnknownFields` 严格解码；库错误统一转换为「字段路径 + 原因 + 错误码」，不直接暴露库文案。

| 字段 | 校验规则 |
|---|---|
| `client_contract_id` | 必填字符串；1–64 字符；仅 `[A-Za-z0-9._:-]` |
| `type` | 必填枚举：`buy` / `sell` / `repeat_buy` / `repeat_sell` |
| `account_key` | 必填字符串；必须存在且属于当前调用方 |
| `symbol` | 必填字符串；`^[0-9]{6}\.(SH\|SZ\|BJ)$`；能转换为东财 market code；第一版两个券商适配器仅支持 `.SH/.SZ`，`.BJ` 在创建/信号校验被拒（HTTP 创建 400 字段错误 / 信号 `UNSUPPORTED_SYMBOL`） |
| `quantity` | 必填对象 `{unit, value}`；`unit` ∈ `shares` / `amount`；`value` 为正整数；`shares` 为股数（执行前再校验合法手数/零股），`amount` 单位为分（按本次保护限价折算股数并按该证券申报数量规则向下取整） |
| `valid_until` | 必填；RFC3339 带时区时间戳；解析后必须晚于创建时间 |
| `price` | 必填对象；`mode` 枚举精确匹配：`limit` 必须且只能带正数 `limit_price`（最多 2 位小数）；`opponent` 必须带 `slippage`（`type: none` 不带值；`bps` 带 1–2000 的 `value`；`amount_cents` 带 1–1,000,000 的 `value`，单位分）；`market_protection` 不带额外参数 |
| `cancel_after_seconds` | 可选；正整数（> 0） |
| `params` | 可选对象（`buy`/`sell` 省略或 `{}`）；按 `(type, type_version)` schema 严格校验；`repeat_*` 字段见下（错误路径如 `params.max_count`） |
| `params.max_count` | `repeat_*` 必填；正整数（≥ 1） |
| `params.daily_max_count` | `repeat_*` 可选；正整数（≥ 1）；与 `max_count` 同时存在时必须 ≤ `max_count` |
| `params.max_days` | `repeat_*` 可选；正整数（≥ 1） |
| `params.inflight_policy` | `repeat_*` 可选；枚举 `reject` / `queue`；默认 `reject` |
| `signal_id` | 必填字符串；1–64 字符；仅 `[A-Za-z0-9._:-]` |
| `kind` | 必填枚举：`buy` / `sell`；必须与契约当前可接受方向匹配（第一版匹配契约方向；多腿契约须匹配当前期望腿） |
| `occurred_at` | 必填；RFC3339 带时区时间戳 |
| `expires_at` | 可选；RFC3339 带时区时间戳；需晚于 `occurred_at` 且不晚于契约 `valid_until` |

## 创建幂等与内容指纹

- 契约创建后参数不可修改；`client_contract_id` 在调用方内唯一、**永久唯一**（即使契约已结束也不能复用）。
- 创建时先严格校验并归一成「有效契约」：按 `type` 解析当前 `type_version`、套用默认值（`inflight_policy` 缺省 = `reject`）、时间归一为 UTC 固定精度、数字用整数/定点（价格用整数分，不用浮点）、字符串原样（大小写敏感、不 trim）、可选字段按固定 schema 形状序列化（缺省用 `null`）。
- 指纹：对**客户端提交字段（公共信封 + `params`）**的规范化 JSON 按 **RFC 8785（JCS）** 生成 canonical 字节（库 `github.com/gowebpki/jcs`），再算 `SHA-256("pactum.contract.v1\\x00" || canonicalJSON)`（版本前缀域分隔）；存指纹与 `fingerprint_version`（可另存 canonical JSON 便于排查）。指纹不含服务端解析的 `type_version`，类型升版本后重放同一请求仍返回原契约。
- 数据库建唯一索引 `(caller_id, client_contract_id)`；冲突时读原契约比对指纹：
  - 指纹相同 → 幂等重放，返回原契约，不重复落库；
  - 指纹不同 → HTTP 409 `CONTRACT_ID_CONFLICT`，原契约不动。
- 并发创建靠唯一索引 + 事务保证只落一份。
- 要修改契约：先终止原契约，再用新的 `client_contract_id` 创建新契约。


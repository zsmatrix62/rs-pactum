# Go 包划分与通用券商协议接口

> 状态：已确认（2026-12-31，经团队审查修订）

## 目录与包布局

```
cmd/pactum/main.go            # 唯一二进制：装配 config→store→market→broker→account→engine→api，跑启动恢复/扫描/HTTP
migrations/0001_init.sql...   # 编号 SQL，embed.FS（文件在 migrations 目录下）；不建 ORM
testdata/                     # emtl-rs/miaoxiang 响应样本、requirements.json、replay/ 回放夹具与 manifest
test/e2e/                     # 模拟盘 e2e（//go:build integration），不进默认 CI
internal/
  contract/    # 契约 schema/信封/params、信号、状态与事件常量、reason_code 枚举与领域错误类型、
               # 严格 JSON 解码、校验、规范化指纹、按 (type,type_version) 分派、纯状态转移函数；唯一事实来源
  pricing/     # 纯函数：保护限价三模式、滑点、板块笼子、涨跌停封顶、数量校验与 amount 折算；
               # 只依赖 contract 值类型与传入的证券元数据（价位/每手/ST/板块），不依赖 market/store
  broker/      # 通用券商协议：单一 Broker 接口、标准类型、能力声明、错误分类
    emtl/      # 1:1 移植 emtl-rs crates/core（client/client_manager/captcha/security/outcome/endpoints），会话仅内存
    miaoxiang/ # 对齐 miaoxiang.rs；无会话、限频退避、无查询缓存
    fake/      # 假券商（单测、集成、回放共用）
  market/      # tdx 行情与 SecurityInfo（pre_close/volunit/name/最小价位/板块）客户端；
               # fuyao 交易日历客户端；连续竞价时段、交易时段秒计时、交易日/自然日计算纯函数；
               # 不直接访问数据库（日历持久化/刷新编排在 store + engine）
    fake/      # 假行情/假日历
  account/     # 账户登记/身份指纹（独立指纹密钥 keyring）/别名、凭据加解密（密文盒，key_id 多密钥）、
               # 账户级互斥/单飞、online/offline/离线原因与下次重试时间、持有每账户的 broker 实例、
               # 受锁调用入口（engine 经此调用 broker）；不反向调用 engine
  store/       # 具体 Store 结构 + 行结构（不抽 store 接口）；mysql.go 用 database/sql 实现；事务与锁顺序封装在 store 内
               # （callers/账户/契约/方向/订单/成交/信号/事件/审计/交易日历）
  engine/      # 用例编排：创建契约、信号受理/拒绝/排队、出队、执行前校验、提交、盯单、撤单、
               # 重启核对/认领、到期/日终/队列扫描、暂停恢复终止、unknown 复查、日历刷新调度；
               # 通过注入的 Clock 触发 08:30 刷新/15:00 收盘核对/1s 盯单/定期扫描
  clock/       # 小包：Clock/Ticker 接口 + 假时钟（包内，不另建 clock/fake），engine/account 注入
  testkit/     # 仅测试辅助（建库/夹具/启动完整栈/捕获 slog 与 canary）；不承载业务规则，不进生产依赖图
  api/         # HTTP 路由、API Key 鉴权（查 store.callers）、调用方隔离、JSON 边界、错误码映射、
               # 事件轮询/分页、请求限流、healthz/readyz
  config/      # 配置加载与校验（仅此小包）
```

### 依赖方向（严格单向）

```
contract → 无
pricing  → contract（仅值类型/常量）
broker   → 无（自带标准类型，不引 contract）
market   → 无（自带行情/日历/证券元数据类型）
store    → contract（枚举常量 + ID/值类型）
clock    → 无
account  → broker, store, clock
engine   → contract, pricing, broker, market, account, store, clock
api      → engine, contract, account, store（仅 callers 鉴权查询）
cmd      → 全部
```

- 通用 `broker` 不依赖 `contract`：由 `engine` 把契约方向/数量/保护限价映射成 `broker.OrderRequest`。
- `market` 不落库：日历表属于 `store`，刷新由 `engine` 编排（`market` 拉取 → `store` 写 → 读本地判断）。
- `account` 不回调 `engine`：登录成功后的在途委托核对由 `engine` 驱动（先核对再放行），避免循环依赖。
- `store` 不调用 `broker`/`engine`；`engine` 不写 SQL、不接触事务句柄。

### 会话/锁/重登的唯一归属

- **`account` 是账户级串行与状态的唯一 owner**：每账户互斥/单飞、`online/offline`、`offline_reason`（如 `auth_failed`/`captcha_failed`/`network`/`decrypt_failed`）、`next_retry_at`，以及凭据解密、Login/Renew 编排。
- **`engine` 只能经 `account` 的受锁入口调用 `broker`**（如 `account.WithBroker(ctx, accountKey, fn func(broker.Broker) error)`），保证执行前校验/提交/撤单/查询在同一账户串行锁内。
- **EMTL 适配器**把 `Status=-2` 映射为 `SessionExpired`（`MaybeSent=false`，可判定未受理）上抛，**不自行重登/重发**；低层 client 可保留 `emtl-rs` 同名函数（含重试包装供库层兼容），但适配器调用未自动重试的原始函数。由 `account` 在账户锁内单飞 `Renew/Login` 后重试一次（下单同样只重试一次，因 `-2` 可判未受理）；仍失败返回 `SessionExpired`。凭据、登录限流、`online/offline` 状态与重试预算只在 `account` 一处。`account` 按错误种类决定：`AuthFailed` / 连续登录失败达配置上限 → 停止自动重试（需下游重开更新凭据）；`CaptchaFailed`/`RateLimited`/`Transport`/其余暂时性错误按退避重试。
- **妙想适配器**无会话、每请求 API Key、限频退避在适配器内完成；向引擎暴露 `RateLimited`（含 `RetryAfter`）。

### 避免过大/过碎

- **`engine` 保持一个包**：内部按文件分（`signal.go`/`order.go`/`queue.go`/`scan.go`/`recover.go`/`control.go`/`calendar.go`），不拆 `queue`/`scanner`/`recovery` 包。
- 不建独立的 `domain`/`dto`/`port` 层；接口留在使用方包内。
- `store` 初期不拆 `store/mysql`；`account` 暂不拆 `crypto`（密钥方案定了再抽）；审计写库属于 `store`，日志用 `slog`，不建独立 audit 包。
- **store 领域事务方法不复制业务规则**：方法内部负责锁顺序（`pctm_callers`→`pctm_contracts`→`orders/signals`）、当前读与事务写入；状态/额度/方向等判定由 `contract` 纯函数 + `engine` 在锁内给定（store 接收判定/写入计划或回调执行），保持规则唯一事实来源。
- 测试实现：`internal/broker/fake`、`internal/market/fake`、`internal/clock` 假时钟供单测/集成/回放共用；`internal/testkit` 仅测试辅助；根 `testdata/` 放 EMTL/妙想响应样本、`requirements.json` 与 `replay/` 回放夹具。

### 强类型与泛型约定（Go）

- **强类型优先，不用裸 `string`/`int64` 传业务值**：ID、金额、价格、数量、枚举在各自拥有包里定义为命名类型：
  - `contract`：`CallerID`、`AccountKey`、`ContractID`、`ClientContractID`、`SignalID`、`Symbol`、`PriceCents`、`MoneyCents`、`Shares`、`TypeVersion`、`ContractStatus`、`OrderStatus`、`ReasonCode` 等；
  - `broker`：`BrokerKind`、`Side`、`Symbol`、`Qty`、`PriceCents`、`OrderRef`、`ErrorKind`、`OrderStatus` 等（不引 `contract`，由 engine 做显式类型映射）；
  - 枚举用「命名类型 + 常量 + 校验方法」，不用裸字符串比较。
- **禁止业务层使用 `any` / `interface{}` / `map[string]any`**（泛型约束除外）：
  - JSON 边界用严格解码 + 判别式分派（按 `type`/`type_version` 解码到具体 `params`/`price`/请求结构体），不把 `any` 向下传播；
  - 事件 `data`、审计快照用**类型化 struct** 序列化；确需动态载荷时只在边界使用 `json.RawMessage`（`[]byte` 别名），不转成 `any`；
  - 禁止靠字符串拼接/解析错误文本做控制流（错误用类型化 `BrokerError`/sentinel + `errors.Is/As`）。
- **泛型用于与类型无关的复用组件，不为泛型而泛型**：
  - 如分页/列表容器 `type Page[T any] struct { Items []T; NextCursor Cursor }`、`store` 的行扫描/映射辅助、并发单飞/缓存等通用工具；
  - 领域对象（契约、订单、事件等）用具体类型，不用泛型参数包装；能用具体类型解决时不引入泛型抽象。
- **接口只在真实替换点定义（尽量少、小而聚焦）**：
  - `broker.Broker`：已确认的单一接口（EMTL/妙想/fake 三个实现，方法集一致）；
  - `clock` 的时钟接口（真时钟/假时钟）；
  - `engine` 消费的行情/日历小接口（真实客户端/fake）；
  - 其余（`store`、`account`、`pricing`、`api` handlers、各 DTO/类型）用**具体结构体/具体类型**，不预建 interface、不建 port/dto 层；
  - 构造函数接受接口、返回具体类型；实现处加编译期检查（如 `var _ broker.Broker = (*Adapter)(nil)`）。
- 其他 Go 风格：导出结构体序列化字段必须有 `json`/`db` tag；切片/映射初始化为空值而非 nil（JSON 输出 `[]`/`{}` 而非 `null`）；错误早返回减少嵌套；函数参数 ≤4，过多用 options struct。

## 通用券商协议接口（`internal/broker`）

### 单一 `Broker` 接口

```go
type Broker interface {
    Kind() BrokerKind
    Capabilities() Capabilities
    Login(ctx context.Context, req LoginRequest) (SessionState, error)
    Renew(ctx context.Context, req RenewRequest) (SessionState, error)
    SessionState() SessionState
    Snapshot(ctx context.Context) (AccountSnapshot, error)
    Orders(ctx context.Context, q OrderQuery) (OrderList, error)
    Trades(ctx context.Context, q TradeQuery) (TradeList, error)
    Submit(ctx context.Context, req OrderRequest) (SubmitResult, error)
    Cancel(ctx context.Context, ref OrderRef) (CancelResult, error)
}
```

- 不做 Logout、交互式登录、价格模式（引擎统一按限价提交）。
- `Login`：EMTL 用户名+密码（自动 OCR）；妙想实际调用查询校验 API Key。
- `Renew`：EMTL 会话续期；妙想重新校验 Key。
- 查询必须支持：当日全量、日期区间历史（跨日逐段）、按委托号、仅非终态、按标的过滤与截断标识（见下）。

### 标准类型

| 类型 | 字段/语义 |
|---|---|
| `OrderRequest` | `Symbol`、`Side`、`Qty`（股）、`PriceCents`（保护限价，分）、`TradeDate`（北京交易日） |
| `OrderRef` | `ID`（账户内全局唯一：EMTL `Wtrq_Wtbh`、妙想 `id`）、`ShortID`（EMTL `Wtbh`）、`Date`（EMTL `Wtrq`）、`Symbol`（妙想撤单 `stockCode`/查询） |
| `SubmitResult` | `Outcome`（`Accepted`/`Rejected`）、`Ref OrderRef`、`RejectReason`、`RawSummary`（脱敏审计摘要） |
| `CancelResult` | `Outcome`（`Submitted`/`Rejected`）、`RejectReason`、`RawSummary`（`Submitted` 仅表示撤单请求已提交，异步确认由引擎轮询） |
| `OrderQuery` | `From, To *time.Time`（都为空=当日当前委托；都非空=日期区间含端点；只填一个→`InvalidInput`）、`Symbol`、`Ref *OrderRef`、`OpenOnly bool`、`Limit int` |
| `OrderList` | `Items []RemoteOrder`、`Complete bool`（命中 Limit/上游截断时为 false；风控/认领遇 false 一律 fail-closed） |
| `TradeQuery` | `From, To *time.Time`、`Symbol`、`Ref *OrderRef`、`Limit int` |
| `TradeList` | `Items []RemoteFill`、`Complete bool`；妙想由 `/orders` 聚合成交合成（`TradeID=id-tradeCount`），但 `OrderReportsComplete=false`，引擎不消费 `Trades` |
| `RemoteOrder` | `Ref`、`Symbol`、`Side`、`Qty`、`FilledQty`、`AvgPriceCents?`、`Status`（`submitted`/`partially_filled`/`filled`/`canceled`/`rejected`/`unknown`）、`RawStatus`（妙想为中文状态标签，未知状态为 `未知`）、`RejectReason`、`OrderTime` |
| `RemoteFill` | `Ref`、`TradeID`（EMTL `Cjbh`；妙想 `id-tradeCount`）、`PriceCents`、`Qty`、`TradedAt` |
| `AccountSnapshot` | `CashCents`（**可用资金**，非总资产/冻结）、`Positions[{Symbol, TotalQty, SellableQty}]`、`ObservedAt` |
| `Capabilities` | `OddLotSellAllowed`、`CancelIsAsync`、`OrderReportsComplete`、`HasSession`（两者均无客户端委托号，不设该能力字段/请求字段） |
| `SessionState` | `Status`（`online`/`offline`）、`OfflineReason`（`auth_failed`/`captcha_failed`/`network`/`rate_limited`/`decrypt_failed`/`config_error`/`solver_unavailable` 等）、`NextRetryAt *time.Time` |
| `Credential` | 强类型字段 `Username`/`Password`/`APIKey`（按券商取用：EMTL 用 Username+Password；妙想用 APIKey）；仅内存、不写日志 |
| `LoginRequest` | `Credential`（解密凭据）+ `MaxAttempts int`（1..8；account 按剩余安全预算截断，EMTL 内换图/密码实际提交上限；妙想忽略上限仅一次校验） |
| `RenewRequest` | `MaxAttempts int`（1..8；EMTL 续期触发重登时的实际提交上限；妙想单次校验忽略） |

- 通用层**不出现** `Wtrq`/`Wtbh`/`Htxh`/`Cjsl` 等东财字段；原始响应摘要只进审计。
- `OrderRef` 对应存储 `broker_order_id`/`broker_order_no`/`broker_order_date`（符号另存于订单 `symbol`）。
- 成交差异由能力表达：EMTL 按 `TradeID` 去重累加；妙想按委托行累计量/价覆盖（`FilledQty` 以 `RemoteOrder` 为准）。
- 券商查询失败、不完整或 `Complete=false`：引擎按 fail-closed 拒绝信号/不做认领，不用不完整数据做风控。

### 错误模型

```go
type BrokerError struct {
    Kind       ErrorKind // AuthFailed | CaptchaFailed | CaptchaUnavailable | SessionExpired | RateLimited |
                         // InvalidInput | Decode | Transport | BrokerAPI | Crypto | Unsupported | Other
    MaybeSent  bool      // true=请求可能已被券商受理（超时/断连/解码失败等不确定）；false=可确定未发送/未受理（参数校验失败、明确拒单前置/会话过期 -2 等）
    RetryAfter time.Duration
    LoginAttempts int    // Login/Renew 实际发往券商的登录 POST 次数（验证码换图/密码尝试；0=未提交）
    Raw        string    // 脱敏摘要
}
```

- `Submit` 明确拒单走 `SubmitResult.Outcome=Rejected`，不返回 `error`；`Cancel` 明确拒绝走 `CancelResult.Outcome=Rejected`。
- `Submit` 发送后超时/断连/解码失败 → `BrokerError{Kind: Transport|Decode, MaybeSent: true}` → 引擎置 `unknown`，不重发。
- `Cancel` 发送后超时/断连/解码失败同样 `MaybeSent=true`：引擎不把撤单失败当终态，也不直接当未发送（先查询委托状态，按 `05` 收敛）。
- EMTL `Status=-2`（会话过期，可判定未受理）由适配器重登后重发一次；仍失败以 `SessionExpired` 返回（可判定未受理）。
- 错误分类与 `emtl-rs` `ErrorKind` 逐类映射（保留 `Captcha`/`Crypto`/`Other` 分类，不合并成模糊项）；`AuthFailed`（凭据无效/账号被锁）停止自动重试，`CaptchaFailed`/`RateLimited`/暂时性错误退避重试。`CaptchaFailed`（真实提交后验证码/密码错）由 account 按 `LoginAttempts` 计入登录预算/硬锁；`CaptchaUnavailable`（OCR solver `ErrTransient`/超时/运行中不可用，未提交）映射 `offline_reason=solver_unavailable`、退避自动重试，未提交不计预算；solver 输出原样提交（空/非法也按真实 POST 计 `CaptchaFailed`）；`InvalidInput`（solver 未配置）映射 `config_error` 不耗预算不自动重试。
- 妙想限频在适配器内按 2s→30s 退避；向引擎暴露 `RateLimited`（含 `RetryAfter`）。

### EMTL 与妙想实现边界

- **`internal/broker/emtl`**：Client/Outcome 层逐函数、逐字段对齐 `emtl-rs/crates/core`（含 `Wtrq`/`Wtbh`、`Cjbh`、`OrderOutcome.date_confirmed`、`CancelOutcome` 判定）；去掉 `FileSerializer`（会话仅内存）；测试复用 `testdata/` 的 `emtl-rs` 响应样本做契约测试。
  - 下单返参只带 `Wtbh` 时：适配器可沿用 `emtl-rs` 下单后回查一次补齐 `Wtrq`；未补齐则返回 `Accepted` + `Ref{ShortID: Wtbh, Symbol}`，引擎记 `submitted` + `broker_order_no`，后续通过 `Orders` 查询补齐 `Date/ID`；收盘前仍无法补齐 → `unknown`。
  - 跨日历史查询由通用 `From/To` 映射到 EMTL 历史接口（按日期区间逐段查）。
- **`internal/broker/miaoxiang`**：对齐 `miaoxiang.rs`；无会话、每请求 API Key；**Go 版去掉 2s 查询缓存**（风控/认领直接查最新）；限频退避在适配器内；委托字段 `id`、撤单 `orderId`+`stockCode`（`OrderRef.Symbol`）；`OrderReportsComplete=false`、`OddLotSellAllowed=false`、`CancelIsAsync=true`；`Trades` 返回 `Unsupported`。

## 分阶段建包（避免空脚手架）

1. **阶段 1**：`contract`、`pricing`、`market` 纯逻辑（时段/交易日计算）、`clock`、`config`、`cmd/pactum` 空壳 + 单测。
2. **阶段 2**：`store` + `migrations`（embed）+ 测试库夹具；`broker` 接口 + `broker/fake`；`market/fake`；`testdata/` 放 `emtl-rs` 响应样本与 EMTL 模型/状态映射契约测试（用注入假 transport）。
3. **阶段 3**：`account`（加密、锁/单飞、重登状态机，假券商）+ `api`（账户/契约/信号/事件，API Key 鉴权经 store.callers）+ `engine` 受理与提交主干（假券商跑通 e2e）；运维 CLI `pactum caller` 发放/轮换 API Key（仅哈希入库）。
4. **阶段 4**：`engine` 盯单/撤单/队列/扫描/恢复/认领/日历刷新 + `market` 真实 `tdx`/`fuyao` 客户端。
5. **阶段 5（后补）**：`broker/emtl` 真实连接（含 OCR）、`broker/miaoxiang` 真实实现；`pactum rekey` 密钥轮换工具、回放场景库、审计查询。

不提前建：空 adapter 目录、独立 audit/queue/scanner 包、通用事件总线、抽象端口层。

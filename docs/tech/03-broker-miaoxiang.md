# 妙想模拟盘适配（`internal/broker/miaoxiang`）

> 状态：已确认（2026-12-31，经团队审查修订；2027-01-01 对齐 `redshift-x/crates/trading/src/adapters/miaoxiang.rs`）

## 定位与边界

- Go 版妙想模拟盘适配，协议/字段解析/状态映射/限频/缓存/撤单代码反查/历史过滤/成交合成对齐 `miaoxiang.rs`；对外仍实现 `broker.Broker` 的类型与能力。
- 无会话：每个请求带 `apikey` 请求头；`Login` 调一次 `positions` 校验 Key（envelope 成功即通过）；无重登/无交互挑战/无 logout；`Renew` 仅重新校验 Key，不改 Key。
- **Key 是账户级用户数据**：妙想 API Key 只能来自 `/v1/accounts` 创建/重开请求的 `credentials.api_key`，按账户加密存库（与 EMTL 用户名/密码一致）；不在 TOML/配置、环境变量、代码默认值或服务全局状态中固定，pactum 本身是不内置固定券商账户的中性服务。
- 不迁移（接口/架构不需要）：`FileSerializer`、`ClientManager`、`QueryAbbrs`、交互登录挑战、logout、凭据落盘、`account_metrics`/标准资产信封、`query_funds_flow`、`cancel_all_orders`、`serde_json::Value` 透传、`block_on` 运行时、环境变量凭据回落；`intent_orders`/`uncertain_intents` 由 rs-pactum 引擎与 DB 状态机负责，不放进适配器。`order_codes` 仅作为撤单代码反查的内部缓存保留。
- 强类型优先：业务层不出现 `any`/`map[string]any`；`Envelope[T]` 泛型；上游结构用命名类型（`CodeLike`/`MessageLike`/`IntLike`/`DecLike`/`StringLike`）；`Config` 注入 `Clock`（缓存 TTL、冷却/退避、`ObservedAt`、北京“今日”判定与测试）。

## 文件划分

```
internal/broker/miaoxiang/
  client.go      # Config{BaseURL, HTTPClient, Timeout, Clock}；端点/头；HTTP 请求、信封解析、限频状态
  models.go      # 强类型上游结构与 Rust 兼容的宽松解析（Order/Positions/OrdersData/TradeData/CancelData）
  error.go       # 脱敏摘要、限频/认证关键词、Retry-After 解析
  adapter.go     # broker.Broker 映射；内存 apiKey、2s 查询缓存、order_codes 反查、限频状态
  adapter_test.go + adapter_more_test.go + rust_parity_test.go
  testdata/miaoxiang/*.json
```

## 协议与响应判定

- Base：`https://mkapi2.dfcfs.com/finskillshub`（可配置）；`POST {base}/api/claw/mockTrading/{positions|orders|trade|cancel}`；头 `apikey: <key>`、`Content-Type: application/json; charset=UTF-8`；HTTP 超时默认 **15s**；响应体上限 4 MiB（防失控，安全加固）。
- 信封 `{code, message, data}` 按 `miaoxiang.rs` 解析：
  - `code`：字符串或数字转字符串；仅精确 `"200"` 或 `"0"` 为成功；缺失/null/其他类型/其他值均视为**非成功业务响应**（不报 Decode）；`200.0` 不是成功。
  - `message`：字符串取原值；其他非 null JSON 序列化为紧凑文本；缺失/null 为空。
  - `data`：保持原始 JSON；成功但缺失/null 时按零值处理（资产=0/空仓、委托=空列表、下单成功但无单号、撤单成功不读 data）。
- 判定顺序：
  1. 网络/ctx 超时、断连、读体失败 → `Transport`；
  2. 响应体为空/非 JSON：HTTP 非 2xx 先按状态归类（见下），否则 `Decode`；
  3. 响应体是信封：先按信封判定；**成功信封即使 HTTP 非 2xx 也接受**（与基准忽略状态码一致）；非成功信封且 `message` 含限频关键词（`频率/频繁/稍后再试/rate limit/too many`）→ 记录退避/冷却并返回该非成功信封；其余非成功信封在 HTTP 非 2xx 时回退 HTTP 状态归类，2xx 时返回该非成功信封。
- HTTP 状态归类（仅用于非 2xx 的错误响应/非信封回退）：`429` → `RateLimited`（`Retry-After` 支持秒或 HTTP 日期）；`401/403` → `AuthFailed`（`MaybeSent=false`）；其他 → `BrokerAPI`。
- 业务响应到方法结果的映射：
  - 查询（Snapshot/Orders/Trades）非成功 → `BrokerAPI`（空 message 用默认中文文案：`妙想持仓查询失败`/`妙想委托查询失败`/`妙想成交查询失败`）。
  - Submit 非成功 → `SubmitResult.Rejected`（message，空则 `妙想下单失败`；`RawSummary` 保留脱敏摘要）。
  - Cancel 非成功 → `CancelResult.Rejected`（`data.rmsg`（仅对象字符串）优先，空则 message）。
  - Login 非成功/错误 → 清空本适配器 Key（见登录）；消息含认证关键词（或空消息）归 `AuthFailed`，其余 `BrokerAPI`。
  - Renew 非成功/错误 → 保留 Key；消息含认证关键词归 `AuthFailed`，其余 `BrokerAPI`。
- 错误 `Raw` 摘要脱敏（不含 API Key/header），合并换行并截断。

## 协议字段与解析

### 资产/持仓 `positions`

- 载荷 `{"moneyUnit":1}`。
- `availBalance`：数字或字符串，按 `f64 * 100` 四舍五入到分；缺失/非法类型/非有限值 → 0；结果 <0 → 整次 `Decode` 失败（负资金）。
- `posList`：缺失/null/非数组 → 空持仓；`[]` 合法；行内缺字符串 `secCode` → 跳过该行；`count`/`availCount` 缺失/非法 → 0；负数 clamp 到 0；`SellableQty=clamp(availCount,0,total)`；同一 `secCode` 重复行保留。
- `secCode` 去除首尾空白后映射：`6`→`.SH`、`0/3`→`.SZ`；不可映射/不支持（如 `.BJ`）的持仓行跳过（本系统不支持 BJ 合约；基准接受任意 6 位数字，作为平台差异登记）。
- `ObservedAt` 取自注入 `Clock`；`totalAssets/totalPosValue/totalProfit/dayProfit` 不映射（Go `AccountSnapshot` 无对应字段）。

### 委托 `orders`

- 载荷 `{"fltOrderDrt":0,"fltOrderStatus":0}`；历史/跨日由本地过滤（见下）。
- `data.orders`：缺失/null/非数组 → 空列表；行缺少字符串 `id` 或 `secCode`（或行非对象）→ 跳过并置本次 `Complete=false`（Go fail-closed 扩展；基准静默跳过）。
- 行字段宽松解析（对齐基准 `standard_order_row`）：`id`/`secCode` 去空白；`status` 默认 0；`drt` 默认 0（`drt==2`→sell，其他→buy）；`priceDec` 缺失/非法默认 2，负数 clamp 0，超 u32 上限回退 2；`price/count/tradeCount/tradePrice/time` 缺失/非法默认 0；数字字符串可解析；`time` 为 Unix 秒转北京时间。
- 价格换算：`scaledPriceToCents` 等价于基准 `format_scaled` + `parse_decimal_cents`（按 `priceDec` 还原元，四舍五入到分；支持任意非负 `priceDec`，不因非整分丢弃行）。`LimitPriceCents` 仅 `price>0` 且换算 >0 时输出；`AvgPriceCents` 仅在 `FilledQty>0` 且有效价 >0 时输出，有效价取 `tradePrice>0 ? tradePrice : price`（基准回退规则）。
- `RawStatus` 为中文标签：1未报 2已报 3部成 4已成 5部成待撤 6已报待撤 7部撤 8已撤 9废单 10撤单失败 其他未知。
- 状态映射（对齐 `remote_order_from_standard_row`）：`3/5/6`→`partially_filled`（即使 `tradeCount==0`）；`4`→`filled`（不校验成交量）；`7/8`→`canceled`；`9`→`rejected`（`RejectReason="废单"`）；`1/2/10/其他`→`submitted`（不校验 `filled>count`；负数量 clamp 0）。`.SH/.SZ` 之外/非法 `secCode` 行跳过并置 `Complete=false`。

### 成交 `Trades`（由委托聚合合成）

- `/orders` 无逐笔成交接口；`Trades` 读同一 `orders` 数据（共享 orders 2s 缓存并更新 `order_codes`），对 `tradeCount>0` 的每笔委托合成一条 `RemoteFill`：
  - `TradeID="{id}-{tradeCount}"`；`Ref={ID, Symbol}`；`Qty=tradeCount`；`PriceCents` 取 `tradePrice>0 ? tradePrice : price` 按 `priceDec` 换算；价格 <=0 或换算 <=0 的行跳过；`TradedAt` 为委托 `time`（北京时间）。
  - `From/To` 为空时不按日期过滤（对齐基准 `query_trades` 返回全部委托）；两端都填时按 `From..To` 过滤（结束日期为 00:00:00 时自动扩到当日 23:59:59）；只填一端→`InvalidInput`；`Symbol`/`Ref`（ID，可选 Symbol）过滤；`Limit` 默认 100/上限 1000，截断或源行无效/不可映射 → `Complete=false`。
- 能力仍为 `OrderReportsComplete=false`：引擎不消费 `Trades`，成交由引擎按 `RemoteOrder.FilledQty/AvgPriceCents` 覆盖更新。

### 下单 `trade`

- 载荷 `{type:"buy"|"sell", stockCode, quantity, useMarketPrice:false, price}`；`price` 为 JSON number（由 `PriceCents/100` 精确生成，不经 float，与基准 3 位小数四舍五入值等价）。Go 合约只支持限价保护模式，无 market 标志。
- 发送前校验：`Side` 仅 buy/sell、`Qty>0`、`PriceCents>0`、`Symbol` 可映射 → 否则 `InvalidInput, MaybeSent=false`。
- 发送前后均清空 positions/orders 缓存。
- 成功（code 200/0）：`data` 为字符串或对象（`orderID|orderId|id|result.orderID`，仅字符串类型，按优先级取第一个存在的键）→ 该单号 trim 后写入 `Ref.ID`；其他形态/缺失/空单号仍返回 `Accepted` 且 `Ref.ID=""`（引擎据此转 `unknown`，不是错误）。
- 非成功：返回 `SubmitResult.Rejected` + 脱敏原因；空 message → `妙想下单失败`。

### 撤单 `cancel`

- 载荷 `{"type":"order","orderId":Ref.ID,"stockCode"}`；发送前清空 positions/orders 缓存（与基准一致清一次）。
- `stockCode`：`OrderRef.Symbol` 为非空规范代码（`.SH/.SZ`）时取 6 位码；为空时用 `order_codes`（由 `Orders/Trades/Cancel` 读取的委托行更新）按 `Ref.ID` 反查；未命中则调用一次 `/orders` 刷新后重查；仍无 → `InvalidInput`（`妙想委托不存在`）。
- 成功（code 200/0）：不解析/不要求 `data`（null/缺失/任意形状均可），返回 `CancelSubmitted`。
- 非成功：从 `data` 对象中取字符串 `rmsg`（去空白），空则取 `message`；字符串形态 `data` 不当作 `rmsg`（对齐基准）；返回 `CancelRejected`。

## 缓存（2s 查询缓存）

- 成功响应的 `positions`、`orders` 回复缓存 2s（时间戳取请求前注入 `Clock` 时间；失败不缓存，过期先删再请求）；缓存带当前 API Key 标识，Key 变更/登录失败/成功后清空，避免跨 Key 复用旧响应（修正基准共享缓存问题）。
- `Login/Renew/Snapshot` 共用 positions 缓存；`Orders/Trades/Cancel 反查` 共用 orders 缓存；Submit 前后清空两个缓存；Cancel 请求前清空；`order_codes` 不清空（登录 Key 变化/失败时清空）。
- 缓存只影响查询请求次数与最长 2s 延迟；引擎的风控/认领/盯单在 Submit/Cancel 后会读到新缓存。

## 登录/续期与本地状态

- `Login`：忽略 `MaxAttempts`；trim 后空 Key → `InvalidInput, LoginAttempts=1`（不改旧 Key）；非空时先把 Key 写入本适配器并清空旧缓存/order_codes（Key 变化时），调用一次 positions（可命中同 Key 的 2s 缓存）；只检查 envelope 成功，**不解析/校验 data**；任何请求/非成功错误都会清空本适配器 Key 与缓存并返回 offline；成功保持 Key、online。
- account 层仍使用候选实例校验，成功写库后原子替换；失败丢弃候选实例，旧实例/旧 Key/online 不受影响（与适配器内部失败清 Key 不冲突）。
- `Renew`：忽略 `MaxAttempts`；无 Key → `AuthFailed, LoginAttempts=1`；用当前 Key 调 positions（可命中缓存），只检查 envelope 成功，不解析 data；任何失败都不清 Key（失败后 SessionState 仍由 Key 存在决定，与基准保持状态一致）；成功 online。
- `SessionState`：由本适配器内存 Key 是否非空决定 online/offline；不做网络探测；`account` 是 online/offline/OfflineReason/NextRetryAt 与重试预算的 owner。

## 查询与截断（`Orders`）

- 载荷固定 `fltOrderDrt=0, fltOrderStatus=0`；错误处理见上。
- `From/To`：都空=当日当前委托（按注入 `Clock` 的北京日期过滤 `OrderTime`）；都非空=日期区间含端点，本地按基准 `row_matches_time` 规则过滤（`To` 为北京 00:00:00 时扩到当日 23:59:59；`From` 为 00:00:00 从当日开始；支持带时分秒的精确范围）；只填一个或起始日期晚于结束日期 → `InvalidInput`。
- 过滤顺序：解析全部行（缺 id/secCode 等非法行跳过并记 `Complete=false`）→ 日期/今日过滤 → `Symbol` → `Ref`（`Ref.ID` 必填精确匹配；`Ref.Symbol` 可选 AND）→ `OpenOnly`（`submitted/partially_filled`；适配器不再产出 `unknown`）→ 按 `OrderTime` 升序、再按 `Ref.ID` 升序排序 → 截断到 `Limit`。
- `Limit`：默认 100、上限 1000（`<=0` 用默认，超过按 1000）。
- `Complete=false` 条件：任一行无法解析/无法映射为受支持市场、截断发生。`Ref` 查无仅 `Complete=true` 时代表不存在。
- 行级未知整数状态按基准映射为 `submitted`、`RawStatus="未知"`，仍为 `OpenOnly`；不再产生 `StatusUnknown` 行（引擎对 `Complete=false` 仍整体 fail-closed）。

## 错误模型与限频

- 每账户实例维护 `rateLimitUntil`/`backoff`（2s→4s→…封顶 30s，成功归零）与注入 `Clock`。
- 信封非成功且 message 命中限频词 → 记录退避/冷却并返回信封（Submit/Cancel→Rejected，查询→BrokerAPI，Login/Renew→业务错误）；之后冷却期内调用 → `RateLimited`（`MaybeSent=false`，`RetryAfter=剩余`，不发请求）。
- HTTP 429 → `RateLimited`（`RetryAfter` 优先取响应头秒/HTTP 日期，否则本地退避；`MaybeSent=maybeSent`）；提交/撤单发送后 5xx/其他非 2xx → `BrokerAPI, MaybeSent=true`；401/403 → `AuthFailed, MaybeSent=false`。
- 本地冷却期命中 → `RateLimited, MaybeSent=false`；不 sleep/不自动重试；account 侧统一冷却/退避；限频不限 Key 失效。
- 发送后超时/断连 → `Transport, MaybeSent=true`（Submit/Cancel）；响应解码失败 → `Decode, MaybeSent=maybeSent`；Submit 成功但无单号不再当 Decode（`Accepted` 空单号）。
- 限频/认证关键词在查询路径不改变 envelope 结果（Rust 同）；Login/Renew 用认证关键词给 account 层提供 `AuthFailed` 分类。

## 能力与已知平台差异

- 能力：`Capabilities{HasSession:false, OddLotSellAllowed:false, CancelIsAsync:true, OrderReportsComplete:false}`。
- 与 `miaoxiang.rs` 的剩余差异（接口/平台边界，非协议缺失）：
  - Go 类型化 `broker.Broker` 接口替代 Rust 标准信封/Value；无交互登录、logout、account metrics/标准资产接口、funds flow、cancel-all；intent/uncertain 状态机由 rs-pactum 引擎/DB 承担。
  - `Orders` 增加当日默认、Symbol/Ref/OpenOnly 过滤、排序、Limit 与 `Complete` fail-closed；Rust `query_orders` 原样返回全部并静默跳过坏行。
  - `Trades` 通过 `broker.Trades` 暴露合成成交（基准内部同样由 orders 合成），但 `OrderReportsComplete=false`，引擎不消费；`Trades` 的 `TradeID` 使用 trim 后委托号（基准成交行可能保留原始空白）。
  - Snapshot 跳过不支持/不可映射（含 BJ）持仓（基准接受任意 6 位 `SecurityCode`）；`totalAssets` 等指标字段不映射。
  - 下单仅限价（分精度）；`price` JSON number 精确到分（基准 f64 3 位小数，数值对分价等价）。
  - 错误类型/脱敏/截断、4 MiB 响应上限、`Retry-After`、HTTP 非 2xx 错误回退分类、Key 维度的缓存隔离是 Go 侧生产加固；`Login` 失败清 Key、`Renew` 不清 Key、`order_codes` 反查、2s 缓存、状态/价格/成交合成/历史过滤已对齐基准。

## 测试策略

- 假 transport（`http.RoundTripper`）/注入假 `Clock`；样本放 `testdata/miaoxiang/*.json`；测试覆盖：
  1. 信封：code 字符串/数字、缺 code/非法 code 非成功、message 非字符串/缺失/null、data null/缺失零值、非 2xx 成功信封接受、HTTP 401/403/429/5xx 回退；
  2. 登录/续期：envelope 成功忽略 data、失败清 Key/缓存、候选隔离、Renew 不清 Key、缓存命中/Key 隔离；
  3. 限频：2s→30s 封顶/成功归零/冷却不发请求/Retry-After 秒与 HTTP 日期/跨方法/多账户隔离；
  4. 资产：宽松字段/负数资金/缺 balance/posList null 或缺失/重复/负数 clamp/不支持市场跳过/金额四舍五入；
  5. 委托：状态 1–10 + 未知中文标签映射、宽松默认、数字字符串、drt/priceDec/负值/超量、tradePrice 回退、历史边界（日期与精确时间）、排序/Limit/Complete/Ref/Symbol/OpenOnly；
  6. 成交：由委托合成、tradePrice 回退与 3 位小数四舍五入、日期/Ref/Symbol/Limit；
  7. 下单/撤单：payload 精确 number、成功单号形态与缺失单号 Accepted、Rejected 文案、取消 data 忽略、rmsg 仅对象字符串、按 ID 反查/失败、缓存失效；
  8. Rust parity 测试文件 `rust_parity_test.go` 覆盖上述协议边界与缓存语义。
- 真实妙想 e2e 仍为 `integration` tag + 凭据环境变量（不进默认 CI，凭据不入库/日志）；`TestMiaoxiangReadOnlyLogin` 只读校验；不要求生产环境直接对拍。

## Gate P 能力与字段扩展

- `Capabilities`：`RichSnapshot=true`，`OrderHistory/TradeHistory/Fees=false`。
- 快照扩展读取 `totalAssets`、`totalPosValue`、`totalProfit` 及持仓 `secName`/`priceDec`/`price`/`dayProfit`；逐仓市值由券商现价×数量推导，逐仓成本价/持仓盈亏无来源保持 null，不可得字段不填 0。
- 委托补充 `secName`、`AvgPriceMicros`、`UpdatedAt`（无更新时间回退委托时间）；仅当日委托可得。内部 `Trades` 仍按当日委托聚合供引擎撮合对账使用，但 Gate P 不把它当作逐笔成交。
- Gate P 边界：历史区间委托返回 `501 CAPABILITY_UNSUPPORTED`；`/trades`、`/stats` 返回 `501 CAPABILITY_UNSUPPORTED`；快照字段缺失为 null 并在 API 文档能力矩阵中明确。
- 并发：Adapter 增加互斥锁串行化所有公开方法（登录/续期/查询/下单/撤单），保护缓存、委托码映射与客户端限频字段，使 Gate P 只读可与引擎并发调用而不持账户锁。

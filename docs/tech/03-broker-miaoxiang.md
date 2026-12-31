# 妙想模拟盘适配（`internal/broker/miaoxiang`）

> 状态：已确认（2026-12-31，经团队审查修订）

## 定位与边界

- Go 版妙想模拟盘适配，对齐 `redshift-x/crates/trading/src/adapters/miaoxiang.rs` 的协议与字段语义；接口/标准类型/能力以 `01-project-layout.md` 为准。
- 无会话：每个请求带 `apikey` 请求头；`Login` 用一次 `positions` 查询校验 Key；无重登/无续期（`account` 不周期性调用 `Renew`；`Renew` 仅供显式重新校验 Key）。
- **去掉 2s 查询缓存**：每次查询直查最新（风控/认领/盯单不依赖缓存）。
- 不搬：交互登录挑战、logout、凭据落盘、`order_codes`/`intent_orders`/`uncertain_intents`、`account_metrics`、`query_funds_flow`、`cancel_all_orders`、`serde_json::Value` 透传、由委托合成逐笔成交行、`block_on` 运行时、环境变量凭据回落。
- 强类型优先：上游结构用命名类型 + 精确数值（`IntLike`/`DecLike`/`StringLike`），`Envelope[T]` 泛型；禁止 `any`/`map[string]any` 透传到 `broker`/引擎层；`Config` 注入 `Clock`（用于冷却/退避、`ObservedAt`、北京“今日”判定与测试）。

## 文件划分

```
internal/broker/miaoxiang/
  client.go      # Config{BaseURL, HTTPClient, Timeout, Clock}；固定端点/头；do() 请求、信封解析、限频状态
  models.go      # 强类型上游结构：Envelope[T]、PositionsData/Position、OrdersData/Order、CancelData（不使用 any）
  error.go       # HTTP/业务码/限频/认证判定 → broker.BrokerError
  adapter.go     # broker.Broker 薄映射；内存 apiKey、限频互斥状态；编译期断言
  adapter_test.go + testdata/miaoxiang/*.json
```

## 协议与响应判定

- Base：`https://mkapi2.dfcfs.com/finskillshub`（可配置）；`POST {base}/api/claw/mockTrading/{positions|orders|trade|cancel}`；头 `apikey: <key>`、`Content-Type: application/json; charset=UTF-8`；无 cookie/会话。
- 信封 `{code, message, data}`：**上游没有 `success` 字段**，成功仅由 `code` 判断（`"200"`/`"0"` 或数字 `200`/`0`）；`message` 仅在失败时用于细分限频/认证/业务原因。**分类优先级：先限频关键词，再认证关键词，其余业务错误。**
- 判定顺序（所有方法统一）：
  1. 网络/ctx 超时、断连 → `Transport`；
  2. HTTP 非 2xx：`429` → `RateLimited`；`401/403` 对 Login/Renew（或认证类）→ `AuthFailed`；其他 → `BrokerAPI`；
  3. 非 JSON / 结构非法 / 缺 `code` 或 `code` 非法 / `data` 为 null 或缺失必需字段 → `Decode`；
  4. `code` 成功（200/0）→ 解析强类型 `data`；
  5. `code` 失败：`message` 含限频关键词（`频率/频繁/稍后再试/rate limit/too many`）→ `RateLimited`；认证关键词/状态（`apikey` 无效、未授权等）→ `AuthFailed`；其余按方法归 `SubmitResult.Rejected`/`CancelResult.Rejected`（下单/撤单）、`BrokerAPI`（查询）、`BrokerAPI`（Login 的非认证业务失败，不清 Key）。
- 业务失败文案只用于限频/认证归类这一有限用途，且**不作为下单/撤单是否受理的结构判定**（后者只看 `code` 与响应结构；并记录为已知脆弱点，e2e 复核）。

## 协议字段

- **校验/开户**：无专门接口，调 `positions`（`{"moneyUnit":1}`）校验 Key。
- **资产/持仓 `positions`**：`data.availBalance`（可用资金）、`data.posList[]`（`secCode/count/availCount`）；`posList` 为 `[]` 是合法空持仓；`posList` 缺失/null → `Decode`；`totalAssets/totalPosValue` 不映射（无对应标准字段）。
- **委托 `orders`**：载荷 `{"fltOrderDrt":0,"fltOrderStatus":0}`；`data.orders[]` 字段：`id`、`secCode`、`status`(1–10)、`drt`(1 买/2 卖)、`priceDec`(0–3)、`price`（按 `priceDec` 放大的整数）、`count`、`tradeCount`、`tradePrice`（放大整数）、`time`（Unix 秒）。
- **下单 `trade`**：`{type:"buy"|"sell", stockCode, quantity, useMarketPrice:false, price}`；`price` 输出为 **JSON number**（精确十进制由 `PriceCents/100` 生成数字字面量，不经 float；与基准的 `json!(round/1000)` 等价，登记为差异；测试断言 JSON token 为 number）。
- **撤单 `cancel`**：`{type:"order", orderId: Ref.ID, stockCode}`；`stockCode` 来自 `OrderRef.Symbol`（去后缀 6 位码）；`Ref.ID` 或 `Symbol` 缺失/不可解析 → `InvalidInput, MaybeSent=false`；拒因取 `data.rmsg`，缺则 `message`。
- **历史/成交**：无独立历史接口、无逐笔成交；`Trades` 一律 `Unsupported`，成交由引擎按 `RemoteOrder.FilledQty/AvgPriceCents` 覆盖更新（不累加、不超 `qty`）。
- **代码/后缀**：`secCode` 为 6 位裸码，首位 `6`→`.SH`、`0/3`→`.SZ`；其余含 `.BJ`/不匹配 → `InvalidInput`；**`.BJ` 统一在创建/信号校验阶段提前拒绝**（与 02 一致，`07` 的 `reason_code` 可新增 `UNSUPPORTED_SYMBOL`）；持仓中出现无法映射的 `secCode` → 整次 `Decode` fail-closed。
- 时间统一北京时区（`+08:00`）；Unix 秒转换按 `Clock` 时区。

## 适配器映射（`broker.Broker`）

| Broker 方法 | 妙想接口 | 映射要点 |
|---|---|---|
| `Login` | `POST positions` | 使用 `LoginRequest.Credential.APIKey`（`MaxAttempts` 忽略，仅一次校验）；**在候选适配器实例上校验，成功只写入该候选实例的 Key**；由 `account` 写库成功后原子替换实例；校验失败/写库失败丢弃候选实例，旧实例/Key/online 状态不变；`LoginAttempts=1`（失败时） |
| `Renew` | `POST positions` | `RenewRequest.MaxAttempts` 忽略；用当前实例内存 Key 重新校验；无 Key → `AuthFailed`（`account` 恢复走 `Login(解密凭据)`）；成功 `online`；仅认证失败清本实例 Key，网络/限频保留 Key |
| `SessionState` | 本地 | 本实例 Key 非空 → `online`，否则 `offline`；不做网络探测；`account` 是 `online/offline`、`OfflineReason`、`NextRetryAt` 与重试预算的唯一 owner（可降级/叠加） |
| `Snapshot` | `POST positions` | 见「资产/持仓解析」 |
| `Orders` | `POST orders` | 见「查询与截断」 |
| `Trades` | — | 返回 `Unsupported` |
| `Submit` | `POST trade` | `Side`→`buy/sell`；`Symbol`→`stockCode`；`Qty`→`quantity`；`PriceCents`→精确十进制 JSON number；`useMarketPrice=false` |
| `Cancel` | `POST cancel` | `orderId=Ref.ID`、`stockCode=去后缀(Ref.Symbol)`；缺任一 → `InvalidInput, MaybeSent=false` |

- 能力：`Capabilities{HasSession:false, OddLotSellAllowed:false, CancelIsAsync:true, OrderReportsComplete:false}`；**引擎在 `OrderReportsComplete=false` 时不调用 `Trades`**，`Unsupported` 仅作兜底。
- 编译期契约：`var _ broker.Broker = (*Adapter)(nil)`。
- 并发：每账户一个适配器实例，状态（Key、限频）由 `account` 账户级串行锁保护；不另建独立锁。

### 委托号、结果与状态

- 下单成功单号依次取：`data` 字符串、`data.orderID|orderId|id|result.orderID` → `OrderRef{ID, Symbol}`（`ShortID/Date` 为空）；成功但取不到 ID → `Decode, MaybeSent=true` → 引擎置 `unknown`。
- 每行必填字段：`id`、`secCode`、`status`、`drt`、`priceDec`、`price`、`count`、`tradeCount`、`time`；缺任一项/格式非法 → **跳过该行并置本次 `Complete=false`**。
- `RemoteOrder` 映射：`Ref{ID=id, Symbol}`；`Qty=count`；`FilledQty=tradeCount`（`tradeCount>count` → 行非法跳过 + `Complete=false`）；`OrderTime=time`（转北京时间）；`Side`：`drt=2`→sell、`drt=1`→buy，其它→行非法跳过；`AvgPriceCents` **仅在 `FilledQty>0` 且 `tradePrice>0` 时输出** `tradePrice / 10^priceDec`（精确整数分；非整分或 `priceDec` 超 0–3 → 行非法跳过）；否则为空，不伪造均价。
- `status` 映射（`RawStatus` 保留原值；缺 `status` 字段 → 行非法跳过）：
  - 1/2 → `submitted`；6（已报待撤）且 `tradeCount==0` → `submitted`，否则 `partially_filled`
  - 3/5 → `partially_filled`（`tradeCount==0` 时按 `submitted`）
  - 4 → `filled`（但 `tradeCount<count` → 行不一致，跳过 + `Complete=false`）
  - 7/8 → `canceled`
  - 9 → `rejected`（`RejectReason` 恒为「废单」，`miaoxiang.rs` 无原因字段）
  - 10（撤单失败）→ 非终态：`tradeCount==count` → `filled`；`tradeCount>0` → `partially_filled`；否则 `submitted`
  - 其他未知整数 → `Status=unknown` + `RawStatus`，行返回（**不使 `Complete=false`**）

### 资产/持仓解析

- `availBalance` 必填（精确十进制→分；负数/非整分/缺失 → 整次 `Decode`）。
- `posList`：缺失/null → `Decode`；`[]` 合法空持仓。
- 每行必填 `secCode`（6 位且按 `.SH/.SZ` 规则可映射，否则整次 `Decode`）、`count`（≥0 整数）、`availCount`（≥0 整数；缺失/非法 → 整次 `Decode`，不默认 0）；`SellableQty=clamp(availCount,0,TotalQty)`；重复 `secCode` 持仓行 → 整次 `Decode` fail-closed。
- `ObservedAt` 取自注入 `Clock`。

### 查询与截断（`Orders`）

- 载荷固定 `fltOrderDrt=0, fltOrderStatus=0`；响应：`data.orders` **缺失/null → 错误/ `Complete=false`**（不是合法空集）；`orders: []` 是合法空集（`Complete=true`）。
- `From/To` 与今日：
  - 都空 → 当前委托：用 `Clock` 的北京日期，本地按 `OrderTime` 当日过滤；
  - **都非空（历史/区间）**：在 e2e 确认 `/orders` 会跨日返回之前，**直接返回 `Unsupported`（fail-closed）**；e2e 确认后按北京日期闭区间本地过滤开放并回写本文；e2e 若发现只返回当日 → 永久 `Unsupported`；
  - 只填一个 → `InvalidInput`。
- 过滤顺序：解析全部行（任一非法行跳过并记 `Complete=false`）→ 日期/今日过滤 → `Symbol` → `Ref`（`Ref.ID` 必须非空按 `id` 精确匹配；若同时带 `Symbol` 须一致（AND）；`Ref.ID` 为空 → `InvalidInput`）→ `OpenOnly`（非终态含 `unknown`）→ 按 `OrderTime` 升序、再按 `ID` 升序排序 → 截断到 `Limit`。
- `Limit`：默认 100、上限 1000（`<=0` 用默认，超过按 1000 处理）。
- `Complete=false` 条件：任一行被跳过/解析非法、过滤后条数 > `Limit`（发生截断）、`orders` 缺失/null/结构错误。无假设的上游条数上限。
- `Ref` 查无：仅 `Complete=true` 时可解读为「无此单」；`Complete=false` 不得推出未提交/不存在。引擎对 `Complete=false` 整体 fail-closed（不风控放行、不认领、不更新）。
- 已知限制：上游无分页/日期参数，`orders` 可能只含当日；e2e 核实前历史查询 `Unsupported`。

### 行级 `unknown` 的引擎消费

- 行级 `Status=unknown`（未知整数）：用于同向非终态委托校验时视为**非终态**（阻止新信号）；`OpenOnly` 包含 `unknown`；个单盯单/收盘核对无法确认 → 该委托按 `04`/`05` 保持未知/转 `unknown`（契约 `paused`）；认领候选可匹配但认领后仍未知、不自动解除暂停。
- `Complete=false` 的列表：引擎视为查询失败（同 `02` 语义）。

## 错误模型与限频

- **限频状态在适配器内（选择：不 sleep/不重试）**：每账户实例维护 `rateLimitUntil`、`backoff`（2s→4s→…封顶 30s，成功响应归零）；命中限频或冷却期命中 → 立即返回 `RateLimited`（`RetryAfter` 取响应头 `Retry-After`（秒或 HTTP 日期）或本地退避剩余，使用注入 `Clock`），冷却期不发请求；`account` 统一设置 `OfflineReason`/`NextRetryAt` 与退避调度，适配器不改 `online/offline`；限频不清 Key、不判认证失效。
- `RateLimited` 的 `MaybeSent`：HTTP 200 业务失败码已明确未受理 / 本地冷却未发请求 / 查询类 → `false`；提交/撤单发送后遇 HTTP 429/5xx → `true`（同 `02` 非 200 保守口径）。
- **Submit/ Cancel 收到限频 `success=false`（`code` 失败）**：`RateLimited, MaybeSent=false`（明确未受理）；引擎按拒单落 `rejected`（不重发、不置 `unknown`）并记录账户冷却；本地冷却期同样。
- 发送前参数校验（发射前）：`Side`（仅 buy/sell）、`Qty>0`、`PriceCents>0` 且整数分、`Symbol` 可映射、`Ref.ID`/`Symbol` 非空等 → 非法返回 `InvalidInput, MaybeSent=false`。
- 错误/结果映射表：

| 情况 | 结果 | MaybeSent | 引擎/04 处理 |
|---|---|---|---|
| 下单 `code` 非成功（参数/资金/拒单，非限频） | `SubmitResult.Rejected`+原因 | — | 委托 `rejected` |
| 撤单 `code` 非成功（非限频） | `CancelResult.Rejected`+原因 | — | 记录；委托保持原状态 |
| 提交/撤单发送后超时/断连 | `Transport` | `true` | 委托 `unknown`/先查状态 |
| 提交/撤单发送后 HTTP 429/5xx/其它非 2xx | `RateLimited`/`BrokerAPI` | `true` | 委托 `unknown`/先查状态 |
| HTTP 200 但解码失败/成功缺 ID | `Decode` | `true` | 委托 `unknown`/先查状态 |
| 本地冷却期命中 / HTTP 200 明确限频（提交/撤单） | `RateLimited` | `false` | 拒单（不重发）+ 账户冷却 |
| 本地冷却期命中 / 限频（查询） | `RateLimited` | 不涉及 | 查询失败 fail-closed，account 退避 |
| 认证失败（Key 无效/HTTP 401/403） | `AuthFailed` | `false` | 仅 Login/Renew 清本实例 Key；account 置 offline/auth_failed、停止自动重试 |
| 发送前参数/代码校验失败 | `InvalidInput` | `false` | 拒单，不重发 |
| 查询类其他错误 | `BrokerAPI`/`Decode`/`Transport` | 不涉及 | fail-closed |

- 错误 `Raw` 摘要不含 API Key/完整 header。

## 与 `miaoxiang.rs` 的差异与强类型

- 差异（显式记录）：无 2s 查询缓存；`Trades` 返回 `Unsupported`（不再由委托合成逐笔成交）；未知 `status` → `unknown`（不默认 0/submitted）；缺必填字段/非法行跳过并 `Complete=false`（基准默认 0/1970）；`RejectReason` 恒「废单」（基准无字段）；状态 6 按 `tradeCount` 区分、状态 10 按 `tradeCount` 映射（基准 6 恒 partially_filled）；`AvgPriceCents` 仅 `FilledQty>0` 且 `tradePrice>0` 输出（不用 `price` 伪造）；价格提交为精确 JSON number 而非 f64 计算；缺 `availCount` → `Decode`（基准回退/跳过）；限频只维护状态并返回 `RateLimited`（不 sleep）；远端历史 e2e 前 `Unsupported`；Login 失败保留旧 Key（基准会清空）；去掉 `order_codes` 反查（撤单要求 `OrderRef.Symbol`）；`Login` 在候选实例校验、由 account 原子替换（基准直接改内部状态）。
- 强类型：`models.go` 用命名类型 + `IntLike`/`DecLike`/`StringLike`；`Envelope[T]` 泛型；多形态 `data` 仅在下单响应边界用自定义 `UnmarshalJSON` 解析为强类型；不出现 `any`/`map[string]` 透传。

## 测试策略

- 假 transport（`http.RoundTripper`）/`httptest` 捕获路径、`apikey` 头、JSON 体；样本放 `testdata/miaoxiang/*.json`（取自 `miaoxiang.rs` 测试/响应样例）；注入假 `Clock`。
- 用例：
  1. 信封：`code "200"`/数字 `0`/非成功码/缺 `code`/`data` null/缺失；限频关键词优先于认证；Login 认证失败 vs 临时业务错误（后者不清 Key）；HTTP 401/403/429/5xx、非 JSON、空体；
  2. 登录/续期：候选实例校验成功才替换 Key（account 写库失败不替换）；失败保留旧 Key/在线状态；`Renew` 无 Key → `AuthFailed`；并发换 Key 串行；日志/错误不含 Key；
  3. 限频：2s→4s→…→30s 封顶、成功归零、冷却期不发请求、`Retry-After` 秒/HTTP 日期/回退、冷却跨 Login/Renew/Snapshot/Orders/Submit/Cancel、多账户隔离；
  4. 资产：字符串/数字金额、负资金/非整分、缺 `availBalance`/`availCount`/`count`/`secCode`、`posList: null` vs `[]`、重复持仓、可卖 clamp、`.BJ` 持仓→Decode；
  5. 委托：状态 1–10 + 未知/缺失/`drt` 异常/缺字段/超量/`status=4` 量不足/`3/5` 零成交/`tradePrice=0` 有成交/`priceDec` 超界/非整分/`time` 缺失；`tradeAmount` 忽略；`Complete=false` 触发项；
  6. 下单：价格输出 JSON number 精确、`useMarketPrice=false`、成功单号多形态/缺 ID、拒绝/限频（MaybeSent=false）与错误表逐项；撤单 `orderId+stockCode`、缺 ID/Symbol→InvalidInput、拒因 `rmsg` 回退 `message`；
  7. 查询：`orders` 缺失 vs `[]`；`From/To` 单端→InvalidInput、有区间→Unsupported（e2e 前）、当日过滤；`Symbol`/`Ref`（ID 必填、AND 语义）/`OpenOnly`（含 unknown）/`Limit` 默认/上限/截断 `Complete=false`；排序（时间/ID）；`Ref` 查无与 `Complete` 组合；`Trades→Unsupported`；
  8. 引擎消费：行级 `unknown` 在风控阻断、认领/收盘、`OpenOnly`；`Complete=false` fail-closed；
  9. 编译期 `var _ broker.Broker = (*Adapter)(nil)`。
- 真实妙想模拟盘 e2e 加 `integration` tag（不进 CI，凭据不入库/日志）：核实 `/orders` 是否跨日、`status=10` 语义、撤单成功是否可能带失败文案。

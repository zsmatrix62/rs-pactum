# EMTL 券商实现（`internal/broker/emtl`）

> 状态：已确认（2026-12-31，经团队审查修订）

## 定位与边界

- Go 版 EMTL 协议库：接口函数、输入参数、返回数据结构、结果/错误分类与 `emtl-rs/crates/core` 一致，只做 Go 生态适配（`context`/`net/http`/命名/类型）。
- 不移植：`emtl-rs` 的 HTTP server / CLI；`FileSerializer` 文件会话（**会话仅内存**，重启由 `account` 解密凭据重登）；`abbrs` 字段词典（样本放 `testdata/`）。
- 不搬 `redshift-x adapters/emtl.rs` 的业务逻辑：凭据落盘、`live_trading_enabled` 只读开关、交互式登录、定时续期/重试状态、认领表、`AdapterState`、指标、`serde_json::Value` 透传；这些归 `account`/`engine`/`store`。
- 强类型优先：内部行结构用命名类型（`OrderRow`/`TradeRow`/`AssetRow`/`PositionRow`、`StringLike`、枚举），响应包引用泛型 `Response[T]`；禁止 `any`/`map[string]any` 透传到 `broker` 或引擎层。
- 标准类型、`broker.Broker` 接口与能力字段定义以 `01-project-layout.md` 为准，本文只写 EMTL 侧实现与映射。

## 文件划分

| Go 文件 | 对应 `emtl-rs/crates/core/src` | 处理 |
|---|---|---|
| `endpoints.go` | `endpoints.rs` | 1:1 移植 `Tag`/`Endpoints`/URL/`BASE_HEADERS`；base 可配置（测试假站点/反向代理）；`Host`/`Origin` 头默认 `jywg.18.cn`，配置 base 时随 base 生成（显式差异见下） |
| `error.go` | `error.rs` | 1:1 移植 `Error{Kind,Message,StatusCode,Response}` + `ErrorKind`；去掉 `Serializer` 类错误 |
| `security.go` | `security.rs` | 1:1 移植校验函数；补 `ParseSymbol`（`.SH` 且首位 `6`→`HA`；`.SZ` 且首位 `0/3`→`SA`；其它含 `.BJ`/不匹配→`InvalidInput`） |
| `utils.go` | `utils.rs` | 1:1 移植 RSA PKCS#1 v1.5 加密、`FormatFloat`（整数值保留 `.0`，对齐 Rust Debug）、`IsTruthy`/`AsIntLike`/`RandomUnit`；去掉 `password_hash`；价格/金额解析用**精确十进制字符串→分**，不经浮点往返 |
| `outcome.go` | `outcome.rs` | 1:1 移植 `OrderOutcome`、`CancelOutcome`、`FromResponse`、`NeedsDateLookup`、`FillDateFromOrders`（多候选行为见下） |
| `captcha.go` | `captcha.rs` | `CaptchaSolver` 接口 + `FixedCodeSolver`（含 `EMTL_CAPTCHA_CODE` 默认）/`UnavailableSolver`（内置 Go OCR 实现在 `internal/broker/emtl/ocr`，见 `10-ocr.md`）；solver 输出原样提交、solver 错误立即中止登录；solver `ErrTransient` 返回 `CaptchaUnavailable`；未配置/`ErrUnavailable` 返回 `InvalidInput`；登录重试/会话/错误处理与 `emtl-rs` 对齐 |
| `client.go` | `client.rs` | 逻辑 1:1 移植 `ClientConfig`/`EmtClient`；async/reqwest→同步方法带 `context.Context` + `net/http`；cookie jar 用 `net/http/cookiejar`；去掉环境变量回落与 `QueryAbbrs`；请求/登录/OCR 均有可配置 `ctx` 超时 |
| `client_manager.go` | `client_manager.rs` | 纯内存 `map[accountKey]*Client` + 每用户互斥/epoch；无文件序列化；`Invalidate` 仅清内存 |
| `models.go` | 新增 | 强类型上游行：`OrderRow`（`Wtrq/Wtbh/Wtsj/Zqdm/Mmlb/Wtsl/Wtzt/Cjsl/Cjjg/Cdbz...`）、`TradeRow`（`Wtrq/Wtbh/Zqdm/Cjbh/Cjsl/Cjjg/Cjsj/Cjsj2...`）、`AssetRow`、`PositionRow`；`Response[T]{Status,Message,Errcode,Count,Data []T}`；数字字符串用 `StringLike` 精确解析 |
| `adapter.go` | 新增 | 实现 `broker.Broker` 的薄映射（不做业务判断），见下 |

## 核心类型与函数

- `Client`：`New(Config)`、`Login(ctx,user,pass)`、`LoginWithDuration(ctx,user,pass,min)`、`LoginWithEnv(ctx)`、`CheckSession(ctx)`、`Query(ctx,Tag,Form)`、`QueryRaw`、`QueryPositions`、`QueryOrders`、`QueryTrades`、`QueryAssetAndPosition`、`QueryCreditAssetAndPosition`、`UnifiedAssetsAndPositions`、`QueryHistoryOrders/Trades`、`QueryFundsFlow`、`CreateOrder/CreateOrderOutcome`、`CancelOrder/CancelOrderOutcome`、`ValidateKey`、`Username`；低层逻辑与 `emtl-rs` 同名函数对齐（含 `query_something_with_retry`/`re_login`/epoch 单飞）。**适配器禁用客户端自动重登**：`Adapter` 的查询/下单路径在 `Status:-2` 时返回 `SessionExpired, MaybeSent=false`，由 `account.WithBroker` 在账户锁内按登录预算/冷却/硬锁单飞重登后重试一次；独立 raw `Client` 仍保留 `query_something_with_retry` 语义。
- `FormData`：有序 `[]Field`（提交顺序固定），保留默认表单 `qqhs=100&dwc=`、历史表单 `qqhs/dwc/st/et`。
- `OrderOutcome`（`emtl-rs` 规则）：成功仅认 `Status==0` 或 `retcode==0`（`Errcode` 不参与 outcome 判定，`check_resp` 仅处理 `Status:-1/-2`）；`Wtrq/Wtbh` 只接受 JSON 字符串（数字/null 忽略、不 trim），`Data` 为空/非数组时回退顶层字段；`DateConfirmed = Wtrq 存在`（空串也算已确认），`OrderID = Wtrq_Wtbh` 仅两者非空时拼接；`Message` 仅取 `error`（字符串原文，非字符串取紧凑 JSON），无 `error` 时成功/失败默认文案；失败时仍提取字段。
  - **错误分类**：下单/查询先走 `check_resp`；`Status:-1` 直接成为 `Api` 错误（`BrokerAPI`，`MaybeSent=true`），`Status:-2` 走会话重登/过期；无 `Status` 且 `retcode:-1` 或两者都缺失时 `OrderOutcome.Success=false` → `SubmitResult.Rejected`（不重试、不置 unknown）；`Errcode` 不参与成功/失败判定。
  - 成功响应但缺 `Wtbh`（无委托号）→ 适配器 `Decode` 且 `MaybeSent=true`（券商可能已受理）→ 引擎置 `unknown`。
- `CancelOutcome.FromResponse`（`emtl-rs` 规则）：失败关键字优先（`失败/错误/无法/不能/已成交/不存在/fail/error/invalid/unsuccessful`）；成功认 `已提交/成功/success`；空串失败。
- 错误映射：`Captcha`/`LoginFailed`→`CaptchaFailed`；solver `ErrTransient`→`CaptchaUnavailable`；`ErrUnavailable`→`InvalidInput`；`Session`→`SessionExpired`；HTTP 非 200 / `Api`→`BrokerAPI`（HTTP 429→`RateLimited`，保留 Retry-After）；`Transport`→`Transport`；`Decode`→`Decode`；`InvalidInput`→`InvalidInput`；`Crypto`→`Crypto`；`Unsupported`→`Unsupported`；其余→`Other`。登录 POST 的 HTTP 非 200 在 login_once 内转为 `LoginFailed` 并按 `emtl-rs` 重试（不直接返回 `RateLimited`）。

## 登录、会话、重登、续期与 OCR

- 登录流程与 `emtl-rs` 对齐：验证码图 → OCR → POST `/Login/Authentication?validatekey=`（`userId`、RSA base64 密码、`randNumber`、`identifyCode`、`duration=180`、`authCode=""`、`type="Z"`、`secInfo=""` 等表单 + 头）→ GET `/Trade/Buy` 提取 `em_validatekey`；空/空白 `validate_key` 判失败。请求头 `Host=jywg.18.cn`、`Origin=https://jywg.18.cn`、`Referer=https://jywg.18.cn/Login?el=1&clear=&returl=%2fTrade%2fBuy`（即使 base_url 重定向/测试也不变）。用户名/密码为空时分别回落到 `EM_USERNAME`/`EM_PASSWORD`；表单/凭据前 trim。2027-01-01 已实测该端点 + `duration=180` 实盘登录成功。
- 登录重试（`emtl-rs`）：单次 Login 最多 `max_captcha_attempts` 次（默认 8，可配置）；`account` 通过 `LoginRequest.MaxAttempts` 截断为实际循环上限（1..8，按剩余 N/M 预算）。**仅 `LoginFailed` 重试**：登录 POST 返回 `Status:-1`（数字/字符串）或 HTTP 非 200（`Api` 在 login_once 内转 `LoginFailed`）或成功响应但缺/空 `validate_key`；每次失败（含最后一次）后 sleep 300ms。验证码 GET 网络/HTTP/API 错误、solver 错误、登录 POST `Status:-2`、`GET /Trade/Buy` 错误、`Transport` 均立即返回不重试。solver 输出原样提交（不做 4-6 位字符/长度预校验）；内置 Go OCR 仅自身校验图片尺寸/格式并在非法时返回 `ErrTransient`。
- **`LoginFailed` 归类**：上游验证码错与密码错返回同一报文，**无法区分、不靠文案分类**；`LoginFailed` 统一映射为 `CaptchaFailed`（可退避重试）。`AuthFailed` 仅用于本地凭据缺失/非法等可明确判定情形；**所有真实发往券商的登录 POST 尝试**共享 `account` 的全局身份失败预算（见 `06-security.md`）：达 N 进入指数冷却，达硬上限 M 停止自动重试、置 `offline_reason=auth_failed` 并持久化硬锁，需下游重开更新凭据；适配器通过 **`LoginAttempts` 回报实际提交 POST 次数**。solver/验证码 GET 失败且未提交 POST 不产生真实尝试，不计预算；solver `ErrTransient` 走 `CaptchaUnavailable`/`solver_unavailable` 暂态退避，不得写成 `auth_failed` 或 `config_error`（未配置除外）。
- 会话：登录表单 `duration=180`；客户端不本地计时过期；**适配器路径禁用客户端自动重登**，`Status=-2` 由适配器返回 `SessionExpired, MaybeSent=false`，`account.WithBroker` 在账户锁内单飞重登（计入同一全局身份失败预算/冷却/硬锁）后重试一次（下单同样最多重发一次，因 `-2` 明确未受理）。独立 raw `Client` 的 `query_something_with_retry` 仍保留 `re_login`/epoch 单飞语义；`Transport`/`Decode`/HTTP 非 200 不判会话失效、不删会话、不重发。
- `CheckSession`：执行一次未自动重登的 `query_something(Tag::QueryAssetAndPos, None)`（资产持仓查询，会走 `check_resp`）；仅 `SessionExpired` 视为过期；非 JSON 的 200 响应按 `emtl-rs` 视为成功；`Transport`/`Api` 返回错误、保留会话。
- **主动续期**：`cmd/pactum` 按 `engine.renew_interval`（默认 2 小时 / 7200s，早于 180 分钟会话）定时调用 `account.RenewAccount`，在账户锁内单飞执行；`Renew` 调 `CheckSession`，仅 `SessionExpired` 时用内存凭据走锁内 `re_login`（`LoginWithDuration(180)`，受 `RenewRequest.MaxAttempts` 截断）；续期失败按账号错误处理（网络失败不判失效、不删会话、退避重试）；续期与业务调用受同一登录失败预算/冷却/硬锁约束。
- **OCR**：`CaptchaSolver.Solve(ctx, image []byte) (string, error)`；solver 错误立即中止登录；`FixedCodeSolver` 供测试/固定码（`EMTL_CAPTCHA_CODE` 作为默认 solver），`UnavailableSolver` 返回 `ErrUnavailable`；内置实现为进程内纯 Go OCR（`internal/broker/emtl/ocr`，嵌入裁剪模型，`ocr.mode=internal` 启用），不依赖 sidecar/CGO/ONNX Runtime；详细实现见 `10-ocr.md`。

## 适配器映射（`broker.Broker`）

| Broker 方法 | emtl-rs 调用 | 映射要点 |
|---|---|---|
| `Login` | `Login(user, pass)` | `LoginRequest.Credential` 的 `Username`/`Password`（由 account 解密传入，仅内存/不日志）；按 `MaxAttempts` 截断实际 POST 次数；成功后 `SessionState{Status: online}`；错误按上分类并通过 `BrokerError.LoginAttempts` **回报实际提交次数**（供 account 计入预算/硬锁；未提交 solver 故障为 0 或仅已提交部分） |
| `Renew` | `CheckSession`，必要时 `re_login`/`LoginWithDuration(180)` | `RenewRequest.MaxAttempts` 传给锁内重登循环并截断实际提交次数；同一内存凭据来源；无凭据返回 `SessionExpired`（不先清 `validate_key`）；`SessionState` 由 adapter/`account` 同步 |
| `SessionState` | 本地 `validate_key` 是否非空 | 不做网络探测；`OfflineReason/NextRetryAt` 由 `account` 维护 |
| `Snapshot` | `QueryAssetAndPosition`（不用会吞错的 `UnifiedAssetsAndPositions`） | `Kyzj`→`CashCents`（可用资金；负值→`Decode`）；`Zqsl`→`TotalQty`；`Kysl` 优先、缺失回退 `Sssl`→`SellableQty`（clamp 到 Total）；**空持仓/零资金是合法值**；缺必填字段/格式错才 `Decode` |
| `Orders` | 当日 `QueryOrders`；区间 `QueryHistoryOrders` | 见「查询与截断」 |
| `Trades` | `QueryTrades` / `QueryHistoryTrades` | `Cjbh`→`TradeID`；`Cjjg`（回退 `Wtjg`）→`PriceCents`；`Cjsl`→`Qty`；`Cjrq + Cjsj`（缺回退 `Cjsj2`，北京）→`TradedAt` |
| `Submit` | `CreateOrderOutcome`（原始函数） | `Side`→`B/S`；`symbol` 映射见`ParseSymbol`；`PriceCents`→元字符串；`Qty`→`amount` |
| `Cancel` | `CancelOrderOutcome` | `OrderRef` 需 `ShortID+Date` 或可解析的 `ID=Wtrq_Wtbh`（两者都有须一致）；`Date` 兼容 `YYYY-MM-DD`/`YYYYMMDD` 并归一化后校验；否则 `InvalidInput, MaybeSent=false`；`order_str = YYYYMMDD + "_" + ShortID` |

### 委托号、结果与状态

- 下单：`SubmitResult{Accepted, Ref}` 或 `SubmitResult{Rejected, RejectReason}`；`OrderRef.ID = Wtrq_Wtbh`、`ShortID = Wtbh`、`Date = Wtrq`、`Symbol`。
- **`Wtbh` 回查**：`date_confirmed=true`（`Wtrq` 字段存在，哪怕空串）直接填完整 Ref；仅 `Wtbh` 时回查一次当日委托，按 `emtl-rs` 取**首条**同号命中的 `Wtrq`（`Wtbh` 字符串或整数文本均可）补 `Date/ID`；0 条或回查失败不补，返回 `Accepted + Ref{ShortID, Symbol}`，后续 `Orders` 可见 `Wtbh` 后由适配器/引擎补齐；仍不齐由引擎转 `unknown`。
- 撤单：`CancelOutcome.Success=true` → `CancelResult{Outcome: Submitted}`（异步，仅表示请求已提交）；失败关键字 → `CancelResult{Outcome: Rejected, RejectReason}`；空文本判失败。
- **`Wtzt` 状态归一化**：`已成/已成交/全部成交`→`filled`；`部成/部分成交`→`partially_filled`；`已撤/已撤销`→`canceled`；`废单/已废单/拒单/已拒绝`→`rejected`（`RejectReason=Bzxx`，无则原文）；`已报/已提交`→`submitted`；**无法识别的 `Wtzt` → 该行 `Status=unknown`、保留 `RawStatus`，不猜测终态**（不因此把整个查询置 `Complete=false`；逐条语义见下）。`RawStatus` 始终保留原文。
- 成交：`Cjbh`→`TradeID`，引擎按 `(order_id, trade_id)` 去重累加；**任何无法解析/被跳过的行（缺 `Cjbh`、`Wtbh`/`Wtrq`、数量/价格/时间非法）→ 该行跳过并置该次 `Complete=false`**（fail-closed）。

### 查询与截断（`Orders` 与 `Trades` 同规则）

- 当日委托/成交：`qqhs=100`（无分页）；去重后返回；任一条数 ≥ `Limit` 或 ≥100 → `Complete=false`；适配器内做 `Symbol`/`OpenOnly`/`Ref` 过滤（过滤不改变 `Complete` 与原始条数截断判断）。**已知限制：单日超过 100 条时当日查询会长期 `Complete=false`（接口无分页）；引擎 fail-closed。**
- `Ref` 查无：**仅当本次结果未截断（`Complete=true`）才可解读为“无此单”**；如果截断（`Complete=false`），不得推出未提交/不存在。
- 历史：`From/To` 为北京日期闭区间（格式归一 `YYYY-MM-DD`，忽略非零点）；只填一个 → `InvalidInput`；按上游 730 天限制**从新到旧顺序逐段**、窗口不重叠（730 天切窗参考 `redshift-x` 适配器逻辑，非 `emtl-rs` 内置）；`len == qqhs` 即 `Complete=false`；某段失败整体返回错误（不做部分结果，fail-closed）。`Limit` 默认 100、上限 1000（超过按 1000 处理）。
- 响应包验证：`check_resp` 仅按 `Status` 处理（`-2` 会话、`-1` API、其他忽略；`Errcode` 不参与通用校验）；`Count > len(Data)`、缺 `Data`（按适配器类型要求）、非 JSON 响应 → 适配器 `Decode`/`Complete=false`（客户端 `QueryOrders` 允许 `{}`，由适配器判定缺失字段）。
- 跨日归属按 `Wtrq`+`Wtbh`（`Wtbh` 跨日复用，不能仅按 `Wtbh` 跨日匹配）；`Trades` 同样支持 `From/To/Ref/Symbol/Limit/Complete`。
- 适配器契约：只保证字段精确（`Symbol/Side/Qty/PriceCents/OrderTime/Ref/RawStatus`）与 `Complete` 语义；`unknown` 认领、候选匹配、收盘核对、风险校验由引擎按 `05` 执行，适配器不推断日期/不猜状态。

### 未知状态与 Complete 的引擎消费语义

- 行级 `Status=unknown`（未知 `Wtzt`）：保留原状态；用于**同向非终态委托校验时视为非终态（阻止信号）**；用于个单盯单/收盘核对的判定时无法确认 → 该委托按 `04`/`05` 保持未知/转 `unknown`（契约 `paused`）；用于认领候选时可作为匹配候选，但认领后仍未知、不自动解除暂停。
- 列表级 `Complete=false`（截断/解析跳过/上游不完整）：引擎视为本次查询失败（fail-closed）——不用于风控放行、不做认领、不更新成交/状态；重试或按 `04`/`05` 转 `unknown`。

## 错误模型与 MaybeSent

| 情况 | 结果 | MaybeSent | 引擎/04 处理 |
|---|---|---|---|
| `Submit` 上游 `Status:-1`（`check_resp` 转 API 错误） | `BrokerAPI`（HTTP 429→`RateLimited`） | `true` | 委托 `unknown`、契约 `paused`，不重发 |
| `Submit` 成功但缺委托号 | `Decode` error | `true` | 委托 `unknown`、契约 `paused` |
| `Submit` 发送后 `Transport`/`Decode`/HTTP 非 200/429/5xx | `Transport`/`Decode`/`RateLimited`/`BrokerAPI` error | `true` | 委托 `unknown`、契约 `paused`，不重发 |
| `Submit` 收到 `Status=-2` | `SessionExpired` | `false` | `account` 单飞重登后重发一次；第二次仍 `-2` 或重登失败 → 委托 `rejected`（明确未受理），不 unknown |
| `Submit` 发送前 `InvalidInput`（含 `.BJ`/格式非法） | `InvalidInput` error | `false` | 委托 `rejected`，不重发；次数按创建即扣 |
| `Submit/Cancel` 重登后遇 `Transport`/`Decode`/非 200 | 相应 error | `true` | 同发送后不确定：`unknown` / 先查状态 |
| 查询类错误（任何） | 相应 error | 不涉及 | fail-closed，不用于风控/认领/更新 |
| `Cancel` 明确拒绝（失败关键字） | `CancelResult.Rejected` + 原因 | — | 记录；委托保持原状态，继续盯单/查询 |
| `Cancel` 成功 | `CancelResult.Submitted` | — | 仅表示请求已提交，轮询到终态 |
| `Cancel` 发送后 `Transport`/`Decode`/非 200 | 相应 error | `true` | 引擎先查询委托状态，按 `05` 收敛，不直接当未发送 |

- `RateLimited` 仅 HTTP 429（可取则带 `RetryAfter`，否则 `account` 退避）；EMTL 无内置限频/退避。
- 能力：`Capabilities{HasSession:true, OddLotSellAllowed:true, CancelIsAsync:true, OrderReportsComplete:true}`；不设 `price_modes`、`HasClientOrderID`、交互式登录、只读开关。

### 北交所（`.BJ`）说明

- `emtl-rs` / 现有代码只映射 `.SH`（`HA`）与 `.SZ`（`SA`）；`.BJ` 不支持：`ParseSymbol` 返回 `InvalidInput`（`MaybeSent=false`），引擎按拒单处理（`07` 的 `reason_code` 可新增 `UNSUPPORTED_SYMBOL`，只增不改）。建议在创建/信号校验阶段按券商能力提前拒绝，避免创建后才拒绝（实现阶段补）。

## 与 emtl-rs / redshift-x 的差异与不搬项

- 差异（显式记录）：`Wtbh` 回查多候选不补齐（emtl-rs 取首条）；新增 `CaptchaSolver` 接口注入；主动续期由 account/clock 定时触发；`LoginFailed` 映射 `CaptchaFailed` + 账户登录失败上限；`CheckSession` 仅 `SessionExpired` 触发重登（网络/API/Decode 保留会话）；base 可配置时 `Host/Origin` 随 base 生成；`-2` 重登重试由 account 单飞执行（低层保留 emtl-rs 同名函数但适配器不自动重试）。
- 不搬：`StoredLogin`/凭据落盘与 reload、`live_trading_enabled`、交互式登录 `LoginChallenge`、`renew_gate`/`next_renew_attempt`、`uncertain_intents`/`intent_orders` 认领表、`AdapterState`/`replace_client`、`AccountMetrics`、`serde_json::Value` 透传到通用层。
- 保留并强类型化：`map_order_status`、`remote_order_from_row`、`fill_from_row`、资产/持仓解析、历史切窗逻辑。

## 测试策略

- **契约测试**（把 `emtl-rs` 测试函数内联样本提取到 `testdata/emtl/` + 假 transport，不连真实网络/实盘）：
  1. 下单：仅 `Wtbh`（回查命中 1 条/多条取首条/0 条）、带 `Wtrq`、`Status:-1`（API 错误）、`retcode:-1`/缺 `Status`（拒单）、`Errcode!=0`（不参与判定）、`Data[0]`/顶层/Data 非数组、成功缺委托号、HTTP 429/5xx；
  2. 撤单中文：`已提交`/`成功`/`失败`/`已成交无法撤销`/`部分成交后撤单`/空文本/英文 `success/fail`；`OrderRef` 仅 ID/日期不一致/缺失；
  3. `Wtzt` 全表 + `Bzxx` + 未识别值（`Status=unknown`、`RawStatus`）；成交 `Wtrq/Cjbh/Cjjg/Cjsl/Cjrq/Cjsj/Cjsj2` 多笔/缺 `Cjbh`/缺 `Wtbh`（`Complete=false`）/价格回退 `Wtjg`；三位小数价位解析；
  4. 资产：`Kyzj`、负资金、缺字段、空持仓/零资金合法、`Kysl` 空回退 `Sssl`、持仓 clamp；`Response.Count > len(Data)`；
  5. 历史切窗：跨 730 天、闰日、方向新→旧、窗口不重叠、单端缺失、反向区间；达到 Limit/`qqhs` → `Complete=false`；某窗失败整体失败；
  6. 错误：`Status=-2` 首登重试成功/仍失败、`Transport`、`Decode`、`Captcha`、`LoginFailed` 耗尽、连续登录失败达上限、HTTP 429、非 JSON 文本；逐项断言 `BrokerError{Kind, MaybeSent}`；`CheckSession` 遇 Transport/Api/Decode 保留会话；
  7. 登录表单字段/头/正则（含 Host/Origin/Referer 固定值、duration=180）、验证码无会话 cookie、无 `validatekey` 不隐式登录、只重试 `LoginFailed`/sleep 含末次、solver 错误/不可用立即中止且不 POST、env 回落、客户端 `query_something_with_retry` 过期自动重登一次/并发 epoch 单飞/二次仍过期不重试、`UnifiedAssetsAndPositions`、`CheckSession` 非 JSON 成功、`OrderOutcome`/`CancelOutcome` Rust 规则、`Status` 浮点/字符串/Errcode 忽略、`IntLike`/`FormatFloat`/RSA 边界、`ctx` 超时；
  8. `FormatFloat`、RSA 密文长度 128/明文 117 字节边界、`ctx` 超时；
  9. 编译期契约：`var _ broker.Broker = (*Adapter)(nil)`。
- 真实 EMTL 网络测试加 `integration` build tag，不进 CI、不碰实盘；OCR 单测用 `FixedCodeSolver`。

## Gate P 只读数据扩展

- `Capabilities` 增加 `RichSnapshot` / `OrderHistory` / `TradeHistory` / `Fees`（EMTL 全为 true）。
- 快照：`RMBZzc`（回退 `Zzc`）→ 总资产，`totalSecMkval`（缺失时按全部持仓 `Zxsz` 求和）→ 持仓市值，`Kyzj` → 可用资金，`Dryk` 空值保持 null；持仓浮盈取各仓 `Ckyk` 之和（不全时回退 `Ljyk`）。持仓字段：`Zqmc`、`Cbjg`（回退 `Ckcbj`）→ 成本价、`Zxjg`、`Zxsz`、`Ckyk`、`Dryk`。价格统一解析为 1e-6 元（`PriceMicros`）。
- 委托：方向优先 `Mmlb_bs`，其次 `Mmlb`（兼容 `8B`/`3m` 等，按 `Mmsm` 回退）；北交所 `Market=B` 映射 `.BJ`；`Wtjg=0` 的非交易类委托保留且 `side=other`；`updated_at` 取 `Wtsj2`/`Wtsj`（无更新字段时等于委托时间）。
- 历史分页/补齐：先按 730 天窗口切分；上游历史接口单次最多返回 999 行，触顶（或上游 `Count > len(Data)`）时对日期区间二分递归补齐（最多 48 次请求，单日仍触顶/超限或达到请求上限则 `Complete=false`，Gate P 映射 `BROKER_DATA_INCOMPLETE`）。去重键为 `Ref.ID`/`Ref.ID|TradeID`；外部/手工委托与北交所委托一并返回。
- 成交：历史成交无 `Wtrq` 时回退 `Cjrq` 生成委托关联；方向/名称/金额 `Cjje` 入模；费用 `Sxf`（佣金）、`Yhs`（印花税）、`Ghf`（过户费）、其余规费/清算费等并入 `other`，`total = commission+stamp+transfer+other`（`Jsxf` 为内部构成不重复加总）；缺失 `Cjbh` 的成交使用确定性回退 `trade_id`，`broker_trade_no` 保持为空/null。
- 测试：`gatep_test.go` 覆盖富快照、北交所/非交易类方向、历史成交字段回退与费用、999 行上限递归补齐与去重。

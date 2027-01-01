# 数据源与东财适配

> 状态：已确认（2026-12-30，经团队审查修订）

## 行情与交易日历

- **行情：`tdx`（通达信）**。报价须属于当前交易日；执行前的字段要求与保护规则见 `05`。
  - 节点池：默认使用与 `redshift-x/tdxfeed` 对齐的 40 个候选节点（也可由 `data_sources.tdx.addresses` 指定），每个行情请求按 IP 轮询；候选与可用性持久化到 `pctm_tdx_servers`（`enabled`/`status`/冷却/延迟/错误摘要），失败节点冷却 30s 内跳过并自动尝试下一候选（见 `08`/`09`）。
  - 已核实：现有 `tdxfeed` 协议层（`SecurityQuote` / `parse_quote`）**不提供涨跌停价与停牌标记**；`reversed_bytes*` / `active*` 语义未定义，不依赖。
  - 因此涨跌停本地按 `SecurityInfo.pre_close` + 板块/ST 规则计算，停牌按行情状态判定；缺所需字段/无有效行情一律拒绝信号（见 `05`）。
- **交易日历：`fuyao`** —— `GET /api/a-share/calendar/trading-days`（请求头 `X-api-key`，参数 `start_date`、`end_date`，格式 `YYYYMMDD`；响应 `data.item[].date`，仅包含请求范围内的交易日）。拉取后持久化到 MySQL；启动 + 每日开盘前刷新；拉取范围至少覆盖当年与次年；缺失/刷新失败时拒绝创建契约与信号（见 `05`）。

## 东财账户协议（EMTL 实盘 / 妙想模拟盘）

- 只接东财账户：EMTL 实盘 + 妙想模拟盘；第一版同时接入；EMTL 由服务用 Go 重写（登录、验证码、会话、交易协议）。
- **协议与行为以现有 Rust 实现为准（EMTL 为生产验证过的成熟实现）**：
  - **EMTL 实盘**：`emtl-rs` 的 `crates/core`（`client` / `client_manager` / `captcha` / `security` / `outcome` 等：登录、会话、查询、下单、撤单）。Go 版与它的**接口函数、输入参数、返回数据结构、结果/错误分类完全一致**（字段名与语义一一对应），只做 Go 生态适配（命名、类型映射、`context`/`error` 习惯等），不改变协议行为。
  - **妙想模拟盘**：redshift-x `crates/trading/src/adapters/miaoxiang.rs`（直接 HTTP 调妙想官方接口；**无会话**，每请求带 API Key；查询/委托字段以 `miaoxiang.rs` 为准：下单返回 `orderID`、委托列表字段 `id`、撤单传 `orderId` + `stockCode`）。
  - **统一账户语义、委托状态映射**：redshift-x `crates/trading/src/account.rs` 与对应 adapter 实现。
- 标的采用交易所后缀格式（如 `600519.SH`），服务内部转换为东财使用的 market code。
- 价格精度统一 0.01 元（整数分）；证券最小价位不是 0.01 元（如 ETF）第一版拒绝信号。

## 能力声明：采纳与不采纳

redshift-x 的 `TradingCapabilities` 不能整套照搬（含 Redshift 自身开关），pactum 的取舍：

| 能力/字段 | 现有实现 | pactum |
|---|---|---|
| `has_client_order_id` | EMTL / 妙想均 `false` | **采纳**：无客户端委托号，`unknown` 只能按 `05` 认领规则 |
| `price_modes` | EMTL 仅 `Opponent`；妙想 `Opponent` / `Market` | **不采用为限制**：引擎自行算保护限价，最终统一按限价提交，支持 `limit` / `opponent` / `market_protection` 三种契约模式（见 `05`） |
| `requires_interactive_login`、`automation` | `true` / `ManualOnly` | **不采用**：pactum 用自动 OCR 登录、无交互式挑战、无人值守（登录失败返回错误） |
| 默认只读 / `live_trading_enabled` | 默认只读开关 | **不采用**：账户类型（实盘/模拟盘）决定能否真实下单 |
| `odd_lot_sell_allowed` | EMTL `true`；妙想 `false` | **采纳**：零股卖出按此校验；妙想零股卖出直接拒绝，EMTL 按规则 |
| `cancel_is_async` | 两者均 `true` | **采纳**：撤单接口成功只表示请求已提交，必须轮询到终态；无幂等键，不盲目重发（见 `05`） |
| `order_reports_complete` | 妙想 `false` | **采纳**：妙想无逐笔成交/Cjbh，成交按委托行累计成交量/价覆盖更新；EMTL 按订单内 `Cjbh` 去重累加（`fills(order_id, trade_id)`） |
| 妙想请求特征 | 无会话、API Key 头；频率限制退避 2s→30s；查询有 2s TTL 缓存 | 开户时实际查询校验 Key；限频按退避暂停/降速该账户请求；Go 版无查询缓存、始终直查最新 |

## 迁移边界

- 只转换券商协议 / 账户 / 委托查询与回报层到 Go；**不搬** redshift-x 的交易任务引擎、T0、守卫开关、自动重挂等业务逻辑（pactum 自己的契约/状态机/执行规则见 `03` / `04` / `05`）。
- 不迁移 `emtl-rs` 的 HTTP 服务与 CLI；也不照搬其 `FileSerializer` 文件会话持久化（该文件含 `validate_key`、cookies、可选不可逆 `password_hash`，无明文口令）——pactum 券商会话只在内存；账号凭据按 `06` 使用 AES-256-GCM + 文件密钥环加密持久化（密钥与密文分离保管，不明文落盘）。
- 验证码 OCR 的技术实现已在 `docs/tech/10-ocr.md` 定稿（接口、solver 形态、错误分类、安全与测试；不把重型 OCR 依赖编入主二进制）。


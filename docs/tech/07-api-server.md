# API 服务实现（`internal/api`）

> 状态：已确认（2026-12-31，经团队审查修订）
>
> 经团队讨论按最佳实践定稿的选项：Go 1.22+ 标准库 `net/http` ServeMux；`internal/contract` 手写 schema 驱动严格解码（拒绝重复键、精确路径、区分大小写）；补 405/415/503 CALENDAR_UNAVAILABLE/504 REQUEST_TIMEOUT；readyz=状态加载+恢复任务已启动+DB+密钥环（不等待离线账户）；提交券商在同一账户锁内用独立 context（不继承请求取消），handler 全程等待后返回回执；登录 60s 独立超时；`/events` 独立限流桶；`GET /accounts` 只读不触发重登；读用例经 engine/account，api 仅用 store.CallerByAPIKeyHash 鉴权。

## 框架与路由

- **Go 1.22+ 标准库 `net/http`**：`ServeMux` 方法+路径模式（`GET /v1/contracts/{contract_id}`、`r.PathValue`）；不引入 chi/gin/echo；中间件为 `func(http.Handler) http.Handler`。
- 自写两处：JSON 404/405 兜底包装（405 响应带 `Allow` 头）与路由组注册辅助；`httptest` 直接测试。
- 强类型、禁 `any`/`map[string]any`；handler 只做「解析 → 调一个 engine/account 用例 → 映射响应/错误」；不写业务规则；依赖具体类型（`*engine.Engine`、`*account.Service`，以及仅用于鉴权的 `store.CallerByAPIKeyHash`），**不直接用 store 做业务查询**（列表/详情/委托/事件等读用例封装在 engine/account 并强制 caller 过滤）；不预建 handler 接口；handler 超过 ~60 行应把逻辑退回 engine/contract。
- 路径前缀 `/v1`；所有 JSON 字段 `snake_case`；时间输出固定 `+08:00` RFC3339；`limit_price` 由分→元 JSON number（整数运算格式化，禁 float）；空切片 `[]`、可空字段显式 `null`。

## 文件划分（单包 `internal/api`）

```
internal/api/
  server.go        # Server{cfg,mux,*http.Server,slog,clock}、New、Handler、Run/Shutdown
  routes.go        # 集中注册路由 + 中间件装配
  middleware.go    # recover、request-id、脱敏访问日志、IP 预限流、auth、调用方令牌桶、body 上限、Content-Type
  auth.go          # Bearer 解析、store.CallerByAPIKeyHash、常量时间复核、context 写 CallerID
  cursor.go        # ev_<uint64> 编解码（与 store 规则一致）
  errors.go        # APIError{Status,Code,Message,Details}（Details 为封闭强类型：FieldErrors/ConflictDetails 等，无 any/map）与 typed error → 07 错误码映射
  dto.go           # 响应 DTO（显式 json tag/转换：分↔元、时间 +08:00、pause_reason 派生、params 归一化）+ 纯映射；请求解析强类型直接复用 contract，不在 api 重复定义请求 schema
  handlers_accounts.go / handlers_contracts.go / handlers_signals.go / handlers_events.go / handlers_health.go
```

## 中间件顺序与请求限制

`recover → request-id → 访问日志（脱敏）→ 路由匹配（/healthz、/readyz 显式放行：免鉴权、免限流）→ 按 IP 预限流 → 鉴权 → 按路由选调用方限流桶（默认桶 / `/events` 事件桶 / 登录请求桶）→ body 上限 → 按路由声明 Content-Type 校验 → 严格解码 → 路由级超时 → handler`

- `recover`：捕获 panic 返回 `500 INTERNAL_ERROR`；仅记录 panic 类型/堆栈/request_id，不记 panic 值/请求体/头。
- **路由级豁免与超时**：`GET /healthz`、`GET /readyz` 免鉴权/免限流；`GET`/空体请求不要求 `Content-Type`；`pause/resume/terminate` 空体直接放行，不解析 JSON；仅带 JSON body 的 POST 校验 `Content-Type: application/json`。路由级超时：普通请求 15s、开户/登录 60s（HTTP WriteTimeout 90s 覆盖）、信号受理+提交 30s；context deadline 超时映射 `504 REQUEST_TIMEOUT`（券商调用超时仍映射 `503 BROKER_UNAVAILABLE`）。
- 访问日志：method、path（去/脱敏 query）、status、耗时、caller_id、request_id；不记 body/header；敏感键脱敏（同 06）。
- body 上限：`http.MaxBytesReader` 1 MiB（可配置）；超限用 `errors.As(*http.MaxBytesError)` 判定 → `413 PAYLOAD_TOO_LARGE`；`Content-Type` 仅对带 JSON body 的 POST 必须为 `application/json`（允许带 charset）否则 `415 UNSUPPORTED_MEDIA_TYPE`；405 带 `Allow`；HTTP Server 默认 `ReadHeaderTimeout 10s`/`ReadTimeout 15s`/`WriteTimeout 90s`/`IdleTimeout 60s`/header 64 KiB。
- 限流：IP 预限流仅在可信代理 CIDR 配置时解析 XFF；调用方令牌桶（默认 60/min burst 20）超限 `429 RATE_LIMITED` + `Retry-After`（向上取整秒）；`GET /events` 独立可配置桶（默认 600 req/min，按路由选桶）；登录接口每调用方登录请求桶；429 由限流中间件产生（登录失败冷却的 429 由 account typed error 经 api 映射，带 `Retry-After`）；健康端点免限流。
- 鉴权：只读 `Authorization: Bearer`；统一 401；context 写强类型 `contract.CallerID`；资源查询带 `caller_id` 条件，越权/不存在统一 404（含过滤器）。
- 不做 CORS/CSRF（M2M、Bearer 无 Cookie）。

## 严格 JSON 解码与错误映射

- **`internal/contract` 手写 schema 驱动严格解码**（不散落 handler、不做二次 decode、不用反射扫 struct tag）：
  - 用 `json.Decoder.Token()` 按每个 schema（公共信封、`params` 按 `(type,type_version)`、`price` 按 `mode`、`slippage` 按 `type`、信号）逐字段解析：**字段名区分大小写精确匹配**（不依赖 `encoding/json` 大小写不敏感）、拒绝未知字段、**同一对象内重复键**、请求中的 `null`（可选字段用省略；响应可空字段才输出 null）；
  - 顶层必须 JSON 对象（拒绝 `null`/数组/空 body）；拒绝尾随数据；限制嵌套深度/token 数（防滥用）；
  - 返回强类型结构体或 `[]FieldError{field,reason}`（路径精确如 `price.slippage.type`/`params.max_count`）；**一次解析同时完成结构/类型/必填/判别式校验**，不先解成 map/any、不二次解码、不把 validator 文案直接暴露（字段级业务校验可在强类型值上复用 validator/显式函数，统一转 FieldError）；
  - 可选字段在 schema 解码中用显式 presence 标记或指针（不用与 validator tag 冲突的 `Opt[T]`）；必填缺失/null 均 `VALIDATION_ERROR` + 路径。
- **错误映射**（`errors.Is/As` typed error，不靠文案）：
  - 400 `VALIDATION_ERROR`（`details.fields[{field,reason}]`）/ `INVALID_CURSOR`；
  - 401 `UNAUTHENTICATED`；405 `METHOD_NOT_ALLOWED`；413 `PAYLOAD_TOO_LARGE`；415 `UNSUPPORTED_MEDIA_TYPE`；
  - 404 `NOT_FOUND`（不存在与越权同文案）；
  - 409 `CONTRACT_ID_CONFLICT` / `DIRECTION_CONFLICT`（`details` 带冲突方向+现有 contract_id）/ `ACCOUNT_CONFLICT` / `INVALID_CONTRACT_STATE` / `RESUME_BLOCKED`；
  - 422 `ACCOUNT_LOGIN_FAILED`；429 `RATE_LIMITED` + `Retry-After`；
  - 503 `BROKER_UNAVAILABLE` / `CALENDAR_UNAVAILABLE`；500 `INTERNAL_ERROR`；504 `REQUEST_TIMEOUT`（路由级请求 context 超时）；
  - `APIError.Details` 为封闭强类型（`FieldErrors`/`ConflictDetails` 等），无 `any`/`map`。
  - 固定安全文案：404 `"not found"`、401 `"unauthenticated"`、422 `"account login failed"`、429 `"rate limited"`、503 对应固定文案、500 `"internal error"`；永不回显 SQL/券商原文/凭据。
- **HTTP 错误 vs 领域回执**：信号处理结果（accepted/rejected/queued/duplicate）一律 200 + 回执（含 `ACCOUNT_OFFLINE`/`BROKER_UNAVAILABLE`/`CALENDAR_UNAVAILABLE` 等 `reason_code`）；HTTP 503 只用于非回执路径（开户、resume 复查）。`contract.ReasonCode` 只增不改，出现在回执/事件 `data`。
- 请求超时：普通 handler context 超时约 10–15s；登录/开户独立 60s 上限（HTTP WriteTimeout 90s 覆盖）；请求 ctx 取消不产生半状态（事务回滚/未受理）；**受理后的券商提交与请求 ctx 解耦**。

## 端点与用例映射

| 端点 | 请求 → 响应 | 状态码 | 调用/要点 |
|---|---|---|---|
| `POST /v1/accounts` | `{broker_type, client_account_id, credentials}` → Account | 201 新 / 200 重开 / 400 / 409 / 422 / 429 / 503 | api 严格解码 → account：在**身份锁** `(broker_type, identity_fingerprint)` 内完成（防首次开户并发 1062）：指纹查重（跨 caller 同身份/同 caller 别名占用→409，**仅冲突时不调用券商**）→ 同 caller 同身份重开仍须 Login 校验凭据（计入登录预算）→ `store.UpsertAccountSecret`（accounts+secrets+audit 同事务）→ 原子替换内存会话；认证失败 422、网络/超时/OCR 未配置或 solver 暂态不可用 503（不建账户、不替换旧会话）、冷却/限流 429 |
| `GET /v1/accounts/{account_key}` | → Account（account_key, broker_type, client_account_id, status, created_at, updated_at） | 200/404 | 只读：account 用例 + DB 状态（online/offline）；**不触发券商调用/重登**；不返回 offline_reason |
| `POST /v1/contracts` | 契约实例（不含 `type_version`）→ Contract | 201/200/400/404/409/503 | 判定顺序固定：`contract` 严格解码/校验/归一/指纹（`.BJ`/不合法 symbol → 400 `VALIDATION_ERROR` 字段错误）→ engine 校验 `account_key` 归属（404）→ **幂等查重**（同指纹 200 原契约/不同 409 `CONTRACT_ID_CONFLICT`；先于日历/方向检查）→ 日历 fail-closed（缺失/刷新失败→503 `CALENDAR_UNAVAILABLE`）→ 方向冲突 409 `DIRECTION_CONFLICT` → `store.CreateContract` 事务插 contracts+directions+event+audit（并发 1062 回滚回读）→ 201 |
| `GET /v1/contracts` | `status,client_contract_id,account_key,symbol,limit,cursor` → `{items,next_cursor}` | 200/400 | `store.ListContracts` keyset 倒序；`limit` 默认 50/最大 200，非法或超限→400；`next_cursor` 仅还有更多时出现 |
| `GET /v1/contracts/{id}` | → Contract | 200/404 | caller 隔离 |
| `GET /v1/contracts/{id}/orders` | → `{items:[Order]}` seq 升序 | 200/404 | 先校验契约归属→`store.ListOrders` |
| `POST /v1/contracts/{id}/signals` | `{signal_id,kind,occurred_at,expires_at?}` → 回执 | 200（含 rejected/queued；重复返回原回执）/400/404 | 判定顺序：严格解码/校验 body（400）→ 路径契约归属（404）→ `(caller,signal_id)` 去重（已存在→返回原回执 200，**不是 result 值**）→ engine.AcceptSignal：事务外校验/账户锁内券商 Snapshot+Orders→pricing→受理/入队事务（decider）；受理后**仍在同一账户锁内**用独立 context（`context.WithoutCancel`+提交超时默认 20s）执行 StartSubmit→Submit→结果事务；handler 等待后返回受理回执（accepted 仅表示已受理并创建委托；提交结果看 `order.*` 事件/委托查询） |
| `POST /v1/contracts/{id}/pause`、`resume`、`terminate` | 空体（可省略 Content-Type/body） → Contract | 200/404/409/503 | engine.ControlContract→`store.ControlContract(decider)`；pause 已 paused / resume 已 active、terminate 已 terminated 幂等 200；终态非法→409；resume 先账户锁内复查 unknown（未决→`409 RESUME_BLOCKED`），券商不可用→503 契约不变；控制以契约状态事务为准，在途撤单异步/失败按 04/05 扫描收敛 |
| `GET /v1/events` | `after,limit,contract_id,account_key` → `{items,next_cursor}` | 200/400/404 | 游标规则见 05：`after` 为 `ev_<uint64>`（输出至少 6 位零填充；解析接受前导零，非数字/负/溢出/空→400 `INVALID_CURSOR`）；无 `after` 返回空 items+当前最新游标；无新事件/过滤无匹配原样返回游标；`limit` 默认 100/最大 500，非法或超限→400；未知 query 参数→400；格式校验→归属校验（越权 404）→ 查询；事件 `data` 由 `contract` 强类型定义（如 `order.*` 带 `order_id/status/broker_order_id`，拒绝带 `reason_code`，`contract.*` 带 `type_version`） |
| `GET /healthz` | → 200 | 200 | 进程存活；无鉴权、无敏感信息 |
| `GET /readyz` | → 200/503 | 200/503 | **状态已加载 + 恢复任务已启动 + DB 健康（后台周期探测缓存结果，非每请求重查）+ 密钥环有效**（不等离线账户登录重试完成；登录/核对后台重试）；账户 offline/日历缺失不使 readyz=false；未就绪 503 固定文案；免鉴权/免限流，仅内网/经反代 deny 暴露 |

- 控制/查询所有路径先做 caller 归属校验（带 `caller_id` 条件，越权=404）。
- 契约响应字段与 07 示例一一对应：`pause_reason` 由 `paused_by_user`+存在 unknown 委托派生；`type_version` 只读输出；`params` 归一化；金额/时间序列化遵循约定。

## 幂等/冲突与并发

- 创建契约判定顺序固定：解码校验(400) → account_key 归属(404) → 幂等（同指纹 200/不同 409）→ 方向冲突 409 → 201；并发 1062 回滚回读；终态/重启后同 `client_contract_id` 仍可重放原契约。
- 信号重复：`(caller, signal_id)` 已存在→返回 DB 原回执（含原拒绝原因/queued/order_id）；被拒也占 id；并发 1062 回滚回读。
- **请求 ctx 与提交解耦（同一账户锁内）**：信号 handler 在账户锁内完成校验→受理事务→StartSubmit→Submit→结果事务；券商提交使用 `context.WithoutCancel` + 提交超时（默认 20s），客户端断开/HTTP 超时不会取消提交或把它变成 `Transport,MaybeSent=true`；校验到提交全程持同一账户锁，不存在锁空窗；未发出的 `pending_submit` 由扫描回收 `canceled`（设计 04 已补转移）。若提交超时/断连 → 结果事务按 `unknown`+`paused`；若进程崩溃由启动核对恢复。
- 开户登录：独立 60s context 上限（HTTP WriteTimeout 90s）；超时/网络/OCR 配置错误返回 503，不建账户；写库失败不替换会话；并发重开同账户由 account 锁/指纹查重串行；同请求重试幂等语义（同身份重开返回原 account_key）。
- 锁/超时沿用 04/05：账户锁→callers→contracts→orders/signals；DB 事务 ctx 10s > lock wait 5s；DB 重试不重发券商请求。

## 服务生命周期

- 启动：校验配置/密钥环/DB → 装配依赖 → 加载状态/启动恢复任务（账户置 offline、自动登录与核对在后台重试；**按账户 gating**：未完成在途核对的账户不参与出队/到期/日终扫描；`08` 顺序）→ 启动 clock 调度 worker → 监听（默认回环）；`/readyz` 在状态加载+恢复任务启动前 503（不等待离线账户登录重试）。
- 关闭：SIGINT/SIGTERM → readyz 置 false（停止接单）→ `srv.Shutdown`（默认 120s，大于登录 60s/WriteTimeout 90s）排空在途请求 → 取消后台 worker context 并等待退出 → **最后关 DB**；超时后 `srv.Close()`、等待 in-flight handler 到独立 deadline 或强制进程退出（不提前关 DB 避免写库竞态）；提交中的请求不因关闭取消而丢失（独立 context 完成或按 unknown+启动核对）；二次信号强制退出；`api.Run(ctx)` 由 `cmd` 统一管理信号。
- 事件轮询与限流：`GET /events` 独立桶（可配置），默认允许高频轮询；客户端按 `Retry-After` 退避；不做长轮询（第一版）。
- 请求日志/审计/脱敏沿用 06；API 只做 handler 边界，不直连 broker/market。

## 测试策略

- `httptest` + 真实 handler + 真 MySQL 测试库 + `broker/fake`/`market/fake`/假 Clock：端点契约表驱动（DTO 字段、null、`+08:00`、元/分精度、空数组 `[]`）；错误码/安全文案快照；幂等并发（双连接同 client_contract_id/signal_id/方向占用；**双契约同账户并发校验-提交无锁空窗**）；游标边界/无 after 无竞态/未知 query 400/越权过滤 404；限流/登录预算/429 `Retry-After`（向上取整）/events 独立桶/登录桶/429 来源；healthz/readyz 免鉴权与路由级超时豁免；开户 201/200/409/422/429/503 及**并发首次开户同身份串行**；信号 200 领域回执（含 rejected/queued，重复非 result 值）/无 409；controls 空体不带 Content-Type、200/409/503；慢 fake broker 提交超时/请求取消不中断提交（WithoutCancel）→ unknown+100 事件/订单查询可读；readyz 在离线账户重试时不阻塞、优雅关闭在途请求/DB 最后关闭；canary 哨兵断言响应/日志/审计无凭据/Authorization/密文；`-race`。
- 严格 JSON：顶层非对象、未知字段（顶层/嵌套判别式）、字段名大小写错误、类型不符、null/缺失、重复键（仅同对象）、尾随数据、深度/token 上限、空体、>1MiB→413、非 JSON Content-Type→415、405 Allow；`FuzzDecodeStrict`（重复键/深嵌套/大数/不 panic/错误含路径）。

## Gate P 只读路由（2027-01 增补）

- 新增路由：`GET /v1/accounts/{account_key}/snapshot|orders|trades|stats`，handler 与 DTO 在 `internal/api/gatep.go`，业务编排与 FIFO 统计在 `internal/portfolio`。
- 只读不触发登录：`account.BrokerForRead` 仅使用当前在线会话，离线返回 `AccountOfflineError`（映射 503），不会调用 `Login` 或消耗登录预算；只读调用不持账户锁以免阻塞盯单与下单。并发安全由适配器保证：EMTL client 内部锁保护会话状态，妙想 Adapter 用互斥锁串行化公开方法（含缓存/委托码表/限频状态）。
- 快照按账户内存缓存 3 秒（`portfolio.Service` 使用注入时钟），委托/成交/统计每次实时查询；订单关联 `pctm_orders.broker_order_id`/`broker_order_no+date` 归属 `contract_id`（外部委托为 null）。
- 错误映射新增：`CAPABILITY_UNSUPPORTED`(501)、`BROKER_DATA_INCOMPLETE`(503)、`portfolio.ErrCalendarUnavailable`→`CALENDAR_UNAVAILABLE`(503)；游标复用 `store.ErrInvalidCursor`→400。
- 路由沿用默认 15s 超时；统计接口受 `range`（1–500 或 all）与交易日历约束，历史窗口由适配器递归补齐并受最大请求数保护。
- 测试：`internal/portfolio/stats_test.go`（FIFO/区间/回撤/费用缺失）、`service_test.go`（关联与游标）、`internal/api/gatep_integration_test.go`（真实 MySQL + fake broker 全流程、缓存、分页、越权、校验、妙想 501）。

# 对外接口（HTTP + JSON）

> 状态：已确认（2026-12-30）

## 约定

- Base path：`/v1`；JSON 请求/响应，`Content-Type: application/json`；字段名 `snake_case`。
- 鉴权：`Authorization: Bearer <api_key>`；每个调用方一个 API Key。资源按调用方隔离——所有列表、详情、事件查询只返回当前调用方拥有的账户/契约/事件；过滤参数（`account_key`、`contract_id` 等）不能越权，传入不属于自己的值返回 404 `NOT_FOUND`。同一调用方名下的多个账户归该调用方所有。
- 时间：RFC3339 带时区；金额口径遵循 `03`（`quantity.amount` 为分，`price.slippage.amount_cents` 为分，`limit_price` 为元、最多 2 位小数）；ID 均为不透明字符串。
- 严格 JSON：拒绝未知字段、重复键、类型不符、缺必填、请求中的 `null`（字段名区分大小写精确匹配；同 `03` 校验规则）。
- 运维端点（无鉴权、无敏感信息）：`GET /healthz` 进程存活；`GET /readyz` 就绪（启动状态加载+DB+密钥环；账户 offline/日历缺失不使 readyz=false）。
- 成功响应：直接返回数据对象（列表接口用 `{ "items": [...], "next_cursor": "..." }`，`next_cursor` 仅出现在分页/事件流）。
- 错误响应：

```json
{
  "error": {
    "code": "VALIDATION_ERROR",
    "message": "contract validation failed",
    "details": {
      "fields": [
        { "field": "price.limit_price", "reason": "must be > 0" }
      ]
    }
  }
}
```

## 账户

### `POST /v1/accounts` 开户 / 重开（含登录）

请求：

```json
{
  "broker_type": "emtl",
  "client_account_id": "my-account-1",
  "credentials": { "username": "xxx", "password": "***" }
}
```

`broker_type`：`emtl` | `miaoxiang`；妙想 `credentials` 为 `{ "api_key": "***" }`。

响应：`201`（新账户）/ `200`（重开，同调用方同账户身份返回原 `account_key`）——Account 对象：

```json
{
  "account_key": "acc_xxx",
  "broker_type": "emtl",
  "client_account_id": "my-account-1",
  "status": "online",
  "created_at": "2026-12-30T09:00:00+08:00",
  "updated_at": "2026-12-30T09:00:00+08:00"
}
```

`status`：`online` | `offline`。登录失败返回 `422 ACCOUNT_LOGIN_FAILED`，不创建账户；账号身份/别名冲突返回 `409 ACCOUNT_CONFLICT`。

### `GET /v1/accounts/{account_key}` 查询账户状态

返回 Account 对象；不存在/不属于调用方 → `404 NOT_FOUND`。

## 契约

### `POST /v1/contracts` 创建契约

请求体 = `03` 的契约实例：公共字段（`client_contract_id`、`type`、`account_key`、`symbol`、`quantity`、`valid_until`、`price`、`cancel_after_seconds`）+ 类型专属 `params` 对象（`repeat_*`：`max_count`、`daily_max_count`、`max_days`、`inflight_policy`；`buy`/`sell` 无 `params` 或 `{}`）。请求不传 `type_version`（由服务固定当前版本）。

- `201`：新创建 → Contract 对象。
- `200`：幂等重放（`client_contract_id` 同内容指纹）→ 同一 Contract 对象（不重新落库、不重新占用方向）。
- `409 CONTRACT_ID_CONFLICT`：同 `client_contract_id` 但内容指纹不同。
- `409 DIRECTION_CONFLICT`：同账户 + 同标的方向集合与现有 `active`/`paused` 契约重叠；`error.details` 带冲突方向与现有 `contract_id`。
- `404 NOT_FOUND`：`account_key` 不存在或不属于调用方。
- 校验失败 `400 VALIDATION_ERROR`。

Contract 对象：创建时提交的已归一契约参数 + 服务字段：

```json
{
  "contract_id": "ctr_xxx",
  "client_contract_id": "ct_001",
  "type": "repeat_sell",
  "type_version": 1,
  "account_key": "acc_xxx",
  "symbol": "600519.SH",
  "status": "active",
  "pause_reason": null,
  "valid_until": "2026-12-30T15:00:00+08:00",
  "quantity": { "unit": "shares", "value": 100 },
  "price": { "mode": "opponent", "slippage": { "type": "bps", "value": 10 } },
  "params": {
    "max_count": 3,
    "daily_max_count": 1,
    "max_days": 3,
    "inflight_policy": "reject"
  },
  "cancel_after_seconds": 30,
  "created_at": "2026-12-30T09:00:00+08:00",
  "updated_at": "2026-12-30T09:00:00+08:00",
  "ended_at": null
}
```

`type_version`：服务在创建时固定的契约类型版本（旧版冻结、请求不传，见 `03`）；`params`：归一化后的类型专属参数（基础契约为 `{}`）；`status`：`active` / `paused` / `completed` / `expired` / `terminated`（见 `04`）；`pause_reason`：非 `paused` 时 `null`，`paused` 时为 `user` / `unknown` / `both`（由 `paused_by_user` 与是否存在 `unknown` 委托派生）；`ended_at` 进入终态时写入。

### `GET /v1/contracts` 契约列表

可选查询参数：`status`、`client_contract_id`、`account_key`、`symbol`、`limit`（默认 50，最大 200）、`cursor`。返回 `{ "items": [Contract...], "next_cursor": "..." }`；仅返回当前调用方的契约。

### `GET /v1/contracts/{contract_id}` 契约详情

返回 Contract 对象；不存在/非本调用方 → `404 NOT_FOUND`。

### `GET /v1/contracts/{contract_id}/orders` 委托列表

返回 `{ "items": [Order...] }`（按 `seq` 升序）。Order 对象：

```json
{
  "order_id": "ord_xxx",
  "contract_id": "ctr_xxx",
  "seq": 1,
  "symbol": "600519.SH",
  "side": "sell",
  "qty": 100,
  "limit_price": 1680.5,
  "status": "submitted",
  "filled_qty": 0,
  "broker_order_id": null,
  "reject_reason": null,
  "created_at": "2026-12-30T10:15:00+08:00",
  "submitted_at": "2026-12-30T10:15:00+08:00",
  "updated_at": "2026-12-30T10:15:00+08:00"
}
```

`status`：`pending_submit` / `submitted` / `partially_filled` / `filled` / `canceled` / `rejected` / `unknown`（见 `04`）；`broker_order_id` 未绑定时为 `null`。

## 信号

### `POST /v1/contracts/{contract_id}/signals` 发送信号

请求：

```json
{
  "signal_id": "sig-001",
  "kind": "sell",
  "occurred_at": "2026-12-30T10:15:00+08:00",
  "expires_at": "2026-12-30T14:00:00+08:00"
}
```

`kind`：`buy` | `sell`（须匹配契约当前可接受方向/期望腿）；`expires_at` 可选。

**领域处理结果一律 HTTP 200 + 回执**（包括拒绝、排队、重复）：

```json
{ "signal_id": "sig-001", "contract_id": "ctr_xxx", "result": "accepted", "order_id": "ord_xxx" }
```

```json
{ "signal_id": "sig-002", "contract_id": "ctr_xxx", "result": "rejected", "reason_code": "NON_TRADING_TIME", "reason": "non-trading time" }
```

```json
{ "signal_id": "sig-003", "contract_id": "ctr_xxx", "result": "queued", "expires_at": "2026-12-30T14:00:00+08:00" }
```

- `result`：`accepted`（已扣次数并创建委托，带 `order_id`）/ `rejected`（带 `reason_code` + `reason`）/ `queued`（`repeat_*` 且 `inflight_policy=queue`，带 `expires_at`）。
- 重复 `signal_id`（同调用方）：返回**原回执**（同样的 `result` / 原因 / `order_id`），不重复执行；重试须换新 `signal_id`。
- 请求体格式/字段错误 → `400 VALIDATION_ERROR`；契约不存在/非本调用方 → `404 NOT_FOUND`。
- `reason_code` 枚举（只增不改）：`CONTRACT_NOT_ACTIVE`、`DIRECTION_MISMATCH`、`NON_TRADING_TIME`、`CALENDAR_UNAVAILABLE`、`ACCOUNT_OFFLINE`、`BROKER_UNAVAILABLE`、`QUOTE_UNAVAILABLE`、`SUSPENDED`、`LIMIT_UP_NO_CHASE`、`LIMIT_DOWN_NO_SELL`、`PRICE_OUT_OF_LIMIT`、`UNSUPPORTED_TICK_SIZE`、`UNSUPPORTED_SYMBOL`、`INVALID_QUANTITY`、`INSUFFICIENT_FUNDS`、`INSUFFICIENT_SELLABLE`、`ORDER_CONFLICT`、`INFLIGHT_EXISTS`、`DAILY_LIMIT_REACHED`、`QUOTA_EXHAUSTED`。

## 契约控制

- `POST /v1/contracts/{contract_id}/pause` → `200` + Contract 对象（空体请求可省略 Content-Type）（`active → paused`；已 `paused` 幂等返回 200）。
- `POST /v1/contracts/{contract_id}/resume` → `200` + Contract 对象（按 `04` 复查后推进）；若因 `unknown` 仍无法判定 → `409 RESUME_BLOCKED`（契约保持 `paused`）；券商不可用 → `503 BROKER_UNAVAILABLE`（契约不变）。
- `POST /v1/contracts/{contract_id}/terminate` → `200` + Contract 对象（`terminated` 幂等返回 200）。
- 对终态契约做 pause/resume，或对 `completed`/`expired` 做 terminate → `409 INVALID_CONTRACT_STATE`。

## 事件轮询

### `GET /v1/events` 调用方级事件流

查询参数：`after`（游标，可选；缺省从当前最新位置之后开始，不重放历史）、`limit`（默认 100，最大 500）、`contract_id`（可选过滤）、`account_key`（可选过滤；只能是当前调用方的账户，否则 404 `NOT_FOUND`）。

响应：

```json
{
  "items": [
    {
      "cursor": "ev_000123",
      "type": "order.filled",
      "occurred_at": "2026-12-30T10:16:00+08:00",
      "account_key": "acc_xxx",
      "contract_id": "ctr_xxx",
      "data": { "order_id": "ord_xxx", "status": "filled", "filled_qty": 100 }
    }
  ],
  "next_cursor": "ev_000123"
}
```

- 事件按调用方内单调顺序返回；`next_cursor` 作为下一次 `after`；无新事件时 `items` 为空、`next_cursor` 原样返回（若无 `after` 则返回当前最新游标）。
- `type` 为 `04` 的事件清单（`contract.*` / `signal.*` / `order.*`）；`account_key` / `contract_id` 均属于当前调用方；`data` 带与该事件相关的 `signal_id` / `order_id` / `status` / 原因等字段（`contract.*` 事件含 `type_version`）。
- 事件游标是调用方级单调序列；带 `contract_id` / `account_key` 过滤时只返回匹配事件，`next_cursor` 指向最后一条返回事件的游标（无匹配时原样返回 `after`）。
- 游标无效 → `400 INVALID_CURSOR`。

## 错误码

| HTTP | code | 场景 |
|---|---|---|
| 400 | `VALIDATION_ERROR` | 请求体/参数严格校验失败；`details.fields` 给出字段路径与原因 |
| 400 | `INVALID_CURSOR` | 事件/列表游标无效 |
| 401 | `UNAUTHENTICATED` | 缺少或无效 API Key |
| 405 | `METHOD_NOT_ALLOWED` | 路径存在但方法不支持（响应带 `Allow`） |
| 413 | `PAYLOAD_TOO_LARGE` | 请求体超过配置上限 |
| 415 | `UNSUPPORTED_MEDIA_TYPE` | `Content-Type` 非 `application/json` |
| 404 | `NOT_FOUND` | 资源不存在或不属于当前调用方（账户/契约/订单） |
| 409 | `CONTRACT_ID_CONFLICT` | 同 `client_contract_id` 但内容指纹不同 |
| 409 | `DIRECTION_CONFLICT` | 创建契约方向集合重叠（`details`：冲突方向、现有 `contract_id`） |
| 409 | `ACCOUNT_CONFLICT` | 账户身份/别名冲突（同别名不同身份或跨调用方同账户） |
| 409 | `INVALID_CONTRACT_STATE` | 契约控制操作在非法状态 |
| 409 | `RESUME_BLOCKED` | 恢复时 `unknown` 仍无法判定 |
| 422 | `ACCOUNT_LOGIN_FAILED` | 券商登录 / 妙想 API Key 校验失败 |
| 429 | `RATE_LIMITED` | 调用方/登录限流（响应带 `Retry-After`） |
| 503 | `BROKER_UNAVAILABLE` | 券商/上游不可用或超时（登录、查询等） |
| 503 | `CALENDAR_UNAVAILABLE` | 创建契约时交易日历缺失/刷新失败（fail-closed） |
| 500 | `INTERNAL_ERROR` | 服务内部错误 |
| 504 | `REQUEST_TIMEOUT` | 请求处理超过路由级超时（普通请求约 15s；开户/登录 60s） |

> 信号领域结果（拒绝/排队/重复）不走错误码，按上文 `200 + 回执` 处理。

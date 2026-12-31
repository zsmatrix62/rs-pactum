# 验证码 OCR 实现

> 状态：已确认（2026-12-31，经团队讨论定稿）
>
> 结论：采用**部署方提供的独立 OCR sidecar**（首选 Unix socket，回环/HTTPS HTTP 可选），`pactum` 只编译轻量 HTTP 客户端，不内嵌 ONNX/模型/CGO，不提供任意命令/脚本 solver；接口 `CaptchaSolver` 不变。solver 仅 EMTL 登录使用；未配置走 `config_error`，运行中不可用走 `solver_unavailable` 暂态退避，均不计券商登录预算；只有真实提交到券商的登录尝试才计入预算/硬锁。

## 实现形态与协议

- **第一版形态：独立 OCR sidecar**，由部署方以独立进程/容器/systemd 单元运行，独立发布/重启/限流；`pactum` 不新增 Go OCR 依赖、不编入模型/ONNX、不引入 CGO。
- 参考部署实现：`ddddocr`（旧分类模型）+ ONNX Runtime 常驻进程，**串行推理**（模型实例非并发安全）；参考实现不属于 `pactum` 仓库依赖，版本/镜像/模型哈希与许可证随 sidecar 发布清单记录并扫描漏洞；sidecar 以非 root、只读根文件系统、资源受限、默认无出网运行。
- **sidecar 协议**（HTTP/1.1，可走 Unix socket 或 HTTP）：
  - `POST /v1/solve`，请求体为原始验证码图片字节，`Content-Type: image/png` 或 `image/jpeg`；成功响应 `200` + JSON `{"code":"<识别串>"}`。
  - `GET /healthz` → `200`（存活）；不返回版本/模型/图片/识别码。
  - 非 2xx、连接失败、超时、响应非 JSON/缺字段 → 基础设施错误（`CaptchaUnavailable`）；HTTP 200 但 `code` 为空/空白/非法字符/超长 → 无效输出（按环换图处理，不提交券商）。
- **不提供**可配置的任意命令、脚本、shell 或运行时从网络下载模型的模式；传输/地址来自只读配置，不来自 API/用户输入。

## 接口、错误与配置

- **`CaptchaSolver` 不变**（`internal/broker/emtl`）：`Solve(ctx context.Context, image []byte) (string, error)`；保留 `FixedCodeSolver`（测试/固定码）与 `UnavailableSolver`。sidecar 客户端实现返回哨兵错误：`ErrUnavailable`（未配置/明确不可用，仅 `UnavailableSolver`）与 `ErrTransient`（超时/网络/协议/非 2xx/熔断）。
- EMTL 适配器映射：`ErrUnavailable` → `InvalidInput`；`ErrTransient`/熔断/基础设施错误，或 **0 次真实提交**下无效输出耗尽换图上限 → `CaptchaUnavailable`（`MaybeSent:false`，`LoginAttempts=已实际提交次数`，通常 0）；已有真实提交后剩余周期耗尽或券商返回 `LoginFailed`/`Captcha` → `CaptchaFailed` + `LoginAttempts`（按实际提交次数）。
- `ocr` 配置（全局一份，仅 EMTL 读取；妙想不读取；**不热加载**，改配置需重启）：

| 配置项 | 默认/规则 |
|---|---|
| `ocr.mode` | `off`（默认）| `unix` | `http`；`off` 等价未配置（EMTL 登录 `config_error`） |
| `ocr.socket` | `unix` 必填，默认 `/run/pactum-ocr/ocr.sock`；目录 0750、socket 0600、属主为运行用户（同用户 `pactum`；跨用户需 `SO_PEERCRED` 校验且不推荐） |
| `ocr.url` | `http` 必填；仅允许回环 `http://127.0.0.1`/`[::1]` 或 `https://`（TLS1.2+ 校验证书，禁重定向）；远程 HTTPS 需 `token_file` |
| `ocr.timeout` | 单次 solve 默认 `3s`（1s–5s）；受登录总超时 60s 约束 |
| `ocr.token_file` | 可选/远程 HTTPS 必填；0600 普通文件、拒绝符号链接；内容作为 `Authorization: Bearer` 发送；不写日志 |
| `ocr.max_inflight` | 默认 2（1–4）；另有界队列默认 8，队满立即 `CaptchaUnavailable` |

- `pactum config check`：离线校验 `mode`/互斥字段/超时上下界/socket 目录或 URL 形式/token 文件权限；`--online` 可选探测 `/healthz` 仅报告告警，**不阻塞启动**（避免 sidecar 启动顺序耦合）。未配置/不可用允许进程启动：EMTL 账户走 `config_error` 或 `solver_unavailable`，妙想和其他账户不受影响，`/readyz` 不因 OCR 失败变 false。

## 登录流程、图片与错误分类

- **次数口径**：只有实际发往券商的登录 POST（`/Login/AuthenticationSec`）才计入登录失败预算与持久化硬锁；`LoginAttempts` 由适配器按实际提交次数回报。空/无效 OCR 输出在提交前拦截，**不产生真实尝试、不计预算**，只消耗本次登录的换图周期。图片下载失败/超时为券商传输错误（`Transport`，不计登录预算）。
- 每次登录最多 **8 个验证码换图周期**（默认间隔 300ms，可配置注入）；每周期：下载验证码图（大小/格式校验）→ solver → 若有效则提交券商（实际提交次数受 `LoginRequest.MaxAttempts` 限制）→ 失败换图。登录总 deadline 60s；每周期开始前检查 ctx 剩余时间，不足即停止。
- **预算截断**：`account` 在调用 `LoginRequest` 时传入 `MaxAttempts`：
  - 自动登录/重登：`min(8, M - 已累计失败尝试数, N - (已累计失败尝试数 mod N))`（`mod` 结果为 0 时取 N；至少 1；已达 M/硬锁则跳过自动登录）。因此单次 Login 不会跨过 N 冷却边界或 M 硬上限。
  - 下游显式重开（同调用方/身份/凭据，仍受冷却与限流）：允许尝试，`MaxAttempts = min(8, N)`；成功清零计数与硬锁，失败保持/更新硬锁；仍受冷却 429。
  - 默认 N=5、M=20：自动登录每批最多 5 次后冷却，累计 20 次写 `login_locked_at`。
- 图片输入（不可信）：仅 PNG/JPEG（校验魔数并用 `image.DecodeConfig`）；字节上限 **1 MiB**（`io.LimitReader`），像素上限 **2000×2000**；拒绝 GIF/SVG/WebP/动画/畸形/超限；不写盘、不入日志/审计/事件。
- 输出校验：`TrimSpace` 后必须非空、仅 ASCII 字母数字、长度 4–6（匹配当前 EMTL 验证码规格）；不匹配按无效输出处理。**不记录识别码、图片或 solver 原始响应**。

| 情形 | 是否提交券商 | 适配器/账户结果 | 计预算 | 自动重试 |
|---|---|---|---|---|
| `ocr.mode=off` / `UnavailableSolver` | 否 | `InvalidInput` → `config_error` 离线 | 否 | 否（配置 solver 后重启/重开） |
| sidecar 连接失败/超时/5xx/协议错/队满/熔断 | 否（或中止本周期） | `CaptchaUnavailable` → 离线 `solver_unavailable`；此前已实际提交的 POST 次数照常回报 | **仅已提交 POST 次数计入，未提交不计** | 是，账户退避 1m→15m（不涉 `config_error`） |
| 识别码空/非法/超长；图片无效/过大/解码失败 | 否 | 换图继续（计入 8 周期）；**连续 3 次无效输出**或 0 次提交耗尽周期 → `CaptchaUnavailable` | 否 | 退避重试（solver 可能故障） |
| 识别码有效但错误 / 密码错误（真实 POST） | 是 | `LoginFailed`/`Captcha` → `CaptchaFailed`；对外 422 `ACCOUNT_LOGIN_FAILED`（冷却时 429） | **是，每 POST 计 1** | 周期内换图受 `MaxAttempts`/8 限制；跨 Login 由预算/冷却/硬锁制约 |
| 部分提交失败后剩余周期全部无效输出 | 已有提交 | `CaptchaFailed`，`LoginAttempts`=实际提交次数 | 按实际提交次数 | 按失败预算 |

- **熔断**：进程级 solver 健康（5 次连续基础设施故障 / 60s 或成功率 <50% → open 30s → half-open 单探针）；open 时直接 `CaptchaUnavailable`，不阻塞其他账户/妙想/启动/readyz，退避自动重试；成功后恢复。
- **重启**：`login_locked_at` 非空仍跳过自动登录；`config_error`/`solver_unavailable` 不写持久化硬锁，重启后按当前配置重新评估；solver 恢复后账户按退避自动登录，仍受预算/硬锁约束。

## 安全

- Unix socket 仅同运行用户、目录 0750/socket 0600；HTTP 回环默认无跨网暴露；远程必须 HTTPS（TLS1.2+ 校验证书、禁重定向）+ Bearer token 文件（0600）；`pactum` 出网白名单仅加入 sidecar 地址（09）。
- 验证码图视为恶意输入：大小/尺寸/格式/解码错误均安全失败；solver 自身隔离（非 root/只读/资源限制/无出网），不得因异常输入崩溃或泄漏堆栈到 API 响应；`pactum` 不解析像素。
- 不落盘、不缓存、不记录验证码图/识别码/solver 原文；日志只记枚举结果与耗时。Go 无法保证内存清零，只保证不持久化/不写日志。
- 供应链：sidecar 镜像/模型/ONNX Runtime pin digest/哈希，许可证清单记录；`pactum` 主仓依赖不变（`go mod verify`/`govulncheck` 保持）；不把真实验证码语料入库。

## 观测、告警与测试

- 日志字段（`component=ocr`）：`account_key`、`outcome`（ok/empty/invalid/timeout/unavailable/rate_limited/oversize）、`latency_ms`、`attempt_index`、`breaker_state`、`error_class`；**禁止** code、image、原始响应文本、凭据。
- 告警：`config_error` 出现、solver 连续失败/熔断 open >1m、solver p95 >2s 持续 5m、登录失败/硬锁突增；指标先通过日志/SQL/探针观测，不新增 `/metrics` 端点（09）。
- 测试（假 solver，CI 不接真实 OCR）：
  - 单元：固定码正常；空/空白/非法字符/超长输出；`ErrTransient`/超时/挂起/连接拒绝/5xx/畸形 JSON/队满；图片超 1MiB/非 PNG-JPEG/超大尺寸；ctx 取消。
  - 预算/硬锁：无效输出不产生 POST、`LoginAttempts=0`、不写 `login_failed_attempts`；真实 POST 按次数累加；`MaxAttempts` 截断不跨 N/M；连续 3 次无效输出中止；solver 恢复后自动重登录；`solver_unavailable` 不置硬锁；妙想不受影响；熔断半开恢复；日志/错误/审计 canary 不含验证码图/识别码。
  - 真实 OCR 引擎仅可选 nightly/人工验收：准确率（如首图命中率、p95 延迟）**只作非阻塞观察**，不作为 CI 门禁；样本用私有合成/本地数据，不入库。模拟盘 e2e 仅覆盖妙想，不接 EMTL；EMTL 全程 fake/sidecar 协议测试。
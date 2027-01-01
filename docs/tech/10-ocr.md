# 验证码 OCR 实现

> 状态：已确认（2027-01-01 修订；原 sidecar 方案作废）
>
> 结论：OCR 为**进程内 Go 实现**，模型与推理嵌入 `pactum`，不使用 sidecar、不依赖 Python/ONNX Runtime/外部进程；`CaptchaSolver` 接口保持不变。后续扩展（模型升级、字符集调整）也只扩展 Go 实现，并继续遵守同一 `CaptchaSolver` 适配器约定。EMTL 登录/重试/识别码提交逻辑以 `emtl-rs` 为准（见 `02-broker-emtl.md`）。solver 仅 EMTL 登录使用；未配置走 `config_error`，运行中不可用走 `solver_unavailable` 暂态退避，均不计券商登录预算；只有真实提交到券商的登录尝试才计入预算/硬锁。

## 实现形态

- **代码位置**：`internal/broker/emtl/ocr`（`Solver` 实现 `emtl.CaptchaSolver`），由 `cmd/pactum/adapters.go` 在 `ocr.mode=internal` 时装配；`emtl` 侧只依赖 `CaptchaSolver` 接口，不依赖具体实现。
- **模型来源与格式**：
  - 上游模型：`ddddocr` 旧分类模型 `common_old.onnx` + `common_old.json`（`86maid/ddddocr`，固定 rev `cc249cc4d79c6d609d808c540689f0187257a74f`，上游 README 标注 Apache-2.0；来源/哈希见 `internal/broker/emtl/ocr/NOTICE`）。
  - 仓库内保存转换后的紧凑二进制 `internal/broker/emtl/ocr/model.bin`（约 5.0 MiB，SHA-256 见 NOTICE），由 `scripts/convert_ddddocr_model.py` 从上游 ONNX 生成；转换保留卷积/LSTM 量化权重、scale、zero-point 与 bias，仅保留 **blank + 0-9** 分类列（线上验证码为 4 位数字），加载时反量化为 float32。
  - `model.bin` 用 `go:embed` 编入二进制；加载时校验魔数、结构维度与 CRC32，损坏直接启动失败（`config check` 同样校验）。
- **纯 Go 推理**：不引入 CGO/ONNX Runtime/动态库，`CGO_ENABLED=0` 可构建；卷积、Swish、双向 LSTM、分类与 CTC 解码均为 Go 实现，模型权重只读、可并发调用（进程内 worker 上限 8）。当前主机单张推理约 0.4s。
- **预处理**：按参考实现一致的方式解码 PNG/JPEG → 转 RGB → Pillow 等价 LANCZOS 缩放到高度 64（宽度按 `int(w*64/h)`）→ 灰度 `L24` → `/255` 归一化；输入图像仅在内存处理。
- **识别与输出**：对 blank + 0-9 做逐帧 argmax，CTC 去重/去 blank 得到识别串（通常 4 位数字）；solver 原样返回该字符串（不再额外按长度裁剪/置空）。登录客户端按 `emtl-rs` 语义把 solver 返回串原样提交券商；若识别串错误/为空/非 4 位，由上游返回 `Status:-1` 并按登录失败重试（真实 POST 计入预算）。内部 solver 仅在图片非法、ctx 超时/取消、模型执行失败时返回错误（`ErrTransient`）。
- **不提供**任意命令/脚本 solver、网络下载模型或运行时动态加载模型；模型必须随二进制发布。

## 接口、错误与配置

- **`CaptchaSolver` 不变**（`internal/broker/emtl`）：`Solve(ctx context.Context, image []byte) (string, error)`；保留 `FixedCodeSolver`（测试/固定码，支持 `EMTL_CAPTCHA_CODE` 环境变量作为默认 solver）与 `UnavailableSolver`。内置 solver 错误映射：
  - `ErrUnavailable`：未配置 solver（`ocr.mode=off`/`UnavailableSolver`）或内嵌模型不可用 → 客户端映射 `InvalidInput`（`config_error`）；
  - `ErrTransient`：图片非法/解码失败、ctx 超时/取消、推理内部错误 → 适配器映射 `CaptchaUnavailable`（`solver_unavailable`）；
  - 其他 solver 错误（如测试注入的自定义错误）→ `ErrorKindCaptcha` → 适配器 `CaptchaFailed`（`emtl-rs` 的 `Error::Captcha` 语义）；
  - solver 返回错误时 Login 立即中止，不再换图重试（与 `emtl-rs` 一致）。
- `ocr` 配置（全局一份，仅 EMTL 读取；不热加载，改配置需重启；严格 TOML，旧 `socket/url/token_file/max_inflight` 字段不再接受）：

| 配置项 | 默认/规则 |
|---|---|
| `ocr.mode` | `off`（默认，等价未配置，EMTL 登录 `config_error`）或 `internal`（内置 Go OCR） |
| `ocr.timeout` | 单次 solve 默认 `3s`（1s–5s），仅限制内置 OCR 单次推理；不影响券商请求超时 |

- `pactum config check`：离线校验 `mode`/超时上下界；`mode=internal` 时校验内嵌模型可加载；`--online` 不探测 OCR 外部服务（无外部依赖）。未配置/不可用允许进程启动：EMTL 账户走 `config_error` 或 `solver_unavailable`，妙想和其他账户不受影响，`/readyz` 不因 OCR 失败变 false。

## 登录流程与错误分类（以 `emtl-rs` 为准）

- **登录流程**：验证码图（独立无 cookie 客户端，60s HTTP 超时）→ solver → POST `/Login/Authentication?validatekey=`（`userId`、RSA base64 密码、`randNumber`、`identifyCode`、`duration=180`、`authCode=""`、`type="Z"`、`secInfo=""`）→ `GET /Trade/Buy` 提取 `em_validatekey`；空/空白 `validate_key` 判登录失败。请求头 `Host=jywg.18.cn`、`Origin=https://jywg.18.cn`、`Referer` 固定线上登录页。
- **重试口径（`emtl-rs`）**：
  - 单次 `Login` 最多尝试 `max_captcha_attempts` 次（默认 8；`pactum` 适配器按 account 预算把 `LoginRequest.MaxAttempts` 截断为实际循环上限）；每次失败必须重新拉取验证码。
  - **仅 `LoginFailed` 重试**：登录 POST 返回 JSON `Status:-1`（字符串/数字均可）或登录 POST HTTP 非 200（被 `check_resp` 归为 `Api` 后由 login_once 转为 `LoginFailed`）、或成功响应但缺/空 `validate_key`；每次失败后 sleep 300ms（包括最后一次尝试之后，与 Rust 一致）。
  - **立即中止、不重试**：验证码 GET 的网络/HTTP/API 错误；solver 错误；登录 POST 的 `SessionExpired`（`Status:-2`）；`GET /Trade/Buy` 的错误；任何 `Transport` 错误。
  - 用户名/密码为空时按 `emtl-rs` 分别回落到 `EM_USERNAME`/`EM_PASSWORD`；表单前 trim；`duration=180`；`Login` 不设置整体 60s 内部超时（由调用方 ctx/API 路由超时控制）；请求客户端超时 30s，验证码 HTTP 60s。
  - 识别码不做提交前字符/长度校验，solver 输出原样提交；验证码图也不在 HTTP 层做魔数/尺寸校验（内置 OCR solver 自己校验图片并在非法时返回 `ErrTransient`）。
- **次数口径**：只有实际发往券商的登录 POST（`/Login/Authentication?validatekey=`）才计入登录失败预算与持久化硬锁；`LoginAttempts` 由适配器按实际提交次数回报。solver 错误/验证码 GET 错误发生在 POST 前 → `LoginAttempts=0`，不计预算。
- **预算截断**：`account` 在调用 `LoginRequest` 时传入 `MaxAttempts`：
  - 自动登录/重登：`min(8, M - 已累计失败尝试数, N - (已累计失败尝试数 mod N))`（`mod` 结果为 0 时取 N；至少 1；已达 M/硬锁则跳过自动登录）。因此单次 Login 不会跨过 N 冷却边界或 M 硬上限。
  - 下游显式重开（同调用方/身份/凭据，仍受冷却与限流）：允许尝试，`MaxAttempts = min(8, N)`；成功清零计数与硬锁，失败保持/更新硬锁；仍受冷却 429。
  - 默认 N=5、M=20：自动登录每批最多 5 次后冷却，累计 20 次写 `login_locked_at`。
- 图片输入（内置 OCR solver）：仅 PNG/JPEG（魔数 + `image.DecodeConfig` 尺寸 ≤2000×2000、≤1 MiB）；超限/畸形按 `ErrTransient` 安全失败；不写盘、不入日志/审计/事件。

| 情形 | 是否提交券商 | 适配器/账户结果 | 计预算 | 自动重试 |
|---|---|---|---|---|
| `ocr.mode=off` / `UnavailableSolver` / `ErrUnavailable` | 否（先 GET 验证码，再在 solver 阶段失败） | `InvalidInput` → `config_error` 离线 | 否 | 否（配置 `ocr.mode=internal` 后重启/重开） |
| 内置推理超时/ctx 取消/模型执行失败/图片解码失败（`ErrTransient`） | 否 | `CaptchaUnavailable` → 离线 `solver_unavailable` | 否 | 是，账户退避 1m→15m |
| 其他 solver 错误（`ErrorKindCaptcha`） | 否 | `CaptchaFailed`（对外 422 `ACCOUNT_LOGIN_FAILED`，`LoginAttempts=0`） | 否 | 由调用/重开决定；不耗预算 |
| 识别码有效但错误 / 密码错误 / 登录 POST HTTP 非 200（真实 POST） | 是 | `LoginFailed`/`Captcha` → `CaptchaFailed`；对外 422 `ACCOUNT_LOGIN_FAILED`（冷却时 429） | **是，每 POST 计 1** | 周期内换图受 `MaxAttempts` 限制；跨 Login 由预算/冷却/硬锁制约 |
| 登录 POST 返回 `Status:-2` / 会话类错误 | 是（已提交） | `SessionExpired`（不换图重试；重登由账户/client 会话恢复负责） | 是（已提交 POST 计 1） | 不在此循环重试 |

- **无进程级熔断器**：solver 为进程内纯计算，无外部服务/队列；单次失败只影响本次调用，不阻塞其他账户/妙想/启动/readyz。
- **重启**：`login_locked_at` 非空仍跳过自动登录；`config_error`/`solver_unavailable` 不写持久化硬锁，重启后按当前配置重新评估；solver 恢复后账户按退避自动登录，仍受预算/硬锁约束。

## 安全

- 不新增出网依赖/监听端口/本地 socket；验证码请求只发券商原站点；模型嵌入二进制，启动时校验 CRC32 与结构边界。
- 验证码图视为恶意输入：大小/尺寸/格式/解码错误均安全失败；推理用纯内存切片与边界检查，不因异常输入崩溃或泄漏堆栈到 API 响应。
- 不落盘、不缓存、不记录验证码图/识别码/原始响应；日志只记枚举结果与耗时（如需）。Go 无法保证内存清零，只保证不持久化/不写日志。
- 供应链：`model.bin` 入库并带 SHA-256/CRC32 校验，来源固定到上游 commit；上游许可证记录在 `NOTICE`；不引入 CGO/ONNX Runtime/Python 依赖，`go mod verify`/`govulncheck` 范围不扩大。`testdata/` 仅保留公开登录页采样、无账户/会话信息的验证码回归样本与期望结果。

## 测试与验收

- 单元/回归（`internal/broker/emtl/ocr`）：
  - `TestSolverFixtures`：5 张公开登录页验证码样本，校验 4 位数字结果（`0401`、`7025`、`3299`、`7177`、`5127`）；
  - `TestSolverConcurrent`：同一 `Solver` 并发调用，`-race` 无数据竞争；
  - `TestSolverRejectsBadInputAndCanceledContext`：非法图片/已取消 ctx 返回 `ErrTransient`；
  - 图片大小/格式/尺寸校验见 `internal/broker/emtl/captcha_test.go`；
  - 登录/Rust 对齐：`login_test.go` 与 `rust_parity_test.go` 覆盖固定码/任意输出原样提交、只重试 `LoginFailed`、登录 POST HTTP 非 200 重试、solver 错误/不可用立即中止且不 POST、`MaxAttempts` 截断、每次失败含末次 sleep 300ms、env 回落、失败预算/硬锁、cookie/表单/头、session 过期自动重登一次/并发单飞/二次仍过期不重试、`UnifiedAssetsAndPositions`、`CheckSession` 非 JSON 语义、`Status` 浮点/字符串解析、`OrderOutcome`/`CancelOutcome` Rust 规则。
- 实盘验收：真实登录只允许只读验证（账户状态/资产查询），严禁真实下单/资金操作；验证码图/识别码不写入日志、审计、测试夹具或提交；真实验证码识别率只作人工观察，不作 CI 门禁。
- 当前模型只在公开登录页采样与实盘登录上验证（2027-01-01 实盘只读登录成功）；若上游更换验证码字体/字符集，更新 `scripts/convert_ddddocr_model.py` 的字符集与 `testdata` 回归样本即可，不改 `CaptchaSolver` 接口。

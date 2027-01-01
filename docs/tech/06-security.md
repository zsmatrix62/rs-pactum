# 安全：凭据、密钥、OCR、限流（`internal/account` + `internal/api` + `internal/config`）

> 状态：已确认（2026-12-31，经团队审查修订）
>
> 经团队讨论按最佳实践定稿的选项：主密钥/指纹密钥/Fuyao Key 与 DSN 统一放在单一 TOML 配置，运行时由 age 整文件密文外挂挂载（配置环境变量覆盖已移除，不引入云 KMS）；指纹密钥只增不删；API Key 纯 SHA-256（高熵随机）；轮换前旧密钥保留至无引用；限流为进程内令牌桶+登录预算（时钟注入）；审计超限按白名单截断；429 `RATE_LIMITED`（已补入 07）。

## 凭据加密（`internal/account` 的密文盒）

- **算法**：AES-256-GCM（标准库 `crypto/aes` + `cipher.NewGCM`）；每行随机 12 字节 nonce（`crypto/rand`），绝不复用。
- **AAD**：域分隔 + 版本 + `broker_type` + `account_key` + `key_id`，如 `"pactum.secret.v1\x00" + broker_type + "\x00" + account_key + "\x00" + key_id`；防止密文整段替换到其他账户/其他用途/版本混用。
- **密文格式（自描述、可演进）**：
  `magic "PACTUM1"(7B) | alg u8(=1 AES-256-GCM) | key_id_len u8 | key_id | nonce 12B | ciphertext+tag`
  - `key_id` 同时存列（用于查询/轮换），格式内副本用于一致性自校验，不一致视为解密失败；解析严格校验 `key_id_len`（1..32）、`key_id` 字符集（`[a-z0-9_-]`）、最短长度（nonce 12B + tag 16B）、无尾部多余字节；明文为空视为失败。
  - 明文为强类型 `broker.Credential` 的 canonical JSON（只填适用字段：EMTL `username/password`；妙想 `api_key`），不存其他元数据。
- **随机源失败**：`crypto/rand` 错误必须直接失败报错，禁止回退弱随机/默认值。
- **解密失败**：一律归类 `decrypt_failed`，不回显细节、不回退空凭据/跳过校验；不解密成功不得进入登录/交易路径。
- **密钥来源（选择：整文件 age 加密 + 容器外挂挂载）**：
  - 真实配置 `configs/pactum.toml`（本地明文，0600、gitignored）在 `[keys.encryption]` / `[keys.fingerprint]` 中以 `key_id = "<base64(32 字节)>"` 保存多版本密钥环，`keys.fuyao_api_key`、DB DSN 同在其中；`task seal` 用操作机本机的 age X25519 公钥整文件加密为 `configs/pactum.toml.age`，镜像不再内嵌任何配置。
  - 容器运行时只读挂载 `/etc/pactum/pactum.toml.age`，通过 Compose secret 只读挂载操作机本机私钥到 `/run/secrets/pactum_age_key`；age 私钥默认在 `~/.config/pactum/age/active.key`（0600，仓库/镜像/服务器配置中均不存在），不在 TOML 内或 `PACTUM_*` 环境变量覆盖中；配置/identity 读取拒绝符号链接（头文件读取同 fd 防 TOCTOU）。
  - 加载强制校验：`key_id` 1..32 `[a-z0-9_-]`、无重复、每个密钥恰好 32 字节 base64、默认 key_id 必须存在；明文配置权限 ≤0640，age 密文配置权限 ≤0644；解密失败/缺 identity fail-closed，错误与日志不回显明文/密钥。
  - 默认写入 `key_id`：`keys.encryption_default_key_id` / `keys.fingerprint_default_key_id`（TOML 密文配置内），轮换先加新 key 并切换默认，经 `task decrypt` → 编辑 → `task seal` → `task up` 生效（无需重建镜像）。
  - 配置不热加载；不引入云 KMS/凭据服务（成本与部署边界考虑），age 私钥由操作者本机持有并单独离线备份。
  - 密钥永不入库、不进 `pctm_schema_migrations`/审计/日志、不随 mysqldump 备份；`key_id` 列使用二进制排序规则（与密钥环查找精确一致）。
- **启动/失败边界**：
  - **拒绝启动**（配置/全局错误）：主密钥环缺失/格式错/无任何密钥；指纹密钥环缺失；无法连接 MySQL 或连接参数断言失败。
  - **账户级离线**（数据错误）：某行 `key_id` 不在密钥环、GCM 校验失败、明文缺字段 → 仅该账户 `offline` + `offline_reason=decrypt_failed`、`next_retry_at=NULL`，**不自动重试**，其他账户正常；直到凭据更新（重开重新加密为当前 `key_id`）或密钥补齐（配置 age 密文更新后需经 `task seal`/`task up` 重建容器加载）。
- **轮换（`pactum rekey`，阶段 5 实现）**：① 生成新 key 加入密钥环并设新写入默认 `key_id`（配置 age 密文改动经 `task decrypt`/`task seal`/`task up` 重建容器加载；切换默认前需排空在途写入/在账户级锁内切换；**age 密钥轮换**不影响 DB 已写入的账户密文，旧 age key 保留在 archive 以解密旧配置备份）；② `pactum rekey --from old --to new` 按 `account_key` 游标分批用**密文 CAS** `ReencryptSecret ... WHERE account_key=? AND ciphertext=? AND key_id=?`（防与并发重开/并发 rekey 丢失更新；0 行跳过重读；幂等可重跑/可在线）；`key_id` 列与密文头不一致的行跳过并报告；③ 重启后再次确认旧 `key_id` 行数=0，且自**最后一份含旧密文备份**起已超过**最长备份保留期（日备/周备取最大，如 8 周）+ 恢复演练周期**，才可从配置密钥环移除；**旧密钥在无行引用且过保留窗口前必须保留**（旧备份仍需可解密）。

## 身份指纹（`accounts.identity_fingerprint`）

- 身份值：EMTL = 用户名；妙想 = API Key。**两者都经 HMAC 后只存指纹**（用户名的明文也不入库）。
- **HMAC-SHA256(指纹密钥, domain_sep + "\x00" + broker_type + "\x00" + 身份值)**；独立指纹密钥环与加密密钥完全分离（独立表与默认 key_id（如 `fp_` vs `enc_` 前缀））；`accounts.identity_fingerprint_key_id` 记录所用指纹密钥 id；域分隔防跨 broker 冲突。
- **指纹密钥只增不删**：轮换只加新 key 并切换 `keys.fingerprint_default_key_id`（新开户默认）；已有身份不重算（改唯一键/归属）；旧指纹密钥永久保留（否则无法识别重开与跨调用方冲突）。
- 查重/重开匹配：用指纹密钥环中的**全部 key（新+保留旧）**依次计算指纹并查 `pctm_accounts`（命中即同一账户；新开户写入配置默认 key 的 key_id）；因此旧 key 不能删。跨调用方同身份→`409 ACCOUNT_CONFLICT`。
- 指纹只存 `BINARY(32)`；唯一键 `(broker_type, identity_fingerprint)` 保证跨调用方冲突检测。
- 缺失处置统一：**无任何指纹密钥，或 `pctm_accounts` 中引用的任一 `identity_fingerprint_key_id` 不在密钥环 → 拒绝启动**（fail-closed 健康检查）；绝不静默生成新指纹。
- 残留风险：指纹密钥泄漏后，EMTL 用户名可被离线字典枚举（密钥为高熵随机值，保护密钥即保护指纹）。

## API Key 与鉴权（`internal/api`）

- **只存哈希**：`sha256.Sum256(key)` → `callers.api_key_hash BINARY(32)`（Key 为高熵随机值，无需盐）；查询后再用 `subtle.ConstantTimeCompare` 复核哈希（防时序）。不引入 pepper（若未来要求 DB 泄露抗离线枚举再加 HMAC+pepper 并迁移）。
- **生成**：`crypto/rand` 32 字节 base64url（前缀 `pk_`），仅生成/发放时展示一次明文，不落库、不落日志/审计；第一版由运维 CLI/脚本发放/轮换（单 key 原子替换，不新增多 key 表，运维窗口切换）；无对外管理接口。
- **解析**：仅接受 `Authorization: Bearer <key>`（scheme 大小写不敏感、单空格）；禁止从 query/cookie/自定义头读取 key；缺失/格式错/未知 key 统一 `401 UNAUTHENTICATED`（同文案不区分）。鉴权不依赖时钟/签名过期。哈希算法版本存 `callers.api_key_hash_algo`（默认 `sha256`），便于未来迁移 pepper 时区分旧值。
- **发放/轮换工具**：`pactum caller`（阶段 3）创建/轮换调用方；Key 仅生成时展示一次到受控终端，不写日志/历史/审计；单 key 原子替换（运维窗口切换，期间在途请求短暂 401），不写明文；记录不含 Key 的审计。
- **调用方上下文**：强类型 `contract.CallerID` 放入 context，handler/store 必传；所有查询带 `caller_id` 条件，越权与不存在同返回 `404 NOT_FOUND`（含过滤参数 `account_key/contract_id`）。
- **中间件顺序**：recover → request ID → 访问日志（脱敏）→ 按 IP 预限流 → 鉴权 → 按调用方限流 → 路由。
- 无 Cookie/无状态 Bearer → 无需 CSRF；泄漏面控制：请求/代理日志、错误响应、进程参数/env、备份（不记录 Authorization/body/credentials）。

## 限流、登录预算与防锁号（`internal/api` + `internal/account`）

- **调用方限流**：进程内令牌桶（自实现小滑窗/令牌桶 + 注入 `clock.Clock`，不新增外部依赖）；默认 60 req/min、burst 20（可配置，config 校验上下界）；超限返回 `429 RATE_LIMITED` + `Retry-After`（整数秒向上取整）；`GET /events` 使用独立可配置桶（默认 600 req/min，按路由选桶）；登录接口另有每调用方登录请求桶；按 IP 预限流仅对配置的可信代理取最右侧非信任跳解析 `X-Forwarded-For`，否则忽略该头；健康端点免鉴权/免限流；429 由限流中间件产生，登录失败冷却的 429 由 account 返回 typed error 经 api 映射（带 `Retry-After`）；共享出口 NAT 下 IP 桶可配得比调用方宽。
- **登录失败预算（account 在账户锁内唯一持有）**：
  - **券商侧总尝试预算键 = `(broker_type, identity_fingerprint)`（全局、不含 caller）**——同一券商身份被多个调用方共享，防叠加刷锁；另设每调用方的登录接口请求限流（令牌桶）防轮换身份绕过。
  - **只有真实发往券商登录 POST 的尝试计入**：每周期提交一次验证码/密码即计 1 次（`LoginAttempts` 由 adapter 回报），`CaptchaFailed`/`LoginFailed` 不可区分、**统一计入**；`Renew` 的 `CheckSession` 探测不计，但触发的 `LoginWithDuration` 实际提交计入。**验证码 GET/解析失败、solver 报错或未配置发生在登录 POST 之前，未产生真实券商尝试、不计不提交部分；solver 输出原样提交（含空/非 4 位），上游拒绝即计 1 次真实 POST（`emtl-rs` 语义）**。
  - 单次自动登录最多 8 周期且实际提交次数受 `LoginRequest.MaxAttempts` 截断：`min(8, M-已累计, N-(已累计 mod N))`（mod=0 取 N，至少 1），确保单次调用不跨 N 冷却边界或 M 上限；显式重开允许尝试，上限 `min(8,N)`（仍受冷却/限速）。
  - 连续失败 N 次（默认 5，可配置）→ 指数冷却（默认 1m 起翻倍，封顶 15m）；冷却期内拒绝并返回 `429 RATE_LIMITED` + `Retry-After`；登录成功清零；达**硬上限 M 次（默认 20）**→ 停止自动重试，置 `offline_reason=auth_failed`；下游显式重开（同调用方/身份/凭据，仍受冷却与限速）成功可清零解除；不提供接口/手工改库解锁。
  - `offline` 自动重登/重开服从同一总预算；`CaptchaFailed`（真实提交后识别码/密码错）对外返回 `422 ACCOUNT_LOGIN_FAILED`（或 429 冷却），不泄露验证码/密码错差异。**OCR 未配置/`UnavailableSolver` → `config_error` 离线、不进入预算、不自动重试**（配置 solver 后重启/重开）；**solver 运行中不可用/超时/`ErrTransient` → `solver_unavailable` 离线、退避 1m–15m 自动重试、不进入券商登录预算、不置硬锁、不影响其他账户/妙想/`/readyz`；其他 solver `ErrorKindCaptcha` 立即中止登录（无 POST，`LoginAttempts=0`）**。
  - **调用券商 Login 前先做指纹查重**：身份已归属其他调用方 → 直接 `409 ACCOUNT_CONFLICT`，不调用券商登录（避免泄露/白耗尝试）；同调用方同身份重开才校验凭据并计入预算。
  - 限流/冷却/连续计数内存表设**容量上限（默认 10k 条）+ 空闲 TTL 清理**（与冷却同量级）；满时先清过期再淘汰最旧；登录按 IP 桶另设容量上限。**登录失败硬锁持久化**：每次真实尝试失败后由 account 用短事务更新 `accounts.login_failed_attempts`（不持 DB 事务调券商；adapter 回报实际尝试次数），达 M 或 `AuthFailed` 写 `login_locked_at`；登录成功清零两列；重启后 `login_locked_at` 非空的账户保持 `offline/auth_failed`、**不自动重登**（不绕过硬上限）；仅显式重开凭据成功解除。首次开户尚未建行时的失败仅在内存预算内计数（无自动重试）。阈值集中 `config` 校验。

## 敏感数据、日志与审计

- `Credential` 实现 `String()/GoString()/slog.LogValuer` 返回 `***`；错误包装用固定文案，不透传底层报文/凭据；审计/事件不含凭据/密文/会话/API Key。
- **slog 脱敏**：自定义 `ReplaceAttr`/`Handler` 包装；敏感键集合（`authorization`/`api_key`/`apikey`/`password`/`credentials`/`token`/`cookie` 等）统一 `[REDACTED]`；`broker.Credential` 实现 `slog.LogValuer` 返回 `***`；访问日志只记 method、path（剔除或脱敏 query）、status、耗时、`caller_id`、`request_id`，不记录 body/header；`pctm_account_secrets` 行结构不实现明文日志。
- **错误映射集中**：typed error → `{code,message,details}`；仅 `VALIDATION_ERROR` 带字段路径；内部错误固定 `"internal error"`；不暴露 SQL/券商原始文本/凭据；券商认证失败 `422 ACCOUNT_LOGIN_FAILED`、上游失败 `503 BROKER_UNAVAILABLE`、限流 `429 RATE_LIMITED`（+Retry-After）、请求体超限 `413 PAYLOAD_TOO_LARGE`（已补入 07）。
- **审计**：`contract.AuditKind` + 类型化 payload（不用 `map[string]any`），只对白名单安全字段输出；写库前经 `RedactAudit`；单条 >16KB 按字段优先级截断（**必保拒因/证券/券商状态/关键 ID**，仍为合法 JSON）并置 `truncated=true`（`audit_logs.truncated` 列）；请求/响应摘要必须剔除 `validate_key`/Cookie/API Key/Authorization；永不包含凭据/密文/会话。
- **panic/recover**：HTTP 中间件与**所有后台 goroutine/worker/调度/续期循环**顶层均设 recover；recover 只记录 panic 类型、堆栈、request_id，**不记录 `panic(v)` 原值/请求体/头**（防 canary 经 panic 泄漏）；worker 单任务 panic 记录后继续/调度器按受控退化，DB 为事实来源可重试；HTTP 返回 `500 INTERNAL_ERROR`。
- **内存处理**：仅对 `[]byte` 明文缓冲做 best-effort 清零（用完即清）；**不承诺 Go 内存零化**（字符串不可变/GC 复制/swap/core dump 不在威胁模型内），文档明示。

## 通道、部署与运维安全边界（不选具体组件）

- 服务默认只监听回环；非回环/生产必须 TLS（反向代理终止或 mTLS），明文 HTTP 仅允许回环。`X-Forwarded-For` 仅在配置了可信代理 CIDR 且请求来源可信时解析（取最右侧非信任跳）；HTTP Server 默认：请求体上限 1 MiB（超限 `413 PAYLOAD_TOO_LARGE`）、header 上限 64 KiB、ReadHeaderTimeout 10s / ReadTimeout 15s / WriteTimeout 90s（覆盖登录 60s 上限）/ IdleTimeout 60s；健康端点不暴露敏感信息。
- DB 最小权限：应用账号只业务库 DML（SELECT/INSERT/UPDATE；DDL 由迁移账号分离）；禁 `FILE/SUPER`；网络隔离；跨主机 MySQL 连接强制 TLS 并校验证书。
- 密钥分离：凭据加密密钥、指纹密钥不入库/不入库备份；备份加密且与密钥分开保管；定期恢复演练。
- 依赖与漏洞：`govulncheck`、锁定依赖版本、CI 执行（对应 `08-verification-ci`）。

## 测试策略

- **密文盒单测**（独立测试密钥 fixture，不连真实密钥）：AES-GCM 往返、篡改任一位/nonce/密文/AAD/`account_key` 不匹配/`key_id` 不一致→失败；同明文两次密文不同；格式解析拒绝截断/未知版本；重开同身份→同 `account_key` 且密文更新；`ReencryptSecret` 条件更新幂等/失败；密钥缺失→`decrypt_failed` 账户 offline 而非 panic。
- **指纹**：跨 broker/跨 caller 冲突、域分隔、轮换后旧身份仍匹配、密钥缺失 fail-closed。
- **鉴权/隔离**：缺失/错 scheme/错 key/空 key→统一 401；越权账户/契约/订单/事件过滤→404；ID 大小写敏感。
- **限流/锁号**：假时钟验证令牌桶、连续总登录尝试（含每次验证码换图）达阈值冷却、硬上限停止自动重试、多调用方同身份共享预算、冷却期内 429 带 `Retry-After`、`Renew` 探测不计而 Login 计入、指纹查重先于券商登录、容量上限/TTL 淘汰、可信代理 XFF 解析、`Retry-After` 向上取整。
- **Canary 脱敏测试**：唯一哨兵串作为 API Key/密码/**密文及其 base64** 触发正常、校验失败、登录失败、券商报错、panic、审计截断、轮换等路径，断言日志/错误响应/审计/事件**按路径列出禁止值**（哨兵、完整 Authorization 值、密文、API Key），不把合法错误文案中的固定词作为断言；`Credential` 格式化输出掩码；panic recover 路径不泄漏哨兵/请求头。
- **轮换竞态**：`ReencryptSecret` 密文 CAS 与并发重开/并发 rekey、key_id 列/密文头不一致跳过、CAS 0 行重读、旧 key 保留窗口（备份保留期+恢复演练周期）。
- **OCR**：拆分测试——真实提交后 `CaptchaFailed` 按 `LoginAttempts` 计入预算/冷却/硬锁并返回 422/429（solver 输出原样提交，空/非法识别码也按真实 POST 计 1）；验证码 GET/solver 错误不 POST、不计预算、不写失败计数；未配置走 `config_error` 不耗预算不自动重试；solver `ErrTransient`/超时走 `solver_unavailable` 暂态退避不计预算；`MaxAttempts` 截断不跨 N/M；日志/错误不含验证码图/识别码/原文（实现见 `10-ocr.md`）。

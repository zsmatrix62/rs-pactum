# 部署与运维

> 状态：已确认（2026-12-31，经团队审查修订）
>
> 经团队讨论按最佳实践定稿的选项：**二进制 + systemd 为基线**（单副本容器可选，不设 HPA/多副本）；**flock + MySQL `GET_LOCK` 双保险**强制单实例（锁丢失立即停服/退出）；**反向代理终止 TLS（同机回环接入）或直配 TLS/mTLS**；**迁移只向前 + 备份先行 + 人工修复步骤**；日志 **stderr JSON → journald**；第一版**不引入 Prometheus 依赖**；备份 **每日全量 + binlog PITR（RPO ≤5 分钟，RTO 1–2 小时）**；**登录失败硬锁持久化**；**维护窗口停机升级**，不做双实例灰度。

## 部署形态与目录

- **单实例 + 外部 MySQL**。账户锁/限流/冷却/会话为进程内存态，**必须只运行 1 个进程**；禁止水平扩展、双机主备同时服务、蓝绿双实例（会双下单/绕过预算）。登录失败硬锁、凭据密文、业务数据持久化在 MySQL。
- 基线：**单个静态二进制 `pactum` + systemd**（子命令 `serve`、`migrate`、`config check`、`caller`、`rekey`）；容器可选：Deployment `strategy: Recreate` 或 StatefulSet `OnDelete`，**单副本**、不设 HPA；配置/密钥只读挂载。不建议 MySQL 与应用同机。
- 运行用户：专用非登录用户 `pactum`（无 shell/sudo）；`umask 0027`、`LimitCORE=0`（内存含明文）、`LimitNOFILE=65536`、`TasksMax` 按 worker 数留余量。
- 退出码与重启：`0` 正常；`1` DB/锁连接丢失等运行故障（`Restart=on-failure`，限速重启）；`75` 单实例/迁移锁冲突；`78` 配置/密钥/schema 校验失败。systemd `RestartPreventExitStatus=75 78`（配置/锁冲突不重启风暴）；`RestartSec=5`、`StartLimitIntervalSec=300`、`StartLimitBurst=3`（超限进 failed 需人工，DB 恢复后 `systemctl reset-failed pactum` 再启动）。`TimeoutStopSec=150`，内部关停总预算约 140s（`Shutdown 120s` + worker 等待 + 关 DB）。
- 目录约定：

```
/usr/local/bin/pactum              # 0750 root:pactum；内嵌单一 TOML 配置与密钥，运行时无需外部配置文件
/run/pactum/serve.lock             # RuntimeDirectory=pactum；flock 本地盘锁
/var/lib/pactum/                   # StateDirectory=pactum（0750），当前无业务状态
/var/log/pactum/                   # 可选；默认日志走 stderr/journald

# 构建机（非运行机）：
configs/pactum.toml                # 0600；已 gitignore 的真实单一 TOML 配置/密钥；由 scripts/build.sh 内嵌后不必分发
configs/pactum.example.toml        # 入库示例（占位值）
```

- systemd 单元要点（示例，权限/路径按环境调整）：

```ini
[Unit]
Description=Pactum trading service
After=network-online.target mysql.service
Wants=network-online.target
StartLimitIntervalSec=300
StartLimitBurst=3

[Service]
Type=simple
User=pactum
Group=pactum
UMask=0027
ExecStart=/usr/local/bin/pactum serve
Restart=on-failure
RestartSec=5
RestartPreventExitStatus=75 78
TimeoutStopSec=150
KillMode=mixed
RuntimeDirectory=pactum
RuntimeDirectoryMode=0750
StateDirectory=pactum
StateDirectoryMode=0750
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/run/pactum /var/lib/pactum
LimitNOFILE=65536
LimitCORE=0

[Install]
WantedBy=multi-user.target
```

- 迁移 SQL `embed.FS` 内嵌二进制，不落盘服务器；备份目录独立且不在应用只读挂载内。

## 配置管理

- **单一 TOML 配置文件 + 构建内嵌**：所有配置与密钥（DB DSN、加密/指纹密钥环、fuyao key、券商/数据源/HTTP/引擎/OCR 参数）统一放在一个 TOML 文件（源码树 `configs/pactum.toml`，已 `.gitignore`；示例 `configs/pactum.example.toml` 入库）。构建发布二进制使用 `scripts/build.sh configs/pactum.toml bin/pactum`：脚本把配置复制为 `internal/config/pactum.embedded.toml`（临时、gitignore），以 `-tags embedconfig` 编译并由 `//go:embed` 将配置嵌入二进制，构建结束后清理临时文件。运行时无需在宿主机放置 config/keys 文件。
- **加载优先级**：显式 `--config <path>`（本地开发/测试/运维覆盖）> 内嵌配置（`embedconfig` 构建）> 默认 `/etc/pactum/config.toml`（未内嵌的普通构建）。**不读取任何配置环境变量覆盖**（`PACTUM_CONFIG`/`PACTUM_LOG_LEVEL`/`PACTUM_MASTER_KEYS_FILE`/`PACTUM_FINGERPRINT_KEYS_FILE`/`PACTUM_MASTER_KEY_*` 均已移除）；不使用 YAML；`mode: prod|dev` 默认 `prod`；配置不热加载，变更需重新构建/重启。TOML 解码严格（拒绝未知字段/重复键/非法语法）；文件加载时权限 ≤0640 且须为普通文件。内嵌配置不经过文件权限检查，因此二进制含密钥，必须 `0750 root:pactum` 并限制宿主机访问（`LimitCORE=0` 已在 systemd 单元中设置）。
- **券商凭据不入配置**：EMTL 用户名/密码与妙想 API Key 均为**账户级用户数据**，只能通过 `POST /v1/accounts` 的 `credentials` 提交并按账户加密存入 `pctm_account_secrets`（与服务配置、环境变量完全分离）；TOML 中 `[brokers.*]` 只有地址/超时，严格解码不接受 `api_key` 等凭据字段，服务不持有固定账户或固定妙想 Key。
- **密钥格式（TOML 内联）**：`[keys.encryption]` / `[keys.fingerprint]` 是 `key_id = "<base64(32 字节)>"` 表（`key_id` 1..32 `[a-z0-9_-]`、每个密钥恰 32B、无重复）；默认写入 key_id 由 `keys.encryption_default_key_id` / `keys.fingerprint_default_key_id` 指定且必须存在于对应密钥环；`keys.fuyao_api_key` 内联 Fuyao Key，缺/空启动与 `config check` 失败。密钥与 DSN 同文件，严禁把 `configs/pactum.toml` 提交或外传；不再使用独立密钥文件。
- 关键配置清单（config 校验上下界/格式，非法 fail-fast）：

| 配置项 | 默认/要求 |
|---|---|
| `mode` | `prod`（默认）/ `dev`；dev 仅本地开发/测试，不启用任何 env key 覆盖 |
| `db.dsn` | 必填（DML 运行账号）；参数须含 `parseTime=true&loc=UTC&clientFoundRows=true`、禁用多语句；跨主机默认强制 TLS 并校验证书（异常受控环境需显式 `db.allow_plaintext_remote=true`，默认 false，须审计记录） |
| `db.migrate_dsn` | `migrate` 专用 DDL 账号；`serve` 不读取/不使用；`config check --online` 分别校验两个 DSN 会话参数；不打印密码 |
| `db.tx_timeout` / `db.pool` | 事务 10s（> lock wait 5s）；`MaxOpen=20/MaxIdle=10/Lifetime=5m/IdleTime=1m`（05） |
| `keys.encryption` / `keys.fingerprint` / `keys.fuyao_api_key` | 全部内联在 TOML；`[keys.encryption]`/`[keys.fingerprint]` 为多版本 key_id 表，默认 key_id 必须存在；缺/空/非 32B base64 启动与 `config check` 失败 |
| `http.listen` | `127.0.0.1:8080`；**明文监听仅回环**；非回环必须 `http.tls.enabled=true` |
| `http.tls` | `enabled`、`cert_file`、`key_file`、`min_version` 默认 TLS1.2（推荐 1.3）、可选 `client_ca_file`（mTLS）；证书/私钥文件校验权限与有效期 |
| `http.trusted_proxies` | CIDR 列表，默认空（忽略 `X-Forwarded-For`）；同机反代接回环时列 `127.0.0.1/::1`；跨主机反代→应用必须 TLS/mTLS |
| `http.limits` | body 1 MiB、header 64 KiB、ReadHeader 10s、Read 15s、Write 90s、Idle 60s（06/07） |
| `http.route_timeouts` | 普通 15s、登录/开户 60s、信号 30s（API 路由级；超时 `504`；券商调用超时 `503`） |
| `http.rate_limit` | 调用方 60 req/min burst 20；events 桶 600 req/min；IP/登录桶可配；内存表容量默认 10k + TTL（06） |
| `engine.submit_timeout` / `engine.*` | 提交 20s（`WithoutCancel`）；扫描 5s、unknown 只读核对 15s、盯单 1s、calendar 08:30/5m 退避、登录预算 N=5/M=20/冷却 1m–15m（硬锁持久化）、`pending_submit` 回收 60s、`Renew` 7200s |
| `brokers` | `emtl.base_url`（默认 `https://jywg.18.cn`，超时默认 30s）/ `miaoxiang.base_url`（默认 `https://mkapi2.dfcfs.com/finskillshub`，超时默认 15s）；不配置任何券商凭据 |
| `data_sources` | `tdx.addresses` 多候选（按顺序 IP 轮询；缺省时回退兼容 `tdx.base_url` 单地址，两者都不配则使用内置 40 个 `tdxfeed` 默认节点），`timeout` 默认 5s；`pctm_tdx_servers` 表持久化候选与可用性（见下）。`fuyao` 地址/超时；fuyao API Key 来自 `keys.fuyao_api_key`（不进日志）；密钥缺失为配置错误启动拒绝；网络/401/5xx 为运行时日历 fail-closed |
| `ocr` | `mode: off|internal`（默认 off；internal 为进程内 Go OCR，模型内嵌无外部依赖）、`timeout` 默认 3s（1–5s）；旧 `socket/url/token_file/max_inflight` 字段已移除（严格 TOML）；详见 `10-ocr.md`；未配置/不可用允许启动（EMTL `config_error` 或 `solver_unavailable`，不耗预算；妙想不受影响） |
| `audit` / `log` | 审计 16KB 上限；日志级别 info、JSON 到 stderr、时间 UTC |

- `pactum config check`：默认**离线**校验：严格 TOML、必填/上下界、内联密钥环 base64/默认 key_id 存在、fuyao key 非空、TLS 证书/私钥可解析、可信代理 CIDR、DSN 格式；**`--online`** 额外连接 app/migrate DSN 做会话参数断言与最小权限探测（不执行 DDL/不迁移）。退出码 0/非 0，不打印密钥/DSN 密码。

## 启动、停止与单实例锁

- **迁移与启动分离**：`pactum migrate` 由运维执行；`pactum serve` 绝不自动迁移。
- **锁名与获取顺序**：hash 源为 `sha256(@@server_uuid || ':' || DATABASE())[:16]`（固定长度 ≤64，且含 server_uuid 避免主从/同库名实例误互斥）；锁名 `pactum_serve:<hash>` / `pactum_migrate:<hash>`。
  - `serve`：配置/密钥校验 → DB 连接/会话断言 → 非阻塞 `flock(/run/pactum/serve.lock)`（仅同机本地盘有效）与**专用非池连接** `GET_LOCK('pactum_serve:<hash>', 0)` → 检查 `IS_USED_LOCK('pactum_migrate:<hash>')` 为空 → **之后**校验全部已应用 checksum 且版本 = 内嵌最新（05）→ 启动恢复/worker/监听。锁被占用或迁移进行中 → 退出 `75`；schema/checksum 不符 → 退出 `78`。
  - `migrate`：获取 `GET_LOCK('pactum_migrate:<hash>', 10)`（返回必须=1），检查 `pactum_serve` 锁未被占用（serve 运行中则拒绝退出 `75`）；校验全部已应用 checksum、拒绝 DB 版本超前；逐文件执行。
  - 专用锁连接**不进连接池、不自动重连**；每 1–2s 校验 `SELECT IS_USED_LOCK(?) = CONNECTION_ID()`。查询失败/返回非当前连接 → 立即停止接单/提交、`readyz` false、取消 worker 并以 `1` 退出（DB 故障由 systemd 限速重启；另一实例持锁则由其运行），避免双写。进程退出自动释放锁；容器跨主机由 MySQL 锁兜底。
- 启动顺序（按账户 gating）：配置/密钥/DB 会话断言 → 获取并校验锁/schema → 加载状态 → 全部账户置 `offline` → 启动恢复任务（逐账户解密并自动登录；**`login_locked_at` 非空跳过自动登录保持 `offline/auth_failed`**；登录成功后核对/认领在途委托）→ 启动 clock 调度 worker（**每账户完成在途核对前，不参与该账户出队/到期/日终扫描；其他账户不受影响**）→ 监听。`/readyz` 在状态加载 + 恢复任务已启动 + DB 健康（后台周期探测缓存）+ 密钥环有效前 503（不等离线账户登录重试）。
- 停止：SIGTERM → `/readyz` false/停止接单 → `srv.Shutdown` 默认 120s 排空在途 → 取消后台 worker 并等待退出 → **最后关 DB**；内部总预算 140s 内完成，超时 `Close()`/受限等待/强制退出，`TimeoutStopSec=150` 兜底；二次信号立即退出。提交中请求按 07：`WithoutCancel` 完成或落 `unknown`，启动核对恢复。

## 网络、TLS 与反向代理

- 服务默认只监听回环；**明文监听仅允许回环**。生产两种模式：① 同机反向代理（Caddy/Nginx）终止外部 TLS，反代→应用走回环明文；② 应用直配 TLS（可选 mTLS 客户端证书），或跨主机 LB/反代→应用经 TLS/mTLS 连接（代理再加密）。TLS 最低 1.2（推荐 1.3）；证书/私钥文件权限校验、到期告警；证书轮换由反代 reload 或应用维护窗口重启（应用不热加载）。
- 反代透传 `X-Forwarded-For` 必须**覆盖**（不信任客户端值）；`http.trusted_proxies` 仅列反代/LB 地址段。服务解析算法：仅当直连对端 IP 在 trusted_proxies 中才读取 XFF，**自右向左跳过可信跳，取第一个非可信 IP 为客户端 IP**；全为可信回退直连对端；格式非法一律忽略该头。未配置 trusted_proxies 则完全忽略 XFF。反代访问日志不得记录 `Authorization`/body。
- 防火墙/安全组仅开放反代→应用端口；MySQL 仅应用网段；出网白名单仅券商 API、tdx 行情、fuyao 日历、MySQL、NTP、备份目标、OS 更新源与所需 DNS（OCR 为进程内实现，无额外外部依赖）。`/healthz`、`/readyz` 免鉴权/免限流，但**仅内网/管理口或反代 deny 暴露，不公网开放**；readyz 用缓存 DB 健康结果，不对每请求重查 DB，不暴露版本/密钥/账户信息。

## 数据库与迁移

- MySQL ≥8.0.17；数据库可与其他项目共享，所有本服务表使用 `pctm_` 前缀（含 `pctm_schema_migrations`）；账号授权与最小权限按其实际数据库名配置，DSN 可从运维既有 Python 后端配置复用（仅放私有配置文件，不入库/不提交）。**每条新连接**（DSN 会话参数 + 连接初始化 SET，含池内新连接）设置并启动断言：`time_zone='+00:00'`、会话 `READ-COMMITTED`、`innodb_lock_wait_timeout=5`、严格 `sql_mode`（05 列表）；不符拒绝启动。主机 OS 与 DB 均 UTC；二进制 `import _ "time/tzdata"` 保证北京时间计算不依赖宿主 tzdata；连接池 20/10/5m/1m；事务 ctx 10s（> 锁等待 5s）。
- 精确最小权限：
  - `pactum_app`：`SELECT, INSERT, UPDATE, DELETE ON pactum.*`（`DELETE` 用于终态删除 `pctm_contract_directions`）；禁 DDL/FILE/SUPER/PROCESS。
  - `pactum_migrate`：`CREATE, ALTER, DROP, INDEX ON pactum.*` + `SELECT, INSERT, UPDATE, DELETE ON pactum.pctm_schema_migrations`；禁 FILE/SUPER/GRANT。
  - `pactum_backup`：`SELECT, LOCK TABLES, RELOAD, REPLICATION CLIENT, PROCESS`（按 `mysqldump --single-transaction --source-data=2` 最小集验证；只读，禁写）。
  - CI/运维负向验证：app 执行 DDL 被拒、migrate 不能 FILE/SUPER、backup 不能写入。
- **迁移只向前、无 down**：发布前先备份 → `pactum migrate --dry-run`（校验版本/全部 checksum/待执行计划/权限）→ 正式 `pactum migrate`（迁移锁串行，按编号执行，失败即停）。`0001` 为 `IF NOT EXISTS` 多表例外，后续每文件一个 DDL。
- **半迁移人工修复**：`pctm_schema_migrations` 记录与 DDL 非原子（DDL 隐式提交）。失败后：① 停应用/迁移，先备份当前库；② 对照 `--dry-run` 的版本/checksum 与 `SHOW CREATE TABLE/SHOW INDEX` 判断失败文件 DDL 是否已生效；③ 未生效 → 恢复备份或人工补执行（仅评价幂等 DDL）；已生效未记录 → 核对表结构与 checksum 一致后在 `pctm_schema_migrations` 补记该版本（checksum 用 dry-run 值）；④ 无法判定 → 恢复备份；**禁止盲目重跑非幂等 DDL**；修复过程记录变更单。
- `serve` 绝不自动迁移；旧二进制不得连新 schema；版本落后/超前/已应用 checksum 不符均拒绝启动（退出 78）。
- **TDX 节点池 `pctm_tdx_servers`**（迁移 `0002`）：`address` 主键、`name`、`enabled`、`status`（`unknown`/`available`/`unavailable`）、`consecutive_failures`、`cooldown_until`、`last_checked_at/last_success_at/last_failure_at`、`last_latency_ms`、`last_error`、`priority`。表为空时启动按配置/默认池写入种子；之后以表为维护源：运维可直接 `enabled=0` 摘除节点、调整 `priority` 或新增节点，服务每 30s 重载并只对 `enabled=1` 节点做轮询。服务按请求记录成功/失败（失败后 30s 冷却优先跳过，全部冷却时兜底重试）；数据库暂不可用时回退静态候选，不阻塞行情请求。

## 密钥与凭据运维

- 密钥与 DSN 统一保存在 gitignored 的 `configs/pactum.toml`（构建时内嵌二进制）；不随库备份、不入库/日志；**加密密钥与指纹密钥分开管理、离线加密备份**；指纹密钥**只增不删**（历史指纹查重依赖，06）。二进制含密钥，必须 `0750 root:pactum` 且限制宿主访问；旧密钥文件/环境变量方案不再使用。
- **初始生成/交付**：在受控主机构建 `configs/pactum.toml`（权限 0600），用 `openssl rand -base64 32` 或等价 CSPRNG 生成新 key 写入 `[keys.encryption]`/`[keys.fingerprint]`；经离线/密钥管理系统交付，不经聊天/邮件/工单明文/命令行参数；运行 `scripts/build.sh configs/pactum.toml bin/pactum`、`pactum config check` 并做解密演练；配置/二进制单独加密备份并测试恢复解密。
- 加密密钥轮换：加新 key + 设 `keys.encryption_default_key_id` → 排空/维护窗口**重启加载** → `pactum rekey --from old --to new`（密文 CAS、幂等可在线）→ 确认旧 key_id 行数=0 → **自最后一份含旧密文备份起**超过最长备份保留期（日备/周备取最大，如 8 周）+ 恢复演练周期 → 才移除旧 key 并重启。
- `pactum caller`：创建/轮换 API Key，仅在受控终端一次性展示，不写日志/历史/审计；单 key 原子替换（切换瞬间在途请求可能 401）；记录不含 Key 的审计。`rekey` 运行中可执行；改配置/密钥并重新构建内嵌二进制后需维护窗口重启；删除/重建/轮换密钥建议双人复核；不手工改密文/事件/审计表。

## 可观测性

- **日志**：生产 `slog` JSON 到 stderr，journald 采集；开发可文本。字段固定 `ts`(UTC ISO8601)/`level`/`msg`/`component`，按需 `request_id/caller_id/account_key/contract_id/order_id`；访问日志记 `method/path`(去敏感 query)/`status`/`duration_ms`/`caller_id`/`request_id`。禁止 body/header/Authorization/凭据/密文/会话/`validate_key`；`ReplaceAttr` 脱敏 + canary；DSN/连接错误在构造处脱敏（不输出密码/完整 DSN）。journald 持久化与限额/轮转由系统配置（`SystemMaxUse`、`RateLimitBurst` 等，注意限流可能丢日志）；应用不自行轮转。
- **Metrics**：第一版不引入 Prometheus 依赖、不新增 `/metrics` 端点；用日志、`/readyz`、只读 SQL 与外部探针。未来若引入须鉴权且仅低基数指标（`http_requests_total{route,status}`、`orders_total{state}`、`unknown_orders`、`accounts_offline`、`job_last_success_timestamp{job}`、`audit_write_failures_total`）；`caller_id/account_key/contract_id/order_id/symbol` 只进日志不做标签。
- **告警（触发源→阈值）**：进程退出/重启循环（systemd failures/3 次内）；`/readyz` 503 持续 ≥1m；DB 不可用/锁连接丢失/连接池耗尽（连接数 >80% 或连接失败日志）；连续登录失败/出现 `auth_failed`/硬锁；出现 `unknown` 委托（**>0 立即告警**）；NTP 偏移 >1s（chrony/chronyc tracking）；日历刷新失败/缺失；**OCR `config_error` 出现/连续 `solver_unavailable`/单次 solve 超时或 p95 >2s 持续 5m**；审计写失败或后台任务连续失败（>3× 周期）；磁盘/日志使用率 >80%；备份失败/备份年龄 >26h/binlog 归档滞后 >5m/证书到期 <14d；队列/事件积压持续增长。
- 账户状态：`GET /v1/accounts/{account_key}` 返回 07 定义的 Account 对象（不含 `offline_reason`/预算/硬锁细节）；诊断用 journald、审计表、只读 SQL 查 `pctm_accounts`（含 `login_locked_at`）/`account_secrets(key_id,updated_at)`；**不新增暴露凭据/预算/密文的接口，不手工改库**。登录失败硬锁由显式重开凭据解除，运维不能绕过。
- 时间：主机 UTC、MySQL `+00:00`、应用内嵌 tzdata；NTP/chrony 强制同步。发现偏移 >1s：先停流量或由调用方暂停契约 → 校正 NTP → 核对时间戳/委托状态后再恢复；不手工跳时/重放。

## 发布、升级与回滚

1. 维护窗口停流量（反代维护页）→ `/readyz` false → SIGTERM 排空（≤140s）→ 确认进程退出。
2. 备份（全量 + binlog 位点）；`pactum config check --online`；`pactum migrate --dry-run`。
3. `pactum migrate`；替换二进制；`pactum serve` 启动；核对 `/healthz`、`/readyz`、401、严格 JSON 400、账户重连（`login_locked_at` 账户不自动登）、在途核对、`unknown` 数量、审计/事件写入。
4. 流量切回；观察告警/日志。
- 回滚：仅当旧二进制与当前 schema/全部 checksum 匹配时允许换回旧二进制；否则恢复迁移前备份并回退二进制（**丢失备份后数据**）或前向修复。不假设 expand/contract 可任意回退；不做双实例灰度/双写。
- 重启/崩溃恢复遵循 05/06：不重发已提交委托，无法判定落 `unknown` 并暂停契约；不得手工改状态或重复信号。

## 备份、恢复与演练

- **备份配置**：应用库开启 binlog（`log_bin`、`binlog_format=ROW`，保留至少覆盖全量间隔+余量，如 `binlog_expire_logs_seconds` ≥14 天），**binlog 持续异地归档**并监控归档失败/滞后；备份账号用 `--defaults-extra-file=/etc/pactum/backup.cnf`（0600，禁止命令行 `-p`）：
  `mysqldump --defaults-extra-file=/etc/pactum/backup.cnf --single-transaction --source-data=2 --set-gtid-purged=OFF --databases pactum > pactum_full.sql`；`--source-data=2` 记录 binlog 文件/位点（或备份前 `SHOW MASTER STATUS`）。
- **范围/保留**：全表（含 `pctm_schema_migrations`、`pctm_accounts`、`pctm_account_secrets`、契约/方向/委托/成交/信号/事件/审计/日历）；每日全量保留 14 天 + 每周周备 8 周；备份加密后异地存放；**含密钥的配置/内嵌二进制独立加密备份、与库备份分开保管**；监控备份失败/年龄/binlog 归档延迟。
- **目标**：RPO ≤5 分钟（依赖 binlog 归档滞后 ≤5m；若未部署 binlog 归档则明确 RPO=24h）；RTO 1–2 小时。
- **恢复步骤**：停应用 → 恢复最近全量备份 → 用 `mysqlbinlog --start-position=<全量位点> --stop-datetime=<目标时间>` 回放 binlog（PITR）→ 校验 `pctm_schema_migrations` 全部 checksum、每表行数及无外键引用一致性（accounts↔account_secrets 一一对应；contracts→accounts；contract_directions→contracts；orders→contracts/accounts；signals→contracts；fills→orders；events/audit 关键 ID 可回查）→ 部署匹配二进制 → 启动并核对账户、在途委托、事件、审计、队列、`unknown` 收敛。
- **密钥保留**：旧加密 key 自最后一份含旧密文备份起保留 ≥ 最长备份保留期（8 周）+ 恢复演练周期；指纹密钥永久保留；旧备份解密必须演练验证。
- **演练**：每月（至少每季度）在隔离环境（**非 CI**，严禁将生产备份恢复到 CI）执行全量恢复 + binlog PITR + 旧密钥解密 + RTO 计时并留档；可用合成/测试数据做常规演练，生产备份演练在隔离受控环境进行。

## 故障处理 Runbook（不绕过安全/不重复下单）

| 故障 | 诊断信号 | 保守处理（运维命令参考） |
|---|---|---|
| DB 不可用/连接耗尽 | `/readyz` 503、lock 连接校验失败退出、DB 日志/连接数/慢查询 | `journalctl -u pactum`、`SHOW PROCESSLIST`、查磁盘/连接池；先止血扩容，不循环重启、不手工删表；DB 恢复后若 systemd failed：`systemctl reset-failed pactum && systemctl start pactum` |
| 密钥缺失/权限错/TOCTOU 拒绝 | 启动退出 78；或某账户 `decrypt_failed` offline | 修复为 pactum 属主/0600/普通文件（拒符号链接）后**重启加载**；从独立备份恢复缺失 key；不覆盖旧 key、不改密文 |
| 磁盘满/日志爆 | 磁盘/日志使用率 >80% | 查 journald `SystemMaxUse`/logrotate；不删 `audit_logs/events/fills` 等永久表；扩容/归档备份 |
| 时钟漂移 | chrony 偏移 >1s 告警 | 停流量/让调用方暂停契约 → `chronyc tracking`/校时 → 核对时间戳与委托后再恢复；不手工跳时/重放 |
| 券商认证失败/登录硬锁 | `auth_failed`、`accounts.login_locked_at` 非空 | **不重启试图绕过**（硬锁持久化）；下游用正确凭据显式重开（受冷却/限速）；不高频重登、不重发 `unknown`、不改库 |
| OCR 未配置/运行中不可用 | 账户 `config_error`（未配置，不重试）或 `solver_unavailable`（暂态退避） | 未配置：配置 `ocr.mode: internal` 后重启/重开；不可用：检查二进制内嵌模型/日志（CRC/推理错误/券商页面变更），等待退避自动恢复；不反复登录、不耗券商预算、不置硬锁 |
| 日历刷新失败/缺失 | 刷新失败日志；创建/信号 503/拒绝 | 检查网络与 fuyao key（`keys.fuyao_api_key`）；修复后等待刷新；fail-closed，不用记忆规则 |
| `unknown` 委托堆积 | 事件/日志/只读查询 | 保持契约 `paused`，只读核对/唯一候选认领；0/多候选保持 unknown，保留审计；禁重发/试探撤单/改状态 |
| 崩溃循环/锁被占用 | systemd 重启计数、退出码 75/78/1 | 收集日志定位；75 检查是否有另一实例/迁移；78 修配置/密钥/schema；不关闭校验绕过；必要时按发布回滚 |
| 半迁移失败 | migrate 非零、版本/表结构不一致 | 按「数据库与迁移」人工修复步骤，先备份、核对 checksum/DDL，不盲目重跑 |
| 备份/证书/binlog 归档失败 | 备份告警、归档滞后 >5m、证书 <14d | 修复备份任务/权限/磁盘与出网；补做全量+binlog 归档；轮换证书；记录 RPO 缺口 |
| 误删/误回滚 | 数据缺失/版本不符 | 停服务 → 隔离环境验证备份+PITR → 启动核对；不重放旧信号、不手工补单 |

## 安全运维

- 专用非 root 用户运行；唯一真实配置 `configs/pactum.toml` 0600 且 gitignore，构建内嵌进 `/usr/local/bin/pactum`（0750 root:pactum）；不使用配置环境变量或独立密钥文件；DB 账号最小权限并做负向验证；默认只监听回环，明文仅回环，非回环强制 TLS。
- `pctm_audit_logs`/事件永久保留并纳入备份；NTP/chrony 同步；出网白名单（券商/行情/日历/DB/NTP/备份/更新源/DNS）；日志/审计/备份不含 Authorization、API Key、密文、会话；运维命令不打印密钥与 DSN 密码。
- 密钥生成/轮换/备份恢复、调用方 Key 轮换建议双人复核并记录变更单；依赖升级小批次评审（`go mod verify`/`govulncheck`）后走备份、演练与发布窗口。

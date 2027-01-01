# 部署（容器优先 + age 配置加密）

> 状态：已确认（2027-01-01 容器化部署）

## 部署形态

- **唯一运行方式是 Docker Compose 容器**：镜像只包含静态 `pactum` 二进制和出站 HTTPS 根证书（`ca-certificates.crt`），不包含任何配置文件、密钥或宿主路径依赖。
- 运行不依赖宿主进程管理、宿主安装路径配置或本地 MySQL；数据全部在外部 RDS，容器无状态（运行锁只在容器内 `/run/pactum`）。
- 配置与私钥全部外挂：
  - `configs/pactum.toml.age` → 容器 `/etc/pactum/pactum.toml.age`（只读 bind mount）
  - age 私钥 → 容器 `/run/secrets/pactum_age_key`（Compose secret，只读，不进镜像/仓库）
  - age 公钥/轮换旧私钥在操作机本地，不在容器运行路径中
- 网络不用 host：
  - Compose 默认 bridge 网络；
  - Compose 只发布 `127.0.0.1:18080:18080`，公网入口由宿主机/外部反向代理终止 HTTPS 后转发到回环 18080；
  - 容器内应用监听 `0.0.0.0:18080`（配置 `[http] listen = "0.0.0.0:18080"` 且显式 `allow_plaintext_container = true`）；该开关默认关闭，禁止普通宿主部署直接无 TLS 监听公网口。
- 镜像构建使用本机 Go 1.24+ 与宿主机 CA bundle 打包进 `scratch` 镜像（无需 Docker Registry 拉取基础镜像）：`Taskfile.yml` 的 `build` 任务编译 `CGO_ENABLED=0` 静态二进制并复制 CA 证书；`GOARCH` 默认取宿主机 `go env GOARCH`（可用 `GOARCH=... task build` 覆盖），`compose.yaml` 不固定 `platform`，因此 x86_64 生产机默认产出 linux/amd64 镜像，跨架构覆盖时需自行匹配 Docker 平台；容器默认用户 UID 10001，Compose 以调用者 UID/GID 运行以便只读访问 0600 的 age 私钥文件。

## 仓库文件

```
Taskfile.yml        # 唯一部署/密钥/配置入口（go-task）
Dockerfile          # scratch 运行镜像（binary + CA certs + /run/pactum）
compose.yaml        # 单容器、bridge 网络、127.0.0.1 端口发布、age secret
.dockerignore       # 构建上下文隔离
configs/
  pactum.example.toml   # 入库示例（占位密钥）
  pactum.toml           # 本地明文配置（gitignored，0600，仅编辑用）
  pactum.toml.age       # age 密文配置（gitignored，0644）
```

- 构建产物 `bin/`、`.docker-build/` 均 gitignored；配置/密钥不进入构建上下文。

## 配置与 age 密钥

### 操作机本机（默认 `~/.config/pactum/age`）
| 路径 | 说明 |
|---|---|
| `active.key` | 当前 age X25519 私钥（`AGE-SECRET-KEY-...`，0600，绝对不入库/镜像/服务器配置） |
| `active.pub` | 当前 age 公钥 recipient（0644，可保存/挂载/复制给运维） |
| `archive/<timestamp>.key` | 轮换保留的旧私钥（永久保留，0600） |
| `archive/<timestamp>.pub` | 对应旧公钥 |
| `archive/<timestamp>.toml.age` | 对应旧密文配置备份 |

- 私钥丢失无法解密配置；请把 `active.key` 与 `.age`/DB 备份分开离线备份。
- 轮换不删除旧 key：旧密文 + 旧 key 可应急解密；确认旧备份过期后再人工清理归档。

### 加密范围

- **整个配置 TOML 文件**用 age（X25519 + ChaCha20-Poly1305）加密，不逐字段加密；启动时在内存解密后复用现有严格 TOML 解码/校验。
- 内置年龄私钥查找顺序：
  1. 显式 `config.LoadWithAgeIdentity(path, identityPath)`（CLI/测试）；
  2. `$CREDENTIALS_DIRECTORY/pactum_age_key`；
  3. `/run/secrets/pactum_age_key`（容器 Compose secret）；
  4. `~/.config/pactum/age/active.key`（本地开发/CLI 便利）。
- 密文配置权限须 ≤0644（密文非明文）；明文配置权限须 ≤0640；身份/解密失败 fail-closed，错误和日志不输出明文或密钥。
- 容器内只做配置解密，不重新加密；配置改动由操作机 `task seal` 完成。

### 业务配置字段（TOML）

| 配置项 | 说明 |
|---|---|
| `mode` | `prod` / `dev`；生产为 prod |
| `db` | `dsn`（app 账号）/ `migrate_dsn`（migrate 账号）、TLS/明文开关、tx 超时、连接池；库表统一 `pctm_` 前缀 |
| `keys` | `encryption`/`fingerprint` 密钥环（key_id → base64 32B 密钥）、默认 key_id、`fuyao_api_key`；**均只存在于 age 密文配置中**，用于账户密文/指纹与日历接口 |
| `http` | `listen`（容器内 `0.0.0.0:18080`）、`allow_plaintext_container = true`（仅容器内明文 HTTP 用）、TLS/mTLS 可选、trusted proxies、limits、route timeouts、rate limit、CORS 等 |
| `engine` | 提交超时、扫描/盯单/日历/登录预算/关闭超时等 |
| `brokers` | `emtl.base_url` / `miaoxiang.base_url` 与超时；**不配置券商凭据**（EMTL 用户名/密码、妙想 API Key 都是账户级用户数据，经 `POST /v1/accounts` 加密入库，与配置无关） |
| `data_sources` | `tdx.addresses` 多候选（按顺序 IP 轮询，缺省默认池；可选旧 `base_url` 单地址）、`fuyao.base_url` 与超时 |
| `ocr` | `off` / `internal`（进程内 Go OCR），timeout 1–5s |
| `audit` / `log` | 审计 16KB 上限；日志级别/格式 |

- `pactum config check`：默认离线校验 TOML 结构、age 密文可读性/默认 identity 可解密、密钥环格式/默认 key_id、fuyao key 非空、TLS 文件、trusted_proxies CIDR、DSN 格式；`--online` 额外连接 app/migrate DSN 校验会话参数与最小权限。退出码 0/非 0，不打印密钥/DSN 密码。
- 配置文件路径：容器默认 `/etc/pactum/pactum.toml.age`；本地开发/测试可显式 `--config configs/pactum.toml` 使用明文 TOML（仅开发/测试，生产镜像不包含明文）。

## Taskfile 操作流（简单命令行）

首次或配置变更在操作机项目根执行；`task` 使用 go-task。

| 命令 | 行为 |
|---|---|
| `task init` | 首次生成 `~/.config/pactum/age/active.key/.pub`（已有 key 不覆盖）；若存在 `configs/pactum.toml` 则加密生成 `configs/pactum.toml.age` |
| `task seal` | 用当前公钥把 `configs/pactum.toml` 加密到 `configs/pactum.toml.age`（原子写，校验） |
| `task decrypt` | 用当前私钥解密 `.age` 到本地 `configs/pactum.toml`（0600）供编辑 |
| `task build` | 编译静态二进制（`GOARCH` 默认宿主机架构，可 env 覆盖）、打包 CA 证书与运行目录，构建 `pactum:local` scratch 镜像 |
| `task up` | 不重建镜像；用当前镜像 + 挂载的 `.age` + secret 强制重建容器并等待 `/readyz` |
| `task deploy` | 若明文配置更新则先 seal → `task build` → `task up`（代码/镜像变更时） |
| `task rotate` | 归档旧 key/pub/旧 `.age` → 生成新 keypair → 用旧 key 解密/新 key 重加密配置（内存中，无明文临时文件）→ 原子替换 → **不重建镜像**，仅 `task up` 重建容器；旧 key 保留在 archive |
| `task check` | 在容器内运行 `pactum config check --online`（解密配置 + DB 校验） |
| `task migrate [-- --dry-run]` | 在容器内运行 `pactum migrate`（迁移前先备份；默认无参数应用） |
| `task status` / `task logs` | 查看容器状态 / 最近日志 |

关键点：
- **轮换无需重构二进制或镜像**；只需 `task rotate` 重新封装挂载配置和替换 secret，然后重建容器。
- 配置文件通过单文件只读 bind mount 挂载；原子替换后 `task up --force-recreate` 确保容器读新 inode。
- 私钥文件权限 0600（loader 强制普通文件且 group/other 无权限），由 Compose 以只读 secret 挂载；镜像默认用户 UID 10001，Compose 以 Taskfile 注入的调用者 UID/GID 运行以匹配私钥属主；绕过 Taskfile 直接 `docker compose up` 时必须自行导出匹配的 `PACTUM_UID`/`PACTUM_GID`。
- `task decrypt` 在明文配置比 `.age` 新时拒绝覆盖；`task up`/`task rotate` 在存在未 seal 的较新明文时拒绝执行；先 `task seal`。
- **注意范围**：`task rotate` 只轮换 age 外层密钥并重加密配置；`.age` 内部的 DB DSN/密码、`keys.encryption`/`keys.fingerprint`、`fuyao_api_key` 等秘密不会自动轮换，需要分别轮换后重新 `task seal`。
- **归档保留**：旧 age 私钥/公钥与旧 `.age` 永久保存在 `~/.config/pactum/age/archive/`，因为旧备份可能仍由旧 key 加密；它们仍能解密旧配置中的同一批内部秘密，确认旧备份过期后可人工清理（保留期规则见 `06-security`）。
- 密钥/密文/明文错误日志严格脱敏；Taskfile 不在命令参数中打印私钥内容。

### 常用命令
```bash
task init          # 首次生成 age key + seal
task decrypt       # 修改配置前解密到 configs/pactum.toml
task deploy        # 重新打包镜像并部署
task rotate        # 轮换 age 私钥 + 重新加密配置 + 重建容器（不重建镜像）
task logs
task status
```

## 数据库与迁移

- MySQL ≥8.0.17；数据库可与其他项目共享，所有本服务表使用 `pctm_` 前缀（含 `pctm_schema_migrations`）；账号授权与最小权限按其实际数据库名配置，DSN 仅存在于 age 密文配置（或本地明文配置），不入库/不提交。每条新连接设置并启动断言：`time_zone='+00:00'`、会话 `READ-COMMITTED`、`innodb_lock_wait_timeout=5`、严格 `sql_mode`；主机 OS 与 DB 均 UTC；二进制内嵌 `time/tzdata` 保证北京时间计算；连接池 20/10/5m/1m；事务 ctx 10s（> 锁等待 5s）。
- 精确最小权限：
  - app 账号：`SELECT, INSERT, UPDATE, DELETE`；禁 DDL/FILE/SUPER/PROCESS。
  - migrate 账号：`CREATE, ALTER, DROP, INDEX` + `pctm_schema_migrations` 读写；禁 FILE/SUPER/GRANT。
  - backup 账号：只读 + LOCK TABLES/RELOAD/REPLICATION CLIENT/PROCESS。
- **迁移只向前、无 down**：发布前先备份 → `pactum migrate --dry-run` → 正式 `pactum migrate`（迁移锁串行，按编号执行，失败即停）。`serve` 绝不自动迁移；旧二进制拒绝连新 schema；版本落后/超前/checksum 不符拒绝启动（退出 78）。
- 容器内运维命令（Taskfile 已注入 UID/GID 与密文 secret 路径；`task check` 做配置+DB 在线校验，`task migrate` 透传参数）。`serve` 持有运行锁时 `migrate` 会拒绝执行，因此迁移前先 `docker compose stop pactum`，迁移失败不要启动旧容器：
  ```bash
  docker compose stop pactum
  task migrate -- --dry-run
  task migrate
  task up
  task check
  PACTUM_UID="$(id -u)" PACTUM_GID="$(id -g)" docker compose run --rm pactum caller create --id clr_example
  ```
- 半迁移人工修复：停容器/迁移 → 备份 → 对照 `--dry-run` 与 `SHOW CREATE TABLE/INDEX` 判断已执行 DDL → 恢复备份或人工补执行 + `pctm_schema_migrations` 补记/校正 checksum；禁止盲目重跑非幂等 DDL，过程记录变更单。

## 网络、TLS 与反向代理

- 容器内 `pactum` 提供**明文 HTTP**，只因容器 bridge 网络监听 `0.0.0.0:18080`；Compose 固定 bridge 子网为 `172.30.80.0/24`（网关 `172.30.80.1`）并只发布 `127.0.0.1:18080:18080`，绝不在 Compose 中绑定 `0.0.0.0` 或公网地址。若该子网与宿主现有网络冲突，同时修改 `compose.yaml` 与配置 `http.trusted_proxies`。
- 宿主机/外部反代经回环访问容器时来源地址是 Compose 网关 `172.30.80.1`，因此配置 `http.trusted_proxies = ["172.30.80.1/32"]` 才能正确读取反向代理覆盖的 `X-Forwarded-For`；不要信任任意网段。
- 外部流量由宿主机/外部反向代理（HTTPS 终止）转发到回环 `18080`；若没有反代且确需直接暴露，必须改为启用应用内 `[http.tls]`（挂载证书/私钥）并移除 `allow_plaintext_container` 的无 TLS 暴露方式。
- 反代透传 `X-Forwarded-For` 必须覆盖；应用只对 `http.trusted_proxies` 中的直连对端读取 XFF，自右向左跳过可信跳取第一个非可信 IP。`/healthz`、`/readyz` 免鉴权/免限流，但仅内网/管理口或反代 deny 暴露，不公网开放。
- 容器出站只允许券商/行情（含 TDX 7709 TCP）、Fuyao、MySQL RDS、NTP/更新/备份目标与 DNS；RDS 安全组仅允许应用出口 IP/网段。镜像内的 CA bundle 仅用于出站 HTTPS 校验（券商/Fuyao/DB TLS），不用于入站 HTTPS。
- `pactum` 单实例约束：容器使用 MySQL `GET_LOCK` + 容器内 flock；同一数据库只能运行一个 serve 容器。
- 生产公网入口：`https://pactum.eeerr.cc`（阿里云 DNS `A → 8.137.151.210`；宿主机 `rail-caddy`/Caddy 自动 TLS → `127.0.0.1:18080`）；Caddy 对 `/healthz`、`/readyz` 返回 404，健康检查只走本机回环。

## 备份、恢复与演练

- 备份包含：MySQL（`mysqldump --single-transaction` 或云备份）+ age 密文配置 `configs/pactum.toml.age` + **离线保留的 age 私钥（至少最近一份 active 与旧 archive key，单独介质）**；三者分开保存，禁止把私钥与密文放同一备份包。
- 恢复演练：在隔离环境用备份的 `.age` + 对应 age 私钥启动容器 → 验证 `/readyz`、`config check --online`、账户登录/委托查询（只读）→ 记录结果；私钥丢失则密文不可恢复，只能从其他密钥副本恢复或重建配置。
- 账户凭据密文和密钥环的历史保留要求沿用设计 06/08：旧 key_id 在无行引用且超过最长备份保留期 + 恢复演练周期前不得移除；`pactum rekey --from old --to new` 分批 CAS 重加密；密钥环更新在 age 密文配置中完成后需要重新 seal/deploy（使用 `task decrypt`/`task seal`/`task up`，无需重建镜像）。

## 可观测性与运维
- 容器日志通过 Docker json-file 驱动（20MB × 5 轮转），JSON 到 stderr；字段固定 `ts/level/msg/component` 等；严禁记录 body/header/Authorization/凭据/密文/会话/validate_key；`setupLogger` ReplaceAttr 脱敏，canary 断言。
- `docker compose ps` / `task logs`；宿主反代/监控检查 `GET /healthz` 与 `GET /readyz`（readyz 使用缓存 DB 健康结果，不每请求查 DB）。
- 升级/回滚：修改代码 → `task deploy`（重建镜像+容器）；仅配置变更 → `task seal && task up`；仅 age 轮换 → `task rotate`（不重建镜像）；回滚代码用旧镜像 + 当前挂载配置/密钥重建容器（镜像不打包配置，回滚不涉及配置回退）。
- 宿主机只需 Docker Engine + Docker Compose 与反向代理；应用、配置与密钥生命周期统一由 Taskfile 编排。

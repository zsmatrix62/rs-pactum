# 验证与 CI（`testdata/` + `internal/testkit` + CI 流水线）

> 状态：已确认（2026-12-31，经团队审查修订）
>
> 经团队讨论按最佳实践定稿的选项：golangci-lint 固定版本（少量 linter，不叠加 staticcheck CLI）；核心包覆盖率告警（≥80%，与 main 基线对比）+ 全部需求映射与 P0 硬门禁，不设全仓硬阈值；测试库用 `PACTUM_TEST_MYSQL_DSN` + CI service/本地 Compose（不引 testcontainers）；崩溃注入用仅测试可见的 engine `Hooks` + 子进程 re-exec 真实中止（覆盖提交前/后），生产恒为 nil；回放用强类型 JSON 步骤 + 不变量断言（不做 golden）；妙想 e2e 用 `integration` tag + secrets，夜间/手动跑、不进 PR，但发布要求最近一次成功或书面豁免；容器镜像采用 Taskfile 构建（无 Registry 依赖的 scratch 镜像）；镜像签名/仓库按发布阶段再定。

## 测试分层与目录

| 层次 | 位置 | 范围 |
|---|---|---|
| 单元测试 | 各包 `*_test.go`（无 tag） | `contract`（严格解码/校验/指纹/状态机纯函数）、`pricing`（表驱动/性质/fuzz）、`market` 时间/规则纯函数、`account` 密文盒/指纹/预算、`broker/{emtl,miaoxiang}` 样本解码与错误/MaybeSent 映射、`api` 严格 JSON、`config` 校验 |
| 集成测试（store） | `internal/store/*_test.go` | 真实 MySQL：锁序/当前读/1062/条件更新/事件游标/迁移/并发提交 |
| 集成测试（engine） | `internal/engine/*_test.go` | 真 MySQL + `broker/fake` + `market/fake` + `clock` 假时钟：信号→委托→事件/审计→重启恢复全流程 |
| API 集成 | `internal/api/*_test.go` | `httptest` + 真 handler + 真 store + fakes（不 mock handler） |
| 回放场景 | `internal/engine/replay_test.go` + 根 `testdata/replay/` | 执行器 + manifest/场景 JSON（见下） |
| 模拟盘 e2e | `test/e2e/miaoxiang_test.go`（`//go:build integration`） | 真实妙想接口；dedicated 测试账户；不进默认 CI，缺凭据不得报通过 |
| 测试辅助 | `internal/testkit`（仅测试工具） | 建库/夹具/启动完整栈/捕获 slog 与 canary；不承载业务规则；fakes 仍在 `internal/broker/fake`、`internal/market/fake`，假时钟在 `internal/clock` |

- `-short` 跳过 MySQL/回放/e2e/长 fuzz，保留纯单测；并行用例使用独立库或每 worker 共享库 + 唯一键/账户范围隔离。CI MySQL job 生成 `coverage.out` 并运行 `scripts/coverage_report.sh`（核心包函数覆盖均值 <80% 输出 warning，不设硬阈值）上传报告；static job 运行需求/基线门禁并上传追溯矩阵。
- 根 `testdata/`：`{emtl,miaoxiang}/` 放响应样本（从 `emtl-rs`/`miaoxiang.rs` 测试提取）；`requirements.json` 需求登记；`replay/` 放场景与 manifest（**唯一路径**，不再使用 `internal/engine/testdata/replay/`）。

## 假实现与确定性

- **`broker/fake`**：按方法脚本队列（`Login/Renew/Snapshot/Orders/Trades/Submit/Cancel`），响应/错误可脚本化（`MaybeSent`、`Complete=false`、`RateLimited`、`SessionExpired`、行级 `unknown`）；记录带序号调用日志（互斥）；支持阻塞通道编排竞态（撤单 vs 成交、终止 vs 提交开始）；按 `BrokerKind` 返回能力；`var _ broker.Broker = (*Fake)(nil)`。
- **`market/fake`**：`map[Symbol]Quote/SecurityInfo`、日历集合、按调用返回错误/缺字段/停牌/涨跌停边界。
- **`clock` 假时钟**：`Now/Set/Advance` + 手动触发定时器/节拍；推进 08:30/09:30/11:30/13:00/14:57/15:00/跨日驱动调度；不另建 `clock/fake` 包。
- **MySQL 测试库**：`PACTUM_TEST_MYSQL_DSN`（CI service 或本地 Compose，**不引 testcontainers**）。本地无 DSN 时集成测试显式 skip；**CI 设 `PACTUM_TEST_REQUIRE_DB=1`，DSN 缺失即失败**。
  - 首次建模板库跑全部迁移；子库按 `SHOW TABLES` **复制全表**并校验表数量，不硬编码表清单；库名格式 `pactum_test_t<unix>_tpl_<runid>` / `pactum_test_t<unix>_<runid>_w<pid>`，启动与定时清理超 TTL 的残留库，单测设超时。实现位于 `internal/testkit/isolate.go`：设置 `PACTUM_TEST_ADMIN_DSN` 时每个测试进程创建独立 worker 库（模板 → 复制全表 → 校验表数），**子库 DSN 使用 admin 凭据**以匹配 CI MySQL 仅授予基础库权限的限制；CI/nightly MySQL service 使用 root admin DSN；各集成测试通过 `testkit.TestDSN(t)` 获取解析后的 DSN，避免顺序依赖；本地共享实例无建库权限时回退共享库串行（`-p 1`），该受控例外记录于 decisions。
  - 普通用例可用每 worker 共享库 + 唯一键/账户范围隔离；**engine 扫描类（全局查询/到期/日终/核对/认领）与并发/锁用例必须用独立库并真实提交**（回滚夹具会隐藏行锁与串扰）。
- **API harness**：`{URL, Store, Broker, Market, Clock, LogBuf}`；辅助发送请求、断言状态码/错误体；canary 哨兵写入 API Key/密码/密文走正常、校验失败、登录失败、券商报错、panic、审计截断、轮换路径，断言响应/日志/审计/事件不含哨兵、完整 Authorization/密文及其 base64。
- **确定性**：回放注入固定 Clock + 确定性 ID 生成器（计数器+场景前缀）；`IDGen` 与崩溃 `Hooks` 为包内测试可见注入点（经 `export_test.go` 或非导出选项设置，生产构建恒为 nil、零开销）。

## 回放场景格式与执行器

- 场景 JSON 顶层含 `schema_version`，**严格解码拒绝未知字段/重复键/缺失必填**（复用严格解码约束）；步骤为强类型判别式（`kind` + 具体字段，不用 `map[string]any`）：`create_account`、`create_contract`、`signal`、`pause/resume/terminate`、`advance_clock`、`set_quote`、`broker_script`、`cancel`、`restart`、`crash`。
- 执行语义固定：步骤顺序执行；`broker_script` 预置对应方法队列，后续步骤按调用时序消费；`advance_clock` 推进后同步驱动到期调度任务至静默（quiescent）再进入下一步；`restart` 丢弃 engine 重建并跑启动恢复，**保留 fake、clock、调用日志**；`crash` 在子进程中触发崩溃点并真实中止。
- **崩溃点（`Hooks`，明确事务内/提交后）**：创建契约 `BeforeCreateContractCommit` / `AfterCreateContractCommitBeforeResponse`；信号受理 `BeforeSignalAcceptCommit` / `AfterSignalAcceptCommit`（含扣次数+建单）；提交 `AfterSubmitStartedBeforeBrokerCall`、`AfterBrokerAcceptBeforeResultCommit`、`AfterSubmitResultCommitBeforeResponse`；成交 `AfterFillWriteBeforeCommit` / `AfterFillCommit`；终态释放 `BeforeTerminalReleaseCommit` / `AfterTerminalReleaseCommit`；`pending_submit` 回收 `BeforeReclaimCommit`。事务内点触发回滚/中止，提交后点用子进程 re-exec + `os.Exit`/SIGKILL 验证**真实崩溃**（同进程返回错误或 panic 只测到 defer 回滚）。
- 最小示例（示意）：
  ```json
  {"schema_version":1,"scenario_id":"crash_submit_after_commit","steps":[
    {"kind":"create_account","credential_ref":"test_emtl"},
    {"kind":"create_contract","client_contract_id":"c1"},
    {"kind":"signal","signal_id":"s1"},
    {"kind":"crash","at":"AfterSubmitResultCommitBeforeResponse"},
    {"kind":"restart"},
    {"kind":"assert","invariant":"submit_calls_exactly_once"}
  ]}
  ```
- **断言只表达设计不变量，不复制业务规则**：`Submit` 调用次数 ≤1（accepted 恰好 1 次、重启后重新提交 0 次）、`broker_order_id` 唯一、`unknown` 期间契约保持 `paused`、已接受次数 ≤ `max_count`、卖出量 ≤ 可卖、终态同事务释放方向、事件按 `(type, 关键 ID)` 子序列匹配且游标不漏、计数与信号结果自洽、审计存在且脱敏；避免全量 golden 快照。
- 场景覆盖 `10-verification` 全部必测项（崩溃窗口、unknown 认领、未发出 `pending_submit`、撤单竞态/异步、跨日/队列、方向占用、金额精度、日历 fail-closed、会话重登、并发幂等、时间/锁竞态）。
- **redshift-x 既有基线映射**：`manifest.json` 的 `redshift_baseline` 固定源仓库/commit/153 条清单，明细见 `testdata/replay/redshift_baseline.json`（每条 `mapped` / `intentional_difference` / `pending` + 差异说明）；`TestRedshiftBaselineMappingGate` 与 `scripts/traceability_report.py` 在 CI 对 `pending` 失败、校验 mapped 场景存在，并归档 `traceability-matrix.md`。
- **pactum 新场景**：按 `01`–`09` 全量重写，manifest 记 `refs`（`REQ-*`）、`priority: P0|P1`。
- **需求登记与追溯**：`testdata/requirements.json` 人工维护稳定 `REQ-*` ID（对应设计章节/锚点）；各层测试/场景以 `// @req REQ-...`（或场景 manifest `refs`）登记；**不从 Markdown 自动抽取**。`TestTraceability` 校验：每条需求至少一条映射或显式豁免（附原因与期限）、P0 映射存在、引用测试存在；CI 生成追溯矩阵报告并上传，**缺映射/豁免过期即失败**；P0 用例不得被 `t.Skip` 跳过。
- P0 集合由 registry/测试元数据聚合到报告（不依赖子测试名），P0 = 设计 10 验收五条 + 安全/迁移硬门禁；P1 提示性，非 P0 失败需列原因与处理。

### 必测项映射（ID 由 registry 登记；层次 U 单测 / I 集成 / R 回放 / A API / E e2e）

| 类别 | 覆盖设计 10 条目与用例 ID（层次） |
|---|---|
| 提交/认领与崩溃 | `T-UNKNOWN-01..04`（R/I）、`R-CRASH-create/signal/submit/fill/release`（R，子进程中止）、`T-PENDING-01..03`（R/I）、`T-SUBMIT-STARTED-MISSING`（R） |
| 撤单/时段 | `T-CANCEL-01..05`（R/I：异步确认、失败/超时/被拒/未确认先查、撤单成交竞态、`cancel_after_seconds` 交易时段秒/暂停不停表）、`T-TIME-1457`（U/I） |
| 行情/保护/数量 | `T-QUOTE-01..03`（U/I：缺失/非当日/缺字段/停牌/涨跌停）、`T-PROTECT-01..05`（U：三模式/笼子/交集/非 0.01 价位拒绝）、`T-QTY-01..04`（U/I：板块手数/零股/`amount` 折算/`limit` 涨跌停） |
| 日历/日终 | `T-CAL-01..04`（U/I/R：缺失/刷新失败/跨年 fail-closed、0:00 重置、`max_days` 日终补结算） |
| 账户/会话/密钥 | `T-AUTH-01..08`（U/I/R：暂时性 vs 认证失败、offline 先重登、单飞、重启解密重登、解密失败 offline、密钥轮换/重加密/CAS、重开原子替换、身份/别名冲突）、`T-LOGIN-BUDGET-01..04`（I：总预算/冷却/硬上限/多调用方共享/**硬锁跨重启持久化与重开解除**）、`T-MIAO-RATE-01`（U/I：限频退避）、`T-KEYFILE-01`（U：文件权限/符号链接/key_id/AAD） |
| 并发/幂等/游标 | `T-IDEM-01..06`（I/A：并发契约/方向/signal_id/唯一键回滚回读/计数不超发/重复与跨契约同 id）、`T-EVENT-CURSOR-01..03`（I/A：并发序号不漏/过滤/无 after/列表分页） |
| 执行前校验与 unknown 边界 | `T-PREVAL-01..05`（I/R：资金/可卖/同向冲突/查询失败 fail-closed/费用不足）、`T-UNKNOWN-EDGE-01..06`（U/I/R：时间窗两端、缺 `submit_ended_at`、已绑定排除、跨日、`Wtbh` 次日复用、多候选审计、已绑定只读） |
| 方向/控制/队列 | `T-DIR-01..04`（I：占用/终态同事务释放/幂等先于冲突/组合冲突）、`T-CTRL-01..05`（I/R：pause_reason 派生、unknown 优先、恢复复查、终态丢弃队列、出队触发与 FIFO）、`T-EMTL-WTBH`（U/I：仅 Wtbh 先记、收盘未补 Wtrq → unknown）、`T-MIAO-FILL`（U/I：委托行覆盖、不超 qty）、`T-CJBH-DEDUP`（I：按订单内 Cjbh 去重） |
| API/幂等响应与隔离 | `T-API-ACCOUNT-01..04`（A：开户 422 不建、重开失败不动旧、妙想错误分类、凭据不回显）、`T-API-CONTRACT-01..04`（A：201/200 终态重启重放、排队重复回执、错误码/reason_code/事件 data、越权 404）、`T-API-STRICT-01`（U/A：严格 JSON/重复键/大小写/null）、`T-API-ROUTE-01`（A：405/413/415/504/healthz/readyz） |
| 审计/安全/跨调用方 | `T-AUDIT-01..03`（I：快照字段/永久保留/拒绝凭据、16KB 截断必保与 truncated）、`T-SEC-CANARY-01..04`（U/I/A：日志/错误/审计/事件 canary、Authorization/密文/API Key）、`T-SEC-LIMIT-01`（I/A：429/Retry-After/可信代理）、`T-ISOLATION-01..02`（A/I：资源/过滤越权 404） |
| 持久化约束 | `T-DB-01..04`（I：二进制排序规则、NULL 唯一、条件更新 0 行告警、启动顺序/扫描过期队列） |
| CLI/运维 | `T-CLI-01..03`（U/I：`config check`/`migrate` 校验、`caller` 发放轮换、`rekey` CAS/幂等） |
| OCR | `T-OCR-01..05`（U/I：内置 Go solver 5 张回归样本/并发/非法图片/取消；固定码登录正常、solver 输出原样提交、仅 `LoginFailed` 重试与末次 sleep、solver 错误/不可用立即中止不 POST、`ErrTransient`/`ErrUnavailable` 分类；未提交不计预算、`MaxAttempts` 截断不跨 N/M；`config_error`/`solver_unavailable` 区分；图片大小/尺寸限制；cfg 严格校验；canary 不含图/识别码；testdata 无账户/会话数据） |

## CI 流水线（PR 必需门禁 + nightly/手动）

1. **格式/静态检查**：`gofmt -l` 无差异（当前 CI 未接 goimports）；`go vet ./...` 与 `go vet -tags integration ./test/e2e`；**golangci-lint 固定版本**（配置入库 `.golangci.yml`，只启用 `govet/staticcheck/errcheck/ineffassign/unused/gosec`；不叠加 staticcheck CLI）；action 与工具版本 pin。
2. **单测（独立 job，`CGO_ENABLED=1` + gcc）**：`go test -race -short ./...`（`t.Parallel()`）；无 MySQL/网络。与静态构建 job 分开。
3. **MySQL 集成（PR 必需）**：CI service 使用 `mysql:8.0.40`（当前固定 8.0 patch tag，尚未 pin digest；设计最低兼容仍为 8.0.17，不把 EOL 8.0.17 当 CI 镜像；nightly 另跑 8.4 LTS 兼容）；`PACTUM_TEST_MYSQL_DSN` 必填，`PACTUM_TEST_ADMIN_DSN` 用于 per-process 隔离库建库/迁移/清理，子库 DSN 使用 admin 凭据；`go test -race ./internal/contract ./internal/pricing ./internal/account ./internal/engine ./internal/store ./internal/api ./internal/market/... ./internal/broker/...`（含并发提交/锁/扫描用例），随后在同一 MySQL job 跑无密钥确定性 `TestMiaoxiangFullFlowAPIServer`（`-tags integration`）；启动断言 version≥8.0.17、RC、UTC、lock timeout、sql_mode、二进制排序规则。
4. **回放/API 契约（PR 必需）**：`go test ./internal/engine ./internal/api` 场景回放 + httptest 契约/错误码与字段白名单校验/幂等并发/游标/限流/canary/readyz/关闭；**断言错误码与字段白名单，不做全量响应 golden**。
5. **Fuzz**：PR 只跑种子语料（不执行 `-fuzz`）；nightly 对每个 target 循环执行（`go test -run=^$ -fuzz=FuzzDecodeStrict -fuzztime=30s ./internal/contract` 等，含 pricing 数量/限价整数边界）；失败语料上传并入库。
6. **依赖/漏洞**：`go mod verify`、`go mod tidy -diff` 无漂移、`go.sum` 锁定；`govulncheck`（当前固定 `v1.1.4`）在 PR static job 以 `continue-on-error` 提供 warning 报告（不阻断必需门禁），nightly **必须绿**，仅允许 triage 基线中带原因与期限的公告豁免。
7. **构建（独立 job）**：`CGO_ENABLED=0` 静态二进制；`-trimpath`；`-ldflags "-s -w -X main.version=… -X main.commit=… -X main.date=…"`；产物+checksum；**上传测试报告、追溯矩阵报告、失败清单**。
8. **迁移校验**：空库与“**上一个 release tag** 的 schema+数据”（首版为空基线）跑 `go run ./cmd/pactum migrate`：断言版本/checksum、重复执行幂等、checksum 不符/版本超前拒绝、迁移锁并发、`serve` 拒绝自动迁移；**用 DDL 账号执行迁移，再验证仅 DML 运行账号不能执行 DDL**。
9. **缓存/耗时**：module/build cache 键含 `go.sum`+Go 版本+OS+arch；PR 目标 ≤5 分钟（不含 e2e），各 job 并行。
10. **nightly/手动**：真实妙想 e2e（`integration` tag + secrets）、长时 fuzz、并发用例 `-count` 重复、MySQL 8.4 兼容、备份恢复演练（合成库，不恢复生产备份）、（部署需要时）容器镜像。

### 模拟盘 e2e 与真实网络

- 真实网络一律 `//go:build integration`，**PR 不跑**；仅 main/tag 的定时/`workflow_dispatch` + environment 审批；**禁止 `pull_request_target` 或任意分支手动触发获取 secrets**。使用确定性 stub 券商且不需要 secrets 的 `TestMiaoxiangFullFlowAPIServer` 在 PR mysql job 中运行（真实 MySQL/handlers，无外部网络）。
- 凭据仅经 CI secret store → 环境变量注入；测试内密文写隔离测试库；使用**专用测试账户**，测试库/数据带 TTL 清理（崩溃后仍可清）；日志/制品/canary 断言不含 API Key/Authorization/密文。
- **缺凭据/跳过在 nightly 不算通过**：nightly 缺凭据直接失败或明确标“未验证”（不得绿）；发布要求最近一次 e2e 成功或书面豁免。
- 覆盖（对应设计 10）：开户/重开、契约创建、信号 accepted/rejected/queued、下单、成交/部分成交、撤单确认、委托查询、事件轮询、账户状态、重启自动恢复、账户离线/重登、跨调用方隔离、妙想能力口径（无会话/无客户端委托号/OrderReportsComplete=false；Trades 由委托聚合合成但不被引擎消费）、测试后清理。CI 中以确定性 stub 券商 + 真实 MySQL/API handler 跑 `TestMiaoxiangFullFlowAPIServer`；真实网络全流程 `TestMiaoxiangRealSimulatedFlow` 需设置 `PACTUM_MIAOXIANG_FULL_E2E=1` 及 `PACTUM_MIAOXIANG_API_KEY`、`PACTUM_MIAOXIANG_E2E_SYMBOL`、`PACTUM_MIAOXIANG_E2E_LIMIT_CENTS`、`PACTUM_MIAOXIANG_E2E_QUANTITY`（nightly e2e job 已接线，缺凭据/参数按文档硬失败）。
- **EMTL 实盘绝不连**（仅协议层/fake/样本）；妙想 e2e 用测试账户，结果留档。

## 质量门禁与分支策略

- PR 必需检查：fmt/vet、lint、`-race` 单测、MySQL `-race` 集成、回放/API 契约、构建、迁移校验、追溯矩阵完整性；`govulncheck` PR 先告警（报告入 PR）；main 分支保护 + 必需评审 + 禁止直接 push。
- **需求追溯**：`requirements.json` 中每条 `REQ-*` 至少一条映射或显式豁免（附期限）；P0 必须有映射且不得跳过；`TestTraceability` 与 CI 脚本共同校验，矩阵报告归档；缺映射/过期豁免失败（不是只查 P0）。
- **覆盖率**：核心包（`contract`/`pricing`/`account`/`engine`/`store`/`api`/`market`/`broker`）覆盖率报告全部上传；行覆盖 ≥80% 作为告警/防回退参考（保存 main 基线并在 PR 对比下降）；**不设全仓硬阈值**，重点 P0 行为与故障注入用例，禁止无断言凑数。
- **flaky**：禁止自动重试掩盖；失败用例记录并隔离（`t.Skip` 需附 issue 与期限）；仅真实网络 e2e 可重试且次数/结果显式报告。
- 允许失败项仅限 PR 阶段的 `govulncheck` 新公告告警（须 triage）；nightly 的 fuzz/e2e（凭据有效）/govulncheck/并发重复均为硬门禁；竞态/并发/脱敏/迁移/P0 用例始终为硬门禁。

## 安全、合规与供应链

- Secrets 仅 CI secret store/环境注入，不入仓库/日志/制品；PR 不授予 secrets；CI token 最小权限（`contents: read`）；禁止 `set -x`，依赖平台 secret masking + 测试内 canary。
- 日志事后扫描需 `actions:read` 与额外权限，当前不引入；覆盖范围明确为**in-process canary + platform masking**，其余靠代码审查与日志脱敏测试，不声称全量扫描。
- 依赖：锁定 `go.sum`、`go mod verify`、`govulncheck`；依赖升级由 Dependabot/Renovate 小批次评审；`gosec` 随 lint。
- 制品签名/SLSA provenance/镜像仓库：**发布阶段按部署方式再定**；先产二进制+checksum。
- 数据库账号分离：迁移账号 DDL、应用账号 DML；密钥不随库备份。

## 运维/发布验证

- 配置校验：启动/`pactum config check` 校验必填、age 密文配置解密与 keyring 内容/权限、非回环必须 TLS（或显式容器明文 HTTP 开关）、可信代理 CIDR；非法 fail-fast；CLI 单测/集成覆盖 age keygen/seal/rewrap/decrypt、`config check`、`caller`、`rekey`。
- 迁移门禁：发布前 `pactum migrate --dry-run`（或先迁移后部署），`serve` 只校验版本/checksum 不自动迁移；版本/checksum 双校验；DDL 账号与运行 DML 账号分离验证。
- 健康烟雾：部署后 `/healthz`、`/readyz`、401 鉴权、严格 JSON 400、DB 连接、无敏感响应；就绪前不切流量。
- 备份/恢复演练：nightly 或发布前用**合成/隔离测试库**（严禁恢复生产备份到 CI）验证 `mysqldump --single-transaction` 恢复、`pctm_schema_migrations`/关键表/引用一致性；密钥与密文分开保管；保留期与演练周期写入 checklist 并留档。

## 可测试性预留（实现必须支持）

- `clock.Clock/Ticker`；broker/行情 HTTP `http.RoundTripper`/`http.Client` 注入（回放录制响应）；仅测试可见的 engine `IDGen` 与 `Hooks`（生产恒 nil）；退避抖动/限流阈值/审计大小上限/提交超时可配置；迁移作为可调用库（`store.Migrate`）。
- 测试性能：`-short` 快速通道；独立库并发；CI 缓存；nightly 加长；`-race` job 与 `CGO_ENABLED=0` 构建 job 分离。

## Gate P 验证增补

- 领域单测：`internal/portfolio/stats_test.go` 覆盖 FIFO 部分匹配、未匹配卖出不计收益、盈利/亏损笔数、区间前累计起点、最大回撤、逐日费用缺失不填 0、`all` 区间与日历不足 fail-closed。
- 适配器单测：`internal/broker/emtl/gatep_test.go` 覆盖富快照字段/价格微元、`Market=B`→`.BJ`、非交易类 `side=other`、历史成交 `Wtrq` 回退/费用映射/缺 `Cjbh` 回退、999 行触顶递归拆分补齐；`internal/broker/miaoxiang/gatep_test.go` 覆盖富快照/委托名称与精度、缺失字段 null。
- API 集成：`internal/api/gatep_integration_test.go`（真实 MySQL）覆盖快照缓存与过期刷新、委托游标稳定分页与 `contract_id` 关联、成交费用/null、统计口径、跨 caller 404、非法查询/游标 400、日历不足 503、妙想 501、只读不新增登录。
- 真实只读核对：EMTL 实盘（不下单）验证快照字段、全量历史委托（1675 笔，含北交所/非交易类）与成交（1134 笔，含缺成交编号回退）完整返回、FIFO 统计与旧客户端按委托口径逐项一致（最近 10 个交易日已实现 2570.86、盈 13/亏 10，差异 0）；妙想模拟盘验证快照读写与能力矩阵（历史/成交/统计显式 501）。

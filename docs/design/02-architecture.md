# 架构与包划分

## 已确认

- 独立 Go 服务，不属于 Redshift 或任何现有项目。
- 部署形态：**单实例 + 外部 MySQL**；凭据使用 AES-256-GCM 加密持久化（多版本 `key_id` 文件密钥环；身份指纹使用独立 HMAC 密钥环；密钥不入库、与密文分开保管）、券商会话只在内存；同账户串行依靠进程内锁。
- 对外：HTTP + JSON，下游轮询状态与事件。
- 契约 schema 用**同仓库独立 Go 包**承载（建议路径 `internal/contract`），作为单一事实来源：
  - 契约类型枚举（基础 `buy`/`sell`、派生 `repeat_buy`/`repeat_sell`）、公共信封与各类型专属参数结构体、JSON 字段名
  - 参数校验
  - 信号种类与结构体
  - 契约/委托状态与事件常量
  - （可选）每类契约的纯状态转移函数，不碰 IO
- HTTP handler、执行引擎、存储、券商适配都只引用该包，不重复定义字段；校验只有一处。
- 状态机执行逻辑、IO、下单、行情、持久化不放进 schema 包。

## 参考实现与迁移边界

- 券商账户 / 协议层以现有 Rust 实现为准，Go 版**协议行为与数据结构保持完全一致**：
  - EMTL 实盘 = `emtl-rs` 的 `crates/core`（生产验证过的成熟实现）：Go 版的接口函数、输入参数、返回数据结构、结果/错误分类与 `emtl-rs` 一一对应（字段、语义不变），只做 Go 生态适配（命名、类型映射、`context`/`error` 习惯等），不改变协议行为。
  - 妙想模拟盘 = redshift-x `crates/trading/src/adapters/miaoxiang.rs`；统一账户语义与能力声明 = redshift-x `crates/trading/src/account.rs`。
- 只把协议 / 查询 / 回报层转换到 Go；不搬 redshift-x 业务逻辑，不迁移 `emtl-rs` 的 server / CLI 与文件会话持久化（券商会话只在内存；账号凭据按 `06` 加密持久化）。
- 验证码 OCR、会话管理等实现细节已由技术文档定稿（`docs/tech/10-ocr.md`、`02-broker-emtl.md`、`06-security.md`、`09-deployment.md`）；设计文档约束行为与边界。

## 已定包划分（详见 `docs/tech/01-project-layout.md`）

- 单二进制 `cmd/pactum`；`internal/` 包：`contract`（契约 schema/严格解码/校验/状态与事件常量，唯一事实来源）、`pricing`（纯函数）、`broker`（通用接口 + `emtl`/`miaoxiang`/`fake`）、`market`（tdx/fuyao + fake）、`account`、`store`（具体 Store + MySQL）、`engine`（单包内文件划分）、`clock`、`api`、`config`；测试辅助 `testkit`，根 `testdata/`、`test/e2e/`。
- 第一版**不**把契约 schema 抽成公共模块供下游 SDK 引用；`contract` 保留在仓库 `internal/contract`，如下游需要 SDK 另行立项/建模块（不属于第一版范围）。

# Changelog

本项目遵循 [Semantic Versioning](https://semver.org/lang/zh-CN/)。
0.x 阶段不保证 API 与配置向后兼容，**升级前请阅读对应版本的「升级注意」**。

格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)：
`新增 / 变更 / 修复 / 安全 / 升级注意`。

---

## [Unreleased]

---

## [v0.3.0] - 2026-12-04

对外集成：AI 客户端可以通过 **MCP 服务**按**个人访问令牌**接入平台，查看授权范围内的数据、
提交变更工单。写能力只到「提工单」，审批与执行仍在网页，审批闸门不动。
这一版的核心不是「多了一个协议入口」，而是**同一套权限与审计对两个入口都成立**：
MCP 不是新的执行路径，只是 querysvc 与建单编排的另一个调用方。

### 新增

- **MCP 服务**：`POST /api/v1/mcp`（MCP Streamable HTTP，无状态），8 个工具 ——
  `list_datasources` / `list_databases` / `list_tables` / `describe_table` /
  `query_sql` / `query_mongo` / `query_redis` / `submit_change_ticket`。
  写能力只到「提工单」，审批与执行仍在网页。不需要的部署可设 `MCP_ENABLED=false` 整体关闭。
- **个人访问令牌**：`access_token` 表（迁移 **0023**、**0024**）+「系统管理 → 访问令牌」页面。
  只存 SHA-256 哈希，明文仅在创建时显示一次。
- 审计新增 `token.create` / `token.disable` / `token.enable` / `token.delete` / `mcp.call`；
  查询与建单审计新增 `source` 字段（`web` / `mcp`），审计页把来源显示成中文入口名。
- 新增配置项 `MCP_ENABLED`（默认 `true`）与 `MCP_MAX_ROWS`（默认 `200`）。
- 令牌页顶部提供可直接复制的 MCP 客户端配置片段。

### 变更

- **令牌生命周期与 `v0.2.0` 不同**：原设计只有「本人撤销」，现在拆成三种语义 ——
  本人 **删除**（物理删除）、超管 **禁用**（保留行、可再启用）、超管 **删除**任何人的令牌。
  `revoked_at` 列保留兼容，读取侧统一当作「已删除」。
  **可用判定从「`revoked_at` 为空」扩成「三个时间戳全为空」**（迁移 0024 一并放宽了部分索引谓词）。
- **「系统管理」菜单对所有角色可见**（组内新增「访问令牌」，其余四项仍仅超管）。
  在此之前该分组整体只对超管渲染。
- 建单编排从 `ChangeTicketHandler.Create` 抽出为共享函数 `createTicket`，
  网页与 MCP 共用一份；`Create` 变为 HTTP 薄壳（行为不变）。
  **通过 MCP 提交的工单同样会写 `change.submit` 审计并发钉钉通知**，两个入口口径一致。
- Mongo / Redis 的参数归一抽到 `querysvc`（`NormalizeMongoInput` / `RedisSubject`），
  网页与 MCP 共用同一份判定。

### 升级注意

- **新增迁移 0023 与 0024**，启动时自动执行，均幂等（`db.Migrate` 无版本表，每次启动重跑，
  脚本已按此写成 `IF NOT EXISTS` 形态）。升级前请照常备份元数据库。
- 不配置任何新环境变量也能用：`MCP_ENABLED` 缺省为开，
  但**没有任何令牌时 MCP 端点一律 401**，等于没人能用。
  不需要 MCP 的部署建议显式设 `MCP_ENABLED=false`（端点回 404）。
- 结果脱敏仍按**列名关键字**匹配（`SELECT phone AS p` 不脱敏）。
  MCP 会把结果交给第三方模型，敏感表请从**目标库账号权限**层面收窄，详见 `SECURITY.md`。

### 修复

- **`notify.send` 审计曾整条静默丢失**：审计辅助函数在 MCP 路径上拿到的是 `nil` 的 gin 上下文，
  取客户端 IP 直接 panic，又被自身的 `recover` 吞掉——表现为「通知发了，但审计一条没落」，
  任何日志都看不出。现在显式判空并补齐两条入口的审计口径。
- **通过 MCP 提交的工单没有钉钉通知、没有 `change.submit` 审计**：两个入口的「登记与通知」
  此前是各自补的，MCP 侧漏了。已补在 `afterTicketCreated`，并在 main 显式装配 `MCPDeps.Audit`。
- **Redis 查询结果被整个 KeyValue 结构序列化后交给模型**，模型读到的是内部包装而非值，已改为只回值。
- **MCP 工具的数据源可见性存在 fail-open**：所有工具统一走同一口径判定，缺参数一律拒。
- 网页入口的 `change.submit` 审计改用落库后的说明，与 MCP 入口对齐。
- 探写权限失败的中文提示在一次重构中退化，已补回并加端到端令牌用例。

---

## [v0.2.0] - 2026-12-03

审计日志从「只写不读」变成可在界面上查询，并顺带调整了 `audit_log` 的表结构。

### 新增

- **审计日志查询页**（`/audit-logs`，仅超级管理员）。
  此前审计一直在写 `audit_log`，但平台没有任何读取入口——只有能连元数据库的人
  看得到，对日常使用而言审计等于不存在。现在可以按时间区间、操作类型、操作人、
  对象、关键字（库名 / 工单号 / SQL 片段）筛选，服务端分页。
- 新增接口 `GET /api/v1/audit-logs` 与 `GET /api/v1/audit-logs/actions`，
  路由中间件 + handler 内均校验 superadmin。
- `audit_log` 新增五列（迁移 `0021`）：
  - `object_type` / `object_id`：把原来 `datasource:14` 这种拼接字符串拆成
    可精确筛选的类型与编号（此前只能前缀匹配，查 `datasource:1` 会误中 `14`）；
  - `actor_role`：**操作当时**的角色快照。账号后续被提权/降权不会改写历史记录；
  - `subject`：主体名快照（数据源名 / 用户名），对象改名或删除后历史仍可读；
  - `summary`：写入时生成的一句话描述，列表直接显示。
  新增 `idx_audit_object` / `idx_audit_actor` / `idx_audit_action` 三个索引。

### 变更

- 审计列表的「对象」「做了什么事」「来源 IP」三列改为人类可读：
  `datasource:14` → 「数据源 #14（订单库）」；`::1` → 「本机 (127.0.0.1)」；
  detail 的原始 JSON 改为摘要句（如「工单 #42 · 库 shop · 第 1 条 · 影响 3 行」）。
  每行仍可展开查看未翻译的原始字段，用于核对。
- 操作人一列附带操作当时的角色标签。

### 安全

- **移除 `audit_log` 的防篡改触发器**（迁移 `0022`，见下方「升级注意」）。
  据此`audit_log` 的完整性保障从「表上触发器」改为「数据库账号权限 +
  平台不提供删除接口」。
- 加固：审计名称对照查询失败只降级为空表，不影响列表返回；
  审计写入始终发生在业务生效之后，名称查询带 2 秒上限，避免拖慢用户请求。

### 升级注意

> **本版包含数据库迁移，服务启动时会自动执行，无需手工操作。**
> 但有两件事必须提前知道：

1. **破坏性变更：`audit_log` 不再有防篡改触发器。**
   此前 `UPDATE` / `DELETE` 该表会被 `BEFORE UPDATE OR DELETE` 触发器拒绝
   （报 `audit_log is append-only`）。本版移除了它，理由：
   - 它挡不住真正有权限的人——`TRUNCATE` 不受行级触发器约束，一句就能清空全表；
   - 它让清理测试数据、修正写错记录、按合规删除过期数据都必须先 `DISABLE TRIGGER`，
     这个洞一开保护就已失效；
   - 它给了「审计不会丢」的错误安全感。

   **如果你的运维流程依赖过这个触发器阻挡误操作，请改为在数据库侧控制权限：**
   ```sql
   REVOKE DELETE, TRUNCATE ON audit_log FROM your_app_user;
   ```
   应用只需要 `INSERT` 与 `SELECT`。

2. **历史审计记录的新列为空。**
   `0021` 新增的五列只对**本版之后**写入的记录生效。旧记录在页面上会回退到
   按 `detail` 现算摘要，显示正常但精度略低（例如没有主体名快照）。
   迁移脚本**不回填历史数据**——回填需要临时禁用触发器，属于破坏性操作，
   如需回填请自行评估并单独执行。

- 未新增任何环境变量，现有 `.env` 可直接沿用。
- 未修改任何既有 API 的请求/响应结构，前端可独立升级。

### 已修复（随本版一并发布的问题）

以下问题都是在做审计功能时自审发现的，未曾在 `v0.1.0` 上单独发布：

- 摘要拼接：`「{name}」` 这类带引号的段落被误判为纯占位符，导致部分记录摘要整条为空；
- 模板分隔符依赖字面量匹配，少一个空格就会让整条模板失效；
- 数值字段（`user_id`、`bytes`）未特殊处理，界面上出现裸数字与裸字节数。

---

## [v0.1.0] - 2026-12-03

首个公开版本。包含：

- 受控只读查询：SQL（MySQL / PostgreSQL）、MongoDB、Redis 三类数据源，
  库级鉴权、行数限制、结果脱敏、全量审计。
- 数据更新工单：提交 → DBA 审批 → 自动执行 → 平台按执行前快照自动生成回滚语句；
  四类数据源全覆盖；执行失败逆序自动回滚。
- 授权申请与审批：申请粒度为数据源，审批时确定有效期与导出权限；
  授权变更即时生效（Casbin 策略即时刷新，兜底 60 秒定时重建）。
- 账号与权限：开发者 / DBA / 超级管理员三角色；账号管理仅超管，
  删除为逻辑删除；组仅用于归类，不承载数据权限。
- 消息通知：授权申请与工单关键事件推送到钉钉群机器人，配置仅超管可改。
- 部署：`docker-compose` 一键启动（元数据库 + 后端 + 前端镜像），
  含健康检查与容器冒烟。
- 安全说明见 `SECURITY.md`，支持版本策略以本文件与 Release 页面为准。

---

[Unreleased]: https://github.com/WangChengJin666/DataWarden/compare/v0.3.0...HEAD
[v0.3.0]: https://github.com/WangChengJin666/DataWarden/compare/v0.2.0...v0.3.0
[v0.2.0]: https://github.com/WangChengJin666/DataWarden/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/WangChengJin666/DataWarden/releases/tag/v0.1.0

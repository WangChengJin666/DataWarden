# AGENTS.md

## 项目概述

**DataWarden** —— 面向研发团队的数据审计工单平台，为开发人员提供生产数据库的受控只读查询能力。
Go + Gin 单体后端（`cmd/server`）+ React SPA 前端（`web/`），元数据库为 PostgreSQL。

当前状态：阶段一（地基 + 只读查询 + Redis 通道）已交付；阶段二的数据更新工单（审批通过自动执行、
回滚语句由平台按执行前快照自动生成、DBA 可回滚，四类数据源全覆盖）已交付；
阶段三（授权申请 / 变更工单的钉钉消息通知）已交付。
阶段四（MCP 服务 + 个人访问令牌）已交付，见文末「对外集成」。
定时执行工单（提交时可指定计划时间、审批通过后到点自动执行、24 小时补跑窗口）
在 `feat/scheduled-change-ticket` 分支上完成，见「定时执行工单」一节。

不显然的依赖：

| 依赖 | 用途 |
|---|---|
| `casbin/v2` | 权限策略，object 形如 `ds:<数据源ID>:<库>:<表>` |
| `pgx/v5` | 平台元数据库连接池（非业务库） |
| `go-redis/v9` | Redis 查询通道 |
| `mongo-driver/v2` | MongoDB 查询通道（go.mod 中为 indirect，实际使用） |
| `golang-jwt/v5` + `x/crypto/bcrypt` | 登录与密码哈希 |
| Ant Design 5 + CodeMirror 6 | 前端 UI 与 SQL 编辑器补全 |

Trino 联邦查询在 README 中列为远期规划，**代码里没有实现**，不要去找相关配置。

## 常用命令

```bash
# 后端
cp .env.example .env.local     # 首次；.env.local 含真实凭据，绝不提交
go run ./cmd/server            # 启动，自动执行 internal/db/migrations 下的迁移
go build ./...                 # 编译
go test ./...                  # 全量测试（PG/Redis 集成测试未配置 env 时自动 Skip）
go test ./... -short           # 只跑无外部依赖的单元测试
go vet ./...

# 前端（在 web/ 下）
npm install
npm run dev        # Vite :5173，/api 已代理到 :8080
npm run lint       # 实际是 tsc --noEmit，不是 ESLint
npm run build      # tsc -b && vite build，产物 web/dist
```

陷阱：

- **`.env.local` 需要 `source` 才影响测试**；服务启动时会自己读文件，但 `go test` 不会。
- `TEST_DATABASE_URL` 必须与 `DATABASE_URL` 不同，测试会建表删表。
- Redis 测试连 `TEST_REDIS_ADDR`（格式 `host:port/db`），所有测试 key 必须带 `dwtest:` 前缀。
- 仓库根目录与 `.run/` 下有已编译的 `server.exe` / `datawarden.exe`，属于本地产物，不要提交。

## 目录结构

```
cmd/server/main.go        # 唯一入口：配置 → 迁移 → 依赖装配 → 路由 → Casbin 定时刷新
internal/
  config/                 # 环境变量加载
  db/                     # pgxpool + migrations/*.sql（编号递增，只增不改）
  model/                  # 领域模型；Role.IsPrivileged() 是角色判定唯一入口
  store/                  # 元数据库读写：user / datasource / grant / grant_request / change_ticket
  store/env_store.go      # 数据源环境标签；内置「未分类」不可删改
  auth/                   # JWT 签发
  authz/                  # Casbin 封装、内置策略、授权 scope 解析
  adapter/                # 业务库连接层：mysql / postgres / mongo / probe，不含权限判定
  querysvc/               # 查询编排：鉴权 → 只读校验 → 限行 → 执行 → 结果处理（Rules，默认不脱敏）→ 审计
  changesvc/              # 工单语句校验（一条语句、禁止 DROP TABLE 等）与变更语句的执行编排
  notify/                 # 消息通知：Event / Notifier / Multi / Async + 钉钉实现；业务代码只依赖接口
  mcp/                    # MCP 工具注册（13 个工具），只做参数搬运与错误翻译，权限判定全在 querysvc / createTicket
  redisq/                 # Redis 查询与 SCAN 安全护栏
  audit/                  # 审计落库
  httpapi/                # Gin handler + middleware + router，每类 handler 配同名 _test.go
  httpapi/env_handler.go  # 环境管理接口（仅 DBA）
  httpapi/promote.go      # 跨数据源工单流转（旧名「跨环境流转」；复用 createTicket）
  testutil/
web/src/
  api/client.ts           # axios 实例、token 存取、全部接口封装
  pages/                  # Login / Query / Apply / Changes(我的工单) / ChangesNew / ChangeReview /
                          # Review / Datasource / Env / Grants / Groups / Users
  pages/changes/          # 工单页的共用件：useTickets.ts（列表+操作+弹窗状态）、
                          # ActionModals.tsx（详情/审批/回滚/无需回滚弹窗）、SubmitTab.tsx、shared.tsx
  AppLayout.tsx           # 侧边栏，菜单按角色渲染（一级分类 + 二级页面）
scripts/init.sql          # 手工初始化脚本（迁移之外的辅助）
docs/superpowers/         # plans / specs，内部设计资料
```

路由与菜单的关系（改动导航时两边都要动）：

| 一级菜单 | 二级页面 | 路由 |
|---|---|---|
| 日常查询 | 数据查询 / 申请授权（仅开发者） | `/query`、`/apply` |
| 数据变更 | 工单审批（仅 DBA，置顶）/ 提交工单 / 我的工单 | `/changes/review`、`/changes/new`、`/changes/mine` |
| 安全管控（仅 DBA） | 授权审批 / 授权管理 / 数据源管理 / 环境管理 | `/review`、`/grants`、`/datasources`、`/envs` |
| 系统管理（分组对所有角色可见，组内按角色过滤） | 访问令牌 / 用户管理 / 组管理 / 消息通知 / 审计日志 | `/tokens`、`/users`、`/groups`、`/settings/notify`、`/audit-logs` |

- `AppLayout.tsx` 的 `groupOfPath` 决定「进入某页面时自动展开哪个一级分类」，加页面必须补一条。
- 一级节点的 key 带 `group:` 前缀，与页面路径区分开。
- 旧地址 `/changes` 重定向到 `/changes/mine`，不要复用作别的页面。
- **`/apply`（申请授权）只对开发者开放**：dba / superadmin 本就免授权，
  菜单不渲染该入口，路由用 `RequireDeveloper` 把直接输地址的管理角色送回 `/query`，
  后端 `GrantRequestHandler.Create` 也会对 `Role.IsPrivileged()` 返回 **409**。
  **这里必须是 409 而不是 403**：`web/src/api/client.ts` 对任何 403 都
  `clearSession()` + 跳登录页，用 403 会把 token 陈旧的管理员踢进
  「登录 → 403 → 再登录」的循环。业务性拒绝统一用 409，与工单侧同口径。
- 工单相关的三个页面共用 `changes/useTickets.ts` 与 `changes/ActionModals.tsx`，
  新增工单类页面时优先复用，不要复制列表 / 弹窗逻辑。

新增一个后端功能的落位顺序：
`model`（数据结构）→ `internal/db/migrations/NNNN_*.sql`（若需改表）→ `store`（持久化）→
业务服务（`querysvc` 等）→ `authz`（若涉及新权限）→ `httpapi/xxx_handler.go` + `router.go` 注册 →
`web/src/api/types.ts` → `web/src/api/client.ts` → `web/src/pages/*.tsx`。

## 代码规范

**唯一权威来源是 `CONTRIBUTING.md`**，冲突以它为准。`README.md` 补充了架构说明与安全须知。

| 文档 | 核心要求 |
|---|---|
| `CONTRIBUTING.md` 提交时机 | 每完成一项任务**立即 commit**，不询问；一个任务一个 commit；禁止自动 push |
| `CONTRIBUTING.md` 提交前自查 | 逐行看 `git diff --staged`，禁止提交 `.env.local`、真实连接串、JWT 密钥、内网地址 |
| `CONTRIBUTING.md` 分支与提交信息 | `feat/<简述>`、`fix/<简述>`；Conventional Commits（feat/fix/docs/refactor/test/chore） |
| `CONTRIBUTING.md` 代码规范 | `go vet` 通过；新增逻辑必须有测试；注释用中文，公开函数必须写用途说明 |
| `CONTRIBUTING.md` 安全红线 | SQL 必须参数化；禁止 Redis `KEYS`/`FLUSHALL`/`FLUSHDB`；权限判定只在 `querysvc`，不在 adapter |
| `SECURITY.md` | 漏洞报告流程 |
| `.editorconfig` | UTF-8 / LF，Go 用 tab，前端 2 空格，Markdown 保留行尾空格 |

## 项目特定注意

- **换行符是 CRLF**：所有 `.go` 与前端源文件实际存为 CRLF，`.editorconfig` 写的是 LF。
  因此 `gofmt -l` 会把几乎所有文件都报出来——**绝不要整体 `gofmt`/统一换行**，只做局部 Edit。
- **`SyncGrants` 会清空整个 p 段**，内置 `dba`/`superadmin` 策略不在数据库里，会被一起清掉。
  凡调用 `syncAuthz` 之后**必须补一次 `reAddBuiltinPolicies`**，否则刷新一次策略管理角色就全线 403。
- **内置策略对象必须是四段 `ds:*:*:*`**（`authz.BuiltinPolicyObject`）。写成 `ds:*` 在 object 段数变化时会静默失效。
- **`internal/authz` 里 `model` 被 casbin 占用**，引用项目自己的 model 包必须用别名 `appmodel`。
- **Casbin 策略在内存里**，授权过期只体现在数据库，靠 `AUTHZ_REFRESH_SEC`（默认 60s）定时重建回收；
  吊销与审批走即时刷新路径。改动鉴权时别把定时刷新删掉。
- **角色判定统一走 `model.Role.IsPrivileged()`**，不要在别处重复写 `role == "dba" || role == "superadmin"`。
- **权限判定必须在 `querysvc` / handler 层，不能在 `adapter` 层**——adapter 只管连库。
- **跨切面调用（通知 `notifyEvent` / 审计 `auditEvent*`）必须自己吞掉错误与 panic**：
  它们都发生在「业务已落库、语句可能已执行」之后，任何冒泡出去的 500 都会让
  操作人以为没成功而重试——对回滚类工单重试是让语句再跑一遍。通知侧已由
  `httpapi.Safe` 统一包住，审计侧在 `audit_helper.go` 里各自 `recover`。
- **路由注册顺序**：`/datasources/test` 必须写在 `/datasources/:id` 之前，否则 `test` 会被当成 id。
- **开发者与 DBA 的数据源接口是两套**：`GET /datasources` 仅 DBA（返回 host/port/username），
  开发者用 `GET /grants/mine` 拿自己可查的数据源。
- **数据源「免申请查询」开关（`datasource.open_query`，迁移 0040）**：
  开启后所有 developer 无需申请即可查询该数据源，效果**等同整源授权**——查询 / 元数据 /
  Redis key 候选 / 提交变更工单 / 结果导出全部放行。
  - 实现上**不写 `grant_record`**，而是给 `developer` 角色补一条 `ds:<id>:*:*` 策略
    （`authz.AddOpenDatasourcePolicies`），所以判定层与普通授权是同一条路径，没有第二套事实。
  - 补挂必须在 `SyncGrants` **之后**（它会清空 p 段），与 `reAddBuiltinPolicies` 同一个陷阱；
    顺序由 `cmd/server` 的 `syncAuthz` 保证。
  - 改开关走 `DatasourceHandler.OnChange` 即时重建策略——关掉开关等于收回权限，
    不能等 `AUTHZ_REFRESH_SEC` 的定时刷新。
  - 申请页上开了开关的数据源**按钮置灰**（「无需申请」），且 `POST /grant/requests` 回 **409**
    （`GrantRequestHandler.Create` 判 `ds.OpenQuery`）：免申请数据源没有 `grant_record`，
    只靠「已申请」那道闸门拦不住，会往审批队列里塞 DBA 没法处理的单子。
    **该 409 必须排在 `apply_enabled` 判定之前**：两者现在都是 409（业务性拒绝统一 409，
    403 会让前端清会话跳登录），顺序只影响文案——颠倒会把「这个源免申请」误报成
    「这个源不开放申请」。
  - **免申请的口径一律走策略层，不读 `open_query` 列**：MCP 的 `datasourceForTool` 曾按
    `ds.OpenQuery` 早退，绕过了账号状态与角色（g 段只绑 active 的 developer），
    停用账号可经 MCP 枚举开放数据源与 Redis 的全部 db 号。现在改判
    `Enforce(ds:<id>:*:*)`。`MyDatasources` 的合并段同样带 `active + developer` 条件。
  - **Update 是全量覆盖**：`open_query` 用 `*bool`，**缺省即不改**（与 `env_id` 的 COALESCE 同一口径）；
    把没传当 false 会让旧版前端 / curl 的一次 PUT 静默关掉开关。审计同时记 `open_query_before`
    ——权限开关「从开到关」必须可追溯。
  - **策略重建的失败窗口**：`syncAuthz` 现在把 roles / grants / openIDs **三份数据先读齐再动策略**
    （读失败发生在清空 p 段之前），调用方（`refreshAuthz` 与定时任务）**无论成败都补
    `reAddBuiltinPolicies`**；`OnChange` 用 `context.WithoutCancel` + 独立超时脱离请求 ctx。
    早期把 openIDs 查询放在 `SyncGrants` 之后，平台库瞬断会让管理角色全线 403 到下次刷新。
  - **两处不走 Casbin、需要单独放行**：`store.CanExportDatabase`（导出闸门读 `grant_record`）、
    `store.MyDatasources`（查询页下拉）。改开关语义时这两处要一起改，否则会出现
    「能查不能导出」「能查但下拉里没有」。
    `MetadataHandler.datasourceForTool`（MCP 的「能不能碰这个数据源」）**现在走 Casbin**
    （判 `Enforce(ds:<id>:*:*)`），不需要单独放行——早期它按 `ds.OpenQuery` 列早退，
    绕过了账号状态与角色，已改。
- **`GET /datasources/:id/schema`（编辑器字段补全）不再「整库无权限就 403」**：
  申请人还没拿到授权时也要能打字（提交工单页有补全），整库回 403 会让前端拦截器
  清会话跳登录，把「没授权」误报成「权限已变更」。现在的口径是
  整库 / 整源授权 → `ListSchema` 全量；**只授了部分表** → 不连库、按 scope 里的表名
  逐表 `ListTableSchema`（`listGrantedSchema`），不把无权表名读进进程；一张都没授到才 403。
  前端调用它时带 `skipAuthRedirect: true`（见 `client.ts` 的模块声明），
  否则拦截器照样清会话。**别再把这里的 403 当成身份问题处理。**
- **流转的唯一硬约束是「数据源类型相同」**，没有实例组、也不做任何名称配对：
  `promoteTicket` 只判 `dstDS.Type == srcDS.Type`，目标数据源可以是**任意**同类型数据源。
  **不要**把「同组」「同应用」「环境名相似」「库名相同」重新加回校验——
  一个环境里有两个同名库是常态，按名字配对会把 A 团队的测试单流转到 B 团队的
  生产库；而「该不该往那台库走」是操作人与审批人的判断，平台用一个必须提前维护
  准确的归类去代替判断，维护不到位就直接卡住流转。类型是唯一「必然导致失败」的事实：
  把 MySQL 的语句与平台生成的 MySQL 形态回滚发到 PostgreSQL，语法与回滚都跑不通。
  用例 `TestPromote_AnySameTypeDatasource` 钉住了这条（跨应用、无环境标签也要能流转）。
- **环境标签只做展示与配色，不参与任何判定**：`datasource_env` 的 `sort` 只排序，
  不定义流转方向，也不是权限依据。别拿它当「哪个环境更该先上」的判断。
- **流转记录的唯一约束是防重复流转的唯一事实**：`change_ticket_promotion.source_ticket_id`
  UNIQUE。不要在 handler 里用「先查再插」代替它——两个人同时点（或双击）时，
  两次都会查到「没流转过」。冲突翻译成 409，不暴露唯一约束名。
  建单**之后**才写记录：反过来会在中途失败时留下一张永远无法重建的挡板，
  把原单永久锁死。极端情况下回 **201** + `promotion_recorded:false`，前端用
  warning 弹窗（不是 success）——当成功报的话人会再点一次，那就是第二张生产单。
- **撞 UNIQUE 时的补偿必须用 `Discard`，不能用 `Cancel`**：`Cancel` 是「申请人撤销
  自己的单」，只认 `pending` / `approved`；而撞 UNIQUE 的那一刻，本次刚建的新单可能
  已被自动执行链路推过 `approved`、甚至已进 `executing`，用 `Cancel` 必然拿到
  `ErrTicketState`，「已自动撤销」就成了谎话，残留一张没人知道的生产待审批单。
  `Discard` 不按状态判，只认两条证据：**建单人 == 操作人**，且**没有任何子单
  `executed_at` 非空**（有语句真跑过就不能作废——那等于把「改过什么」抹掉）。
  它只该用在「平台自己的补偿」这条路径上，不要拿它替代用户侧的撤销。
  撤不掉时如实回 201 + warning（文案里不许出现「已撤销」），并写进 `change.promote`
  审计的 `warning` 字段，否则事后没人能追这张单是谁建的。
  非撞车的「写流转记录失败」同样写 `warning`——两种降级都要留痕。
- **被拒的流转也写审计**（`change.promote_denied`），不记 `change.promote`：
  后者意味着「确实建了一张新单」，混进来会让「按动作统计流转次数」失真。
  不记被拒的话，有人反复把 partial_failed 的单往生产推，事后一条痕迹都查不到。
- **`GetPromotionBySource` 报错必须中止建单**（500），不能当「没流转过」放行：
  它和 `fillPromotedTo` 是两条独立 SQL，中间一次瞬断就可能两边不一致；
  放行的后果是再建一张生产单，最终防线 UNIQUE 撞车后的补偿本身也可能失败。
- **`GET /datasource-envs` 只对 DBA 开放**（环境清单能推断出
  有几套生产集群），而前端拦截器对 403 一律 `clearSession()`。工单列表页要给
  环境标签配色，所以 `listDatasourceEnvs()` 带 `skipAuthRedirect: true`，且
  **只在 DBA 身份下发请求**：否则开发者打开「我的工单」会因为一个配色请求被踢下线。
- **数据源密码加密存 `datasource.password_enc`**（AES-256-GCM，迁移 `0041`），
  主密钥是**必填**环境变量 `DATAWARDEN_MASTER_KEY`（32 字节 base64，缺失/长度不对直接启动失败）。
  加解密收口在 `internal/secret` + `store.DatasourceStore`，上层不感知；
  `NewDatasourceStore` 必须传 cipher（传 nil 直接 panic，**不做明文退化**）。
  - 解密失败必须报错，**绝不能退化成空密码**（会表现为「账号密码错」，DBA 会去改目标库密码）。
  - `HasPassword` 按存储形态判（密文列或遗留明文列非空），不按解密结果判。
  - Update 留空密码 = 两列都不动；传新密码则写密文并清空明文列。
  - 启动时 `BackfillPasswords` 把遗留明文加密并清空，幂等可重跑，失败即启动失败。
  - **任何接口都不回显密码**（含 DBA 详情接口），前端留空 = 不修改。
  - **读取分两路，别混**：`Get` 严格（解密失败报错）给执行路径（查询 / 工单 / 测试连接 / MCP）；
    `GetForEdit` 与 `List` / `ListApplyable` 容忍（标记 `PasswordUndecryptable`、密码留空）。
    理由是恢复能力：换错主密钥后若列表与编辑都 500，DBA 无法「在界面上重填」，
    一次误配就等于所有数据源永久不可用。执行路径绝不能拿空密码去连库。
  - 错误信息**不回显主密钥指纹**（`secret.Open` 的 ErrKeyMismatch 不带 current kid）；
    指纹只进服务端启动日志。handler 侧 `Get` 失败一律 `isDatasourceMissing` 分流，
    其余 500 + 通用文案，不把 `err.Error()` 吐给前端。
  - 安全边界：只防元数据库只读访问 / 备份泄露 / 拖库；**防不住拿到服务器进程权限的人**。
- **查询鉴权粒度是「数据源 + 库」**：Casbin object 形如 `ds:<id>:<库>:*`，对该库有 read 权限即可查库下所有表。
  SQL 请求的 `tables` 是**选填**，只进审计明细，**不参与鉴权**——SQL 实际访问哪些表由数据库决定，
  按请求体里的表名鉴权等于允许用户少报一张表绕过。缺库返回 `ErrNoDatabase`（fail-closed），缺表不是错误。
  Mongo 同理：`ds:<id>:<库>:*`，集合名只用于定位查询目标。
- **数据源不配置「可申请范围」**：`apply_enabled` 打开即可申请，
  `datasource.apply_scopes` 列已废弃（迁移 `0007`，读取侧忽略）。
- **申请粒度是数据源，不是库**：申请页不选库，落库 scope 固定为
  `authz.ScopeAllDatabases`（`"*"`），NormalizeScope 归一成 `*:*`，
  生成策略 `ds:<id>:*:*`。因此**不要**再把裸 `*` 当成非法输入拦掉
  （那是新的正规写法）。`**` 与 `*:*` 仍被 NormalizeScope 拒绝；
  其中 `*:*` 在展示层（`store.normalizeForDisplay`、前端 `isAllDatabasesScope`）
  额外认作整源，因为它可能由手工改库写入、语义无歧义，但**鉴权侧会跳过它**
  （不生成策略），属于「能显示、不生效」的脏数据。
  存量库级授权 `<库>:*` 仍然兼容。
- **`metadata.tablesFor` 不需要判断整源授权**：`ds:<id>:*:*` 会经 keyMatch
  命中库级通配判定 `allowed(uid, dsID, db, "*")`，直接走 `listAllTables`。
  曾在这里加过 `isAllDatabasesScope` 分支，实测不可达（已删除）——
  不可达的「防护」会让人误以为判定写在这里，而真实判定在 Casbin 策略表。
  顺带注意 `splitScope("*")` 返回的库名是 `"*"`，与真实库名永不相等；
  整源授权不会走到按 scope 裁剪的分支，所以这不会造成漏表。
- **Redis 鉴权的 `KeyCandidates` 末尾那个 `"*"` 不能删**：整源授权对 Redis
  生效完全依赖它拼出 `ds:<id>:<db>:*`。
- **Redis 数据源不绑定 db**：`ds.Database` 对 Redis 恒为空（`toModel` 强制清空），
  db 号由请求携带——`/query/redis` 与 `/query/export` 的 `db` 字段（int，缺省 0）、
  工单的 `database`（字符串，提交时校验非负整数）。`RedisTargetFactory(ctx, id, db)`，
  连接缓存 key 是 `(数据源, db)`（一个 client `SELECT` 后固定在一个 db，按 id 缓存会串库）。
  鉴权对象 `ds:<id>:<db>:<key>` 的 db 段必须用请求里的 db，不能用别的值回落。
- **Redis 的 db 候选列表**：`GET /datasources/:id/databases` 对 Redis 返回实例上**全部** db 号
  字符串（`"0"` / `"1"`…，数值排序）加 `non_empty`，**不按授权过滤**（db 号只是小整数，不泄露业务；
  按授权过滤会让旧口径 `ds:<id>:0:*` 的人只看到 db 0、未授权的申请人永远为空。闸门在查询 / 导出 / 提交时）。
  数据来自 `redisq.Client.ListDBs`：`INFO server`（cluster → 只有 db 0）、`INFO keyspace`（非空 db）、
  `CONFIG GET databases`（数量；被 ACL / rename-command 禁掉时改用 `probeDBCount` 逐 db `SELECT` 探测，
  上限 256）。响应还带 `scan_max_keys`（REDIS_SCAN_MAX_KEYS）：Redis 的「限 N 行」= 模糊查询最多返回的
  key 数，前端输入框按它封顶；精确 key 恒为 1 条。`Client.ScanLimit` 让 limit 在 SCAN 循环里生效，
  不是扫满再切。前端做 AutoComplete（可选可填）是因为探测有上限。
  redisq 包里**不能出现名为 `Keys` 的方法调用**（`safety_test` 按方法名扫，解析 keyspace 用字符串处理）。
- **Redis 前缀授权向下覆盖**：对目标 key 逐级向上生成候选，任一命中即放行；`redisq/safety_test.go`
  通过解析源码强制"不使用 `KEYS`"，有人写了会直接测试失败。
- **MongoDB 用白名单而非黑名单**校验命令，`$out`/`$merge` 在解析阶段拒绝。
- **Mongo 变更允许 `createIndex`（用户提交），必须显式写 `name`**；回滚是 `dropIndex(名字)`，`dropIndex` 只在 rollback 路径放行。执行前集合里已有同名索引时执行侧改名（`<名字>_dwrollback`，`freeIndexNameFrom` 是生成侧 `indexNameForRollback` 与执行侧 `mongoFreeIndexName`**共用**的唯一拼接规则，别在任一侧另写一份），子单带告警。**只接受两个参数**：`createIndex(keys, options)` 或键与选项同层的一个文档；第三个参数（`commitQuorum`）与老式 callback 一律拒绝——静默丢弃会让「写了 unique 却没生效」。**快照只反映提交那一刻**：提交时未占用、执行前被别人建了同名索引时，提交阶段生成的回滚会指向原名（误删）。所以执行成功后必须用执行期回报的实际索引名（`MongoChangeSnapshot.IndexNameUsed`，经 `MongoIndexCreator.ExecIndexed` 拿回）**重算回滚语句**，与 INSERT 执行后补主键同一套机制——不要在 `changesvc.ExecuteChange` 里对 `MongoCreateIndex` 提前 `return`。落库终点：`ExecuteChange` 重写 `RollbackSQL` 并复制快照填 `IndexNameUsed` → `runItem` 里 `saveGeneratedRollback`（`httpapi/change_ticket_run.go:993`）→ `Tickets.UpdateItemRollback`（`store/change_ticket_store.go`）把 `snapshot` JSONB 整份覆盖，`index_name_used` 因此落进工单快照；**装配不上回报能力时必须报错**（`ExecuteChange` 里 `indexUsed == nil` 走不到正常路径就是装配错了），不能静默保留提交时那份「预览」——那份名字在撞名时一定是错的，落库后回滚会删错索引。`executeRaw` 也只对 `Op == MongoCreateIndex` 走带回报的 `ExecIndexed`：它对每条命令调一次 `MongoChangeTarget` → `DirectClient()`，配了 `readPreference` 时每次都 `newMongo`，回滚清单上千条会拖垮执行。撞名时**先比键**（`mongoKeysEqual`）：键相同则不改名（交给 CreateOne 走服务端语义——完全一致就幂等成功、选项不同就报 IndexOptionsConflict），只有键不同才改名为 `<名字>_dwrollback`；否则会把「同名同键」的索引静默复制成一个重复索引（多占存储与写放大，用户毫不知情）。候选名本身被占用时继续找 `_dwrollback_2`…（`indexNameCandidate`）。回滚执行 `dropIndex` 时只容忍**服务端错误码 27（`IndexNotFound`）**（`mongoIndexNotFound`，`mongo.CommandError` 的 `Code == 27 || Name == "IndexNotFound"`，不靠英文文案匹配）：目标「删掉这个索引」已达成，报错会让整单回滚停在这里；权限 / 网络错误照常抛出。
- 索引选项只收 `name` / `unique` / `sparse` / `hidden` / `expireAfterSeconds` / `partialFilterExpression`（`isMongoIndexOption` 与 `splitMongoIndexModel` 的 switch 一一对应）；`collation` / `weights` / `2dsphere` 等重建不了，`isKnownUnsupportedIndexOption` 一律拒。键取值只认 `1` / `-1` / `"text"` / `"hashed"`（`indexKeyValueText`，double 的 `1.0` 也认），校验在 `mongoIndexKeys`——**合并 options 的分支也必须过它**，只拼不校验会放过 `{"status": 0}`。**选项的取值类型同样在提交时校验**（`unique`/`sparse`/`hidden` 布尔、`expireAfterSeconds` 非负整数秒、`partialFilterExpression` 文档），两参写法与键选项同层写法走同一套——别等到 `splitMongoIndexModel` 在执行期才报。
- 本地诊断可用临时 Go 程序走 pgxpool，用完删除临时目录，不要留在仓库里。

## 数据更新工单

- **允许的语句**：SQL DML；结构变更只放开「新增」类——`ALTER TABLE … ADD [COLUMN] 列名 类型`（回滚
  `DROP COLUMN`，含 MySQL 的 `ADD COLUMN (a INT, b INT)` 括号写法）、MySQL 的 `ADD [UNIQUE] INDEX 名 (…)`（回滚
  `DROP INDEX 名`）/ `ADD PRIMARY KEY`（回滚 `DROP PRIMARY KEY`）、PostgreSQL 的 `ADD CONSTRAINT 名 PRIMARY KEY|UNIQUE`
  （回滚 `DROP CONSTRAINT 名`）、`CREATE TABLE 表名 (列定义 …)`（回滚 `DROP TABLE`）、`CREATE [UNIQUE] INDEX 名 ON 表 (…)`
  （回滚 MySQL `DROP INDEX 名 ON 表` / PG `DROP INDEX [CONCURRENTLY] 名`）。同一 ALTER 多个动作回滚**逆序**；
  无名索引 / 主键 / 约束一律拒（名字自动生成，回滚不知删谁）。
  同一 ALTER 重复新增同名对象拒（回滚会拼出两个一样的 DROP）；重复判定 `ddlDupName`：MySQL 列 / 索引 /
  约束名不带引号与带引号都**不区分大小写**（一律折小写），PG 带引号按原样、不带引号折小写。
  回滚语句用原文的 `raw` 拼名，不受折小写影响。语句的结构化部分之后统一过 `ddlScanTail`：索引 /
  约束列清单后只认选项（`WHERE` 之后只拒改结构的动词，括号 / 函数 / 子查询放行；deny 表含 `CHECK` / `EXCLUDE`）、列定义与建表表选项拒 DDL 动词与 `REFERENCES`；
  再接别的改动就拒。`TABLESPACE` / `PARSER` 后按原文读一个标识符，读不出（数字、括号、到结尾）就拒。
  **遮罩按方言**（`maskSQL`，`hashComment=true` 即 MySQL）：反斜杠转义只在 MySQL 的 `'` / `"` 里认（反引号不认），
  PG 只认 `E'…'` 的反斜杠；美元引用只在 PG、且 `$` 处在词首时认（前一字节不是标识符字符 / `$` /
  **≥0x80 高字节**——PG 标识符允许高字节，`é$tag$` 是一个标识符，第五轮的 Critical）；没闭合的字面量在
  `parseChangeSQLStripped` 一律拒（`unclosedLiteral`）。第四轮审查的 3 个 Critical 全是遮罩比数据库
  多吞了（PG `'a\'`、MySQL `"\"`、`c$y$z`）导致尾巴在遮罩里消失。前端 `parse.ts` 的 `maskLiterals` 同规则。
  入口拒 MySQL 可执行注释 `/*!`、代码里的分号、词中间夹注释（`ddlEntryRejected`，看 `masked` 判前一字节，
  免误伤 `COMMENT 'x--y#1'`）。已知低频误拒列在 `sqlddl.go` 文件头，别去"修"它们除非用户要。
  **不要再用「选项白名单 + 进入 WHERE 后全放行」的写法**：第二轮审查证实 `WHERE 1=1 DROP COLUMN b` 会漏。它们的回滚只看语句本身，不读表结构、不取行快照
  （`changesvc/sqlddl.go` 自写解析——sqlparser 不认 `ALTER TABLE … ADD COLUMN c INT`，ALTER / CREATE
  在 `parseChangeSQLStripped` 里先于 sqlparser 分流）。`IF EXISTS` / `IF NOT EXISTS` 一律拒绝：目标已存在时
  前向不报错也不生效，回滚却会删掉原有的表 / 列。禁止 `DROP TABLE` / `DROP DATABASE` / `DROP SCHEMA` / `TRUNCATE`
  （回滚语句恢复不了数据）。回滚语句由平台生成（提交时传的 `rollback_sql` 被忽略），生成的回滚
  放宽允许 `DROP TABLE`（建表类工单的回滚只能是它），仍禁止 `DROP DATABASE`。
  前后端各有一份词法实现（`web/src/sql/parse.ts` 的 `countStatements` / `splitStatements` / `startsWithKeyword`、
  `internal/changesvc`），改规则时两边都要改。
  `web/src/sql/parse.ts` 的 `maskLiterals` 是补全与拆分共用的字面量遮罩：默认模式只遮 `'…'`
  （补全依赖它保持等长，不要改语义）；`{identifiers:true}` 模式额外遮 `"` / `` ` ``（供拆分 /
  `countStatements` 用，取别名 `maskStrings`）。PostgreSQL 美元引用 `$$…$$` / `$tag$…$tag$` 的
  tag 正则必须与后端 `dollarTag` 一致（**空 tag 合法**），否则前后端拆分结果不同、后端会拒。
  **`#` 到行尾只对 MySQL 是注释**（后端 `changesvc.Dialect` / `maskLiterals(sql, hashComment)`，
  `dialectOf(ds.Type)`；前端 `maskLiterals` 的 `mysqlHash`，由 `splitStatements` 等的 `dialect` 参数传入，
  提交页按所选数据源类型给）。`#>` / `#>>` 是 PG 操作符，两边都不算；补全的默认模式不认 `#`。
  不认的话 `UPDATE user SET status = 1 # x` 换行接 `WHERE` 会被拆成不带 WHERE 的全表更新；
  反过来对 PG 认 `#` 会把 `SET a = 1 # 2; WHERE` 的后半截当注释吞掉。**前端调用这些函数、且知道目标库类型时必须传 `dialect`**。
- **一张工单 = 一个父单 + N 条子单（迁移 0015）**：`change_ticket` 是父单（用户眼里的那一张单子：
  变更说明 / 审批 / 整体状态 / 整单回滚），`change_ticket_item` 是子单（一条语句：执行 / 快照 / 回滚的粒度）。
  **变更说明只有一栏 `description`（迁移 0017）**：早先分开的 `title` / `reason` 已合并，接口只认
  `description`（旧调用方带 `title` / `reason` 时由 `mergeTitleReason` 拼成一段兜底）。父单 `title`
  列保留给列表展示，值从说明首行推导（截 100 字），不是用户填的另一栏。
  **所有工单都是「父 + N 子」，N=1 是常态，代码里没有单语句 / 多语句两个分支。** 前端一个编辑器直接提交，
  不拆单、不确认顺序；`statements` 数组按书写顺序给出，**后端不拆分**，`CreateTicket` 单事务建父单 + 全部子单，
  上限 20 条。父单 `sql_text` 是整段原文（展示与审计），执行的是子单的 `sql_text`。
  子单顺序约束写在 store 的 `BeginItemExecute` / `BeginItemRollback` 的同一条 UPDATE 里
  （`NOT EXISTS` 前序未 executed 不能执行 / 后序仍生效不能回滚 → **整单回滚必须逆序**），不要改成先查再改。
  一张工单不是事务：某条**确定执行失败**即停，并由平台**自动逆序回滚**此前已生效的子单
  （`runTicket` 里的 autoRollback，复用 `rollbackItems`，与手动整单回滚同一套规则，结果行带 `auto_rollback`）。
  占位没确认 / 状态没记上（`persist_failed`）时不自动回滚：子单在表里可能仍是 executing，会被顺序约束挡住。
  父单状态由 `ticketDerivedStatus`（SQL 表达式）从子单重算：有 failed 子单时按「有没有 executed 子单」落
  `partial_failed` / `failed`，全部 executed 才是 `executed`；**有 rolled_back 子单且没有 executed 时落 `rolled_back`**
  （自动回滚撤干净了，报 failed 会让人以为改动还在）；重算只在**没有子单处于 executing** 时做。
  `rollback_failed` 可重试（`BeginTicketRollback` 放行它）；`Cancel` 放行父单 `pending / approved` 并同事务取消子单。
  「继续执行」= `BeginTicketExecute` 续跑分支：父单 `failed / partial_failed`、没有任何子单已回滚、无 executing 子单，
  同事务把失败的那一条推回 `approved` 并在 `exec_error` 追加 `resumeNote`。已回滚过的工单不能续跑（重做一遍撤掉的改动）。
  列表一行一张父单；子单只在详情的「执行明细」折叠表里出现（`itemColumns`），recover / 无需回滚的按钮也只在那里。
  操作遇到无响应（`isNoResponse`）要关弹窗 + 提示「不代表没有执行」+ 刷新，回滚弹窗尤其必须关（再点一次回滚语句会重跑）。
- **整张工单是单个 HTTP 请求串行执行**：前端超时按「单条上限 × 条数」给（`approveChangeTicket` 等的 `count` 参数），
  超时只提示「不代表未执行，请刷新」，不要改成前端逐条循环（顺序由后端 store 保证）。
- **复用数据源账号，不新增写账号**：提交时用 `adapter.WriteProber` 探测（MySQL 解析 `SHOW GRANTS`，
  PG 查 `pg_roles` / `role_table_grants`），只读账号直接 400。探测是尽力而为，执行失败才是最终裁决。
- **变更语句走 `adapter.Executer`，永远不走 `Query`**：Query 会加 LIMIT / 包子查询，会改写语句语义。
  权限判定在 handler，不在 adapter。
- **防双执行靠 store 的条件更新**：`BeginItemExecute` 只认子单 `approved → executing`，
  `BeginTicketExecute` 只认父单 `approved`（首跑）或 `failed / partial_failed`（续跑）→ `executing`；
  `BeginItemRollback` 用 `rollback_by IS NULL` 占位，`BeginTicketRollback` 对父单同理。
  不要在运行期把 `executing` 改回 `approved`——只有启动时的 `RecoverStuck`（子单推回 approved、父单重算）可以
  （单实例下进程起来了就说明没有执行者在跑）；运行期的出口是 `RecoverItem`（见下）。
- **执行失败返回 200 + 工单最终状态**，不是 500：语句已经在目标库跑过，
  500 会让人以为没执行而再点一次。
- **无授权不用 403**：前端把 403 当成「权限被改」会强制重新登录，业务拒绝用 400 / 409。
  工单**允许自审**（提交人 = 审批人，靠 `reviewer_id` 与审计留痕）；授权申请仍禁止自审。
- 审批请求会同步等语句执行完（`CHANGE_EXEC_TIMEOUT_SEC`，默认 300 秒），前端执行类请求超时放宽到 10 分钟。
- **可回滚行数上限是配置**：`CHANGE_SNAPSHOT_MAX_ROWS`（`config.ChangeSnapshotMaxRows` → `changesvc.Service.MaxSnapshotRows`，
  缺省 `changesvc.DefaultMaxSnapshotRows` = 50000，`config.DefaultChangeSnapshotMaxRows` 必须与它相等）。超过上限的语句在提交时
  就被拒（`Truncated` + 提示带上限值），不是常量、不要再写死 1000。
- **回滚语句逐行一条、分批发送，且必须在一个事务里**（`changesvc.SplitSQLStatements` 拆分 → `adapter.BatchExecuter.ExecManyInDatabase`，
  MySQL / PG 都走 `batchExec`：`BeginTx` + 逐条 Exec，任一条失败整体撤回并在错误里带「第 i/n 条」）。原因：MySQL 连接默认不允许
  一次发多条语句（1064），且中途失败留下半截时，再点一次回滚会在已补回的行上撞主键。拆分只认代码部分的分号
  （值里带 `;` 不拆），只剩注释的段落丢弃（零命中的回滚就是一条 `-- 说明`，发给 MySQL 报 1065）。
  不支持分批的 adapter（测试替身）退回整段一次 `ExecChange`。**`execSQL` 必须收到带超时的 `execCtx`**，传父 ctx 会让单条超时失效。
- **多表 UPDATE / DELETE 可回滚（MySQL + PG）**：`plan.Joined=true` 时 `Tables` 是语句里全部表、`Modified` 是被改表下标、
  `From` / `Where` / `OrderBy` 是**原文片段**（`clauses` 按 `maskLiterals` 等长遮罩找顶层关键字截取，`clauses.code` 用
  `maskComments` 剥掉片段尾部的行注释——`-- x` 后的换行被 TrimSpace 吃掉会让后面拼的 LIMIT 被注释吞掉；`c.end` 以 WHERE
  为边界只能用于 FROM 清单，`clauseSpans` 取 WHERE / ORDER BY 时要用 `endBefore`，否则片段起止同一点、静默为空）。不要用 sqlparser 回写 WHERE /
  FROM——它会丢标识符引号、把 PG 的 `#` 当注释（`#>` 会被截断）。PG 的 `UPDATE ... FROM` sqlparser 解析不了，走
  `parsePostgresJoin` 自写解析（清单只认逗号分隔具名表 + 别名，`ONLY` 被 `dropOnly` 剥掉）；PG `DELETE FROM t USING u` 会被 sqlparser 误解析成
  「从 u 里删」，`parseDelete` 按「目标是否是清单别名」判别（`findAlias` 只按别名、不回退到表名，否则
  `DELETE FROM t USING t AS t2` 会被误判成 MySQL 形态）。sqlparser 不认目标表的修饰词：能解析时把它当**表名**、真表名当别名
  （`stripTargetModifier`，用 `clauses.word` 从原文核实，引号包住的真表名不会被误剥）；解析失败的形态
  （`UPDATE LOW_PRIORITY db.t`、`UPDATE ONLY public.cfg`、`DELETE FROM ONLY t`）sqlparser 直接解析失败，走
  `withoutTargetModifiers` 切掉修饰词后重解析（**先于**自写 PG 路径：`DELETE FROM ONLY t1, t2 USING t1 JOIN t2` 的 USING 清单带 JOIN，自写路径不支持，切掉 ONLY 后 sqlparser 本来就能解析）；
  `DELETE LOW_PRIORITY FROM t` / `DELETE FROM t USING ONLY u` 能解析（修饰词进了 targets / 被当表名），在 `parseDelete` 里按原文核实后丢掉；
  USING 清单的 FROM 起点用 `skipModifiers` 在遮罩上定位（`USING /* x */ ONLY u` / `USING only.u` 都不能按词长切 `code()` 的返回值）。
  **修饰词后面必须紧跟另一个标识符，且那个标识符不是子句关键字**（`startsTableRef` / `clauseWord`：set / where / order / limit / returning / on / join / as；
  不能含 from / using，`DELETE LOW_PRIORITY QUICK IGNORE FROM quick` 要靠它们逐层剥）：`only.t` 的 `only` 是库名、`USING ONLY quick WHERE` 的 `quick` 是表名，都不是修饰词。
  **剥修饰词一律按方言与语句**（`isModifierFor`：PG 只认 `ONLY`、MySQL 排除 ONLY；`isUpdateModifier`：UPDATE 侧 MySQL 再排除 QUICK——它只在 DELETE 里；
  `isUsingModifier`：USING 清单只有 PG 的 ONLY，MySQL `DELETE FROM t USING quick u` 的 quick 是表名；
  `withoutTargetModifiers` / `skipModifiers` / `stripTargetModifier` 都接收 isMod 判定函数）：`UPDATE ONLY quick u SET`（表 quick 起裸别名 u）
  不能把 quick 剥成表 u；MySQL `UPDATE only u SET` / `USING only u` / `UPDATE QUICK t` 不能把表 only / quick 剥成别名。
  **sqlparser 解析成功后，切过一趟的不再剥**：`withoutTargetModifiers` 切过后经 `parseChangeSQLStripped(sql, d, stripped=true)` 重解析，
  `parseUpdate` 跳过 `stripTargetModifier`、FROM 起点不 `skipModifiers`；PG 的 `parsePGRefOpt` / `parsePGRefListOpt`（含 `parseDelete` 里的独立目标）
  传 drop=false 不 `dropOnly`——MySQL `UPDATE IGNORE low_priority u SET` 切掉 IGNORE 后 low_priority 是表名，PG `UPDATE ONLY only u` 切掉后 only 是表名。
  **sqlparser 仍失败时**：PG 不再进 `withoutTargetModifiers`（只剩一个 ONLY）；MySQL 会递归再切，每趟切最前面一个
  （`DELETE LOW_PRIORITY QUICK IGNORE` 切三趟），此时能被切的词要么是 sqlparser 不认的 `IGNORE`（保留字，不可能是裸表名，
  `UPDATE LOW_PRIORITY ignore u` 只能读成修饰词 + 表 u），要么是 sqlparser 已能当表名 / 修饰词解析的非保留字、到不了这一步。
  `skipModifiers` 自己记 `skipped`：同一个词不剥第二次、MySQL 的 LOW_PRIORITY 只能排最前（`LOW_PRIORITY IGNORE low_priority u`）。
  sqlparser 不认 `DELETE FROM t u` 的**裸别名**（要 AS）：`DELETE IGNORE FROM quick u` 这类切完仍失败的照旧拒绝，是已知限制。
  `parseDelete` 对 sqlparser 给的目标名：能在 FROM 清单里按表名 / 别名对上的是真目标（`DELETE quick, v FROM quick u JOIN v`），不剥；
  sqlparser 已把修饰词当目标吃掉，**FROM 后不再剥**（否则双重剥）；`withoutTargetModifiers` 的 FROM 位置只对 PG 检查。
  不带方言的 `isModifier` 只是词表。`startsTableRef` 在原文上逐字符走
  （空白跳、遮罩为空白且原文是注释开头就跳过注释、是引号就是表引用），不在遮罩上 `skipSpaces`——那会把引号包住的表名整个跳过。
  `skipModifiers` 开头是引号直接返回（遮罩把引号内容抹成了空白）；跳空白用 `skipBlank`（在原文上逐字符走、注释按原文跳到结束），
  **不能 `skipSpaces(遮罩)`**：引号包住的表名在遮罩里也是空白，`UPDATE LOW_PRIORITY \`Orders\` JOIN u` 的 FROM 会从 JOIN 开始。
  PG `DELETE FROM t1, t2 USING ...` 的多目标（`parsePGDeleteUsing`）：目标按**别名**（没起别名时就是表名）在 USING 清单里找，全在就按清单引用全部删，
  有一个不在则拒绝；`DELETE FROM t USING ONLY t AS t2` 里目标 t 独立于读表 t2，两张表各拍一份（自写路径的 FROM 保留 ONLY，PG 下合法且不影响命中行）；
  MySQL 方言没有独立目标，别名匹配不上再按表名匹配。`DELETE ... USING ONLY u JOIN v AS y` 不拒（AS 在后面的表上，sqlparser 解析正确）。
  MySQL 的 `--` 必须后随空白才是注释。子查询判定统一用 `hasKeyword`（整词、跳过字符串 / 注释），
  不要 `Contains(upper, "SELECT")`——`selected_at`、`'SELECT'` 会误拒。快照 `Snapshot.Tables` 每张被改表一份
  （`SELECT DISTINCT 别名.列... FROM <From 原文> <Where 原文>`，DISTINCT 去掉 JOIN 放大的重复行并让 LIMIT 作用在去重后；
  DISTINCT 报错且错误是 PG 的「could not identify an equality operator」（42883，json 列）时才退到 `GROUP BY 主键`，其他错误不退、退路失败也报原错。**不能反过来**：GROUP BY 只在 PG 成立，MySQL 没有 ONLY_FULL_GROUP_BY 时会把行并掉），**查询在工单目标库 db 上执行**（FROM 原文里没写库的表按
  会话库解析，在表所在库跑会拍到另一个库的同名表）；别名限定符：PG 路径用 `RawAlias` 原文（`AS X` 与 `AS "X"` 不是一回事），
  sqlparser 路径按方言加引号。带 JOIN 的删除（含只删一张）要求被删表有主键（否则无法去重）。
  `BuildSQLRollback` 多表分支按**快照表清单逆序**逐表拼（不是 `Modified`：重解析后它可能与快照表数不等；用户通常子表写在前面，逆序就是父表先插回；这不是保证，
  约束失败时回滚事务整体失败、不留半截）、每表前加一行 `-- 表 x（n 行）` 注释，注释与第一条语句
  连在一起（单独成段的注释会被 `SplitSQLStatements` 丢掉，`注释;` 又会拆出空语句）；某表有行却生成失败则整体为空（不回滚一半），
  不再校验 `len(Tables)==len(Modified)`（重解析后 `Modified` 可能只含带限定符的 SET 列，与快照表数不等）。
- **时间字面量按「列是否自带时区」分流**（`timeLiteralTZ` / `isZoneTimeType`）：`timestamptz` / `timetz` /
  含 `with time zone` 的类型**保留偏移**（`'2026-12-01 14:05:52.704264+08:00'`），`timestamp` / `datetime` /
  `date` **摘掉偏移**（它们存钟面值，带偏移 PG 会按会话时区换算成另一个钟面值）。
  原因是 pgx 把 `timestamptz` 解码成**本机时区**的钟面值：UTC+8 机器上 `06:05:52+00` 给的是
  `14:05:52+08:00`，摘掉偏移后写进 timestamptz 会被按**会话时区**解释，回滚后时刻整体偏 8 小时——
  小数秒还在、数字看着对，数据已经错了，比丢精度更难发现。**不要为了「写法统一」把偏移一律摘掉。**
  MySQL 的 `TIMESTAMP` 按「不带时区」处理（它不接受输入带偏移，本身也不会平移）。
  时间字面量只做**文本**改写（`T` 换空格、按需裁 / 留尾巴），**不要走 `time.Parse` → `Format`**，
  那会二次截断 RFC3339 之外的位数（微秒 / 纳秒）。`adapter.normalizeRow` 必须用 `RFC3339Nano`；
  `literalFor` 把时间列一律交给 `timeLiteralTZ`，不要在别处另开分支（两条路径的精度迟早走岔）。
- **回归测试 `TestExecuteChange_PostgresFractionalSecondsIntegration`**（`execute_pg_integration_test.go`）：
  UPDATE 还原 + DELETE 重插，并刻意经 JSONB 落库读回（模拟执行阶段列类型丢失、只能按值形态识别时间的真实路径）。
  断言微秒与**时刻**都要一位不差。这条测试在偏移被摘掉时确实失败（got `14:05:52`），别把它改成只断言精度。
- **无主键表的 UPDATE 回滚要排除 SET 列**：按整行值定位时用被改的列找原值永远找不到（`rowPredicate(exclude)`）；
  单表用 `plan.Columns`，多表用 `TableSnapshot.SetColumns`（随快照落库，另一条请求生成回滚也要它）；全部列都在 SET 里时
  提交即拒（`checkRowLocatable`）；排除后两行谓词相同（无法区分）也拒（`checkRowsDistinct`）；谓词里只剩 `IS NULL`
  （未改列在该行全是 NULL，`hasNonNullColumn` 按列值判——不能看谓词是否以 `IS NULL` 结尾，`k = 1 AND n IS NULL` 有确定取值）也拒。
  `checkRowsDistinct` 只查快照内的行，快照外同谓词的行回滚会一并命中（`locatorRow` 固有精度）。
  **存量多表快照（`TableSnapshot.SetColumns` 落库之前）**：该表有行且不是每行都能按键定位（`allRowsKeyed`）时回滚返回空串（= 无法回滚，
  handler 有兜底文案；不设 Warning），不能按整行定位带上被改列生成一段永远匹配不到的 UPDATE；有键表不受影响。
  **回滚语句在提交时生成并落库、回滚时原样执行**（不重生成），所以这次修复之前的存量工单若是无主键 UPDATE，回滚仍是空操作。
  `DELETE ... LIMIT n`（**仅 MySQL**，PG 在 `parseDelete` 解析期拒绝）必须带只按主键列排序的 `ORDER BY`（可带表限定符，`orderByColumns` → `trimDotSpaces` 先丢掉点号两侧空白（`t . id`）、其他空白一律原样保留 → `trimQualifier` 剥掉，只剥尾部 ASC / DESC——`NULLS FIRST` / `COLLATE` 之类与主键不等即拒）、不支持 OFFSET / 占位符，快照按 `WHERE + ORDER BY + LIMIT n` 取且要求主键。
  **「这一行能不能按键定位」只有一个判定 `usesKeyLocator`**（定位方式是 key、键值个数与表结构一致、不含 NULL）：`rowPredicate` 拼回滚 WHERE、
  `dedupRows` 去重、`checkRowsDistinct` 查重都用它，口径不一致就会出现「提交时按键跳过查重、回滚时却按整行定位」。
  **适配器只把 NOT NULL 的单列唯一索引当键**（`adapter.dropNullableKey`：键列可空**或不在列清单里**都清空；PG 选键 SQL 带 `attnotnull AND attnum > 0`；`ColumnMeta.Nullable` 读 `is_nullable`，读不到按 NOT NULL，否则会把真主键也清掉）：可空唯一索引的 NULL 行按 `=` 定位不到。`snapshotByPrimary` 对可空键再拒一次（兜替身），`rowPredicate` 遇到键值为 NULL 退化整行定位**且排除值为 NULL 的键列**（`nullKeyColumns`；`v IS NULL` 命中的是所有键为 NULL 的行），退化后一列不剩由 `checkRowsDistinct` 提交时拒绝。
  JOIN 路径的 `dedupRows`：键值是 NULL 的两行 Key 都是 `["NULL"]`，不能按 Key 并；UPDATE 按整行值去重（原值相同一条语句都还原），DELETE **不去重**交给 `checkRowsReinsertable`（重插一行一条，并掉就少一行；分不清 JOIN 放大与真有两行相同时拒绝）。
  PG `UPDATE ... FROM` 的 `SET (a, b) = (...)` 多列赋值被拒（pgSetColumns 取不出单列名）。
- **占位与执行期互斥是两回事**：`ordered`（事务 + 咨询锁 `pg_advisory_xact_lock(hashtext('change_ticket'), key)` + 占位 UPDATE）
  只保证占位时刻同一工单串行；语句真正执行的整段时间由 handler 持有 `LockTicket/UnlockTicket`
  （进程内，执行与回滚共用），堵「A 正在回滚第 1 条时 B 占位第 2 条成功」的窗口。依赖单实例部署。
  进程内占位集合分四个 map：`claimBusy`（父单审批 / 续跑 / 回滚占位）、`execBusy` / `rollbackBusy`（子单）、
  `runBusy`（`LockTicket`）——父单与子单 id 都是 int64，混在一个 map 里会串。
- **`runItem` 里三个 ctx 分开**：执行用 `execTimeout`、落库用 `changePersistTimeout`（30s）、
  审计用 `changeAuditTimeout`（10s，**写审计前才建**）。审计 ctx 不能在开头建——语句超 10s
  审计必丢；审批通过自动执行时每条子单各建 ctx，不能整单共用一个。
- **`persist_failed` 必须明说、整单必须立刻停**：语句跑了但落库失败时，该子单结果加 `persist_failed:true`，
  error 追加「[结果未记上]…不要重试」且**不回 persistErr 原文**（含 SQLSTATE）。此时表里这条仍是
  `executing / executed`，下一条必被顺序约束拦下并显示成「工单已被处理」——所以 `runTicket` 遇
  `persist_failed` 直接以 `ticketPersistStopped` 收尾，前端 `showRunResult` 用 warning 弹窗。
- **他人的工单回 404，不是 403**（`Get`，403 会被前端当掉线强制重登）；`requirePrivileged`
  的 403 是刻意的。**工单表操作的非哨兵错误走 `writeChangeStoreError`**（500 + 通用提示，原文只进日志），
  不要经 `writeChangeError` 的 default——那条为了保留目标库排错信息会把原文以 400 回给前端。
- **执行超时 / 取消 = 结果未定**（迁移 0013 `exec_unknown`）：`changesvc.Result.OutcomeUnknown`
  （`errors.Is` ctx 错误，或返回时预算已用完）→ `failed` + `exec_unknown`，错误文本以「[结果未定]」开头。
  这类 failed 允许回滚（`BeginItemRollback` / `FinishItemRollback` 放行，整单回滚不跳过）；
  普通 failed 一定没生效，仍然不许回滚。
- **审批已落库但没执行要明说**：`runMode` 区分 `runExecute / runAfterApprove / runRollback`。
  `runAfterApprove` 下没占到（父单 `BeginTicketExecute` 失败 / `LockTicket` 没占到）回 200 + `approved` + `deferred` + 原因
  （`deferredTicketTaken` / `deferredTicketBusy`），不能回 409「工单已被处理」（会让人以为没批上、再点通过永远 409）。
- **占位用独立的短 ctx，报错后复核**：Begin* 走 `changePersistTimeout`；UPDATE 报错时 store 重新 `Get`，
  已是占位状态就继续，否则释放并返回错误（handler 回 503「本次没有执行」，不是 500）。
  **只有 COMMIT 阶段的错误才复核**（`ordered` 的 `uncertain`），复核用 `context.Background()` + `recheckTimeout`
  （原 ctx 多半已到期）；回滚占位不改变 status，复核还要同时满足「可回滚状态」且 `rollback_by == 本次操作人`。
  `BeginItemExecute` 另有进程内按子单占位 `execBusy`（`FinishItemExecute` 解除），单实例下保证复核到的
  占位只可能是自己的。handler 侧的复读（`takenRun` / `freshGet`）同样用独立 ctx。
- **没连上目标库 ≠ 执行失败**：`adapter.ErrTargetDatabase`（MySQL 建连后显式 Ping、未填目标库）
  由 `runItem` 翻成「[没有执行] 没能连上目标库」，不要落成普通 failed 让人去核实效果。
- **落结果失败会重试一次**（`store.persistRetry`）：语句已经在目标库跑过，这是唯一还能挽回的一步，
  用全新的 Background ctx 再写一次；取消、状态不符、不存在不重试，两次都失败才算 `persist_failed`。
  重试发生在进程内占位的保护之下，中间插不进别人。
- **子单停在 `executing` 有运行期出口**：`RecoverItem`（路由 `POST /change-tickets/:id/items/:seq/recover`，DBA）在
  本进程没有它的 `execBusy` 时把它推回 `approved`，并在 `exec_error` 留 `recoveredNote`
  （与 `RecoverStuck` 同一句话：可能已经生效，重新执行就是再跑一遍）。父单若停在 `executing` 且已无 executing 子单，
  `RefreshStatus` 重算。前端在子单 `executed_at` 为空却有 `exec_error` 时把这句话显示出来（「执行明细」表的说明列）。
  `takenRun` 对 executing 的 409 文案要指向这个入口——不能提示「可回滚」，照做只会得到「正在执行中」。
- **`persist_failed` 判定先于「没成功」判定**：语句失败 + 状态没记上时表里是 executing，
  按执行失败提示「可整单回滚」是误导。执行用 `ticketPersistStopped`，回滚用 `ticketRollbackPersistStopped`
  （表里是 executed），文案说清「先落定、不要重试」。
- **回滚超时用独立字段与文案**：`runItem` 在回滚路径返回 `rollback_unknown`（不是 `exec_unknown`），
  错误文本是「撤回可能已生效也可能没有…再次回滚会让回滚语句再执行一遍」，不能沿用前向的「可点回滚」。
  前端 `showRunResult` 对 `rollback_unknown` 用 warning 弹窗。
- **「无需回滚」解开卡死的整单回滚**（`SkipItemRollback`，路由 `POST /change-tickets/:id/items/:seq/skip-rollback`，DBA，必填核实说明）：
  仅 `exec_unknown` 且 status ∈ {failed, rollback_failed} 的子单 → `rolled_back`，说明写进 `rollback_error`
  （前缀 `[无需回滚]`）。用于前向语句其实没生效、回滚语句必然跑不通的语句：此前每次整单回滚都停在它这里，前序也撤不掉。
  `runTicket` 的回滚路径遇「回滚失败 + 前向结果未定」用 `ticketRollbackNotApplicable`。
  它**不让工单继续往下执行**（父单仍要等 DBA「继续执行」或回滚）。普通 executed 不能标记；审计 `change.skip_rollback` / `change.recover`。

### 定时执行工单

**不新增工单状态**：定时单审批通过后仍停在 `approved`，用两个时间戳字段表达定时语义。
新增 `scheduled` 状态会让 Cancel / RecoverStuck / Discard / BeginTicketExecute
每个判断点都要补分支，收益远小于成本。

- `scheduled_at`：计划执行时刻（迁移 0027）。**NULL = 立即执行**，存量单全是 NULL。
- `scheduled_fired_at`：这一轮定时执行**已有结论**——认领成功 **或** 确认漏跑。
  **一列承载两种语义**，这是本功能所有缺陷的根因，改动前必须理解下面三条判据。

**判据（改动任何一条都要同步四个地方：`DueScheduled` / `MissedScheduled` /
`ClaimScheduled` / `MarkScheduleMissed`）：**

- 24 小时补跑窗口是唯一常量 `store.ScheduledCatchUpWindow`，四处 SQL 全部参数化。
  改常量即全链路生效；**不要**再写字面量 `interval '24 hours'`。
- `DueScheduled` 取 `(now-24h, now]`，`MissedScheduled` 取 `(-∞, now-24h]`，左开右闭、严格互补。
- `MarkScheduleMissed` 写的**不是 `now()`，是哨兵值** `scheduled_at + 窗口 + 1 秒`。
  这样 `fired_at > scheduled_at + 窗口` ⇔「这是漏跑标记」是**结构性**事实。
  改成 `now()` 或改用时间差阈值（如「1 分钟内算认领」）会留下永久卡死的盲区：
  认领时刻本就可能比计划时间晚一小时以上（停机积压、单轮执行耗时数分钟）。
- `ClaimScheduled` 必须带 `scheduled_at > now - 窗口`，与 `MarkScheduleMissed` 的
  `<=` **谓词互斥**。不加会有一个真实覆盖缺陷：一轮 tick 内计划时间跨过边界时，
  刚被认领的单被 `MarkScheduleMissed` 覆盖成漏跑哨兵 → 平台永不执行 + 假漏跑告警。
- **一轮 tick 只取一次时钟**：`now` 从 `changesched.Scheduler.tick` 传进所有 store 方法。
  各取一次时微秒级差异就能让「取数选中了但写不进」（每 tick 重试）或「写进了但取数没选中」。
  同理审批时群消息与响应正文必须共用同一个 `now`。
- `ReleaseStaleClaims` 分两步：窗口内的陈旧认领清回（救回来）；出窗的陈旧认领也清回、
  交给漏跑路径落结论。第二步用 `fired_at <= scheduled_at + 窗口` **跳过已标记漏跑的**，
  否则告警每 grace 刷一遍。

**审批分档必须走 `approveScheduledBranch`（`change_schedule.go`）的四档**，
不要在任何地方另写一套 `if scheduled_at` 判断：

| 档位 | 判定 | 文案要点 |
|---|---|---|
| `Claimed` | `fired_at` 非空 且 仍在窗口内 | 平台已接管，不需要再做任何操作 |
| `ClaimedExpired` | `fired_at` 非空 且 已出窗 | 已过补跑窗口，需手动点「执行」 |
| `Future` | 未认领 且 `scheduled_at > now` | 到点自动执行 |
| `Past` | 未认领 且 `scheduled_at <= now` | 已过点，下一轮调度器会捡起来 |

**「已认领」优先于「到点没到点」**：`fired_at` 非空说明平台已经动手了，
再说「请点执行」就是错向指引——照着点必然撞执行占位 409，然后以为审批没生效反复重试。
三处入口（Approve 响应正文 / 钉钉群消息 `changeApproveScheduledLines` /
`deferredReasonLine`）共用这一个判据。「两边各写一套 switch」时，
**一起改错不会有任何用例变红**，这是最难发现的一类缺陷。

其它注意：

- `Approve` 的定时分支要对定时单**审批后再读一次**（`h.Tickets.Get`）再分档：
  `existing` 是 Approve 落库**之前**取的快照，期间调度器可能已认领。读失败退回原快照，不要 500。
- 计划时间**不能改，只能撤销重提**；上限 30 天（`maxScheduleAheadDays`）；
  任何角色都能提交定时单（不限制角色，这是明确需求）。`CreateTicketInput.ScheduledAt`
  是导出字段，MCP 将来开放时必须自己再校验一次（现已抽 `validateScheduledAt` 共用）。
- 定时执行的操作人是 `system:scheduler`（uid=0），走 `runScheduled` 模式、**gin.Context 为 nil**。
  子单审计要带 `requested_by = t.UserID`，否则事后答不出「谁要改的」。
- 前端 `shared.tsx` 的 `scheduledHint()` 与 `statusTag()` 负责定时语义展示，
  边界一律与后端 24h 窗口对齐。**不要**在页面里内联 `dayjs().subtract(24,'hour')`。
- **`change.schedule_fired` 目前只有审计、没有通知事件**（spec 承诺过，未实现）。
  补的时候新增通知事件必须同时补 `notifyEvent` 调用点，并确认被 `httpapi.Safe` 包住。

### MCP 与个人访问令牌（阶段四）

- **令牌鉴权只产出与 JWT 相同的 context 三件套**（`ctxUserID` / `ctxUsername` / `ctxRole`）。
  这是刻意的：任何 handler 的 `currentUser(c)` 天然支持两种凭证，不会出现「只对网页生效的权限判定」。
  新加鉴权方式时也照此办理，别另起一套身份传递。
- **`internal/mcp` 里不得有任何权限判定**，一律调 `querysvc` 与 `httpapi.createTicket`。
  它对 `httpapi` 的建单结构用的是自己的 `CreateTicketInput` / `TicketResult`，
  由 `httpapi.MCPDeps` 显式搬字段——直接引用 `httpapi` 的类型会形成循环依赖。
- **MCP 的两条入口共享同一批函数**：`querysvc.NormalizeMongoInput` / `RedisSubject` /
  `MetadataHandler.databasesForTool` / `RedisHandler.queryRedisForTool`。
  要改判定，改这些共享函数，不要在 mcp 包重写。
- **`mcp.call` 审计走 `recordMCPCall`**（标准 context + 自己 recover），
  工具拿不到 `gin.Context`，**不要**伪造一个去调 `auditEventCtx`（`ClientIP()` 会是空且掩盖问题）。
- **行数上限由 `mcp.New(deps, maxRows)` 注入**，不是包级常量——否则 `MCP_MAX_ROWS` 改了不生效且不报错。
- **令牌只存 SHA-256 哈希**；禁用 / 删除都靠每次调用查库即时生效。
  本人只有「删除」（`DELETE /tokens/:id`，**物理删除**）；「禁用」是超管的动作
  （`POST /admin/tokens/:id/disable`，保留行、可再启用），超管也能删任何人的令牌。
  `FindActiveByHash` 那条 SQL 必须同时判 `revoked_at/disabled_at/deleted_at` 全空——
  漏一个就是「管理员点了禁用，客户端照常查生产库」。
  创建令牌要校验当前密码（长期凭证不能只凭会话签发）。
- **`ParseAccessToken` 必须按固定位置解析**，不能用 `strings.Split(raw, "_")`：
  base64url 的字母表含 `_`，约 1/4 的令牌体里出现下划线会被切成 4 段而判非法。

## 对外集成：已做的与要做的（动手前先读）

阶段三（消息通知）与阶段四（MCP）**均已交付**。两者都是**对外集成**，
不改现有权限模型与工单状态机。原「临时账号」方案已取消，
不要再按它设计（旧设计文档里的相关章节已标注作废）。

### 阶段四：MCP 服务（已实现）

- **端点**：`POST /api/v1/mcp`（MCP Streamable HTTP，`Stateless: true`）。**不放进 `authed` 组**：
  它挂的是 `TokenAuthMiddleware`（个人访问令牌），不是 JWT。两条入口共用同一组 context key。
- **落位**：`internal/mcp/`（工具定义 + 结果序列化 + 错误分层，不依赖 gin）
  + `httpapi/mcp_handler.go`（装配与身份桥）+ `httpapi/mcp_recorder.go`（`mcp.call` 审计）。
  请求路径：`TokenAuthMiddleware` → `identityBridge`（身份进标准 context）→ SDK handler。
- **工具**（7 个）：`list_datasources` / `list_databases` / `list_tables` / `describe_table` /
  `query_sql` / `query_mongo` / `query_redis` / `submit_change_ticket`。
  查询按数据源类型拆开：合成一个 union 参数会让模型填错参数的概率明显上升。
- **权限判定零新增**：查询走 `querysvc`，建单走 `httpapi.createTicket`（与网页同一个函数）。
  `internal/mcp` 里出现任何「角色判断 / 库判断」都是错的。
- **审计**：`querysvc.SQLRequest.Source = "mcp"` 进 `query.execute` 的 detail；
  另外每次工具调用由 `Server.invoke` 统一记一条 `mcp.call`（含失败与耗时）。
- **错误分层**：`toolError`（本包参数错）/ `UserInputError`（下层判定「改参数能解决」）原样给模型；
  其余脱敏 + 200 字截断后给。`redactNativeError` 去掉库表名、主机端口、凭据，保留 `near ...`。
- **关闭**：`MCP_ENABLED=false` 时 `/api/v1/mcp` 回 404（不是 403：客户端会把 403 当配置错误重试）。

### 阶段三：申请与工单的钉钉消息通知（已实现）

- **落位**：`internal/notify/`（渠道抽象 + 钉钉实现），事件在 `httpapi` 的 handler 里发
  （`notify_hook.go` 的 `notifyEvent`，工单侧经 `ChangeTicketHandler.notifyChange`），**不要塞进 `querysvc` / `changesvc`**——
  那两个包只管正确性，不该知道「钉钉」的存在。**改通知逻辑不要动这两个包。**
- **失败不阻断业务**：`notify.New` 恒把渠道包成 `Async`，投递到容量 256 的队列就返回，
  队列满时丢弃并返回 `ErrQueueFull`。**不要**在 handler 里改成同步发送，
  也**不要**让 `notifyEvent` 的错误冒泡到响应——审批不能因为机器人挂了而失败或变慢。
- **内容收敛**：消息体只有单据号、数据源名、目标库、条数、状态、受影响行数与链接。
  SQL 正文 / 变更说明 / 驳回理由 / 申请人姓名一律不进群消息（群消息会被转发截图）。
  新增事件时按这个口径写 `Lines`，不要图省事把整个对象塞进去。
- **审计**：每次投递写一条 `notify.send`（`ok` 表明成败，失败带 `error`），
  object 对齐 `datasource:<id>`。**审计里不记消息体**。
- **配置在页面上维护**（`/settings/notify`，**仅 superadmin**，路由 + handler 双校验）：
  存在单行表 `notify_settings`，`store.NotifySettingsStore` 读写，保存后
  `notify.Hub.Install` 热替换，**不需要重启**。不给 dba：能改 webhook 的人
  等于能决定「待办消息发给谁」，与「审批必须被看见」冲突。
- **凭据明文入库**（平台要拿原值签名）。注意这与数据源密码**不同口径**：后者已加密（见上文）。
  **接口永不回显凭据**，只回 `has_webhook` / `has_secret`；`model.NotifySettings`
  的 `Webhook` / `Secret` 是 `json:"-"`，只有 `Mask()` 供 handler 用。
  加字段时注意别把它们塞进响应结构体。
- **空凭据 = 不修改**：页面上密钥框永远为空，把空当清空会让「改一下对外地址」
  抹掉机器人凭据。清空走 `ClearCredentials`（并顺手关开关）。
- **env 只用于首次导入**：`SeedIfEmpty` 在库里配置为空时导入
  `DINGTALK_WEBHOOK` / `DINGTALK_SECRET` / `NOTIFY_BASE_URL`。判断依据是库里的值，
  所以管理员清空后重启不会被 env 复活——**别改成「看 env 有没有配」**。
- 日志里出现钉钉错误时，`access_token` 已被 `redactURLErr` 去掉——**别改成直接打印 err**。
- `change.approve` 的通知发在 `runTicket` **之前**：即便执行失败，「审批通过」
  这条消息描述的也是事实，结果另有事件。
  **deferred 出口（工单被占用 / 状态刚被改动 / 占位失败）必须另发
  `change.approve_deferred`**：群里只看到「审批通过」会以为语句在跑，实际
  需要人去点执行。判断原因用 `deferredTicket*` 常量做子串匹配，改文案时
  记得同步 `notifyDeferred` 里的分支（这几句是给用户看的，随时可能被改）。
- **钉钉签名**是 `HMAC-SHA256(timestamp + "\n" + secret)` 的 base64，**不是对 body 签名**；
  成败看响应 `errcode`（大量失败是 HTTP 200 + errcode≠0），不能只看状态码。
- 跳转链接：`/changes/review?ticket=<id>`、`/changes/mine?ticket=<id>`、`/review?request=<id>`，
  由 `useTickets` / `ReviewPage` 按 query 自动打开详情（参数用过即从地址栏去掉）。
  **工单页三个页面共用 `useTickets`，加新页面时链接逻辑不用再写一遍。**

### 阶段四：MCP 服务

- **鉴权必须沿用人本人**：MCP 调用的令牌就是用户自己的令牌，**绝对不要**造一个平台级万能令牌；
  工具内部复用 `querysvc` 的鉴权路径，不新写一套判定。
- **只读通道一条约束都不能少**：白名单语句、限行、超时、审计（结果脱敏由 `querysvc.DefaultRules` 决定，当前为空即不脱敏）。MCP 是协议层封装，
  **不是新的执行路径**，不要为了「方便模型使用」放宽任何一条。
- **写能力只到「提工单」**：MCP 不提供审批 / 执行 / 回滚。提了就自动执行等于拆掉审批闸门。
- **审计标注来源**：`source=mcp`，与网页来源区分，否则事后分不清是人点的还是 AI 调用的。
- **响应体脱敏**：不返回 host / 端口 / 连接账号；目标库原生报错不能整段透出。
- **前置依赖**：现有 JWT 12 小时过期且不能撤销（见 README「停用与删除不是即时踢出」），
  不适合给常驻的 AI 客户端用。MCP 开工前需要先设计**个人访问令牌**（签发 / 撤销 / 审计）。
- 传输：本地 stdio、远端 HTTP+SSE，两种共用同一套鉴权与审计。

## 钉钉扫码登录

阶段五（分支 `feat/dingtalk-login`）。PC 浏览器扫码登录，**不做工作台免登 / H5 免登**。

- **绑定键是 unionId，不是手机号**：手机号会被二次放号，用它当身份会让「离职同事的号码
  落到新人手里」直接继承旧账号。`app_user.dingtalk_unionid` 有部分唯一索引。
- **建号规则**：unionId 已绑定 → 登录；手机号命中一个**从未绑定过钉钉**的账号 → 自动绑定；
  其余（该手机号已绑了别的 unionId）→ 409 拒绝。账号名 = 钉钉手机号，角色固定 `developer`，
  状态 `active`。**用户改手机号后平台账号名不改**。
- **空密码登录靠哨兵哈希堵死**：钉钉建出来的账号 `password_hash = auth.PasswordNotSetSentinel`
  （`!nopassword`，bcrypt 必然校验失败），登录 handler 在 `VerifyPassword` 之前先判
  `auth.IsPasswordSet`。绝不能让「没设密码」退化成「空密码能登」。
- **`/auth/dingtalk/config` 是公开接口，且每次调用都新建一次性 state**（库里 5 分钟过期、
  回调时 `DELETE … RETURNING`）。前端必须**点击那一刻**才取，挂载时取一份放着必然失效。
- **登录失败的状态码分档**：400 state 无效 / 401 钉钉拒绝或账号停用 / 409 手机号缺失或已被
  别的 unionId 绑定 / 502 钉钉不可用。**任何分支都不回 403**（前端对 403 会 `clearSession()`）。
- **登录响应必须带 `username`**：扫码时用户没输过用户名，前端 `setSession(token, username, role)`
  少了它就是「有 token 无身份」，菜单会坍缩成只有「日常查询」。
- **离职同步有三条 fail-safe，任一成立则零改动**：拉取失败、名单为空、名单比上次（`last_sync_count`）
  骤降一半以上。同步**只停用、不自动恢复**——复岗由管理员手工启用，平台不猜。
  同步任务与工单调度器 `changesched` 是两回事，不要复用。
- **配置只给 superadmin**（不走 Casbin）：凭据能直接换取企业成员身份，比群机器人 webhook 更敏感。
  GET 只回 `has_app_key` / `has_app_secret`，凭据**留空 = 不修改**，清空走 `clear: true`。
- 新增审计 action（`auth.dingtalk_login` / `user.dingtalk_auto_create` / `user.dingtalk_bind` /
  `user.dingtalk_set_password` / `user.dingtalk_sync_disabled` / `dingtalk.config`）
  已同时补 `internal/audit/logger.go` 的 `summaryTemplates` 与 `web/src/pages/AuditLogPage.tsx`
  的 `actionMeta`，**两边文案必须逐字一致**。

## 自检清单

提交前逐条确认：

1. `go build ./...`、`go test ./...` 通过；改动前端时 `cd web && npm run lint && npm run build` 也通过。
2. `git status` 逐个看过未跟踪文件，没有 `.env.local`、账号记录、临时诊断程序、`*.exe`。
3. 没有整体格式化（`gofmt -w`）带来的无关行变更。
4. 触及鉴权时：`syncAuthz` 后补了 `reAddBuiltinPolicies`，权限判定在 `querysvc`/handler 而非 adapter。
5. 新增 SQL 全部参数化，没有字符串拼接。
6. 没有引入 Redis `KEYS` / `FLUSHALL` / `FLUSHDB`。
7. 新增逻辑带了测试；Redis 测试 key 带 `dwtest:` 前缀。
8. 公开函数有中文注释，说明了"为什么"而不只是"做什么"。
9. 触及快照 / 回滚的时间字段时：`timestamptz` 的偏移没被摘掉，小数秒没被 `time.Parse` 二次截断，
   集成测试在真实 PG 上通过（不是只跑单测）。
10. 已 `git commit`（一个任务一个）；`push` 仅在用户明确要求时执行。

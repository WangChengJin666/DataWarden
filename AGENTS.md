# AGENTS.md

## 项目概述

**DataWarden** —— 面向研发团队的数据审计工单平台，为开发人员提供生产数据库的受控只读查询能力。
Go + Gin 单体后端（`cmd/server`）+ React SPA 前端（`web/`），元数据库为 PostgreSQL。

当前状态：阶段一（地基 + 只读查询 + Redis 通道）已交付；阶段二的数据更新工单（审批通过自动执行、
申请人填写回滚语句、DBA 可回滚）已交付；临时账号**尚未开始**。

不显然的依赖：

| 依赖 | 用途 |
|---|---|
| `casbin/v2` | 权限策略，object 形如 `ds:<数据源ID>:<库>:<表>` |
| `pgx/v5` | 平台元数据库连接池（非业务库） |
| `go-redis/v9` | Redis 查询通道 |
| `mongo-driver/v2` | MongoDB 查询通道（go.mod 中为 indirect，实际使用） |
| `golang-jwt/v5` + `x/crypto/bcrypt` | 登录与密码哈希 |
| Ant Design 5 + CodeMirror 6 | 前端 UI 与 SQL 编辑器补全 |

Trino 联邦查询在 README 中列为规划，**代码里没有实现**。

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
  auth/                   # JWT 签发
  authz/                  # Casbin 封装、内置策略、授权 scope 解析
  adapter/                # 业务库连接层：mysql / postgres / mongo / probe，不含权限判定
  querysvc/               # 查询编排：鉴权 → 只读校验 → 限行 → 执行 → 脱敏 → 审计
  changesvc/              # 工单语句校验（一条语句、禁止 DROP TABLE 等）与变更语句的执行编排
  redisq/                 # Redis 查询与 SCAN 安全护栏
  audit/                  # 审计落库
  httpapi/                # Gin handler + middleware + router，每类 handler 配同名 _test.go
  testutil/
web/src/
  api/client.ts           # axios 实例、token 存取、全部接口封装
  pages/                  # Login / Query / Apply / Changes / Review / Datasource / Grants / Groups / Users
  AppLayout.tsx           # 侧边栏，菜单按角色渲染
scripts/init.sql          # 手工初始化脚本（迁移之外的辅助）
docs/superpowers/         # plans / specs，内部设计资料
```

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
- **路由注册顺序**：`/datasources/test` 必须写在 `/datasources/:id` 之前，否则 `test` 会被当成 id。
- **开发者与 DBA 的数据源接口是两套**：`GET /datasources` 仅 DBA（返回 host/port/username），
  开发者用 `GET /grants/mine` 拿自己可查的数据源。
- **数据源密码以明文存 `datasource` 表**，没有应用层加密（`DATAWARDEN_MASTER_KEY` 已废弃）。
  平台元数据库权限与备份加密必须按此约束设计。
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
- **Redis 前缀授权向下覆盖**：对目标 key 逐级向上生成候选，任一命中即放行；`redisq/safety_test.go`
  通过解析源码强制"不使用 `KEYS`"，有人写了会直接测试失败。
- **MongoDB 用白名单而非黑名单**校验命令，`$out`/`$merge` 在解析阶段拒绝。
- 本地诊断可用临时 Go 程序走 pgxpool，用完删除临时目录，不要留在仓库里。

## 数据更新工单

- **一张工单一条语句**，含改表结构；禁止 `DROP TABLE` / `DROP DATABASE` / `DROP SCHEMA` / `TRUNCATE`
  （回滚语句恢复不了数据）。回滚语句由申请人填写，放宽允许 `DROP TABLE`，仍禁止 `DROP DATABASE`。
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
- **多条语句 = 批次，不是多语句工单**：前端 `splitStatements` 拆分并让用户确认顺序后，按
  `statements` 数组提交；后端逐条校验、`CreateBatch` 单事务建出多张工单（`batch_id` / `seq`，
  上限 20）。**后端不拆分语句**。顺序约束写在 store 的 `BeginExecute` / `BeginRollback` 的同一条
  UPDATE 里（`NOT EXISTS` 前序未执行 / 后序仍生效），不要改成先查再改。
  批次不是事务：某条失败即停，靠「整批逆序回滚」撤回已生效部分。
  `rollback_failed` 可重试（`BeginRollback` 放行它；无 DB 占位字段，用 store 内 `rollbackBusy`
  进程内占位，依赖单实例前提）；`Cancel` 放行 `pending / approved`，批次里轮不到执行的后序才有出口。
  列表页的整批按钮只挂在该批在**当前页** `seq` 最小的工单上（`batchAgg`，分页受控 `allPage`），
  别改回每行都渲染；详情弹窗的「同批工单」里另有一份——状态筛选会把入口行藏起来。
  单张操作（通过 / 执行 / 回滚）遇到无响应（`isNoResponse`）要关弹窗 + 提示「不代表没有执行」+ 刷新，
  回滚弹窗尤其必须关（再点一次回滚语句会重跑）。
- **整批是单个 HTTP 请求串行执行**：前端超时按「单张上限 × 条数」给，超时只提示
  「不代表未执行，请刷新」，不要改成前端逐张循环（顺序由后端 store 保证）。
- **复用数据源账号，不新增写账号**：提交时用 `adapter.WriteProber` 探测（MySQL 解析 `SHOW GRANTS`，
  PG 查 `pg_roles` / `role_table_grants`），只读账号直接 400。探测是尽力而为，执行失败才是最终裁决。
- **变更语句走 `adapter.Executer`，永远不走 `Query`**：Query 会加 LIMIT / 包子查询，会改写语句语义。
  权限判定在 handler，不在 adapter。
- **防双执行靠 store 的条件更新**：`BeginExecute` 只认 `approved → executing`，`BeginRollback`
  用 `rollback_by IS NULL` 占位。不要在运行期把 `executing` 改回 `approved`——
  只有启动时的 `RecoverStuck` 可以（单实例下进程起来了就说明没有执行者在跑）。
- **执行失败返回 200 + 工单最终状态**，不是 500：语句已经在目标库跑过，
  500 会让人以为没执行而再点一次。
- **无授权 / 自审不用 403**：前端把 403 当成「权限被改」会强制重新登录，分别用 400 / 409。
- 审批请求会同步等语句执行完（`CHANGE_EXEC_TIMEOUT_SEC`，默认 300 秒），前端执行类请求超时放宽到 10 分钟。
- **占位与执行期互斥是两回事**：`execOrdered`（事务 + 批次咨询锁 `pg_advisory_xact_lock` + 占位 UPDATE）
  只保证占位时刻同一批次串行；语句真正执行的整段时间由 handler 持有 `LockBatch/UnlockBatch`
  （进程内，执行与回滚共用），堵「A 正在回滚 seq1 时 B 占位 seq2 成功」的窗口。依赖单实例部署。
- **`run` 里三个 ctx 分开**：执行用 `execTimeout`、落库用 `changePersistTimeout`（30s）、
  审计用 `changeAuditTimeout`（10s，**写审计前才建**）。审计 ctx 不能在 run 开头建——语句超 10s
  审计必丢；整批审批每张各建 ctx，不能整批共用一个。
- **`persist_failed` 必须明说、批次必须立刻停**：语句跑了但落库失败时，响应加 `persist_failed:true`，
  error 追加「[结果未记上]…不要重试」且**不回 persistErr 原文**（含 SQLSTATE）。此时表里这张仍是
  `executing / executed`，下一张必被顺序约束拦下并显示成「工单已被处理」——所以整批接口遇
  `persist_failed` 直接以 `batchPersistStopped` 收尾，前端用 warning 弹窗。
- **他人的批次回 404，不是 403**（`ListBatch`，403 会被前端当掉线强制重登）；`requirePrivileged`
  的 403 是刻意的。**工单表操作的非哨兵错误走 `writeChangeStoreError`**（500 + 通用提示，原文只进日志），
  不要经 `writeChangeError` 的 default——那条为了保留目标库排错信息会把原文以 400 回给前端。
- **执行超时 / 取消 = 结果未定**（迁移 0013 `exec_unknown`）：`changesvc.Result.OutcomeUnknown`
  （`errors.Is` ctx 错误，或返回时预算已用完）→ `failed` + `exec_unknown`，错误文本以「[结果未定]」开头。
  这类 failed 允许回滚（`BeginRollback` / `FinishRollback` 放行，`RollbackBatch` 不跳过）；
  普通 failed 一定没生效，仍然不许回滚。
- **审批已落库但没执行要明说**：`run` 的 `runMode` 区分 `runExecute / runAfterApprove / runRollback`。
  `runAfterApprove` 下没占到（批次顺序约束 / `LockBatch` 失败）回 200 + `approved` + `deferred` + 原因，
  不能回 409「工单已被处理」（会让人以为没批上、再点通过永远 409）。整批遇 `deferred` 以
  `batchApproveStopped` 收尾。
- **占位用独立的短 ctx，报错后复核**：Begin* 走 `changePersistTimeout`；UPDATE 报错时 store 重新 `Get`，
  已是占位状态就继续，否则释放并返回错误（handler 回 503「本次没有执行」，不是 500）。
  **只有 COMMIT 阶段的错误才复核**（`execOrdered` 的 `uncertain`），复核用 `context.Background()` + `recheckTimeout`
  （原 ctx 多半已到期）；回滚占位不改变 status，复核还要同时满足「可回滚状态」且 `rollback_by == 本次操作人`。
  `BeginExecute` 另有进程内按工单占位 `execBusy`（`FinishExecute` 解除），单实例下保证复核到的
  占位只可能是自己的。handler 侧的复读（`takenRun` / `freshGet`）同样用独立 ctx。
- **没连上目标库 ≠ 执行失败**：`adapter.ErrTargetDatabase`（MySQL 建连后显式 Ping、未填目标库）
  由 `run` 翻成「[没有执行] 没能连上目标库」，不要落成普通 failed 让人去核实效果。
- **落结果失败会重试一次**（`store.persistRetry`）：语句已经在目标库跑过，这是唯一还能挽回的一步，
  用全新的 Background ctx 再写一次；取消、状态不符、不存在不重试，两次都失败才算 `persist_failed`。
  重试发生在进程内占位的保护之下，中间插不进别人。
- **停在 `executing` 有运行期出口**：`RecoverOne`（路由 `POST /change-tickets/:id/recover`，DBA）在
  本进程没有它的 `execBusy` 时把它推回 `approved`，并在 `exec_error` 留 `recoveredNote`
  （与 `RecoverStuck` 同一句话：可能已经生效，重新执行就是再跑一遍）。前端在 `executed_at` 为空却有
  `exec_error` 时把这句话显示出来。`takenRun` 对 executing 的 409 文案要指向这个入口，批次里的
  executing 行也一样——不能提示「可整批回滚」，照做只会得到「正在执行中」。
- **批次的 `persist_failed` 判定先于「没成功」判定**：语句失败 + 状态没记上时表里是 executing，
  按执行失败提示「可整批回滚」是误导。通过用 `batchPersistStopped`，回滚用 `batchRollbackPersistStopped`
  （表里是 executed），文案说清「先落定、不要重试」。
- **回滚超时用独立字段与文案**：`run` 在回滚路径返回 `rollback_unknown`（不是 `exec_unknown`），
  错误文本是「撤回可能已生效也可能没有…再次回滚会让回滚语句再执行一遍」，不能沿用前向的「可点回滚」。
  前端 `showResult(..., rollback_unknown)` 用 warning 弹窗。
- **「无需回滚」解开卡死的批次**（`SkipRollback`，路由 `POST /change-tickets/:id/skip-rollback`，DBA，必填核实说明）：
  仅 `exec_unknown` 且 status ∈ {failed, rollback_failed} → `rolled_back`，说明写进 `rollback_error`
  （前缀 `[无需回滚]`，前端据此显示「由 DBA 核实」而不是回滚成功）。用于前向语句其实没生效、回滚语句
  必然跑不通的工单：此前每次整批回滚都停在它这里，前序也撤不掉。`RollbackBatch` 遇「回滚失败 + 前向结果未定」
  用 `batchRollbackNotApplicable`。它**不让批次继续往下执行**（rolled_back 的前序照样拦 `ApproveBatch`）。
  普通 executed 不能标记；审计 `change.skip_rollback` / `change.recover`。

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
9. 已 `git commit`（一个任务一个），**未 push**。

# DataWarden

**English** | 简体中文

面向研发团队的数据审计工单平台。为开发人员提供生产数据库的**受控只读查询**，
写操作必须走**审批工单**（回滚语句由平台按执行前快照自动生成），所有操作留痕可审计。
支持 MySQL、PostgreSQL、Redis、MongoDB 四类数据源。

## 目录

- [核心能力](#核心能力)
- [界面与角色](#界面与角色)
- [快速开始](#快速开始)
- [使用流程](#使用流程)
- [关键概念](#关键概念)
- [安全须知](#安全须知)
- [API](#api)
- [技术栈](#技术栈)
- [文档与许可证](#文档与许可证)

## 核心能力

| 能力 | 说明 |
|---|---|
| 四类数据源只读查询 | SQL（MySQL / PostgreSQL）、MongoDB、Redis。白名单语句、强制限行、超时中断、结果处理（当前不脱敏，原文返回） |
| 数据更新工单 | 提交 → DBA 审批 → 自动执行；平台按执行前快照生成回滚语句，失败自动逆序回滚 |
| 定时执行 | 提交时可指定计划时间（平台本地时间，上限 30 天），审批通过后到点由后台自动执行；错过 24 小时内仍补跑 |
| 跨数据源流转 | 已执行成功的工单可一键转到**任意同类型**的另一个数据源（如测试 → 生产），生成待审批新单（旧名「跨环境流转」） |
| 环境标识 | 数据源可打「测试 / 预发 / 生产」标签（`/envs` 由 DBA 维护），只做展示与配色，不参与任何判定 |
| 语句自动校验 | 查询页与提交工单页边写边校验：`POST /sql/validate` 离线查「必然错」的形态，有授权时再让目标库解析一次，有问题就挡住执行 / 提交按钮 |
| 授权申请与审批 | 申请粒度为数据源，审批时确定有效期与导出权限；授权即时生效、到期自动回收 |
| 导出 Excel | 按「单条授权 + 单个数据源」审批，未批的数据源只能在线查看 |
| 登录与身份 | 账号密码登录；可开启钉钉扫码，组织内成员扫码即自动建号（默认开发者），离职由每日通讯录同步停用 |
| 消息通知 | 授权申请与工单关键事件推送到钉钉群，配置仅超管可改 |
| MCP 服务 | AI 客户端 / 脚本按个人访问令牌接入，写能力只到「提工单」 |
| 全链路审计 | 查询、变更、审批、账号操作、令牌、通知全部留痕，超管可检索 |
| 账号与角色 | 开发者 / DBA / 超级管理员三角色，账号管理仅超管；账号可填姓名（仅展示，不参与鉴权） |

## 界面与角色

侧边栏按「一级分类 + 二级页面」两层组织，按角色裁剪：

| 一级菜单 | 页面 | 路由 | 可见角色 |
|---|---|---|---|
| 日常查询 | 数据查询 | `/query` | 全部 |
| 日常查询 | 申请授权 | `/apply` | 开发者（管理角色免授权，不渲染） |
| 数据变更 | 提交工单 | `/changes/new` | 全部 |
| 数据变更 | 我的工单 | `/changes/mine` | 全部 |
| 数据变更 | 工单审批 | `/changes/review` | DBA / 超管 |
| 安全管控 | 授权审批 | `/review` | DBA / 超管 |
| 安全管控 | 授权管理 | `/grants` | DBA / 超管 |
| 安全管控 | 数据源管理 | `/datasources` | DBA / 超管 |
| 安全管控 | 环境管理 | `/envs` | DBA / 超管 |
| 系统管理 | 访问令牌 | `/tokens` | 全部 |
| 系统管理 | 用户管理 | `/users` | 超管 |
| 系统管理 | 组管理 | `/groups` | 超管 |
| 系统管理 | 消息通知 | `/settings/notify` | 超管 |
| 系统管理 | 钉钉登录 | `/settings/dingtalk` | 超管 |
| 系统管理 | 审计日志 | `/audit-logs` | 超管 |

> **「授权审批」（`/review`）与「工单审批」（`/changes/review`）是两个页面**：
> 前者批的是查询授权，后者批的是数据变更工单。

开发者只有「日常查询」和「数据变更」两组；DBA 额外看到「安全管控」；
「系统管理」分组对全部角色可见，组内页面按角色过滤。

## 快速开始

### 方式一：Docker（推荐，先跑起来看看）

只需要 Docker 与 Docker Compose。

```bash
cp .env.docker.example .env.docker
openssl rand -base64 48        # 输出填给 JWT_SECRET，同时设置 POSTGRES_PASSWORD
openssl rand -base64 32        # 输出填给 DATAWARDEN_MASTER_KEY（数据源密码的加密主密钥，必填）
docker compose --env-file .env.docker up -d --build
docker compose --env-file .env.docker ps   # 等 backend 变成 healthy
```

访问 http://localhost:8081，用演示账号登录：

| 用户名 | 密码 | 角色 |
|---|---|---|
| `admin` | `admin123` | superadmin |
| `dba` | `dba123` | dba |
| `dev` | `dev123` | developer |

> ⚠️ 这三个是**公开的演示账号，仅用于本地试用**。生产部署请按
> [SECURITY.md](SECURITY.md) 的清单改掉密码、启用 TLS，并只给数据源配最小权限账号。
> 种子脚本用 `ON CONFLICT DO NOTHING`，改过密码不会被冲掉；
> 想清空重来用 `docker compose --env-file .env.docker down -v`。

默认端口：前端 `8081`、后端 `8080`、PostgreSQL `5432`。冲突时改 `.env.docker` 里的
`FRONTEND_PORT` / `BACKEND_PORT` / `POSTGRES_PORT`。

### 方式二：本地源码运行

**前置要求**：Go 1.27+（`go.mod` 声明 `go 1.27.4`）、PostgreSQL 16、Redis 7、Node.js 20+。

```bash
# 后端
cp .env.example .env.local     # 填 DATABASE_URL / TEST_DATABASE_URL / TEST_REDIS_ADDR / DATAWARDEN_MASTER_KEY
openssl rand -base64 32        # 输出填给 DATAWARDEN_MASTER_KEY（必填，缺它启动失败）
go run ./cmd/server            # 自动执行迁移，监听 :8080

# 前端（另开终端）
cd web && npm install && npm run dev   # :5173，/api 已代理到 :8080
```

**准备首个账号**（应用本身不创建任何账号）：

```bash
# A. 用迁移建表 + 手工插一条 superadmin（推荐）
createdb -h <host> -U <user> datawarden
psql -h <host> -U <user> -d datawarden -c "
INSERT INTO app_user (username, email, password_hash, role, status)
VALUES ('admin', 'admin@example.com', '<bcrypt-hash>', 'superadmin', 'active');"

# B. 用 scripts/init.sql（需超级用户权限，会建库建表并插入演示账号）
psql -h <host> -p 5432 -U <superuser> -f scripts/init.sql
```

拿到超管后，其余账号都在「用户管理」页面创建，不需要再碰 SQL。

**常用命令**：

```bash
go build ./...                 # 编译
go vet ./...                   # 静态检查
go test ./...                  # 全量测试（未配 PG / Redis 时集成测试自动 Skip）
go test ./... -short           # 只跑无外部依赖的单元测试
cd web && npm run lint         # 实为 tsc --noEmit
cd web && npm run build        # 产物 web/dist
```

> `go test` 不读 `.env.local`，跑集成测试前需 `source .env.local`。
> `TEST_DATABASE_URL` 必须与 `DATABASE_URL` 不同——测试会建表删表。

### 冒烟验证

```bash
# 未带令牌应返回 401
curl -s -o /dev/null -w "%{http_code}\n" http://localhost:8080/api/v1/datasources

TOKEN=$(curl -s -X POST http://localhost:8080/api/v1/login \
  -H "Content-Type: application/json" \
  -d '{"username":"admin","password":"<你的密码>"}' | jq -r .token)

curl -s http://localhost:8080/api/v1/datasources -H "Authorization: Bearer $TOKEN"
```

## 使用流程

1. **超管建组与账号**：用户管理 → 新建用户，选角色与所属组；初始密码只展示一次
2. **DBA 配置数据源**：数据源管理 → 新增，填连接信息，勾选「开放申请」并设最长天数
3. **开发者申请**：申请授权 → 选数据源 → 填天数与理由 → 提交（不需选库）
4. **DBA 审批**：授权审批 → 通过 → 授权立即生效，无需重启
5. **开发者查询**：数据查询 → 选数据源与库 → 执行（库下所有表可查）
6. **需要改数据时**：提交工单 → DBA 审批并执行 → 执行结果与回滚入口都在工单上

## 关键概念

### 授权粒度是「数据源」，不是库表

审批通过即拥有该数据源下所有库、所有表的查询权限，落库 scope 固定为 `*`，
生成 Casbin 策略 `ds:<数据源ID>:*:*`。理由：库里有什么表由数据库决定，
逐库申请只会让拼错库名表现为「审批通过后换库就 403」，双方都看不出原因，
而它给不出更强的安全保证。

SQL 请求体里的 `tables` 是**选填的审计信息，不参与鉴权**——
SQL 实际访问哪些表由数据库决定，按请求体鉴权等于允许用户少报一张表绕过。

### 授权什么时候失效

Casbin 策略在内存里，靠两条路径维护：

| 场景 | 触发方式 | 生效延迟 |
|---|---|---|
| 到期 | 后台定时按 `grant_record` 全量重建（`AUTHZ_REFRESH_SEC`，默认 60 秒） | ≤ 1 分钟 |
| 立即收回 | 授权管理页点「收回」 | 立即 |
| 免申请开关关闭 | 数据源管理页关掉「免申请查询」（触发策略重建） | 立即（重建失败时最迟一个刷新周期） |

### 免申请查询开关（默认关闭）

数据源上有一个「免申请查询」开关（DBA 在数据源管理页开关）。打开后**所有开发者无需申请
即可查询该数据源**，效果与「拿到该数据源的整源授权」完全等价：查询、字段补全等元数据、
Redis key 候选、提交变更工单、结果导出一并放行。

几个容易想错的边界：

- **不写授权记录**：授权表仍然只记录「审批通过」这一种来源，开关是数据源自身的属性，
  实现为一条按角色授予的策略（`developer, ds:<数据源ID>:*:* , read`），与普通授权走同一条
  判定路径，不存在第二套权限事实。
- **只影响开发者**：DBA / 超管本来就免授权；将来新增的普通角色不会自动获得免申请权限。
- **停用 / 已删账号不享受**：策略经角色绑定生效，而绑定只取 `status = 'active'` 的账号。
- **申请页按钮置灰**：免申请数据源在申请授权页显示为「无需申请」，后端同样拒绝提交。
- **打开前想清楚**：这等于把该数据源的全部查询权限（含导出）授予全体开发者，只适合测试库、
  字典库这类可公开的数据源；开关变更会写审计。

### 环境标识与跨数据源流转

> 「跨环境流转」是本功能开发时的旧名，代码注释与迁移脚本里仍沿用；
> 它指的是**跨数据源流转**：目标只要求同类型，不要求跨环境。目标可以是同一环境
> 里的另一套库，也可以是没设环境标签的库。

数据源带一个**环境标签**（`datasource_env`，值由 DBA 自定义，如 测试 / 预发 / 生产）。
标签上的 `sort` **只决定下拉与列表的显示顺序，不参与任何校验**——平台不判断
「哪个环境更该先上」，流转目标由操作人自选。

流转**不要求**任何分组或配对关系：目标可以是任意数据源，唯一硬约束是**类型相同**。

- **同类型**：MySQL 的变更语句与平台生成的 MySQL 形态回滚，发到 PostgreSQL 目标库
  语法与回滚形态都跑不通，所以类型必须一致（`promoteTicket` 里判）。
- **不按名字配对**：不用实例组、不用环境名、也不用库名去推断「这两个库是同一套」。
  一个环境里有两个同名库是常态，按名字配对会把 A 团队的测试单流转到 B 团队的
  生产库。「该不该往那台库走」由操作人判断、由审批人把关。
- **环境标签只做展示**：工单列表与弹窗里显示「测试 → 生产」这类轨迹，方便审批人
  识别风险；它不参与任何校验。

流转的规则：

| 项 | 规则 |
|---|---|
| 前置 | 原单**全部语句执行成功**、没有任何子单回滚过、还没流转过；目标数据源类型相同 |
| 产物 | 目标环境上一张**待审批**的新工单，不立即执行 |
| 回滚语句 | 在目标库上**重新采集生成**，不照搬原单的快照（那是另一台机器） |
| 重复流转 | 禁止。`change_ticket_promotion.source_ticket_id` 的唯一约束是唯一事实 |
| 说明 | 平台追加「由工单 #N 从「测试」流转到「生产」」一行，不接受前端传入 |
| 并发撞车 | 两个请求同时流转同一张原单时，只有一路成功（`source_ticket_id` 唯一约束）；另一路建出的重复单会立刻尝试作废，**作废失败**（那张单在几毫秒内已被推过审批、进了执行态，或只是一次数据库瞬断）时回 **201 + `warning` + `duplicate: true`**——新单确实建成了，回 500 会诱使人再点一次，那才是真正的危害 |
| 审计 | 成功记 `change.promote`（含 `warning` 字段，两种降级都留痕）；**被拒的流转也留痕**，记 `change.promote_denied`，不混进成功记录 |

### 语句自动校验（查询页 / 提交工单页）

输入 SQL 时编辑器下方会实时给出「这条写得对不对」，**有问题就禁用执行 / 提交按钮**。
校验分两层，先说清楚它**不是**什么：它不是权限闸门，也不是唯一防线——
`/query/sql` 与 `/change-tickets` 仍各自做最终校验，直接调接口绕不过去。

| 层 | 触发条件 | 做什么 |
|---|---|---|
| 离线检查 | 总是执行，零成本 | 只报**必然**错的形态：引号 / 块注释 / 美元引用 / 括号不闭合、括号或逗号前后缺一项、`FROM` `WHERE` 后面缺内容等。判断不了的（拼写错误、表名写错）一律放过 |
| 连库检查 | 数据源类型已知、选了库、且**对该库有 read 授权** | PG 走 `PREPARE` + `DEALLOCATE`，MySQL 走 `EXPLAIN`，**都不执行语句**，用数据库自己的解析器确认语法与对象是否存在 |

- **连不上目标库不等于语句错**：探测失败（超时、没有授权、工厂建连失败）时响应里
  `probed=false` 并给出 `probed_reason`，前端展示「基础检查通过」而**不是**「校验通过」——
  两者对用户的承诺不同，不能混成一个绿勾。
- **有授权才连库**，沿用查询页同一把闸门（`ds:<id>:<库>:*` 的 `read`）。不这么做的话，
  数据库的报错能区分「表不存在」与「语法错误」，任何登录用户逐个试 `datasource_id`
  就能当表名 / 库名 oracle 用，而且这条路不落业务审计。
- 探测**不执行**语句，也不写业务审计：用户每改几个字就打一次，写进审计会把真正的操作记录冲淡。
- 单次请求上限 100 条语句、单条 10 万字符，超出回 400。

### 导出权限跟着单条授权走

不是跟着人走：同一个人在 A 数据源批了导出、B 没批，查 B 时按钮直接消失，
后端也会拒绝。同一数据源上有多条生效授权时取「或」。
审批时没勾就默认关闭，**存量授权一律为关闭**——事后自动放开等于把没人审查过的能力发出去。

导出后端会**重新执行**查询而不是接收前端回传的表格：前端那份是当前分页且可被篡改，
重新执行后导出的内容可复现，审计才说得清；导出与查询共用同一套 querysvc 规则（当前不脱敏）。
行数上限默认 5000、最大 20000，超出时响应头带 `X-Export-Truncated: 1`。

### 数据更新工单

一张工单可含多条语句（上限 20 条），按书写顺序执行、一次审批、一次回滚。
界面上分三页：**提交工单**、**我的工单**、**工单审批**（仅 DBA / 超管）。

| 约束 | 说明 |
|---|---|
| 支持的语句 | SQL：`UPDATE` / `DELETE` / `INSERT`（含多表更新、多表删除），以及「新增」类结构变更（`ADD COLUMN` / `ADD INDEX` / `ADD PRIMARY KEY` / `CREATE TABLE` / `CREATE INDEX`）<br>MongoDB：`insert*` / `update*` / `replaceOne` / `delete*` / `drop` / `createIndex`<br>Redis：`SET` / `HSET` / `DEL` / `LPUSH` / `ZADD` / `INCR` 等白名单命令 |
| 拒绝的语句 | 一律是「平台生成不了回滚」的那一类：删列 / 改列类型 / `TRUNCATE` / `DROP` / 改索引、`ON DUPLICATE KEY UPDATE` / `REPLACE INTO`、带 `RETURNING`、空条件的 `updateMany` / `deleteMany`、命中行超过可回滚上限……均在**提交时**拒绝并说明原因 |
| 执行顺序 | 遇错即停并**自动逆序回滚**此前已生效的语句，工单落 `rolled_back`；申请人修正后重新提交 |
| 回滚语句 | **平台自动生成，无人可填**。SQL 按主键还原行、MongoDB 按 `_id` 还原文档、Redis 按 key 重建原值与 TTL；生成不了的语句在提交时就被拒 |
| 谁能提交 | 开发者需对目标库有查询授权；DBA / 超管免授权 |
| 谁能审批 / 回滚 | 仅 DBA / 超管。回滚不走审批，整张工单仅一次 |
| 定时执行 | 可选。提交时指定计划时间（平台本地时间，须晚于当前、上限 30 天），审批通过后**不立即执行**，由后台到点自动跑；任何角色都能定时 |
| 关键配置 | `CHANGE_EXEC_TIMEOUT_SEC`（默认 300 秒）、`CHANGE_SNAPSHOT_MAX_ROWS`（默认 50000）、`CHANGE_SCHEDULE_SEC`（定时轮询间隔，默认 30 秒，最小 5） |

**回滚不是行镜像**，取的是**提交那一刻**的原值：审批期间这些行若被别人改过，
回滚会把它们还原成提交时的样子而非执行前的一瞬间。所以快照只在工单留存期间有意义，
不是数据备份。更大的批量改动请走备份与恢复流程。

**一张工单不是事务**：多条语句逐条执行，第 3 条失败时前 2 条已生效——
这正是自动逆序回滚存在的原因。

**执行失败不是 500**：语句已经在目标库跑过，接口返回 200 + 工单最终状态与目标库报错原文。
回 500 只会让人以为「没执行」而再点一次。

#### 定时执行

提交工单时可指定计划执行时间（`scheduled_at`），审批通过后工单**停在「已通过待执行」**，
由后台轮询（`CHANGE_SCHEDULE_SEC`，默认 30 秒）到点自动执行。**不新增工单状态**——
定时语义完全由 `scheduled_at` / `scheduled_fired_at` 两个时间字段表达，
所以撤销、回收、状态重算等既有路径都不用改。

| 情形 | 行为 |
|---|---|
| 到点时仍在审批中 | 不执行。审批通过后若已过点但没超过 24 小时，下一轮自动补跑 |
| 已到点、超过 24 小时窗口 | 平台**不再自动执行**，工单停在待执行并告警，需人工点「执行」 |
| 改了计划时间 | 不支持。**只能撤销后重新提交**——拿一个三天前的意图去改生产库，风险高于停下来等人 |
| 执行中进程被杀 | 认领后最多 30 分钟（`ReleaseStaleClaims` 宽限）被回收重新认领，不会永久卡死 |

时间基准是**平台服务器时区**，不是浏览器本地时间（提交页在时间输入框下方就写着这句话）。
审批通过的提示与钉钉群消息都会带上「执行时间：定时 X」，并按计划时间分档说明
「审批通过后自动执行」/「已到点，仍在补跑窗口内会补跑」/「已超窗口，需手动点执行」——
不会让人误以为语句已经跑过。

### 账号删除是逻辑删除

删除用户只把 `status` 置为 `deleted`，并把用户名改写为 `<原名>#deleted#<id>`：
历史授权、审批单、审计日志全部按 `user_id` 保留且不会认错人，用户名可立即复用。
查看已删账号用 `SELECT * FROM v_deleted_user;`。**不要** `DELETE FROM app_user`。

**停用与删除不是即时踢出**：数据查询会立刻 403（策略即时重建），
但已签发的 JWT 在 12 小时有效期内仍能通过鉴权中间件。
需要即时踢出目前只能等令牌过期。

### 组不承载数据权限

组是纯归类的组织单元（类似部门），不生成任何 Casbin 策略。
用户能查什么只取决于自己的 `grant_record`。

### 有意不做的事

平台连接的是生产数据库，以下能力是**刻意不提供**的，不是没做：

| 不做的事 | 原因 |
|---|---|
| 绕过工单审批直接执行写语句 | 审批是写操作的唯一闸门 |
| 为 MCP / 自动化提供「能提即执行」 | 能提单即等于能改库，等于拆掉审批 |
| 把数据源密码托管给 KMS / HSM | 已评估并放弃（单实例部署、无 KMS 基础设施；引入网络依赖与启动失败模式）。密码仍做应用层加密（见「安全须知」与 [SECURITY.md](SECURITY.md) 第 7 节） |
| 用 Redis `KEYS` 替代 `SCAN` | `KEYS` 是 O(N) 且阻塞单线程主循环 |
| 按请求体里的表名鉴权 | 见上文「授权粒度」 |
| 在生产部署中内置默认管理员 | 内置弱口令等于公开后门。Docker 试用环境的演示账号仅用于本地 |

## 安全须知

本项目会连接生产数据库，部署前请务必了解：

- **数据源密码加密存储**（AES-256-GCM，主密钥为必填环境变量 `DATAWARDEN_MASTER_KEY`）：
  防得住元数据库只读访问、备份泄露与拖库；**防不住拿到服务器进程权限的人**（密钥与数据库同机）。
  密钥丢失 = 所有数据源密码解不开，只能在界面上重填，务必单独备份。
  完整分析见 [SECURITY.md](SECURITY.md)
- **连接账号按用途区分**：只为查询的数据源配只读账号；**需要提交数据更新工单的数据源必须配可写账号**，
  否则审批执行阶段必然失败
- **Redis 查询绝不使用 `KEYS`**，只允许 `SCAN`；这条约束由自动化测试护栏保证
- **不要用生产库做测试库**，测试会建表删表
- **账号管理只对超管开放**：DBA 已能改数据源与审批，再给账号管理就能自我提权
- **工单允许审批自己提交的单子**：单人运维时这道闸门只是留痕、不是双人复核。
  需要双人复核请约定「自提单由另一名管理角色审批」，并定期查
  `change_ticket` 里 `reviewer_id = user_id` 的记录

## API

所有接口挂在 `/api/v1` 下，除 `POST /login` 外均需 `Authorization: Bearer <token>`。

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| POST | `/login` | 公开 | 换取 JWT |
| GET | `/auth/dingtalk/config` | 公开 | 钉钉扫码开关与回调地址（未配置时 `enabled=false`）；已配 `TRUSTED_PROXIES` 时按来源 IP 限流 |
| POST | `/auth/dingtalk/login` | 公开 | 用扫码拿到的 code 换取登录态；首次扫码自动建号，随后须调 `/auth/dingtalk/password` 设置密码 |
| POST | `/auth/dingtalk/password` | 已登录 | 首次扫码建号后设置自己的密码（已有密码的账号走 `/me/password`） |
| POST | `/me/password` | 已登录 | 修改自己的密码 |
| GET | `/datasources` | DBA / 超管 | 数据源列表（只返回 `has_password`） |
| GET | `/datasources/:id` | DBA / 超管 | 数据源详情（**不含密码**，只回 `has_password`；编辑时留空 = 不修改） |
| POST / PUT / DELETE | `/datasources`、`/datasources/:id` | DBA / 超管 | 新增 / 修改 / 删除数据源 |
| POST | `/datasources/test` | DBA / 超管 | 测试连接（不写库） |
| GET / POST / PUT / DELETE | `/datasource-envs`、`/datasource-envs/:id` | DBA / 超管 | 环境标签（测试 / 预发 / 生产…） |
| GET | `/datasources/:id/databases` | 已登录 | 列出可见的库 |
| GET | `/datasources/:id/tables?db=` | 已登录 | 列出库下可见的表 |
| GET | `/datasources/:id/columns?db=&table=` | 已登录 | 列出表的字段（编辑器补全） |
| GET | `/datasources/:id/schema?db=` | 已登录 | 整库表结构（编辑器补全） |
| POST | `/sql/validate` | 已登录 | 校验语句写法（不执行、不写业务审计）；无该库 read 授权时降级为离线检查 |
| POST | `/query/sql`、`/query/mongo` | 需库级授权 | 执行只读查询 |
| POST | `/query/redis` | 需 key 前缀授权 | 执行 Redis 查询（精确 key 或 SCAN） |
| POST | `/query/export` | 需授权 **且** 该数据源批了导出 | 重新执行查询并导出 xlsx |
| GET | `/grants` | DBA / 超管 | 生效中的授权 |
| GET | `/grants/mine` | 已登录 | 自己当前生效的数据源 |
| POST | `/grants/:id/revoke` | DBA / 超管 | 立即收回授权 |
| POST | `/grants/:id/export` | DBA / 超管 | 单独开关某条授权的导出 |
| GET | `/grant/applyable` | 已登录 | 开放申请的数据源 |
| GET / POST | `/grant/requests`、`/grant/requests/mine` | 已登录 | 提交 / 查看授权申请 |
| GET | `/grant/requests?status=` | DBA / 超管 | 按状态列出申请 |
| POST | `/grant/requests/:id/approve`、`/reject`、`/cancel` | 见路由权限 | 审批通过 / 驳回 / 申请人撤销 |
| POST | `/change-tickets` | 已登录（开发者需目标库授权） | 提交工单，1..20 条语句，**不接收回滚语句** |
| GET | `/change-tickets/mine`、`/change-tickets?status=` | 已登录 / DBA | 我的工单 / 全部工单 |
| GET | `/change-tickets/:id` | 申请人或 DBA | 工单详情（其他人 404） |
| POST | `/change-tickets/:id/approve`、`/reject`、`/cancel` | 见路由权限 | 审批通过并执行 / 驳回 / 撤销 |
| POST | `/change-tickets/:id/promote` | 申请人或 DBA | 流转到任意**同类型**的另一个数据源，生成待审批新单 |
| POST | `/change-tickets/:id/execute` | DBA / 超管 | 首跑或失败后继续执行 |
| POST | `/change-tickets/:id/rollback` | DBA / 超管 | 整单逆序回滚（不走审批，仅一次） |
| POST | `/change-tickets/:id/items/:seq/recover` | DBA / 超管 | 把停在「执行中」的语句放回待执行 |
| POST | `/change-tickets/:id/items/:seq/skip-rollback` | DBA / 超管 | 标记一条「结果未定」的语句无需回滚 |
| GET / POST / DELETE | `/tokens/mine`、`/tokens`、`/tokens/:id` | 已登录 | 查看 / 创建 / 删除自己的访问令牌 |
| GET | `/admin/tokens` | 超管 | 全平台令牌列表（含归属人，排查用） |
| POST / DELETE | `/admin/tokens/:id/disable`、`/admin/tokens/:id` | 超管 | 禁用（保留可再启用）/ 删除他人令牌 |
| ANY | `/users`、`/groups` 及其子路径 | **超管** | 账号与组管理 |
| GET | `/audit-logs`、`/audit-logs/actions` | 超管 | 审计日志检索 / 可选动作类型 |
| GET / PUT | `/notify/config` | 超管 | 消息通知配置（凭据永不回显，只回 `has_*`） |
| POST | `/notify/test` | 超管 | 发一条测试消息 |
| GET / PUT | `/dingtalk-login/settings` | 超管 | 钉钉扫码登录配置（凭据永不回显，只回 `has_app_key` / `has_app_secret`） |
| POST | `/dingtalk-login/sync` | 超管 | 立即同步一次钉钉通讯录（手动入口，**忽略每日同步开关**；独立 10 分钟超时） |
| POST | `/dingtalk-login/reset-baseline` | 超管 | 清空同步基线。名单骤降被拦下或基线判据失效时，同步会一直失败，这是页面上的唯一出口 |
| ANY | `/mcp` | 个人访问令牌 | MCP 端点（不走 JWT 鉴权组） |

**开发者与 DBA 拿数据源的接口是两套**：`GET /datasources` 只对 DBA 开放（会带 host/port/username），
开发者用 `GET /grants/mine` 看自己能查哪些数据源。

**业务性拒绝统一返回 409 而不是 403**：前端对任何 403 都会清会话跳登录页，
用 403 会把「身份不需要这个操作」误报成「登录已失效」。

### 数据源配置要点

| 类型 | 账号 | 密码 | 库名 / db 号 | 认证库 |
|---|---|---|---|---|
| PostgreSQL | 必填 | 必填 | 可选（**引导库**，留空回落 `postgres`；查询用哪个库由请求携带） | — |
| MySQL | 必填 | 必填 | 可选（留空表示连接但不选库） | — |
| MongoDB | 必填 | 必填 | **必填** | 留空 = `admin`（与 mongosh 一致） |
| Redis | 可选（支持 ACL 账号） | 视实例而定 | **不绑定 db**，查询 / 工单时选 db 号 | — |

**高级连接参数**以白名单透传：MongoDB 支持 `replicaSet` / `directConnection` / `tls*` /
`readPreference` / `authMechanism` / `appName`；PostgreSQL 支持 `sslmode`；MySQL 支持 `tls`。
未知键直接报错而不是静默忽略。
⚠ PostgreSQL **不再支持 `connect_db`**：它曾能覆盖查询实际落在哪个库，使鉴权对象与执行目标
不一致。请改用「库白名单」（见下）。

**PostgreSQL 多库与库白名单**：一条 PG 连接只能绑定一个 database，而账号往往对多个库有权限。
数据源上可配置**库白名单**（`databases`）：

- **留空 = 自动发现**实例上该账号可 `CONNECT` 的全部库；
- **非空 = 只允许这些库**，且元数据不再连库探测（直接用白名单）。精确匹配，通配符 `*` / `%` 会被拒。

查询 / 元数据 / 导出 / 语句校验 / 工单都在**请求里携带目标 database**，白名单闸门收口在连接工厂。
鉴权对象 PG 为五段 `ds:<id>:<db>:<schema>:<表>`（其它类型四段）；整源授权 `ds:<id>:*:*`
对五段对象照样命中，**存量授权无需迁移**。

### Redis 查询

Redis 没有表的概念，鉴权用 key 前缀，授权粒度同样是数据源。前缀授权自动向下覆盖：
授权 `user:1001` 后可查 `user:1001:name` 等子 key，但查不到 `user:1002:name`。

```json
{ "datasource_id": 2, "db": 3, "key": "user:1001:name" }
{ "datasource_id": 2, "db": 3, "pattern": "user:1001:*" }
```

模糊查询走 `SCAN` 游标遍历，模式去掉分隔符后不足 2 个字符会被拒绝，
避免退化成接近全库扫描。**Redis 数据源不绑定 db**，一个数据源覆盖整个实例，
db 号在查询 / 导出 / 工单时选择，连接按「数据源 + db」缓存。

### MCP 服务

`POST /api/v1/mcp`（Streamable HTTP，无状态），凭证是**个人访问令牌**，
在「系统管理 → 访问令牌」创建（需输入当前密码，明文只显示一次）。

```json
{
  "mcpServers": {
    "datawarden": {
      "type": "http",
      "url": "https://datawarden.example.com/api/v1/mcp",
      "headers": { "Authorization": "Bearer dw_xxxxxxxx_yyyy..." }
    }
  }
}
```

暴露 13 个工具：

- 元数据：`list_datasources`、`list_databases`、`list_schemas`（仅 PostgreSQL）、
  `list_tables`、`describe_table`
- 查询：`query_sql`、`query_mongo`、`query_redis`
- 变更：`submit_change_ticket`
- 授权申请：`list_applyable_datasources`、`request_grant`、`list_grant_requests`、
  `cancel_grant_request`（只能撤销自己的待审单；审批与吊销仍由 DBA 在网页上完成）

PostgreSQL 是 database → schema → table 三层：`list_databases` 之后要先 `list_schemas`，
`list_tables` / `describe_table` / `query_sql` / `submit_change_ticket` 都要带上 `schema`
（PG 缺 schema 一律拒绝，不猜默认值）；`submit_change_ticket` 另需 `db_name`（目标 database）。

`query_mongo` 支持两种写法二选一：结构化 `collection` + `filter`，或 mongosh 原生命令
`command`（如 `db.users.find({}).sort({"_id":-1}).limit(10)`；链式支持 `.sort(...)` /
`.limit(...)` / `.skip(...)` / `.batchSize(...)` / `.comment(...)` / `.hint(...)` /
`.allowDiskUse(...)`，以及 `.pretty()` / `.toArray()` / `.noCursorTimeout()` 等壳式辅助方法
（识别但忽略；`.explain()` / `.collation()` / `.maxTimeMS()` 会改变结果语义、平台未支持，会报错）；
`count*` 只接受过滤条件（链式 sort/limit/skip 会报错）；`distinct` 也接受链式
sort/limit/skip（落在去重后的值列表上）；`aggregate` 的管道后可跟链式 sort/limit/skip
（追加为管道末尾阶段）；链式 limit 超过 `row_limit` 上限时按上限截断；
两种写法同时给时以 `command` 为准）。

边界：

- **鉴权沿用人本人**，走与网页完全同一条代码，没有「MCP 专用」放行分支，也没有平台级令牌
- **只读通道约束一条不少**：白名单、限行、超时、审计（结果脱敏由 `querysvc.DefaultRules` 决定，当前为空即不脱敏）
- **写能力只到「提工单」**：不提供审批 / 执行 / 回滚
- **令牌即时生效**：本人删除、超管禁用或删除、停用账号、删除账号都是每次调用查一次库，
  不像 JWT 要等 12 小时
- 行数上限 `MCP_MAX_ROWS`（默认 200）；`MCP_ENABLED=false` 可整体关闭端点

## 技术栈

| 层 | 选型 |
|---|---|
| 后端 | Go 1.27+ / Gin |
| 元数据库 | PostgreSQL 16 |
| 数据源驱动 | pgx v5、go-sql-driver/mysql、go-redis v9、mongo-driver v2 |
| 权限 | Casbin v2 |
| 认证 | golang-jwt v5 + bcrypt |
| MCP | modelcontextprotocol/go-sdk |
| 前端 | React 18 + TypeScript + Ant Design 5 + CodeMirror 6 + Vite |

> **没有 Trino。** 早期规划里提过跨库联邦查询，代码中不存在相关依赖或实现。
> 同一数据源内的跨库查询可自己写 `库名.表名`。

## 文档与许可证

| 文档 | 内容 |
|---|---|
| `README.md` | 英文说明（仓库默认入口） |
| `CONTRIBUTING.md` | 贡献流程、代码规范、提交信息格式（**代码规范唯一权威来源**） |
| `SECURITY.md` | 安全策略、已知风险分析、部署检查清单、漏洞报告流程 |
| `CHANGELOG.md` | 版本变更与升级注意 |

> **语言范围**：`README` 与 `SECURITY` 提供英文版（`README.md` / `SECURITY.en.md`）。
> `CONTRIBUTING.md`、`CHANGELOG.md`、Issue / PR 模板、`docs/` 下的设计资料**目前只有中文**——
> 提交信息本身用英文 Conventional Commits 前缀，所以英文使用者仍能读懂历史记录。
> 外部贡献请按 `CONTRIBUTING.md` 的流程操作，有疑问可在 Discussions 用英文提问。

部署文件：`docker-compose.yml`（本地试用环境）、`Dockerfile` 与 `web/Dockerfile`（多阶段镜像）、
`docker/nginx.conf`（SPA 回退 + `/api` 反代）、`docker/seed-users.sql`（演示账号）、
`.env.docker.example`（试用环境变量模板）。

本项目基于 [Apache License 2.0](LICENSE) 发布，Copyright 2026 WangChengJin。
可商业使用、修改、分发；须保留版权与许可证声明、标注修改过的文件。
含专利授权条款，**不含商标授权**，无任何担保——
**本项目会连接并可能修改生产数据库，部署前请自行评估风险。**

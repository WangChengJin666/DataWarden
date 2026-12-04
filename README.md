# DataWarden

面向研发团队的数据审计工单平台。为开发人员提供生产数据库的受控只读查询能力，支持 MySQL、PostgreSQL、Redis、MongoDB 四类数据源，所有操作留痕可审计。

## 产品目标与当前状态

完整产品规划包含三条主线：**只读查询**、**变更工单（含自动回滚）**、**对外集成**（消息通知 + MCP 服务）。

三条主线均已交付：只读查询、变更工单（含自动回滚）、对外集成（钉钉消息通知 + MCP 服务）。

| 阶段 | 内容 | 状态 |
|---|---|---|
| 阶段一 | 地基 + 只读查询（四类数据源）+ 授权申请审批 + 账号管理 | ✅ 已完成 |
| 阶段二 | 数据更新工单（审批通过自动执行、DBA 可回滚），支持 MySQL / PostgreSQL / MongoDB / Redis | ✅ 已完成 |
| 阶段三 | 授权申请与变更工单接入钉钉消息通知 | ✅ 已完成 |
| 阶段四 | MCP 服务（AI 客户端接入：查授权范围内的数据 + 提工单） | ✅ 已完成 |

> 阶段三、阶段四的边界与取舍见文末「对外集成」。

> 变更工单的回滚**不是行镜像**：平台在提交时采集「将被改动的那几行 / 文档 / key」的前置状态
> （有上限，见下文），据此自动生成撤销语句，审批时与变更语句一并审；执行成功后 DBA 可以直接回滚
> （不走审批，仅一次）。**回滚语句没有任何人填写**——生成不了回滚的语句在提交时就会被拒绝。
> 快照取的是**提交那一刻**的原值：审批期间这些行若被别人改过，回滚会把它们还原成提交时的样子（而不是执行前一瞬间的样子）。

## 有意不做的事

这个平台连接的是生产数据库，所以有些能力是**刻意不提供**的，不是还没做。
提需求或被建议时请先对照这张表——除非有非常有说服力的安全论证，否则不会接受：

| 不做的事 | 原因 |
|---|---|
| 绕过工单审批直接执行写语句 | 审批是写操作的唯一闸门。任何「快速通道」都会让审计失去意义 |
| 为 MCP / 自动化提供「能提即执行」 | 能提单即等于能改库，等于拆掉审批。MCP 的写能力只到「提工单」 |
| 数据源密码做应用层加密 | 已评估并放弃，理由见 [SECURITY.md 第 7 节](SECURITY.md)。改进方向是收紧库权限与备份加密，不是再加一层可丢失的密钥 |
| 用 Redis `KEYS` 替代 `SCAN` | `KEYS` 是 O(N) 且阻塞单线程主循环，生产环境一次调用可能让整个实例不可用 |
| 按请求体里的表名鉴权 | SQL 实际访问哪些表由数据库决定，按请求体鉴权等于允许用户少报一张表绕过。鉴权粒度是「数据源 + 库」 |
| 在生产部署中内置默认管理员 | 内置弱口令在开源项目里等于公开的后门。首个管理员由部署者自行创建（见「快速开始 → 方式二」）。**例外**：Docker 试用环境会 seed 三个公开演示账号，那是本地演示用的，不属于「内置到产品里」 |

## 已实现能力

| 能力 | 状态 | 说明 |
|---|---|---|
| 用户登录与 JWT 鉴权 | ✅ | bcrypt 密码哈希，令牌含角色 |
| 自助修改密码 | ✅ | 登录后右上角「修改密码」，需校验当前密码；校验与写入在同一事务内完成 |
| 角色权限（developer / dba / superadmin） | ✅ | Casbin 策略，数据源级 `ds:<id>:*:*` 通配 |
| 用户管理 | ✅ | 仅 superadmin：新建账号（随机初始密码一次性展示）、分配角色与组、重置密码、停用启用、逻辑删除（释放用户名） |
| 组管理 | ✅ | 仅 superadmin：组只做归类（类似部门），**不承载任何数据权限**；删组时成员转为未分组 |
| 数据源管理 | ✅ | 增删改查，仅 DBA / superadmin 可访问（列表与详情同样限权） |
| 可申请配置 | ✅ | 按数据源设置是否开放申请与最长天数（不再配置库表范围） |
| 授权申请与审批 | ✅ | 提交 → DBA 审批 → 授权即时生效；禁止自审 |
| 数据更新工单 | ✅ | 一张工单一条语句，审批通过自动执行；回滚语句**完全由平台按执行前采集的原值自动生成**，无人填写，无法生成的语句在提交时即被拒绝；仅 DBA 可执行且仅一次；支持 MySQL / PostgreSQL / MongoDB / Redis（见下文「数据更新工单」） |
| PostgreSQL / MySQL 受控查询 | ✅ | 只读白名单、强制限行、超时中断 |
| MongoDB 受控查询 | ✅ | 集合+过滤条件或原生命令，写操作与 `$out`/`$merge` 在解析阶段拒绝 |
| Redis 查询通道 | ✅ | 精确 key + `SCAN` 模糊 key，绝不使用 `KEYS` |
| 授权期限与回收 | ✅ | 授权带过期时间，定时重建 Casbin 策略；支持立即收回 |
| 结果脱敏 | ✅ | 手机号、身份证、邮箱、银行卡按列名关键字匹配 |
| 导出 Excel | ✅ | 按数据源单独审批；未批导出的数据源只能在线查看（见下文「导出权限」） |
| 全链路审计 | ✅ | 查询、数据源变更、审批、账号操作全部留痕，超管可在「审计日志」页按时间/类型/操作人/对象检索。**完整性靠数据库账号权限**（见 `SECURITY.md` 第 6 条），不设表级触发器 |
| MCP 服务 | ✅ | `POST /api/v1/mcp`（Streamable HTTP），凭证是个人访问令牌；7 个工具；写能力只到「提工单」，审批仍在网页 |
| Web 界面 | ✅ | React 18 + Ant Design + CodeMirror 6，十三个页面（侧边栏一级分类 + 二级页面），按角色动态渲染 |

## 界面

前端为 React 18 + Ant Design + CodeMirror 6，共**十三个页面**（另有登录页），侧边栏按「一级分类 + 二级页面」两层组织：

| 一级菜单 | 页面 | 路由 | 可见角色 | 功能 |
|---|---|---|---|---|
| 日常查询 | 数据查询 | `/query` | 全部 | 选择数据源执行只读查询，结果自动脱敏；SQL 编辑器带表名/字段名补全 |
| 日常查询 | 申请授权 | `/apply` | 全部 | 查看可申请的数据源、提交申请、查看自己的申请进度 |
| 数据变更 | 提交工单 | `/changes/new` | 全部 | 填写数据源、目标库、变更说明与语句，提交后等待 DBA 审批 |
| 数据变更 | 我的工单 | `/changes/mine` | 全部 | 自己提交的工单列表与执行结果，可查看详情、撤销未执行的工单 |
| 数据变更 | 工单审批 | `/changes/review` | DBA / superadmin | 全部工单按状态筛选，审批通过即执行、断点继续执行、整单回滚 |
| 安全管控 | 数据源管理 | `/datasources` | DBA / superadmin | 登记数据源，配置「是否开放申请 / 最长天数 / 高级连接参数」 |
| 安全管控 | 授权审批 | `/review` | DBA / superadmin | 审批授权申请，通过后授权立即生效 |
| 安全管控 | 授权管理 | `/grants` | DBA / superadmin | 查看生效中的授权，可立即收回、可单独关闭某条授权的导出 |
| 系统管理 | 用户管理 | `/users` | superadmin | 账号增删改查、重置密码、停用启用、查看已删除账号 |
| 系统管理 | 组管理 | `/groups` | superadmin | 组的增删改查，查看成员数 |
| 系统管理 | 消息通知 | `/settings/notify` | superadmin | 配置钉钉机器人（凭据不回显，留空表示不修改），可发测试消息 |
| 系统管理 | 访问令牌 | `/tokens` | 全部 | 给自己的 AI 客户端 / 脚本签发长期令牌（明文只显示一次），不用了就删除，即时生效；超管可禁用 / 删除任何人的令牌 |
| 系统管理 | 审计日志 | `/audit-logs` | superadmin | 按时间 / 操作类型 / 操作人 / 对象 / 关键字检索全平台审计记录；只读，不提供删除 |

侧边栏按角色裁剪：开发者只有「日常查询」和「数据变更」（不含工单审批）两个一级分类；
dba 额外看到「安全管控」整组；「系统管理」只对 superadmin 出现。
侧边栏同时只展开一个分类，进入某个页面会自动展开它所属的分类。
直接访问越权路径会被重定向，接口层同样返回 403。
旧地址 `/changes` 会重定向到 `/changes/mine`。

> 「授权审批」（`/review`）与「工单审批」（`/changes/review`）是两个不同页面：
> 前者批的是**查询授权**，后者批的是**数据变更工单**。

### SQL 编辑器的补全

编辑器是 CodeMirror 6 + `@codemirror/lang-sql`，补全候选来自元数据接口：

1. **库**：进入页面或切换数据源时按 `GET /datasources/:id/databases` 拉取（后端按授权过滤）
2. **表**：选定库后按 `GET /datasources/:id/tables?db=` 拉取，页面上是**只读的表名清单**
   （点击表名即复制）。它不参与鉴权（授权粒度是数据源，见下文「申请的两道校验」），
   也不再需要用户勾选
3. **字段**：选定库后按 `GET /datasources/:id/schema?db=` 一次取回整库结构，
   输入 `别名.` / `表名.` 时直接查表给出该表字段

编辑器只在**带点号的限定前缀**之后给候选（`t.`、`app_user.`、`public.app_user.`），
`SELECT` 之后或 `FROM` 之后不再自动弹表名 / 字段：没有 FROM 时字段候选只能是整库并集，
上千条无从选择，表名则由右侧清单负责。Ctrl+Space 也只在限定前缀处有作用。

字段接口对 MongoDB 走「采样一条文档取键名」——Mongo 没有列定义，只能采样；
空集合取不到字段，界面上会显示成「未采样」而不是报错。

**库表未授权时补全退回手填：** 账号只有单库权限时 `ListDatabases` 会失败，
前端不报错，只把下拉变成可自由输入，不阻断查询。

## 导出权限

申请授权时可以勾选「可导出查询结果」。审批通过后，这个勾选会**复制**到授权记录
（`grant_record.can_export`），查询页才会出现「导出 Excel」按钮。

关键是判定粒度：**跟着单条授权、单个数据源走**，不是跟着人走。

- 同一个人 A 数据源批了导出、B 数据源没批，是两次独立审批各自的决定：
  查 A 时能导出、切到 B 按钮直接消失，B 的导出请求也会被后端 403；
- 同一数据源上有多条生效授权时取「或」（任一条批过就允许）；
- 已撤销、已过期、账号已删除的授权一律不算（与查询侧同一套过滤条件）；
- 审批时没勾就默认 false，**存量授权也一律为 false**——它们当初的审批里没有
  「导出」这一项，事后自动放开等于把没人审查过的能力发给全体持权人；
- dba / superadmin 免授权查询，导出也不拦（他们本来就能拿到全部数据）。

几个实现上的取舍：

| 决定 | 原因 |
|---|---|
| 导出**不进 Casbin** | `act` 段目前只有 `read`。把导出做成 `act=export` 要为每条授权多写一条策略，而判定只需要一个布尔值——两套事实源迟早对不上。判定放在 `httpapi.ExportHandler` |
| 后端**重新执行**语句，而不是接收前端回传的表格 | 前端手里的那份是当前分页、且可被篡改；重新执行后导出的内容可复现，审计才说得清。脱敏规则同样生效 |
| 导出单独记一条审计（`export.sql` / `export.mongo` / `export.redis`） | 数据外带必须能回答「谁、什么时候、导走了哪些数据、多少行」 |
| Redis 导出按「一个元素一行」摊平 | key→值 不是二维表，但 Excel 的用法（筛选、透视）要求一行一条记录。规则：`string` 1 行；`hash` 每个 field 一行；`list` 每个下标一行；`set` / `zset` 每个成员一行（zset 的 score 进 value）。列为 `key / type / field_or_index / value / ttl_seconds / encoding`；二进制 string 导出十六进制并在 `encoding` 标明形态 |
| Redis 导出**不脱敏** | Redis 查询本身就不脱敏，导出与查询同一口径；审批 Redis 的导出时须知悉这一点 |
| Redis 导出有两级闸门 | 导出权限只到 db，而查询权限可以细到 key 前缀。只有 db 级闸门时，持 `37:user:1001` 前缀授权的人能导出 db 37 里任意 key，所以 key 级判定（与查询共用 `KeyCandidates`）也必须是闸门 |
| DBA 可以单独关掉某条授权的导出 | 「先别让他导数据」远多于「让他完全不能查」；否则只能整条收回，再走一遍审批 |

行数上限：默认 5000 行，最大 20000 行（`exportMaxRowLimit`）。不设上限时一条
`SELECT` 就能把整库拉进内存转 xlsx，任何拿到授权的账号都能触发。达到上限时响应头
`X-Export-Truncated: 1`，前端会提示「结果被截断」。

Redis 的上限有两层：「限 N 行」控制最多取多少个 **key**，同时受服务端扫描上限
（`REDIS_SCAN_MAX_KEYS`，默认 200）约束；单个 key 展开后的元素数（hash 的 field、
list 的元素）另有限制，所以「200 行」对 Redis 指的是 200 个 key 而不是 200 行表格。

Excel 生成在 `internal/xlsx`，只写「表头 + 单元格」这一种最小 xlsx（六个 zip 部件），
不引第三方库。**整数一律按文本写**（`numFmtId=49`），否则订单号、雪花 ID、身份证号
打开就是 `1.47591E+16`，15 位之后还被四舍五入成 0；值是整数的浮点（`20.0`、`1e18`）
同样转文本，避免科学计数法。**带小数的数值保持数值单元格**，金额列导出后还能直接求和。
代价是整数列在 Excel 里不能直接 `SUM`（ID / 计数列通常也不需要）。非法控制字符与
NaN/Inf 也做了处理，否则 Excel 直接判文件损坏。

## API

所有接口挂在 `/api/v1` 下。除 `POST /login` 外均需 `Authorization: Bearer <token>`。

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| POST | `/login` | 公开 | 换取 JWT |
| POST | `/me/password` | 已登录 | 修改自己的密码（需当前密码） |
| GET | `/datasources` | dba / superadmin | 数据源列表（只返回 `has_password`） |
| GET | `/datasources/:id` | dba / superadmin | 数据源详情（含明文 `password`，供编辑框直接回显） |
| POST | `/datasources` | dba / superadmin | 登记数据源（含可申请配置） |
| PUT | `/datasources/:id` | dba / superadmin | 修改数据源与可申请配置 |
| DELETE | `/datasources/:id` | dba / superadmin | 删除数据源 |
| POST | `/datasources/test` | dba / superadmin | 测试连接（不写库） |
| POST | `/query/sql` | 需库级授权 | 执行只读 SQL |
| POST | `/query/redis` | 需 key 前缀授权 | 执行 Redis 查询（精确 key 或 SCAN 模式） |
| POST | `/query/mongo` | 需库级授权 | 执行 MongoDB 查询（集合+过滤 或 原生命令） |
| POST | `/query/export` | 需库级 / key 级授权 **且** 该数据源批了导出 | 重新执行查询（SQL / Mongo / Redis）并导出 xlsx |
| POST | `/grants/:id/export` | dba / superadmin | 单独开关某条授权的导出能力 |
| GET | `/datasources/:id/databases` | 已登录 | 列出可见的库（按授权过滤） |
| GET | `/datasources/:id/tables?db=` | 已登录 | 列出库下可见的表（按授权过滤） |
| GET | `/datasources/:id/columns?db=&table=` | 已登录 | 列出表的字段（供编辑器补全） |
| GET | `/datasources/:id/schema?db=` | 已登录 | 一次返回整库表结构（供编辑器补全，逐表过滤权限） |
| GET | `/grants` | dba / superadmin | 列出生效中的授权 |
| POST | `/grants/:id/revoke` | dba / superadmin | 立即收回一条授权 |
| GET | `/grants/mine` | 已登录 | 自己当前生效的数据源（开发者查可用数据源走这里） |
| GET | `/grant/applyable` | 已登录 | 列出开放申请的数据源 |
| POST | `/grant/requests` | 已登录 | 提交授权申请 |
| GET | `/grant/requests/mine` | 已登录 | 我的申请列表 |
| GET | `/grant/requests` | dba / superadmin | 按状态列出申请（默认 pending） |
| POST | `/grant/requests/:id/approve` | dba / superadmin | 审批通过 |
| POST | `/grant/requests/:id/reject` | dba / superadmin | 驳回（必须填原因） |
| POST | `/grant/requests/:id/cancel` | 申请人本人 | 撤销待审申请 |
| POST | `/change-tickets` | 已登录（开发者需目标库授权） | 提交数据更新工单：`statements` 数组按序每项一条语句（`sql_text`），全部属于**同一张工单**（上限 20 条，按书写顺序执行）；**不接收回滚语句**（回滚由平台生成，生成不了返回 400 并指明第几条）；返回 `{id}` |
| GET | `/change-tickets/mine` | 已登录 | 我提交的工单（每行带 `items[]`） |
| GET | `/change-tickets?status=` | dba / superadmin | 按状态列出工单（默认 pending，每行带 `items[]`） |
| GET | `/change-tickets/:id` | 申请人或 dba / superadmin | 一张工单的详情（父单 + 全部子单），其余人 404 |
| POST | `/change-tickets/:id/approve` | dba / superadmin（非本人） | 审批通过并**同步执行**全部语句，返回每条语句的结果 |
| POST | `/change-tickets/:id/reject` | dba / superadmin（非本人） | 驳回（必须填原因） |
| POST | `/change-tickets/:id/cancel` | 申请人本人 | 撤销待审工单 |
| POST | `/change-tickets/:id/execute` | dba / superadmin | 执行整张工单：`approved` 首跑；`failed / partial_failed` 时是「继续执行」（从失败的那一条重跑，已成功的跳过） |
| POST | `/change-tickets/:id/rollback` | dba / superadmin | 整单逆序回滚（不走审批，仅一次；回滚失败可重试） |
| POST | `/change-tickets/:id/items/:seq/recover` | dba / superadmin | 把停在「执行中」的一条语句放回待执行（语句跑完了、结果没记上时用） |
| POST | `/change-tickets/:id/items/:seq/skip-rollback` | dba / superadmin | 标记一条「结果未定」的语句无需回滚（必须填核实说明） |
| GET | `/users` | **superadmin** | 用户列表（默认在用 + 已停用，可筛选已删除） |
| POST | `/users` | **superadmin** | 新建用户，返回一次性初始密码 |
| PUT | `/users/:id` | **superadmin** | 改邮箱 / 角色 / 所属组（用户名不可改） |
| POST | `/users/:id/status` | **superadmin** | 停用 / 启用 |
| POST | `/users/:id/reset-password` | **superadmin** | 重置密码，返回一次性新密码 |
| DELETE | `/users/:id` | **superadmin** | 逻辑删除，释放用户名 |
| GET | `/groups` | **superadmin** | 组列表（含成员数） |
| POST | `/groups` | **superadmin** | 新建组 |
| PUT | `/groups/:id` | **superadmin** | 改组名与说明 |
| DELETE | `/groups/:id` | **superadmin** | 删组（成员转为未分组，不删用户） |

**开发者与 DBA 拿数据源的接口是两套**：`GET /datasources` 只对 DBA 开放（会带 host/port/username），
开发者用 `GET /grants/mine` 看自己能查哪些数据源。

**登录失败会区分原因**：用户名不存在回「用户不存在」，账号停用回「账号已停用」，
密码错误回「密码错误」，数据库故障回 500 而不是伪装成凭据错误。
这是有意的取舍——用户能分清该找回密码还是该找管理员，代价是用户名可被枚举。
若要收紧为黑盒，只需把 `auth_handler.go` 里三处文案改成同一句，前端无需改动。

### Redis 查询

Redis 没有表的概念，鉴权用 key 前缀。授权粒度同样是数据源——
审批通过后策略为 `ds:<数据源ID>:*:*`，对任意 db 的任意 key 有效。

> 历史遗留：早期是按库里手填范围申请（形如 `37:user:1001` → 鉴权对象
> `ds:<数据源ID>:37:user:1001`）。这类库级授权仍然兼容，鉴权侧对两种写法一视同仁。

**前缀授权自动向下覆盖。** 授权 `user:1001` 后可以查 `user:1001:name`、`user:1001:profile`
等所有子 key，但查不到 `user:1002:name`。实现方式是对目标 key 逐级向上生成候选
（`user:1001:name` → `user:1001:*` → `user:1001` → `user:*` → `user` → `*`），
任意一个命中即放行。

请求示例：

```json
// 精确查询（db 号随请求携带，不传按 0）
{ "datasource_id": 2, "db": 3, "key": "user:1001:name" }

// 模糊查询（必须带至少 2 个有效字符的前缀）
{ "datasource_id": 2, "db": 3, "pattern": "user:1001:*" }
```

模糊查询走 `SCAN` 游标遍历，**绝不使用 `KEYS`**（`internal/redisq/safety_test.go`
通过解析源码强制这条规则，有人写 `Keys()` 会直接测试失败）。前缀去掉分隔符后不足 2 个字符
的模式会被拒绝，避免退化成接近全库扫描。

**Redis 数据源不绑定 db。** 一个 Redis 数据源覆盖整个实例，`database` 字段对 Redis 存空；
db 号由用户在**查询 / 导出 / 工单**时选择，随请求携带（`db` 字段，工单填在目标库里）。
连接按「数据源 + db」缓存复用。鉴权对象 `ds:<数据源ID>:<db>:<key>` 里的 db 段用的就是请求里的值：
整源授权（`ds:<id>:*:*`）对所有 db 生效，库级授权（`ds:<id>:3:*`）只放行 db 3。

## 数据源凭据

每个数据源在界面上单独填写 **连接账号** 和 **连接密码**，存入 `datasource.password`。

> ⚠️ **密码以明文保存，不做加密。**

这是一个明确的取舍，不是遗漏。平台必须把明文密码交给驱动去连目标库，
应用层加密只增加一步解密，挡不住拿到整机权限的人（密钥通常和数据库在同一台机器）。
加密仅在「数据库被单独拖走」这一种场景下有防护价值，而代价是密钥管理复杂度。

所以这里如实明文存储，把保护责任放到平台外部：

- **平台元数据库必须做访问控制与网络隔离**
- **备份与 dump 文件要加密**——`pg_dump` 出来的文件里就有明文密码
- **连接账号按用途授权**：只做查询的数据源配只读账号，绝不用业务主账号；
  **要提交数据更新工单的数据源必须配可写账号**（否则审批执行阶段必然失败）
- 列表接口不返回密码（只有 `has_password`）；编辑单条数据源时详情接口返回明文，直接填进编辑框

**残余风险，部署前请确认能接受：**

- 任何能读 `datasource` 表的人（含 DBA、能拿到备份的人）都能直接看到生产库密码
- 审计日志能证明「谁在何时用了某数据源」，但无法证明「密码没有被读走」
- 如果平台库密码与业务库复用，一次平台库泄露等于业务库一起泄露

**如果将来要改为加密存储**：把 `password` 的编解码收拢到一层 `CredentialCodec`
接口（`Encode`/`Decode`），当前实现是恒等变换。切到 AES 只需替换实现，
并在列值上加版本前缀（如 `v2:<base64>`）以区分新旧格式，可逐行迁移。

### 密码回显只发生在单条详情接口

| 接口 | 是否返回密码 |
|---|---|
| `GET /api/v1/datasources`（列表） | **否**，只有 `has_password: true/false` |
| `GET /api/v1/datasources/:id`（详情） | **是**，明文 `password` 字段 |

分开的理由很简单：列表一次返回全部数据源，回显密码等于一次响应就把全库凭据带到浏览器；
而编辑只需要一条，所以只在详情接口回显。

两个接口都限定 `dba` / `superadmin`。能拿到明文的人本来就有权改掉这条密码，
所以回显并不放宽权限边界——它只是省去了管理员翻密码本这一步。

模型层用单独的序列化字段 `PlainPassword`（`json:"password,omitempty"`）承载回显，
`Password` 本身永久 `json:"-"`。只有显式调用 `WithPlainPassword()` 的接口才会带出密码，
「哪个接口会吐密码」在代码里一眼可查。

编辑时密码框里是当前明文：
- 直接改 → 新密码写入
- **清空 → 保留原密码**，不会把已配好的密码抹掉
- 没有配置密码的数据源，详情响应里就没有 `password` 字段

### 测试连接

新增和编辑数据源时，弹窗底部有「测试连接」按钮，会用当前表单值实际连一次目标库。

- **不写库**：不创建记录、不产生授权，只回答「这套配置能否连上」
- **编辑时可留空密码**：没重填密码就用库里已存的密码解密后测试，不用每次重新输
- **限时 10 秒**：目标不可达时不会让前端一直转圈
- **错误已翻译**：认证失败、连接超时、端口不通、库不存在会给出中文说明，
  而不是把驱动原文直接抛出来
- **仅 DBA 可用**：否则等于给所有登录用户开了一个内网端口探测器

**MongoDB 的探测额外执行一次 `listCollections`。** 只做 `Ping` 是不够的：在开启认证的实例上，
未认证的 `Ping` 依然返回成功，直到执行真实命令才报 `Unauthorized`，那样「测试连接」会给出错误的通过结论。

### 各类型对连接字段的要求

| 类型 | 账号 | 密码 | 库名 / db 号 | 认证库 |
|---|---|---|---|---|
| PostgreSQL | 必填 | 必填 | **必填** | — |
| MySQL | 必填 | 必填 | 可选 | — |
| MongoDB | 必填 | 必填 | **必填** | 留空 = `admin`（与 mongosh 一致）；业务库账号填该库名 |
| Redis | **可选** | 视实例而定 | **不绑定 db**（查询 / 工单时选 db 号） | — |

**为什么只有 PostgreSQL 必须填库名：** 它的连接串是
`postgres://user:pw@host:port/DBNAME`，库名是连接的一部分，留空会连到与用户同名的库
并直接失败。
MySQL 不一样，DSN 为 `user:pw@tcp(host:port)/DBNAME`，库名留空表示「连接但不选库」，
查询时写 `库名.表名` 完全可用，所以不该强制填写。

**Redis 支持 ACL 账号。** 早期版本只传密码，填了账号也会被静默丢掉，
遇到 Redis 6+ ACL 或云托管实例时表现为「测试连接失败，且报错和账号毫无关系」。
现在会同时传 username；只有 `requirepass` 的老实例留空即可。

**MongoDB 的「认证库」不是「默认库」。** MongoDB 的账号归属于某个库：

- 建在 `admin` 的账号是全局管理员 → **认证库留空即可**（平台按 `admin` 认证）
- 建在业务库的账号只对该库有效 → 认证库填该库名

默认值是 `admin`，与 MongoDB 官方工具一致：驱动的 URI 不带 `authSource` 时
用 `admin`，`mongosh --authenticationDatabase` 的默认值也是 `admin`。
连接串路径里的库只决定「连上后默认切到哪个库」，不参与认证。

两者混淆的代价很大：认证库填错时服务端**一律返回 `AuthenticationFailed`**，
表现就是「认证失败，请检查账号和密码」，而密码其实完全正确。
现在"测试连接"失败时会把**实际使用的认证库**写进提示，直接对照即可：

> 认证失败：账号或密码不正确。当前未指定认证库，平台按默认的 admin 认证（与 mongosh 一致）。
> 若该账号是建在业务库里的专属用户，请把「认证库」填成那个库名

### 高级连接参数

云实例、副本集、TLS 这些场景，光有 host/port/user/password 是不够的。
表单底部有「高级连接参数」折叠面板，键值以白名单方式透传给驱动：

| 类型 | 支持的参数 |
|---|---|
| MongoDB | `replicaSet`、`directConnection`、`tls`、`tlsCAFile`、`tlsInsecure`、`readPreference`、`authMechanism`、`appName` |
| PostgreSQL | `sslmode`（`disable` / `allow` / `prefer` / `require` / `verify-ca` / `verify-full`） |
| MySQL | `tls`（`true` / `false`） |

**白名单而不是任意透传：** 这些参数会改变连接语义，未知键直接报错而不是静默忽略——
用户填了 `replicaSet` 却没生效，比明确报「不支持该参数」更难排查。

**MongoDB 的 host 支持多个成员**，逗号分隔（`10.0.0.5,10.0.0.6`），
端口统一用「端口」字段；单独指定某个成员的端口可写 `10.0.0.5:27018`。
IPv6 必须加方括号（`[::1]` 或 `[::1]:27017`）：裸写 `::1:27017` 无法区分
最后一段是端口还是地址，驱动会当成非法地址。

**PostgreSQL 的 `sslmode` 之前硬编码成 `disable`**，云厂商的 PG（RDS / ApsaraDB / TencentDB）
基本强制 SSL，一连接就被拒。现在默认仍是 `disable`（内网直连最常见），但可以覆盖。

数据库类数据源的连接账号要按用途区分：**只做查询的配只读账号**，不要用业务主账号
（一个拥有写权限的账号一旦出现绕过，代价是全库级的）；
**需要提交数据更新工单的数据源必须配可写账号**（INSERT / UPDATE / DELETE，
结构变更工单还需建表、加列、加索引等权限），否则工单审批通过后执行会直接失败。
写账号也应按最小权限授予，只开放实际会改动的库表。

### MongoDB 查询

MongoDB 不支持 SQL，查询接口是 `POST /api/v1/query/mongo`，支持两种输入形式：

**一、集合 + 过滤条件**（推荐，非技术人员也能用）

```json
{
  "datasource_id": 3,
  "database": "shop",
  "collection": "users",
  "filter": "{\"status\":\"active\"}"
}
```

**二、原生命令**

```json
{
  "datasource_id": 3,
  "database": "shop",
  "command": "db.users.find({\"status\":\"active\"}).limit(20)"
}
```

允许的命令只有 `find`、`findOne`、`countDocuments`、`count`、`distinct`、`aggregate`。
写入类操作（`insert*`、`update*`、`replace*`、`delete*`、`remove`、`drop`、`createIndex` 等）
在**解析阶段**就被拒绝，不会到达数据库；`aggregate` 中的 `$out`、`$merge` 同样拦截——
这两个阶段会把结果写回集合，本质是写操作。

**鉴权按库判定**，object 形如 `ds:<数据源ID>:<库>:<集合>`。而授权粒度是数据源：
审批通过后该数据源下任意库、任意集合都可查，因此不需要为每个集合单独申请。

**类型采用白名单而不是黑名单。** MongoDB 的命令会随版本增加，黑名单漏掉一个就是一次写权限泄漏。

### 申请的两道校验

提交申请时后端会依次校验，任何一条不满足都拒绝：

1. 数据源已开启 `apply_enabled`
2. 申请天数在 `1 ~ max_apply_days` 之间

**申请时不需要选库**：申请粒度就是数据源本身。审批通过即拥有该数据源下
所有库、所有表的查询权限，落库 scope 固定为 `*`，生成的策略是 `ds:<id>:*:*`
（与 `dba` / `superadmin` 的内置策略 `ds:*:*:*` 同构，只是数据源被钉死）。

不再逐库申请的理由：库里有什么表由数据库决定，用户填的库名可能拼错，
而拼错的表现是「审批通过后换个库就 403」——双方都看不出原因；
逐库申请还会让查两个库的人多跑一遍审批，而它给不出任何更强的安全保证。

`datasource.apply_scopes` 列已废弃（保留历史值，读取侧忽略）。
改口径之前审批的库级授权（`<库>:*`）仍然兼容，鉴权侧不需要区分；
迁移 `0008` 会把当前生效的授权统一提升为 `*`（已撤销与已过期的不动，
历史申请单的审批留痕也不改）。

因为申请粒度是整个数据源，`days` 决定的有效期要按实际需要批——早期版本里
审批只给 7 天，导致授权很快全部过期，表现为「数据源管理里有数据、查询页却为空」，
排查时容易误判成权限失效。

**审批人不能审批自己的申请**，前后端都有拦截。单人 DBA 团队需要另一个 DBA 或 superadmin 来批。

### 授权什么时候失效

授权记录带 `expires_at`，但 Casbin 的策略在**内存里**。早期只在启动和「审批通过」两个
时刻重建策略，于是：

- 一条 7 天的授权，过期后**依然可用**，直到下次重启或有人审批 —— 这是真实的越权窗口
- 吊销更是完全没有入口：`GrantStore.Revoke` 写了，但没有 HTTP 路由

现在两条路径都补上了：

| 场景 | 触发方式 | 生效延迟 |
|---|---|---|
| 到期 | 后台定时重建策略（`AUTHZ_REFRESH_SEC`，默认 60 秒） | ≤ 1 分钟 |
| 立即收回 | 「授权管理」页点「收回」→ `POST /grants/:id/revoke` | 立即（同步重建策略） |

定时重建走的是同一条 `syncAuthz`：按 `grant_record` 里
`revoked_at IS NULL AND expires_at > now()` 的记录全量重建，所以过期和吊销都会被清掉。

注意 `SyncGrants` 会先清空 p 段再重建，内置的 `dba` / `superadmin` 策略不在数据库里，
会被一起清掉。所以凡调用 `syncAuthz` 之后都必须补一次 `reAddBuiltinPolicies`，
否则刷新一次策略，DBA 自己就查不了任何数据了。

### 可申请配置示例

管理员在数据源管理页配置：

```json
{
  "apply_enabled": true,
  "max_apply_days": 14
}
```

**没有范围字段**：开放申请即代表审批通过后拥有该数据源下所有库表。
（旧版字段 `apply_scopes` 已废弃，仍可传入但会被忽略；存量数据只作为历史对照保留。）

查询请求体示例：

```json
{
  "datasource_id": 1,
  "database": "public",
  "tables": ["orders"],
  "sql": "SELECT id, phone FROM orders",
  "row_limit": 100
}
```

`tables` 字段是**选填**的，只写入审计明细便于事后追溯，不参与鉴权。鉴权粒度是
「数据源 + 库」（Casbin object 为 `ds:<id>:<库>:*`）：只要对该库有 read 权限，
库下所有表都可以查。表清单不能作为权限依据——SQL 实际访问哪些表由数据库决定，
不由请求体决定，按请求体里的表名鉴权等于允许用户少报一张表绕过。

## 数据更新工单

普通用户提交一条变更语句，DBA / 超管审批，**通过即自动执行**，执行结果记录在工单上。

界面上分三页（都在侧边栏「数据变更」下）：**提交工单**（`/changes/new`）填写并提交；
**我的工单**（`/changes/mine`）看自己提的工单与执行结果，未执行的可以撤销；
**工单审批**（`/changes/review`，仅 DBA / 超管）看全部工单，审批通过即执行、失败后继续执行、整单回滚。

| 约束 | 说明 |
|---|---|
| 语句数量 | 一张工单可含多条语句（SQL 用分号分隔，上限 20 条），按书写顺序执行、一次审批、一次回滚。MongoDB 一条命令；Redis 一段命令清单（一行一条，逐条执行） |
| 执行顺序 | 遇错即停并**自动回滚**：某一条失败则后面的不执行，此前已生效的语句由平台当场逆序回滚，工单落 `rolled_back`，修正后重新提交。自动回滚中途停止（见下文「回滚」）时工单落 `partial_failed`，由 DBA 核实后再次整单回滚 |
| 允许的语句 | SQL DML：`UPDATE` / `DELETE`（含 MySQL 的 `LIMIT`）/ `INSERT`（含 `INSERT ... SELECT`），以及多表更新 / 多表删除：MySQL 的 `UPDATE t1 JOIN t2 ON ... SET t1.a = ..., t2.b = ...`、`DELETE t1, t2 FROM t1 JOIN t2 ON ...`、`DELETE FROM t1, t2 USING ...`；PostgreSQL 的 `UPDATE t SET ... FROM u WHERE ...`、`DELETE FROM t USING u WHERE ...`（多表语句里 JOIN / FROM / USING 只能是具名表 + `ON` 条件，被改的每张表各拍一份快照、各算一次可回滚上限；PostgreSQL 的 `UPDATE ... FROM` 清单只认逗号分隔的具名表，写 `JOIN ... ON` 会被拒，请改成 `FROM a, b WHERE ...`；多表删除的回滚按书写顺序的**逆序**重插，有外键时请把子表写在父表前面）。`DELETE ... LIMIT n`（仅 MySQL）必须带只按主键列排序的 `ORDER BY`，不支持 `OFFSET`（否则删哪 n 行由数据库或并列取值决定，快照不保证就是被删的那几行）。MongoDB：`insertOne` / `insertMany` / `updateOne` / `updateMany` / `replaceOne` / `deleteOne` / `deleteMany` / `drop`，以及新增类结构变更 `createIndex`（只认两种写法：键与选项同层的一个文档，或「键定义、选项」两个参数；第三个参数 `commitQuorum` 不支持。**必须显式写 `name`**，且**要索引的字段名不能与选项名相同**（给 `name` / `unique` 这类字段建索引分不清是键还是选项，会提示改由 DBA 直接建）；回滚 `dropIndex(名字)`。索引选项只支持 `name` / `unique` / `sparse` / `hidden` / `expireAfterSeconds` / `partialFilterExpression`；执行前集合里已有同名索引时执行侧会改名为 `<名字>_dwrollback`，工单上会带告警，回滚删的正是**执行时实际建成的**那个名字）。Redis：`SET` / `HSET` / `DEL` / `LPUSH` / `ZADD` / `INCR` 等白名单命令（见 `internal/redisq/write.go`）。SQL 结构变更只放开「新增」类：`ALTER TABLE 表 ADD [COLUMN] 列名 类型 [, ADD …]`（含 MySQL 的 `ADD COLUMN (a INT, b INT)` 括号写法）、MySQL 的 `ADD [UNIQUE|FULLTEXT|SPATIAL] INDEX|KEY 索引名 (列…)`（回滚 `DROP INDEX 索引名`）与 `ADD [CONSTRAINT 名] PRIMARY KEY (列…)`（回滚 `DROP PRIMARY KEY`）、PostgreSQL 的 `ADD CONSTRAINT 名 PRIMARY KEY|UNIQUE (列…)`（回滚 `DROP CONSTRAINT 名`）、`CREATE TABLE 表 (列定义 …)`（回滚 `DROP TABLE 表`）、`CREATE [UNIQUE] INDEX 索引名 ON 表 (列…)`（回滚 MySQL `DROP INDEX 索引名 ON 表` / PostgreSQL `DROP INDEX [CONCURRENTLY] 索引名`）。MySQL 的 `ADD CONSTRAINT 名 UNIQUE [KEY|INDEX] [索引名] (列…)` 回滚按**索引名** `DROP INDEX`；同一条 `ALTER TABLE` 里的多个动作回滚按**逆序**（先删索引再删列）；它们的回滚只看语句本身，不读表结构、不取行快照 |
| 禁止的语句 | **一律是「平台生成不了回滚」的那一类**（提交时就被拒，并说明为什么）：「新增列 / 索引 / 主键 / 唯一约束、建表、建索引」之外的 SQL DDL（删列 / 改列类型 / 改默认值 / 删索引 / 加外键 / CHECK 约束 / 改分区 / `RENAME`、`CREATE VIEW` / `DROP` / `TRUNCATE`，结构无法从语句反推；没写名字的索引 / 主键 / 约束，名字由数据库自动生成、回滚时无法确定删哪个；同一条 `ALTER TABLE` 里重复新增同名列 / 索引 / 约束（MySQL 的列 / 索引 / 约束名不区分大小写，`Idx` 与 `idx` 算重复；PostgreSQL 带引号的名字区分大小写）、索引 / 约束列清单或列定义后面再接别的改动（`ddlScanTail`：列清单后只认选项，`WHERE …` 里可以带括号与函数，但不能再出现 `CHECK` / `EXCLUDE` 等改结构的词）、列级 `REFERENCES` 外键（MySQL 删列会因外键依赖失败）、词中间夹注释（`DR/*x*/OP`）、MySQL 可执行注释 `/*! … */`（数据库会执行、平台当注释）、代码里带分号的多条语句、没闭合的字符串 / 标识符（含在 PostgreSQL 里按 MySQL 规则写的 `'a\'` 反斜杠转义：PostgreSQL 默认不认它，串在那里已经闭合，后面的内容会被当字符串遮掉）；PostgreSQL 的 `ADD PRIMARY KEY` 必须写成 `ADD CONSTRAINT 名 PRIMARY KEY`；带 `IF EXISTS` / `IF NOT EXISTS` 的 `ALTER` / `CREATE TABLE` / `CREATE INDEX`，以及 `CREATE TABLE … LIKE` / `AS SELECT`：目标已存在时前向语句不报错也不生效，回滚却会把原有的表 / 列删掉）、`INSERT ... ON DUPLICATE KEY UPDATE` / `REPLACE INTO`（会删掉 / 改写已存在的行，平台没有这些行的快照）、多表语句里的子查询与 `JOIN ... USING`（改成 `ON`）、没写表名且无法按表结构归属的 `SET` 列、没写明删哪张表的多表 `DELETE`、带 JOIN 的删除里没有主键的表（含只删其中一张）、没带 `ORDER BY`（或不是按主键列排序）的 `DELETE ... LIMIT`、带 `OFFSET` 的 `DELETE ... LIMIT`、没有主键的表上的 `DELETE ... LIMIT`、PostgreSQL `UPDATE ... FROM` 里的多列赋值 `SET (a, b) = (...)`、没有主键且全部列都被改的 `UPDATE`（改完后没有任何列能用来定位原来的行）、没有主键且有两行在未被修改的列上取值完全相同的 `UPDATE`（回滚无法区分它们）、没有主键且某行在未被修改的列上全部为 NULL 的 `UPDATE`（回滚只能按 `IS NULL` 定位，会命中所有这样的行）、PostgreSQL 的 `DELETE ... LIMIT`、带 `RETURNING` 的语句、命中行超过可回滚上限的批量改动（`CHANGE_SNAPSHOT_MAX_ROWS`，默认 50000 行）；MongoDB 的 `aggregate` / `bulkWrite`、空条件的 `updateMany` / `deleteMany`、不带 `_id` 的插入、不带 `name` 的 `createIndex`（名字由服务端生成，回滚删不准）、`createCollection` 与 `dropIndex`（只由平台在回滚里生成）、索引选项 `collation` / `weights` / `storageEngine` / `wildcardProjection` / `bits` / `min` / `max` 等（执行侧重建不了等价索引）、键类型 `2dsphere` / `2d` 与非法取值（只认 `1` / `-1` / `"text"` / `"hashed"`）、同一选项同时写在键定义与选项参数里、`createIndex` 的第三个参数（`commitQuorum` 与老式 callback 一律拒绝，只支持「键定义 + 选项」两个参数或键与选项同层的一个文档）、要索引的字段名与索引选项同名（`{"name": 1}` 这类分不清是建 `name` 字段的索引还是给索引起名 `name`）；Redis 的只读命令、`FLUSHALL` / `CONFIG` / `EVAL`、以及 `MSET` / `SETBIT` / `PFADD` 这类「改哪个 key 说不清或还原不了」的命令 |
| 回滚语句 | **平台自动生成，没有任何人填写**：SQL 按主键（没有主键时按整行所有列值）还原被改动的行、MongoDB 按 `_id` 还原文档、Redis 按 key 重建原值与 TTL。`INSERT` 要等执行后才补上：平台在同一条连接 / 同一个序列位置上**先记下自增起点、再执行**，按受影响行数推区间（多行也一网打尽；MySQL 按 `auto_increment_increment` 算步长，PostgreSQL 读同一条连接上的 `currval`——**不用** `pg_sequences.last_value`，那是全局位置，并发插入会盖住别人的行），生成 `DELETE … WHERE 主键 IN (…)`；主键不是自增列（UUID / 业务主键）时无法推出插了哪些行，子单会带上 `rollback_warning` 说明。MongoDB 要求文档自带 `_id`；建索引的回滚是 `dropIndex(执行时实际用的索引名)`（索引已不存在时按成功处理，重复回滚不会卡住整单）。SQL 的回滚是逐行一条语句，执行时在**一个事务**里分批发送：中途失败整体撤回，可以再次回滚。没有自动回滚的子单（无主键 / 命中行超限 / MongoDB 文档无 `_id`）会把原因随子单落库（`rollback_warning`），审批人与 DBA 据此手写回滚 |
| 数据源类型 | MySQL / PostgreSQL / MongoDB / Redis |
| 谁能提交 | 开发者需对目标库有查询授权；DBA / 超管免授权 |
| 账号权限 | 复用数据源现有账号，**不新增写账号**。提交时探测：账号只有查询权限则直接拒绝并提示 |
| 谁能审批 | 仅 DBA / 超管；**允许审批自己提交的工单**（管理角色免授权，自提单子不必等别人；自审的 `reviewer_id` 与申请人相同，审计可查） |
| 谁能回滚 | 仅 DBA / 超管，不走审批，整张工单仅一次（逆序） |
| 执行超时 | `CHANGE_EXEC_TIMEOUT_SEC`，默认 300 秒（每条语句；它的回滚语句整段共用同一个上限） |
| 可回滚行数 | `CHANGE_SNAPSHOT_MAX_ROWS`，默认 50000：单条语句命中的行超过它就拒绝提交（快照与回滚语句都按行存，上限决定工单的落库大小与回滚耗时）；多表语句按每张被改表各算一次。更大的批量改动请走备份与恢复流程 |

状态流转：`pending → approved → executing → executed → rolled_back`，
执行失败后自动回滚：已生效的全部撤回则落 `rolled_back`，撤了一半停下则落 `partial_failed`；
回滚失败落 `rollback_failed`；审批前可 `rejected` / `canceled`。

几个不显然的设计点：

- **回滚是自动推导出来的**：提交工单时平台按语句解析出「要改哪些行」，把它们的原值整行取出来
  （快照，`change_ticket_item.snapshot`），再用主键拼出撤销语句。所以：
  `UPDATE` → 按主键写回原值；`DELETE` → 按原值 `INSERT`；`INSERT` → 执行后读回生成的主键再 `DELETE`；
  MongoDB 按 `_id` `replaceOne` / `insertOne` / 重建集合、建索引按索引名 `dropIndex`；Redis 按 key 的 `SET` / `HSET` / `RPUSH` 重建 + 恢复 TTL。
  快照与回滚语句按行存，命中行数上限由 `CHANGE_SNAPSHOT_MAX_ROWS` 决定（默认 50000，
  多表语句按每张被改表各算一次，见上表）。超过上限的语句**在提交时就被拒绝**，
  不会生成半截恢复命令。
  快照只在工单留存期间有意义，不是数据备份，也不改变「元数据库不存生产数据副本」的口径。
- **执行是同步的**：审批请求会等到语句执行结束才返回，审批人当场看到结果。
  执行用独立的 ctx，审批人关掉页面不会中断一条正在跑的 DDL。
- **防双执行靠条件更新**：`approved → executing` 是一条 `UPDATE ... WHERE status = 'approved'`，
  并发两次只有一个能成功，不需要锁。
- **进程在执行途中崩溃**：子单停在 `executing`，下次启动时由 `RecoverStuck` 推回 `approved`、父单按子单重算状态，
  DBA 可以在「工单审批」里点「继续执行」。语句是否已经部分生效（MySQL 的 DDL 会隐式提交）
  平台无法分辨，必须由 DBA 判断。
- **执行失败不是 500**：语句已经在目标库跑过，接口返回 200 + 工单的最终状态与目标库报错原文。
  回 500 只会让人以为「没执行」而再点一次。
- **一张工单不是事务**：多条语句逐条执行，第 3 条失败时前 2 条已经生效。
  所以遇失败即停（后面的多半依赖前面的结果），**并由平台自动逆序回滚此前已生效的语句**——
  留一张「改了一半」的工单等人决定，不如当场撤干净；申请人修正后重新提交。
  响应里带 `auto_rollback: true`，自动回滚的结果行也带 `auto_rollback`，与手动整单回滚区分。
  自动回滚只对「确定执行失败」的子单做：占位没确认、状态没记上（`persist_failed`）时子单在表里
  可能仍是 `executing`，回滚会被顺序约束挡住，照旧停下、提示先重置再手动整单回滚。
  逆序是强制的：第 2 条引用了第 1 条建的表，先回滚第 1 条会让第 2 条的回滚报错，
  因此 store 拒绝在后序仍生效时回滚前序。回滚失败可以再点「重试回滚」；
  已回滚过的工单不能续跑，需要的话重新提交。
- **语句跑了、但工单状态没写进去**（元数据库瞬时故障等）：接口仍返回 200，并带
  `persist_failed: true` 与「[结果未记上]」说明，前端用警告弹窗而不是成功提示。
  这时工单表里的状态还是旧的，**请先刷新确认，不要立即重试**——重试会让语句再执行一次。
  执行 / 回滚遇到这种情况会立刻停下并说明原因，后面的语句保持未处理。
  那一条在落定之前显示为「执行中」：审批、继续执行、回滚、撤销都会被拒绝。
  确认没有人在执行它之后，DBA 可以在详情的「执行明细」里对它点「重置为待执行」（会带上
  「可能已经执行过」的提示），再先到目标库核实、决定是否继续执行。
- **回滚语句本身超时**：撤回可能已生效也可能没有，接口带 `rollback_unknown`，工单记为回滚失败。
  请先到目标库核实再决定是否再次回滚——再次回滚会让回滚语句再执行一遍，不幂等的回滚会改坏数据。
- **没连上目标库**：错误文本以「[没有执行]」开头，语句一条都没发出去——先去查数据源配置与库是否存在，
  不用到目标库核实效果。
- **前向语句结果未定、回滚语句跑不通**：执行超时的工单其实没有生效时，回滚语句要撤的东西根本不存在，
  整单回滚会停在它这里，前面的语句也撤不掉。DBA 到目标库核实后可以在「执行明细」里对它点「无需回滚」（必须填写核实说明），
  工单记为已回滚并注明「由 DBA 核实未生效」，前面的工单才能继续回滚。
- **回滚语句不接受任何人工输入**：提交接口的 `rollback_sql` 字段仍可传（兼容旧调用方），但会被忽略。
  平台生成不了回滚的语句在**提交时**就被拒绝，不会出现「执行了却撤不回来」的工单。
  唯一的例外是 `INSERT`：回滚要等执行后读到自增主键，提交时先空着，执行成功后自动补上
  （`rollback_source` 从 `none` 变成 `auto`）。
- **时间字段回滚后与执行前完全一致**（小数秒与时刻都不变）：快照里的时间值按**列是否自带时区**写回——
  `timestamptz` / `timetz` 保留偏移（`'2026-12-01 14:05:52.704264+08:00'`），`timestamp` / `datetime` / `date`
  摘掉偏移（存的是钟面值）。小数秒不截断（`DATETIME(3)` / `timestamptz(6)` 的精度原样还原）。
  两个曾经踩过的坑：按 RFC3339（只到秒）写快照会把微秒吞掉；把 `timestamptz` 的偏移摘掉则会让它按会话时区
  重新解释，回滚后时刻**整体平移**（UTC+8 的机器上偏 8 小时）——数字看着对，数据已经错了。
  注意这只对**修复后提交的工单**生效：更早落库的存量快照里可能已经存着缺微秒的值，回滚这些工单仍需人工核对。
- **看不到别人的工单**：工单详情对非申请人、非 dba / superadmin 返回 404，避免泄露工单内容。
- **语句执行超时 / 被取消**：平台没有拿到目标库的结果，改动可能已经生效（MySQL 的 DDL 会隐式提交）。
  工单记为「结果未定」（状态仍是执行失败，但带 `exec_unknown` 标记），**可以回滚**；整单回滚不会跳过它。
  请先到目标库核实，确认改动已生效且需要撤回时再回滚——没生效的话回滚语句可能改坏原有数据。
- **已审批通过但没有执行**：审批生效时这张工单正被执行 / 回滚，审批会落库，接口返回「已审批通过，但本次没有执行」
  并说明原因。等当前处理完后在列表里点「执行」，**不需要重新提交**。

## 技术栈

| 层 | 选型 |
|---|---|
| 后端 | Go 1.27+ / Gin |
| 元数据库 | PostgreSQL 16 |
| 数据源驱动 | pgx v5（PostgreSQL）、go-sql-driver（MySQL）、go-redis v9、mongo-driver v2 |
| 权限 | Casbin v2 |
| 密码 | bcrypt（`golang.org/x/crypto`）+ golang-jwt v5 |
| 前端 | React 18 + TypeScript + Ant Design 5 + CodeMirror 6 + Vite |

**没有 Trino。** 早期规划里写过「基于 Trino 的跨库跨实例联邦查询」，但代码中没有任何
Trino 依赖或实现，跨库查询目前只能靠用户自己在一条 SQL 里写 `库名.表名`
（同一数据源内）。请不要按 README 找 Trino 相关配置——它不存在。

## 快速开始

### 方式一：Docker（最少配置，适合先跑起来看看）

只需要 Docker 与 Docker Compose，不用装 Go / Node / PostgreSQL。

```bash
# 1. 复制环境变量模板
cp .env.docker.example .env.docker

# 2. 生成 JWT 密钥并填进 .env.docker
openssl rand -base64 48        # 把输出填给 JWT_SECRET
#    同时设置 POSTGRES_PASSWORD（随便一个强密码，别与真实库相同）

# 3. 启动（首次会构建镜像，约 2-5 分钟）
docker compose --env-file .env.docker up -d --build

# 4. 看启动状态，等 backend 变成 healthy
docker compose --env-file .env.docker ps
```

然后访问 **http://localhost:8081**，用演示账号登录：

| 用户名 | 密码 | 角色 |
|---|---|---|
| `admin` | `admin123` | superadmin |
| `dba` | `dba123` | dba |
| `dev` | `dev123` | developer |

> ⚠️ **这三个是公开的演示账号，仅用于本地试用。** 生产部署请按
> [SECURITY.md](SECURITY.md) 的清单改掉密码、启用 TLS，并只给数据源配最小权限账号。
>
> 改过密码后不用担心被冲掉：种子脚本用的是 `ON CONFLICT DO NOTHING`，
> 已有账号不会被覆盖。想在演示环境重来一遍，用 `docker compose down -v` 清库。

常用命令：

```bash
docker compose --env-file .env.docker logs -f backend   # 看后端日志
docker compose --env-file .env.docker down              # 停止（保留数据）
docker compose --env-file .env.docker down -v           # 停止并删库（清空重来）
```

关于 compose 的结构，有三处不是「标准模板」写法，原因写在文件注释里：

- **`seed` 是一次性服务**，不是 `postgres` 的 `initdb` 脚本。因为 `app_user` 表由
  **应用启动时的迁移**创建，数据库初始化阶段表还不存在。所以它等 `backend` 健康后才插账号，
  插完退出；并带约 60 秒的重试窗口，避免撞上迁移尚未提交完成的瞬间。
- **`backend` 的健康检查探测端口可连，而不是打业务接口**。项目目前没有 `/health` 端点，
  打任何现有接口都会因为需要鉴权（401）或方法不对（404）而误判。
  实现上给运行镜像装了 `curl` 探测根路径：**只看能否连上、不看状态码**
  （gin 对 `/` 返回 404，加 `-f` 会让探针永远失败）。选 curl 是因为
  `/dev/tcp` 在 alpine 的 busybox sh 里不支持、`/proc/1` 恒存在等于没检查、
  `nc -z` 各版本兼容性不一。
- **nginx 用变量形式的 `proxy_pass` + Docker 内置 `resolver`**，不是 `upstream` 块。
  `upstream` 会在 nginx 启动时解析一次 DNS，backend 未就绪时 nginx 会直接退出，
  且容器重建换 IP 后不会更新。

默认端口：前端 `8081`、后端 `8080`、PostgreSQL `5432`。本机已被占用时改 `.env.docker` 里的
`FRONTEND_PORT` / `BACKEND_PORT` / `POSTGRES_PORT`。

### 方式二：本地源码运行

#### 前置要求

- Go 1.27 或更高版本（`go.mod` 声明为 `go 1.27.4`；[下载](https://go.dev/dl/)，选 `.msi` 安装包）
- PostgreSQL 16
- Redis 7

#### 配置

```bash
# 1. 复制环境变量模板
cp .env.example .env.local

# 2. 编辑 .env.local，填入你的数据库连接信息
#    DATABASE_URL            应用运行库
#    TEST_DATABASE_URL       测试专用库（测试会建表删表，不能与 DATABASE_URL 相同）
#    TEST_REDIS_ADDR         格式 host:port/db，请使用独立 db

# 3. 加载环境变量（仅运行测试时需要；启动服务会自动读取 .env.local）
source .env.local

# 4. 准备测试库
createdb -h HOST -U USER datawarden_test
```

> **消息通知不需要在 env 里配**：登录后由超级管理员在「系统管理 → 消息通知」里
> 填钉钉机器人地址，保存即生效。`.env.example` 里的 `DINGTALK_*` 只在
> 「库里还没有配置」时被导入一次，属于从旧版本升级的兼容路径。

#### 运行后端

服务启动时会自动读取工作目录下的 `.env.local`（其次 `.env`），
因此在 LiteIDE / VS Code 里直接点运行也能拿到配置，无需手动加载。
进程环境中已存在的变量优先级更高，不会被文件覆盖。

```bash
# 启动服务（会自动执行数据库迁移）
go run ./cmd/server

# 运行全部测试
go test ./...

# 只跑不需要外部依赖的测试（跳过 PG / Redis 集成测试）
go test ./... -short
```

服务启动后默认监听 `:8080`。

#### 运行前端

```bash
cd web
npm install
npm run dev
```

访问 http://localhost:5173 。Vite 已配置 `/api` 代理到 `localhost:8080`，无需处理跨域。

首次访问需要先有一个账号登录。**应用本身不创建任何账号**（见「有意不做的事」），
两个办法任选其一：

**A. 用迁移 + 手工插账号**（推荐，表结构以迁移为唯一来源）

```bash
# 1. 建库（迁移不建库）
createdb -h <host> -U <user> datawarden

# 2. 启动服务，自动执行 internal/db/migrations 下的全部迁移建表
DATABASE_URL='postgres://...' JWT_SECRET='...' go run ./cmd/server

# 3. 另开终端插入首个 superadmin（bcrypt 哈希自行生成）
psql -h <host> -U <user> -d datawarden -c "
INSERT INTO app_user (username, email, password_hash, role, status)
VALUES ('admin', 'admin@example.com', '<bcrypt-hash>', 'superadmin', 'active');"
```

**B. 用 `scripts/init.sql`**（需要**超级用户**权限）

```bash
psql -h <host> -p 5432 -U <superuser> -f scripts/init.sql
```

该脚本会一次性建库、建表，并插入 3 个初始账号（`admin`/`admin123` 等，
与 Docker 演示账号相同），整体幂等可重复执行——**注意重跑会重置这些账号的密码**。
它适合「从零准备一台实例」，不适合在已有数据的库上跑。

拿到 superadmin 后，后续账号都可以在「用户管理」页面创建，不需要再碰 SQL。

#### 常用流程

1. **准备超级管理员**：按上节插入第一个 `superadmin` 账号（或用 `scripts/init.sql`）
2. **管理员建组与账号**：用户管理 → 新建用户，选择角色与所属组；初始密码只展示一次
3. **DBA 配置数据源**：数据源管理 → 新增，勾选「开放申请」，设置最长天数
4. **开发者申请**：申请授权 → 选择数据源 → 填申请天数与理由 → 提交（不用选库）
5. **DBA 审批**：授权审批 → 通过（可填意见）→ 授权立即生效，无需重启
6. **开发者查询**：数据查询 → 选数据源与库 → 执行（库下所有表都可查，无需选表）

> 审批天数决定授权有效期，到期后靠 `AUTHZ_REFRESH_SEC`（默认 60 秒）内的定时重建回收。

生产构建：

```bash
cd web && npm run build   # 产物在 web/dist
```

#### 冒烟验证

```bash
# 1. 未带令牌应返回 401
curl -s -o /dev/null -w "%{http_code}\n" http://localhost:8080/api/v1/datasources

# 2. 登录换令牌
TOKEN=$(curl -s -X POST http://localhost:8080/api/v1/login \
  -H "Content-Type: application/json" \
  -d '{"username":"dba1","password":"<你的密码>"}' | jq -r .token)

# 3. 查看数据源
curl -s http://localhost:8080/api/v1/datasources -H "Authorization: Bearer $TOKEN"
```


## 文档

设计文档与实现计划属于内部资料，不随代码公开。

可公开的说明以本 README、`CONTRIBUTING.md`（贡献流程）、`SECURITY.md`（安全策略与
部署检查清单）为准。日后若需要独立的使用手册，会在仓库内新建目录承载。

部署相关文件一览：

| 文件 | 作用 |
|---|---|
| `docker-compose.yml` | 本地试用环境：PostgreSQL + 后端 + 前端 + 一次性种子 |
| `Dockerfile` | 后端镜像（多阶段，`CGO_ENABLED=0` 静态二进制，非 root 运行） |
| `web/Dockerfile` | 前端镜像（node 构建 → nginx 托管） |
| `docker/nginx.conf` | SPA history 回退 + `/api` 反向代理 |
| `docker/seed-users.sql` | 演示账号，**只插账号不建库**（与 `scripts/init.sql` 分工不同） |
| `.env.docker.example` | 试用环境的变量模板，复制成 `.env.docker` 后填写 |

> `.env.docker` 已被 `.gitignore` 忽略（`.env.*` 通配），不会被提交。

CI 会在 Docker 相关文件变更时构建两个镜像并起容器跑冒烟（验证健康检查、seed、nginx 反代、SPA 回退、
安全头）。纯文档或纯 Go 业务代码的提交不跑这一项，避免每次白等几分钟。
冒烟脚本见 `.github/workflows/ci.yml` 的 `docker` job。

## 安全须知

本项目会连接生产数据库，部署前请务必了解以下约束：

**当前已生效：**

- **数据源密码明文存储**，平台元数据库必须做访问控制与网络隔离，备份文件需加密（见上文「数据源凭据」）
- **Redis 查询绝不使用 `KEYS` 命令**，只允许 `SCAN` 游标；这条约束由自动化测试护栏保证
- **不要用生产库做测试库**，测试会执行建表和删表
- **账号管理只对 superadmin 开放**，dba 可通过改数据源与审批间接获得很多能力，不能再给它改账号的权限

- **数据更新工单会用数据源账号在生产库执行写语句**：登记数据源时填的账号若具备写权限，
  它既能用于查询也能用于工单执行。给一个数据源配写权限账号前，请确认接受「持有该数据源授权的开发者
  可以对该库提工单」这一前提（审批是唯一闸门）。**工单允许审批自己提交的单子**——
  DBA / 超管本身免授权，自提单子不必等别人，因此单人运维时这道闸门只是留痕、不是双人复核；
  需要双人复核的场景请约定「自提的工单由另一名管理角色审批」，并定期查
  `change_ticket` 里 `reviewer_id = user_id` 的记录。回滚依赖工单上保存的前置状态快照
  （单条语句命中行的原值，SQL 上限由 `CHANGE_SNAPSHOT_MAX_ROWS` 配置、默认 50000 行，
  MongoDB 文档 / Redis 元素仍为 1000，回滚后即无保留价值）

**尚未实现（当前代码中不存在，部署时不必准备）：**

- 规划中的**行镜像**未实现：当前回滚是「单条语句命中行的前置快照 + 按主键还原」，
  不是整库镜像；DDL 只覆盖「新增」类（加列 / 加索引 / 加主键与唯一约束，回滚 `DROP COLUMN` / `DROP INDEX` / `DROP CONSTRAINT`；建表回滚 `DROP TABLE`；`CREATE INDEX` 回滚 `DROP INDEX`）这些能从语句本身推出回滚的形态，其余 DDL 在提交时就被拒
- **MCP 服务**（见「阶段四」）已实现，凭证是个人访问令牌；它不绕过任何现有闸门，
  写能力只到「提工单」。用 `MCP_ENABLED=false` 关掉即完全不生效。
  消息通知同样只往外推消息、不改任何权限与状态机

### 账号删除是逻辑删除

删除用户**不会**物理删除数据库行，只把 `status` 置为 `deleted`，
并把用户名改写为 `<原名>#deleted#<id>`：

- 历史授权（`grant_record`）、审批单（`grant_request`）、审计日志（`audit_log`）
  全部保留，且只按 `user_id` / `actor_id` 关联。用户名复用不会让历史记录认错人
- 用户名被释放，可以立即分配给新账号
- 查看被删除的账号：`SELECT * FROM v_deleted_user;`（视图会还原出原名）
- **不要**用 `DELETE FROM app_user` 清理账号——那会因外键失败，
  或者在有级联的库上连带删掉审计口径
- 已删除账号的授权同时从 `ActiveGrants`（策略重建来源）与 `ListActive`
  （授权管理页）里排除，所以「人删了、权限也真的没了」

### 停用与删除不是即时踢出

停用或删除只修改 `status`，随后立即重建 Casbin 策略
（操作即时刷新 + `AUTHZ_REFRESH_SEC` 定时刷新两条路径），
所以**数据查询**会立刻 403。

但已签发的 JWT 在 12 小时有效期内仍能通过鉴权中间件
（中间件只验签，不查库），期间仍可访问不依赖 Casbin 的接口。
需要即时踢出，目前只能等令牌过期；引入令牌版本号或黑名单是后续独立需求。

### 账号管理只对超级管理员开放

`/api/v1/users` 与 `/api/v1/groups` 全部路由都挂 `requireSuperAdminMiddleware`，
`dba` 访问一律 403。原因：dba 已能改数据源与审批，若再给账号管理，
dba 可以把自己提成 superadmin，角色分级就形同虚设。

账号管理不走 Casbin 而直接判角色——Casbin 的策略主体来自 `app_user.role`，
用它来判断「谁有权改 `app_user`」会形成循环依赖：策略重建一旦出错，
连修账号的入口都会一起消失。

### 组不承载数据权限

组是纯归类的组织单元（类似部门），**不生成任何 Casbin 策略**。
用户能查什么，只取决于它自己的 `grant_record`。要改成「按组授权」，
必须同时改 `querysvc` 的鉴权与 `SyncGrants` 的策略重建，否则会出现
「界面上看起来有权、实际查不了」的分裂。

## 数据库迁移

迁移脚本在 `internal/db/migrations/`，**编号全局递增，只增不改**。
`db.Migrate` 没有版本表，靠脚本自身幂等来保证可重复执行，
所以新写的迁移必须写成 `IF NOT EXISTS` / `ADD COLUMN IF NOT EXISTS` 风格。

当前共 23 个迁移，新增前先 `ls internal/db/migrations` 确认编号没被占用
（`0003` 曾被复用过一次，是踩过的坑）：

| 编号 | 内容 |
|---|---|
| `0001` | 初始表结构 |
| `0002` | 可申请配置 |
| `0003` | 数据源凭据 |
| `0004` | 明文密码列 |
| `0005` | 数据源认证库 |
| `0006` | 数据源高级连接参数 |
| `0007` | 库级授权范围（`apply_scopes` 随后废弃） |
| `0008` | 授权范围提升为整数据源 |
| `0009` | 用户组与账号状态 |
| `0010` | 授权级别的导出权限 |
| `0011` | 数据更新工单 |
| `0012` | 工单按批拆分（父单 + 子单） |
| `0013` | 工单执行结果未定标记 |
| `0014` | 工单前置快照 |
| `0015` | 工单父单化 |
| `0016` | 子单回滚告警 |
| `0017` | 工单变更说明 |
| `0018` | 清理管理角色自己提交的存量授权申请（置为 `canceled`） |
| `0019` | 通知配置表 `notify_settings`（单行：开关 / 钉钉凭据 / 对外地址） |
| `0020` | 通知配置的「已初始化」标记（`seeded_at`，避免 env 配置被复活） |
| `0021` | 审计表补齐可查字段（`object_type` / `object_id` / `actor_role` / `subject` / `summary`） |
| `0022` | 移除 `audit_log` 的防篡改触发器（完整性边界改由库账号权限承担） |
| `0023` | 个人访问令牌表 `access_token`（个人访问令牌 / MCP 用） |

写新迁移时沿用既有写法：脚本必须**幂等**（`IF NOT EXISTS` / `ADD COLUMN IF NOT EXISTS`），
因为 `db.Migrate` 没有版本表，每次启动都会把历史脚本重跑一遍。

## 对外集成

阶段三（消息通知）与阶段四（MCP）均已交付。两者都是**对外集成**，
不改动现有的权限模型与工单状态机。下面的边界在动手前就要守住，
否则会把「可审计」变成「说不清」。

### 阶段三：申请与工单的消息通知（已实现）

**已解决的事**：授权申请、变更工单的待办过去只存在于列表里，DBA 不主动刷页面就看不到。
现在关键事件会推一条钉钉群消息，带一个可点击的详情链接。

**事件清单**（全部发往同一个群；平台没有「按数据源分配负责人」的概念，
硬造一张收件人表等于引入一套没人维护的身份映射）：

| 事件 | 触发点 |
|---|---|
| `grant.submit` / `grant.approve` / `grant.reject` | `GrantRequestHandler` 的 Create / Approve / Reject |
| `change.submit` / `change.approve` / `change.reject` | `ChangeTicketHandler` 的 Create / Approve / Reject |
| `change.approve_deferred` | 审批已生效但**本次没有执行**（工单被占用 / 状态刚被改动 / 占位失败），`deferredTicket` |
| `change.executed` / `partial_failed` / `failed` / `rolled_back` / `rollback_failed` | `runTicket` 落定父单结果后 |

**接法与边界**：

- 落位 `internal/notify/`：对外只有 `Event` / `Notifier` / `Multi` / `Async` / `New` / `Link`，
  钉钉的加签与 markdown 拼装封在包内。**业务代码不 import 具体渠道**，
  `querysvc` / `changesvc` 零改动，事件在 `httpapi` 的 handler 里发。
- **异步、失败不阻断业务**：`New` 恒把渠道包成 `Async`，投递到容量 256 的队列就返回；
  队列满时丢弃并返回 `ErrQueueFull`（调用方记日志与审计），**绝不阻塞请求**。
  发送失败只记日志——审批不能因为机器人挂了而变慢或失败。
- **每次投递都写 `notify.send` 审计**（成功 `ok:true`，失败 `ok:false` + `error`），
  object 对齐到 `datasource:<id>`，与同链路的业务审计能串起来查。
- **消息体内容收敛**：只有单据号、数据源名、目标库、条数、状态、受影响行数与链接。
  SQL 正文、变更说明、驳回理由、申请人姓名一律不进群消息——群消息会被转发截图，
  平台管不到；需要细节的人点链接回平台（那里每次查看都有审计）。
- **配置在页面上维护**：「系统管理 → 消息通知」（`/settings/notify`），**仅超级管理员**。
  能改 webhook 的人等于能决定「待办消息发给谁」，这是「审批必须被看见」的一部分，
  所以不给 dba。保存后**立即生效**（`notify.Hub` 热替换），不需要重启。
- **凭据以明文存 `notify_settings` 表**（与 `datasource.password` 同一口径）：
  平台要拿原值去签名，应用层加密挡不住拿到整机权限的人。保护责任落在
  「元数据库访问控制 + 备份加密」上——**`notify_settings` 的 SELECT 权限要单独收紧**。
  接口**永不回显**凭据，只回 `has_webhook` / `has_secret`；输入框留空表示「不修改」，
  真要清空走独立的「清空凭据」动作。
- **配置变更写审计**：`notify.config`（改了哪些项、凭据「有 / 无」，**不记值**）、
  `notify.test`（测试消息是否成功）。谁把机器人换成了哪个群，事后能查。
- **升级路径**：从 env 迁移过来的部署，启动时若库里配置还是空的，会把
  `DINGTALK_WEBHOOK` / `DINGTALK_SECRET` / `NOTIFY_BASE_URL` 导入一次，
  不会静默丢通知。判断依据是库里的值——管理员在页面上清空后，重启不会被 env 复活。
- 地址做 http(s) 校验，填错时保存即报错（而不是「保存成功、发送时 310000」）；
  钉钉连接错误会把 URL 里的 `access_token` 打码后再记日志。
- **链接可回放**：`/changes/review?ticket=<id>`、`/changes/mine?ticket=<id>`、
  `/review?request=<id>`，前端按 query 自动打开详情（参数用过即从地址栏去掉）。

### 阶段四：MCP 服务（已实现）

**要解决的事**：让 AI 客户端（Claude Desktop / IDE 里的 Agent / 自研脚本）能在**持有人本人的
授权范围内**查生产库、提变更工单——把「人手动点查询页」换成「人让 AI 帮忙查，但每一笔仍留痕、
写操作仍走审批」。

**接入方式**：`POST /api/v1/mcp`，MCP Streamable HTTP（无状态）。凭证是**个人访问令牌**——
在「系统管理 → 访问令牌」里创建（需输入当前密码，明文只显示一次）。

```json
{
  "mcpServers": {
    "datawarden": {
      "type": "http",
      "url": "https://datawarden.example.com/api/v1/mcp",
      "headers": { "Authorization": "Bearer dw_xxxxxxxx_yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy" }
    }
  }
}
```

**暴露的工具**（工具面越窄越安全）：

| 工具 | 语义 | 对应的现有能力 |
|---|---|---|
| `list_datasources` | 列出「当前令牌持有人」有授权的数据源（不含 host / 端口 / 账号） | `GET /grants/mine` |
| `list_databases` / `list_tables` / `describe_table` | 库、表、字段名，已按授权裁剪 | `/datasources/:id/{databases,tables,columns}` 同一批私有方法 |
| `query_sql` / `query_mongo` / `query_redis` | 只读查询，按数据源类型分开 | `querysvc` 只读通道 |
| `submit_change_ticket` | 提交变更工单（1..20 条），**不执行** | 共享的 `createTicket` 编排 |

为什么查询要按类型拆三个：SQL 的 `sql`、Mongo 的 `collection+filter`、Redis 的 `key|pattern`
放在同一个工具里只能做成 union 参数，模型填错参数的概率明显上升。

**硬约束（实现时逐条落地，不是口号）：**

- **鉴权沿用人本人**：令牌只代表持有人，权限判决走的是与网页**完全同一条代码**
  （`querysvc.ExecuteSQL` / `createTicket`），没有「MCP 专用」的放行分支。
  也没有任何平台级令牌。
- **只读通道约束一条不少**：白名单语句、强制限行、超时、脱敏、审计。
  MCP 只是协议层，**不是新的执行路径**。
- **写能力只到「提工单」**：MCP 不提供审批 / 执行 / 回滚。审批闸门不动。
- **审计区分来源**：查询与建单的审计 detail 里带 `source: "mcp"`；另外每次工具调用
  单独记一条 `mcp.call`（含失败与耗时），否则「这个令牌被用来干什么了」查不到。
- **返回体收敛**：不返回 host / 端口 / 账号；行数上限 `MCP_MAX_ROWS`（默认 200）；
  目标库的原生报错会去掉库名、表名、主机端口，只保留错误码与 `near ...` 提示——
  模型需要后者才能自己改语法。
- **会话无状态**：`Stateless: true`，不维护会话、不需要会话存储，多实例部署也没有粘滞问题。

**个人访问令牌**（`access_token` 表，迁移 0023）：

- 只存 SHA-256 哈希，明文仅在创建响应里出现一次；有效期 1..365 天，每人最多 10 个未撤销。
- **撤销、停用账号、删除账号都即时生效**（每次调用查一次库），不像 JWT 要等 12 小时过期。
- 创建需要当前密码：令牌是长期凭证，只凭会话就能签发等于「谁短暂拿到过会话，谁就能留后门」。
- 超管在「访问令牌」页能看到全平台列表（只读），用于排查。

**已知限制**：结果脱敏规则按**列名关键字**匹配（`phone` / `email` / `id_card` / `bank`…），
`SELECT phone AS p` 这类别名不会被脱敏。MCP 会把结果交给第三方模型，因此对敏感表应从
**目标库账号权限**层面限制，不要只依赖平台脱敏（见 `SECURITY.md`）。

## 贡献

提交前请确认（唯一权威来源是 `CONTRIBUTING.md`，冲突以它为准）：

1. 没有把 `.env.local` 或任何含真实凭据的文件加入暂存区
2. `go build ./...`、`go vet ./...`、`go test ./...` 通过；改动前端时
   `cd web && npm run lint && npm run build` 也通过
3. 新增的敏感配置项同步更新 `.env.example`（只写占位符）
4. 触及鉴权时：`syncAuthz` 后补了 `reAddBuiltinPolicies`，权限判定在
   `querysvc` / handler 而非 `adapter`
5. 新增逻辑带了测试；Redis 测试 key 带 `dwtest:` 前缀
6. **没有整体 `gofmt -w`**——仓库文件是 CRLF，整体格式化会产生全文件 diff
7. 每完成一项任务立即 `git commit`，但**不自动 push**

## 许可证

本项目基于 [Apache License 2.0](LICENSE) 发布，Copyright 2026 WangChengJin。

简要说明（不构成法律意见，以 `LICENSE` 全文为准）：

|  | 内容 |
|---|---|
| ✅ 可以 | 商业使用、修改、分发、私人使用、专利使用 |
| 📌 必须 | 保留版权与许可证声明、标注你修改过的文件、随分发附带一份 `LICENSE` |
| ❌ 不可 | 使用本项目名称或作者名义为你的衍生品背书 |
| ⚠️ 无担保 | 作者不对使用后果承担任何责任。**本项目会连接并可能修改生产数据库，部署前请自行评估风险。** |

Apache-2.0 含专利授权条款，但**不含商标授权**。
若你的分发中包含第三方代码，其许可证与 `NOTICE` 文件需一并保留（见 `CONTRIBUTING.md`）。

# 贡献指南

## 提交前自查

**凭据安全是第一优先级。** 提交前务必确认：

```bash
# 查看将要提交的内容，逐行确认没有真实密码、IP、密钥
git diff --staged

# 确认敏感文件被忽略（有输出说明已忽略）
git check-ignore -v .env.local
```

**绝不能提交的内容**：

- `.env.local` 或任何含真实连接串的文件
- 生产数据库的 host、用户名、密码
- JWT 密钥、加密密钥、证书私钥
- 内网 IP 地址、内部域名

如果误提交了凭据，**仅删除文件是不够的**——git 历史里仍然存在。必须：

1. 立即轮换该凭据（改密码 / 重新签发密钥）
2. 用 `git filter-repo` 或 BFG 清理历史
3. 强制推送后通知所有协作者重新克隆

## 开发流程

### 提交时机（硬性规范）

**每完成一项任务，立即提交一次 git，不需要额外询问。**

这条规则是为了避免三个反复出现的问题：

1. **改动堆积**。一次会话里改完 A 又改 B，最后一起提交，commit message
   只能写成「若干修复」，回溯时无法确定哪一行改动对应哪个问题。
2. **未提交的工作丢失风险**。切分支、`git checkout --`、或者被后续改动
   覆盖时，没有 commit 就等于没有留痕。
3. **无法回滚到已知良好状态**。出问题时想退回「上一版能跑的代码」，
   若中间所有改动都在同一个未提交的工作区里，就没有这个状态。

执行细则：

- **一个任务一个 commit**。一次任务里若包含互不相关的改动（例如顺带修的
  排版问题），拆成多个 commit，各自写清意图，不要混在一起。
- **提交前必须自测通过**。至少保证：`go build ./...`、`go test ./...`、
  前端 `npm run lint` 与 `npm run build`（有前端改动时）全部通过。
  未通过不得提交，也不得用 `--no-verify` 跳过检查。
- **提交前确认没有凭据**。见上方「提交前自查」，这一步不能省。
- **提交信息写「为什么」**。代码本身说明了改了什么，message 要补充
  改动的原因、被替换的旧方案的问题、以及已知的取舍。
- **未跟踪文件要逐个确认**。`git add -A` 之前先看 `git status`，
  避免把本地账号记录、临时脚本、诊断程序一并提交。
- **禁止自动 push**。本地提交是留痕，推送到远程是对外动作，
  由人决定时机。

### 分支

- `main` 保持可运行
- 功能开发用 `feat/<简述>`，修复用 `fix/<简述>`

### 外部贡献者的流程（fork + PR）

**你没有仓库写权限也可以贡献，而且不需要申请。** 标准流程：

```bash
# 1. fork 后在你自己账号下克隆
git clone https://github.com/<你的用户名>/DataWarden.git
cd DataWarden

# 2. 加一个上游远端，方便同步
git remote add upstream https://github.com/WangChengJin666/DataWarden.git

# 3. 从 main 开分支（不要在你的 main 上直接改）
git fetch upstream
git checkout -b feat/your-change upstream/main

# 4. 改代码、跑测试、提交（规范见上）
go build ./... && go vet ./... && go test -p 1 ./...

# 5. 推到你的 fork
git push -u origin feat/your-change
```

然后在 GitHub 上向 `main` 发起 Pull Request，PR 描述会带出模板，逐项填完自查清单。

**关于 `main` 分支保护**：`main` 禁止直接推送、禁止强推、禁止删除，
所有改动必须经过 PR 且 CI 通过才能合并。这条对**所有人**生效，
包括长期维护者——写权限只意味着「能合并 PR」，不意味着「能往 main 推」。

**关于 review**：维护者会看你的 PR。可能要求改几轮，也可能因为不符合项目定位
（例如放宽了某个安全闸门）而拒绝。拒绝时会给理由。

**关于合并方式**：默认 squash merge 到 `main`，你的 commit 记录会保留在 PR 里。
合并后请删掉自己的分支。

### 新增依赖的许可证要求

本项目以 Apache-2.0 发布。引入第三方依赖时：

1. **必须与 Apache-2.0 兼容**。判断方向取决于「谁并入谁」：
   - Apache-2.0 代码**并入 GPLv3 / AGPLv3 / LGPLv3** 项目：允许（Apache-2.0 与 v3 系兼容）。
   - Apache-2.0 项目**引入** GPL / AGPL 代码：**不允许**。这是实际约束所在——
     一旦引入，本项目就不能再以 Apache-2.0 分发。
   - 与 **GPLv2**（不含 "or later"）不兼容，这是 Apache-2.0 的专利条款与 GPLv2 冲突所致。
   - **SSPL** 不是 OSI 认可的开源许可证，无论版本一律拒绝。
   - MIT / BSD-2/3-Clause / ISC / MPL-2.0 通常可以（MPL-2.0 是文件级 copyleft，
     允许与 Apache-2.0 共存，但被 MPL 覆盖的文件本身要保留 MPL）。
   拿不准时，宁可选一个 MIT 的替代库，也不要引入 GPL 系依赖。
2. **若依赖自带 `NOTICE` 文件**，必须在仓库对应的 NOTICE 里保留其归属声明
   （Apache-2.0 第 4(d) 条要求）。目前仓库没有 NOTICE，出现第一个时再建。
3. **不要为了「少写几行代码」引入重依赖**。这个项目连的是生产数据库，
   每个依赖都是供应链风险面——能被用上的依赖越少越好。
4. `go.mod` / `package.json` 的改动要和 `go.sum` / `package-lock.json` 一起提交。

### 提交信息

采用 Conventional Commits 格式：

```
<type>: <简述>

type 取值：
  feat      新功能
  fix       修复
  docs      文档
  refactor  重构
  test      测试
  chore     杂项（依赖升级、构建配置）
```

示例：

```
feat: add redis scan query with prefix guard
fix: prevent casbin ClearPolicy from wiping role bindings
docs: clarify row snapshot encryption strategy
```

### 代码规范

- 遵循 `gofmt`，提交前跑 `go fmt ./...`
- 通过 `go vet ./...`
- 新增逻辑必须有对应测试
- 注释用中文，公开函数必须有注释说明用途

### 测试要求

| 类型 | 要求 |
|---|---|
| 单元测试 | 必须写，不依赖外部服务 |
| 集成测试 | 用 `TEST_DATABASE_URL` / `TEST_REDIS_ADDR`，未配置时 `t.Skip` |
| 安全护栏 | 涉及敏感操作的改动必须补护栏测试 |

**Redis 测试硬约束**：所有测试 key 必须带 `dwtest:` 前缀，清理只能删这个前缀。这保证测试不会误删共享 Redis 上的真实数据。

## 安全红线

以下改动需要额外审查：

- 任何涉及 SQL 拼接的代码 → 必须用参数化查询
- 任何新增的 Redis 命令调用 → 禁止 `KEYS`、`FLUSHALL`、`FLUSHDB`
- 任何涉及权限判定的代码 → 权限判断必须在 `querysvc` 层，不能在 adapter 层
- 任何写入审计日志的代码 → 审计表**没有**数据库触发器保护（迁移 `0022` 起移除，
  且不要再加回来）；完整性靠数据库账号权限（业务账号不给 `audit_log` 的
  UPDATE / DELETE / TRUNCATE）与「平台不提供任何删除审计的接口」

## 报告问题

提交 Issue 时请勿包含真实数据库连接信息。用 `<host>` `<user>` 之类占位符替代。

- **Bug** → 用「Bug 报告」模板，填清版本与复现步骤
- **功能建议** → 用「功能建议」模板。提之前请先看 README 里的「有意不做」清单
- **安全漏洞** → **不要开 Issue**，走 [SECURITY.md](SECURITY.md) 的私密报告渠道
- **使用与配置问题** → 到 [Discussions](https://github.com/WangChengJin666/DataWarden/discussions) 提问

行为准则见 [.github/CODE_OF_CONDUCT.md](.github/CODE_OF_CONDUCT.md)。

## 这个 PR 做了什么

<!-- 一句话说清。如果只有一件事，一句话就够了。 -->

Closes #

## 为什么这么做

<!--
代码本身说明了「改了什么」，这里补充「为什么」：
原来有什么问题、为什么选这个方案、放弃了哪些替代做法、有哪些已知取舍。
-->

## 改动范围

<!-- 勾选涉及的部分，方便 review 快速定位 -->

- [ ] 后端：鉴权 / 权限（`authz`、`querysvc`、`httpapi`）
- [ ] 后端：变更工单（`changesvc`、`adapter`、回滚生成）
- [ ] 后端：查询通道（`querysvc`、`adapter`、`redisq`）
- [ ] 后端：其他 / 基础设施（`config`、`db`、`store`、`notify`）
- [ ] 前端：`web/src`
- [ ] 文档（README / CONTRIBUTING / SECURITY / 注释）
- [ ] 仅依赖升级或构建配置

## 自查清单

> 这份清单与 [CONTRIBUTING.md](../blob/main/CONTRIBUTING.md) 同源，**改规则时两边一起改**。

### 底线

- [ ] **没有提交任何凭据**：逐行看过 `git diff --staged`，没有真实密码、连接串、
      JWT 密钥、内网 IP；`git check-ignore -v .env.local` 有输出
- [ ] 新增的配置项已同步到 `.env.example`，且只写占位符
- [ ] 提交信息符合 Conventional Commits（`feat:` / `fix:` / `docs:` / `refactor:` / `test:` / `chore:`）

### 自测

- [ ] `go build ./...` 通过
- [ ] `go vet ./...` 通过
- [ ] `go test -p 1 ./...` 通过（**`-p 1` 不能省**：store 与 audit 共用 `TEST_DATABASE_URL`，并行会互相删表）
- [ ] 改了前端时：`cd web && npm run lint && npm run build` 通过
- [ ] **没有整体跑过 `gofmt -w`**：仓库文件是 CRLF，整体格式化会产生全文件 diff

### 代码

- [ ] 新增逻辑带了测试；修 bug 带了能复现该 bug 的用例
- [ ] 注释用中文；公开函数写了用途说明
- [ ] **没有用 `--no-verify`** 跳过任何检查

## 安全影响

<!-- 逐条回答；不涉及就写「不涉及」并说明理由。 -->

- [ ] 本次改动**没有**放宽任何闸门（白名单语句、审批、限行、超时、脱敏、审计）
- [ ] 若涉及鉴权：`syncAuthz` 之后补了 `reAddBuiltinPolicies`，权限判定在 `querysvc` / handler 而非 `adapter`
- [ ] 若涉及 SQL 拼接：全部参数化
- [ ] 若涉及 Redis：没有引入 `KEYS` / `FLUSHALL` / `FLUSHDB`
- [ ] 若新增了回滚语句形态：**已补「生成 → 喂回解析器」的往返用例**（参考 `TestMongoRollbackRoundTrip`）
- [ ] 若改了前端路由或菜单：`AppLayout.tsx` 的 `groupOfPath` 已同步

## 已知限制

<!-- 这个 PR 没解决的问题、留待后续的 TODO。有就写清楚，没有写「无」。 -->

## 复核者注意

<!-- 希望 review 者重点看哪里？哪一块你自己最不放心？ -->

---

<sub>提交前请确认：目标分支是 `main`，并且是从 `feat/<简述>` 或 `fix/<简述>` 分支发起的 PR。
`main` 受分支保护，直推会被拒绝。</sub>

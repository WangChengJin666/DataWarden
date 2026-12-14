# Documentation Index

**English** | [简体中文](#简体中文)

## What This Directory Is

`public-docs/` holds **publicly shareable** supporting documents. Internal design material
(specs, implementation plans, meeting notes) lives in `docs/`, which is deliberately excluded by
`.gitignore` and never published.

| Path | Contents | Language |
|---|---|---|
| [`../README.md`](../README.md) | Product overview, key concepts, API, deployment — the main entry | English |
| [`../README.zh-CN.md`](../README.zh-CN.md) | Chinese version of the above | Chinese |
| [`../SECURITY.en.md`](../SECURITY.en.md) | Security policy, risk analysis, pre-deployment checklist | English |
| [`../SECURITY.md`](../SECURITY.md) | Same, and the file GitHub links from its Security tab | Chinese |
| [`issue-templates/`](issue-templates/) | Chinese originals of the GitHub issue templates (`.github/ISSUE_TEMPLATE/` ships the English versions) | Chinese |
| `../docs/superpowers/` | Design specs and implementation plans — **internal, not in the repository** | Chinese |

For what the code does **today**, the authoritative sources are, in order: the code,
[`../README.md`](../README.md), [`../SECURITY.md`](../SECURITY.md), [`../AGENTS.md`](../AGENTS.md)
(conventions and known traps, Chinese only), and [`../CHANGELOG.md`](../CHANGELOG.md).

Design documents are **not maintained retroactively**: when behaviour changes, the code and the
README are updated and the spec stays as the record of the original decision. Do not treat an old
spec as the current specification.

## Language Policy

The project serves a Chinese-speaking team first, so internal material stays in Chinese. What gets
translated is what an outside user or contributor needs before deciding whether to trust the
project:

| File | English | Chinese | Notes |
|---|---|---|---|
| `README.md` | ✅ Default | [`README.zh-CN.md`](../README.zh-CN.md) | GitHub renders the English one first |
| `SECURITY.md` | [`SECURITY.en.md`](../SECURITY.en.md) | ✅ Default | The `SECURITY.md` filename is required for GitHub's Security tab |
| `CONTRIBUTING.md` | ❌ | ✅ | Contribution rules; commit subjects and code comments follow the Chinese convention |
| `CHANGELOG.md` | ❌ | ✅ | Version history |
| `AGENTS.md` | ❌ | ✅ | Coding-convention notes and known traps |
| Issue / PR templates | ✅ | Archived here | GitHub UI text |
| `CODE_OF_CONDUCT.md` | ❌ | ✅ | Contributor Covenant, translated |
| Design specs / plans | ❌ | ✅ | Internal, under `docs/` (not published) |

English readers can still follow the commit history: subjects use English Conventional Commits
prefixes (`feat:` / `fix:` / `docs:` …), so `git log` is readable even though the bodies are Chinese.

## Where to Start as a Contributor

1. [`../README.md`](../README.md) — what the product does and its key concepts
2. [`../SECURITY.en.md`](../SECURITY.en.md) — read this before touching anything that connects to a
   database
3. [`../CONTRIBUTING.md`](../CONTRIBUTING.md) — the only authoritative source for code standards
   (Chinese). The must-know rules in short: one commit per task, never auto-push, never commit
   credentials, `go test -p 1 ./...` (the `-p 1` is mandatory), never run `gofmt` over the whole
   tree (the repository is CRLF), comments in Chinese
4. [`../AGENTS.md`](../AGENTS.md) — the long list of traps accumulated during development
   (Chinese). Worth translating the relevant section before changing a sensitive area

If you do not read Chinese and need something from `CONTRIBUTING.md` or `AGENTS.md` clarified, ask
in [Discussions](https://github.com/WangChengJin666/DataWarden/discussions) — that is a legitimate
question, not a nuisance.

---

## 简体中文

### 这个目录是什么

`public-docs/` 放**可以公开**的配套文档。内部设计资料（spec、实施计划、会议记录）在 `docs/`，
那个目录被 `.gitignore` 排除，不进仓库也不对外。

| 路径 | 内容 | 语言 |
|---|---|---|
| [`../README.zh-CN.md`](../README.zh-CN.md) | 产品说明、关键概念、API、部署 | 中文 |
| [`../README.md`](../README.md) | 同上，英文版（仓库默认入口） | 英文 |
| [`../SECURITY.md`](../SECURITY.md) | 安全策略、风险分析、部署检查清单（GitHub Security 页引用的就是它） | 中文 |
| [`../SECURITY.en.md`](../SECURITY.en.md) | 同上，英文版 | 英文 |
| [`issue-templates/`](issue-templates/) | Issue 模板的中文原件（`.github/ISSUE_TEMPLATE/` 里是英文版） | 中文 |
| `../docs/superpowers/` | 设计文档与实施计划，**内部资料，不在仓库里** | 中文 |

描述**当前代码行为**的权威来源依次是：代码、`README`、`SECURITY`、`AGENTS.md`、`CHANGELOG`。

设计文档**不回溯维护**：行为变了只改代码与 README，spec 保留为当时的决策记录，
不要拿旧 spec 当现在的规格。

### 翻译范围与理由

英文只覆盖「外部使用者建立信任前必须知道的内容」：

- `README.md`（英文，默认入口）+ `README.zh-CN.md`（中文），两份章节结构一一对应
- `SECURITY.md`（中文，GitHub Security 页入口）+ `SECURITY.en.md`（英文）
- `.github/ISSUE_TEMPLATE/` 三个文件（英文），中文原件归档在 `issue-templates/zh-CN/`

`CONTRIBUTING.md`、`CHANGELOG.md`、`AGENTS.md`、`CODE_OF_CONDUCT.md` **保持中文**：
它们的读者是实际改这个仓库的人，而代码注释、提交习惯、内部约定本来就是中文。
英文使用者仍能读懂历史提交——提交前缀是英文 Conventional Commits。

### 改文档时的注意

- 改 `README.md` 时同步改 `README.zh-CN.md`（反之亦然），两份的标题层级要能对上
- 改 Issue 模板时，`.github/` 的英文版与本目录的中文版**字段必须一致**，只改展示文案；
  `id` 不许改（改了历史 Issue 的答案会错位）
- 新增对外文档放 `public-docs/` 或仓库根目录，**不要放 `docs/`**（那里不会进仓库）
- 新增英文文档后回来更新本文件与 `README.md` 的「文档与许可证」表

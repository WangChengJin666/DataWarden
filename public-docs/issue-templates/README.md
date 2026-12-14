# Issue 模板（中文原件）

`.github/ISSUE_TEMPLATE/` 下现在是**英文**模板（面向 GitHub 上的非中文访问者）。
这里保存中文原件，便于需要时切回，或在两个语言之间核对字段是否一致。

## 怎么切回中文

```bash
cp public-docs/issue-templates/zh-CN/bug_report.yml     .github/ISSUE_TEMPLATE/bug_report.yml
cp public-docs/issue-templates/zh-CN/feature_request.yml .github/ISSUE_TEMPLATE/feature_request.yml
```

只改 `name` / `label` / `description` / `options` 这类**展示文案**，不要改 `id` 字段——
GitHub 用它记录已提交 Issue 的答案归属，改 `id` 会让历史 Issue 的答案错位。

## 维护规则

- 字段（`id`、`required`、`type`）必须两边一致，改一边就同步另一边
- 英文版是 `.github/` 里生效的那一份，中文版只是归档

-- 数据更新工单：把「标题」与「变更原因」合并成一个「变更说明」
--
-- 提交页原本让申请人填两栏（标题一句话、原因一段话），实际上两者说的是同一件事，
-- 审批人看的也是同一段话。合并成一栏 description 之后：
--   存量数据不丢：首行（第一句话）仍留作 title，供列表列展示，避免历史工单空着；
--   新提交的数据：title 由平台从说明首行推导，reason 不再写入。
--
-- 脚本写法受 db.Migrate 限制，改这个文件时务必遵守：
--   1) 注释只放在文件开头这一块。**语句之间不要夹 `--` 注释**——pgx 在简单查询
--      协议下按分号切分整段脚本，切出来的一段若以 `--` 开头，整段会被当注释丢掉，
--      表现为「脚本执行成功、改动却没生效」，极难排查；
--   2) **不要用反斜杠**（`E'\n'` 之类）。pgx 会把反斜杠当转义分隔符切分脚本，
--      切出来的片段不再是完整语句。换行一律用 `chr(10)` 拼。
-- 幂等脚本，可重复执行。

ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '';

ALTER TABLE change_ticket ALTER COLUMN title SET DEFAULT '';

UPDATE change_ticket
   SET description = CASE
           WHEN reason = '' THEN title
           WHEN title = '' THEN reason
           ELSE title || chr(10) || reason
       END
 WHERE description = '';

UPDATE change_ticket
   SET title = CASE
           WHEN position(chr(10) IN description) > 0
               THEN left(description, position(chr(10) IN description) - 1)
           WHEN char_length(description) > 100
               THEN left(description, 100)
           ELSE description
       END
 WHERE description <> '' AND title = '';

COMMENT ON COLUMN change_ticket.description IS '申请人填写的变更说明（为什么改、改什么、影响范围）；旧的 title / reason 已合并到这里。';

COMMENT ON COLUMN change_ticket.title IS '说明的首行，仅用于列表展示。新工单由平台从 description 推导，不再由用户单独填写。';

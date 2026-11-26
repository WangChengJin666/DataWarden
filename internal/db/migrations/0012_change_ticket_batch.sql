-- 数据更新工单：批次（一次提交拆成多张工单，按序执行）
--
-- 用户一次提交多条语句时，前端拆成 N 张工单并让用户确认执行顺序，
-- 这 N 张共用一个 batch_id，seq 从 1 开始记录执行顺序。
--
-- 顺序靠 BeginExecute 的一条 SQL 保证：
--   UPDATE ... WHERE status = 'approved'
--     AND NOT EXISTS (同批次中 seq 更小、且尚未执行成功的工单)
-- 不需要额外的锁，也不会出现「第 2 张先于第 1 张执行」。
--
-- batch_id 为空串表示单张工单（绝大多数场景），NOT EXISTS 对它恒真。
-- 不用 NULL：这样查询不用写 (batch_id IS NULL OR batch_id = $1)，
-- 默认值也把存量工单自然归为「单张」。
--
-- 幂等脚本，可重复执行。

ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS batch_id TEXT NOT NULL DEFAULT '';
ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS seq INT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_change_ticket_batch ON change_ticket (batch_id, seq);

COMMENT ON COLUMN change_ticket.batch_id IS
    '批次 ID：一次提交拆出的多张工单共用。空串表示单张工单。';
COMMENT ON COLUMN change_ticket.seq IS
    '批次内的执行顺序，从 1 开始。前一张执行成功之前，后一张不能执行。';

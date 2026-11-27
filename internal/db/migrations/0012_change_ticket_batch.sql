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
--
-- 批次已被父单 / 子单模型取代（迁移 0015）：这里只对**旧形态**的 change_ticket 生效
-- （认旧表独有的 rollback_sql 列）。db.Migrate 每次启动都重跑本脚本，不加守卫的话会把
-- batch_id / seq 加回到新父表上，0015 就会把父表误认成旧表。
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_name = 'change_ticket' AND column_name = 'rollback_sql') THEN
        ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS batch_id TEXT NOT NULL DEFAULT '';
        ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS seq INT NOT NULL DEFAULT 0;

        -- IF NOT EXISTS 只在列不存在时生效：若某个环境先有了可空的 batch_id，
        -- 上面的 NOT NULL 会被静默跳过，NULL 与 NULL 比较得 NULL，顺序保护就悄悄失效了。
        -- 所以这里兜一次：先补默认值，再补约束。两步都可重复执行。
        UPDATE change_ticket SET batch_id = '' WHERE batch_id IS NULL;
        ALTER TABLE change_ticket ALTER COLUMN batch_id SET NOT NULL;
        ALTER TABLE change_ticket ALTER COLUMN batch_id SET DEFAULT '';

        -- 部分唯一索引：只收批次工单。单张工单的 batch_id 全是 ''，收进来只会让索引
        -- 随工单量线性增长。早期版本建过全量索引，这里顺带替换掉。
        DROP INDEX IF EXISTS idx_change_ticket_batch;
        CREATE UNIQUE INDEX IF NOT EXISTS idx_change_ticket_batch
            ON change_ticket (batch_id, seq) WHERE batch_id <> '';

        COMMENT ON COLUMN change_ticket.batch_id IS
            '批次 ID：一次提交拆出的多张工单共用。空串表示单张工单。';
        COMMENT ON COLUMN change_ticket.seq IS
            '批次内的执行顺序，从 1 开始。前一张执行成功之前，后一张不能执行。';
    END IF;
END $$;

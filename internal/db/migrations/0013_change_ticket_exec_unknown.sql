-- 数据更新工单：执行结果未定标记
--
-- 语句在目标库上执行超时 / 被取消时，平台只知道「没拿到结果」，不知道语句有没有生效：
-- MySQL 的 DDL 会隐式提交，也可能语句已提交、只是响应在超时边界丢失。
-- 以前这种情况记成普通的 failed，而 failed 的工单不允许回滚、整批回滚会跳过，
-- DBA 被告知「没有可回滚的内容」——改动实际生效时，重新提交就是双写。
--
-- exec_unknown = true 表示「failed，但语句可能已经生效」，这类工单允许回滚
-- （BeginRollback 放行），与 RecoverStuck 把 executing 推回 approved 交给 DBA 判断是同一个口径。
--
-- 幂等脚本，可重复执行。
--
-- 只对**旧形态**的 change_ticket 生效（认旧表独有的 rollback_sql 列）：迁移 0015 之后
-- 这一列在子表 change_ticket_item 上；db.Migrate 每次启动重跑本脚本，不加守卫会把
-- exec_unknown 加到新父表上。
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_name = 'change_ticket' AND column_name = 'rollback_sql') THEN
        ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS exec_unknown BOOLEAN NOT NULL DEFAULT FALSE;

        COMMENT ON COLUMN change_ticket.exec_unknown IS
            'true：执行超时 / 被取消，语句可能已在目标库生效（状态仍为 failed）。这类工单允许回滚。';
    END IF;
END $$;

-- 0016：子单补「为什么没有自动生成回滚」的说明列。
--
-- 提交时无主键表 / 命中行超限 / Mongo 无 _id，以及执行后才判定回滚不了的 INSERT，
-- 原因一直只在内存里（model.ChangeTicketItem.RollbackWarning），没有落库——
-- 审批人刷新页面就看不到，前端还会显示「执行成功后平台会按插入结果补上」。
--
-- 迁移链每次启动都重跑，这里只用 IF NOT EXISTS，不需要旧形态守卫：
-- change_ticket_item 是 0015 定型的，列名与语义此后没变。
ALTER TABLE change_ticket_item
    ADD COLUMN IF NOT EXISTS rollback_warning TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN change_ticket_item.rollback_warning IS '非空表示这条子单没有自动回滚语句，以及原因；前端据此提示审批人与 DBA 手写回滚。';

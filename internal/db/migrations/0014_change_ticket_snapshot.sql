-- 数据更新工单：执行前快照（用于自动生成回滚语句）
--
-- 变更语句的回滚不再是「申请人手写」：
--   * UPDATE / DELETE / INSERT → 执行前把将被改动的行整行取出来（JSONB），
--     执行成功后按主键生成「恢复原值」的语句；
--   * MongoDB → 执行前取出命中的文档（扩展 JSON），按 _id 恢复；
--   * Redis → 执行前取出涉及 key 的原值与 TTL，按 key 重建；
--   * DDL → 无法推导撤销语句，仍由申请人 / DBA 手写（或到目标库核对后处理）。
--
-- 快照是平台的**中间状态**，不是数据副本：只覆盖单条语句命中的行（有上限），
-- 工单回滚之后就没有保留价值。产品口径仍是「元数据库不存生产数据副本」，
-- 保留期由后续的数据清理策略决定（见 README「数据更新工单」）。
--
-- rollback_source 说明回滚语句从哪来，前端据此决定能否让用户改：
--   auto   —— 平台自动生成（申请人可以覆盖成手写的）
--   manual —— 用户 / DBA 手工填写
--   none   —— 当前没有回滚语句（DDL、或 INSERT 要等执行后才知道主键）
--
-- 幂等脚本，可重复执行。
--
-- 只对**旧形态**的 change_ticket 生效（认旧表独有的 rollback_sql 列）：迁移 0015 之后
-- 这几列在子表 change_ticket_item 上；db.Migrate 每次启动重跑本脚本，不加守卫会把
-- snapshot / rollback_source 加到新父表上。
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_name = 'change_ticket' AND column_name = 'rollback_sql') THEN
        ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS snapshot JSONB;
        ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS rollback_source TEXT NOT NULL DEFAULT 'manual';

        COMMENT ON COLUMN change_ticket.snapshot IS
            '执行前采集的前置状态（行 / 文档 / key 的原值），用于自动生成回滚语句。可为空。';
        COMMENT ON COLUMN change_ticket.rollback_source IS
            '回滚语句来源：auto 平台自动生成 / manual 手工填写 / none 暂无（DDL 或需执行后补）';
    END IF;
END $$;

-- 存量工单的回滚语句都是申请人手写的，默认值 manual 已经正确，不需要回填。

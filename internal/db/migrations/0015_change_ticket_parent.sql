-- 数据更新工单：父单 / 子单
--
-- 一次提交多条语句对用户是**一张工单**：父表 change_ticket 承载标题 / 原因 / 审批 /
-- 整体状态 / 整单回滚；每条语句是子表 change_ticket_item 的一行，承载各自的
-- 执行状态、回滚语句、快照。子单只在「执行明细」里可见。
--
-- 本脚本不做数据搬迁：需求方确认没有历史数据。旧表若有行，直接中止——
-- 宁可迁移失败，也不要悄悄把别人的数据删掉。
--
-- 旧迁移（0011 – 0014）只加了「仅旧形态表才执行」的守卫（db.Migrate 每次启动都重跑
-- 全部脚本），建表逻辑不变：它们先把旧表建出来，这里再改造。
-- 幂等脚本，可重复执行。

-- 第 1 步：改名 + 瘦身 + 守卫。只在 change_ticket 还是旧形态（有 batch_id 列）时执行，
-- 否则重跑会把新建的父表改名掉。删列也必须放在这里：放在外面的话，重跑会把子表的
-- seq 删掉再加回默认值 0，唯一索引 (ticket_id, seq) 当场冲突。
--
-- 注意 db.Migrate 没有版本表，每次启动都会把 0011 – 0014 重跑一遍：
-- 那几个脚本已加「仅旧形态表才执行」的守卫（认旧表独有的 rollback_sql 列），
-- 否则它们会往新父表上加回 batch_id 等旧列，这里再把父单当成旧表改名掉。
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_name = 'change_ticket' AND column_name = 'batch_id') THEN
        IF EXISTS (SELECT 1 FROM change_ticket) THEN
            RAISE EXCEPTION 'change_ticket 已有数据：本迁移不做搬迁，请先人工处理后再执行';
        END IF;
        ALTER TABLE change_ticket RENAME TO change_ticket_item;

        -- 先删上提到父表的列与旧索引，再加 ticket_id / seq（顺序不能反：新旧 seq 同名）。
        ALTER TABLE change_ticket_item
            DROP COLUMN IF EXISTS batch_id,
            DROP COLUMN IF EXISTS seq,
            DROP COLUMN IF EXISTS user_id,
            DROP COLUMN IF EXISTS datasource_id,
            DROP COLUMN IF EXISTS database,
            DROP COLUMN IF EXISTS title,
            DROP COLUMN IF EXISTS reason,
            DROP COLUMN IF EXISTS reviewer_id,
            DROP COLUMN IF EXISTS review_comment,
            DROP COLUMN IF EXISTS reviewed_at;
        DROP INDEX IF EXISTS idx_change_ticket_status;
        DROP INDEX IF EXISTS idx_change_ticket_user;
        DROP INDEX IF EXISTS idx_change_ticket_batch;
    END IF;
END $$;

-- 第 2 步：子表补上挂到父单的列。
ALTER TABLE change_ticket_item
    ADD COLUMN IF NOT EXISTS ticket_id BIGINT NOT NULL,
    ADD COLUMN IF NOT EXISTS seq INT NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_change_ticket_item_seq
    ON change_ticket_item (ticket_id, seq);

-- 第 3 步：父表。名字与旧表相同——第 1 步已经把旧名让出。
CREATE TABLE IF NOT EXISTS change_ticket (
    id                     BIGSERIAL PRIMARY KEY,
    user_id                BIGINT      NOT NULL REFERENCES app_user(id),
    datasource_id          BIGINT      NOT NULL REFERENCES datasource(id),
    database               TEXT        NOT NULL,
    title                  TEXT        NOT NULL,
    reason                 TEXT        NOT NULL DEFAULT '',
    -- 用户提交的整段原文：详情展示与审计用。真正执行的是子单的 sql_text。
    sql_text               TEXT        NOT NULL,
    status                 TEXT        NOT NULL DEFAULT 'pending',
    reviewer_id            BIGINT,
    review_comment         TEXT        NOT NULL DEFAULT '',
    reviewed_at            TIMESTAMPTZ,
    rollback_at            TIMESTAMPTZ,
    rollback_by            BIGINT,
    rollback_affected_rows BIGINT,
    rollback_error         TEXT        NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 外键依赖父表存在，所以放在建父表之后（见第 2 步说明）。
ALTER TABLE change_ticket_item DROP CONSTRAINT IF EXISTS change_ticket_item_ticket_fk;
ALTER TABLE change_ticket_item
    ADD CONSTRAINT change_ticket_item_ticket_fk FOREIGN KEY (ticket_id) REFERENCES change_ticket (id);

CREATE INDEX IF NOT EXISTS idx_change_ticket_status ON change_ticket (status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_change_ticket_user ON change_ticket (user_id, created_at DESC);

COMMENT ON TABLE change_ticket IS '数据更新工单（父单）：用户眼里的一张工单，语句在 change_ticket_item。';
COMMENT ON TABLE change_ticket_item IS '工单的子单：一条语句，承载执行状态 / 回滚语句 / 快照，对申请人不可见。';
COMMENT ON COLUMN change_ticket.status IS
    'pending / approved / executing / executed / partial_failed / failed / rolled_back / rollback_failed / rejected / canceled';
COMMENT ON COLUMN change_ticket.sql_text IS '用户提交的整段原文；执行的是子单的 sql_text。';
COMMENT ON COLUMN change_ticket_item.seq IS '工单内的执行顺序，从 1 开始。前一条执行成功之前，后一条不能执行。';

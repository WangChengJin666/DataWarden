-- 数据更新工单：审批通过后自动执行的变更语句
--
-- 产品口径：
--   * 任意更新 SQL（含 ALTER TABLE 等改表结构），一张工单**一条语句**；
--   * 禁止 DROP TABLE / DROP DATABASE / DROP SCHEMA / TRUNCATE（回滚恢复不了数据）；
--   * 回滚 SQL 由申请人填写，不走审批，仅 DBA / superadmin 可执行，仅一次；
--   * 审批通过后在审批请求内同步执行，审批人当场看到结果。
--
-- 状态机（status 列）：
--   pending → approved → executing → executed → rolled_back
--      │           │           │            └(失败)→ rollback_failed
--      │           │           └(失败)→ failed
--      │           └(进程在执行途中崩溃：停在 approved 或 executing，DBA 可手动执行)
--      ├→ rejected
--      └→ canceled
--
-- 执行结果与回滚结果分别落在各自的列上，而不是拆成子表：
-- 一个工单最多执行一次、回滚一次，拆表的唯一收益是"结构更规范"，
-- 代价是每次看结果都要 JOIN。列上留 executed_at / rollback_at 即可区分。
--
-- 幂等脚本，可重复执行。

CREATE TABLE IF NOT EXISTS change_ticket (
    id                    BIGSERIAL PRIMARY KEY,
    user_id               BIGINT      NOT NULL REFERENCES app_user(id),
    datasource_id         BIGINT      NOT NULL REFERENCES datasource(id),
    -- 目标库。MySQL 用它在专用连接上 USE；PostgreSQL 的这个值是 schema，
    -- 只用于鉴权（ds:<id>:<库>:*），SQL 里的表名需要自己带 schema 前缀。
    database              TEXT        NOT NULL,
    title                 TEXT        NOT NULL,
    reason                TEXT        NOT NULL DEFAULT '',
    sql_text              TEXT        NOT NULL,
    -- 回滚 SQL 由申请人填写，审批时与 sql_text 一并审。
    -- 非空：没有回滚语句的工单不允许提交。
    rollback_sql          TEXT        NOT NULL,
    status                TEXT        NOT NULL DEFAULT 'pending',
    reviewer_id           BIGINT,
    review_comment        TEXT        NOT NULL DEFAULT '',
    reviewed_at           TIMESTAMPTZ,
    -- 执行结果
    executed_at           TIMESTAMPTZ,
    exec_elapsed_ms       BIGINT,
    affected_rows         BIGINT,
    exec_error            TEXT        NOT NULL DEFAULT '',
    -- 回滚结果
    rollback_at           TIMESTAMPTZ,
    rollback_by           BIGINT,
    rollback_affected_rows BIGINT,
    rollback_error        TEXT        NOT NULL DEFAULT '',
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 审批队列按状态 + 时间取，列表页也按状态筛。
CREATE INDEX IF NOT EXISTS idx_change_ticket_status ON change_ticket (status, created_at DESC);
-- 「我的工单」按用户取。
CREATE INDEX IF NOT EXISTS idx_change_ticket_user ON change_ticket (user_id, created_at DESC);

COMMENT ON COLUMN change_ticket.status IS
    'pending / approved / executing / executed / failed / rolled_back / rollback_failed / rejected / canceled';
COMMENT ON COLUMN change_ticket.sql_text IS
    '待执行的变更语句，一张工单一条。禁止 DROP TABLE / DROP DATABASE / DROP SCHEMA / TRUNCATE。';
-- rollback_sql 只存在于旧形态的 change_ticket（迁移 0015 把它改名成 change_ticket_item 并去掉了这一列）。
-- db.Migrate 每次启动都重跑本脚本：父表上没有这一列时不能 COMMENT，否则启动失败。
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_name = 'change_ticket' AND column_name = 'rollback_sql') THEN
        COMMENT ON COLUMN change_ticket.rollback_sql IS
            '申请人填写的回滚语句。允许 DROP TABLE（CREATE TABLE 的回滚只能是它），禁止 DROP DATABASE。';
    END IF;
END $$;

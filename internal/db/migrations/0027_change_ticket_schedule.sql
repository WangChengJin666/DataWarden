-- 数据更新工单的定时执行
--
-- 只加两列，不加状态：定时单审批通过后仍停在 approved，
-- 由 changesched 轮询到点后调用 BeginTicketExecute 推成 executing。
-- 这样 Cancel / RecoverStuck / Discard / BeginTicketExecute 的条件
-- 全都不用改（新增一个 scheduled 状态会让每个判断点都要补分支）。
--
-- scheduled_fired_at 是「平台认领」的时刻，不是状态：它的唯一用途是
-- 让多实例 / 多轮之间只有一路负责这张单（UPDATE ... WHERE IS NULL）。
--
-- 幂等脚本，可重复执行。

ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS scheduled_at TIMESTAMPTZ;
ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS scheduled_fired_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_change_ticket_scheduled
    ON change_ticket (scheduled_at)
    WHERE scheduled_at IS NOT NULL AND scheduled_fired_at IS NULL;

COMMENT ON COLUMN change_ticket.scheduled_at IS
    '计划执行时刻。NULL 表示立即执行（存量单全部为 NULL）。审批通过后由 changesched 到点执行。';
COMMENT ON COLUMN change_ticket.scheduled_fired_at IS
    '平台认领定时执行的时刻。非空表示这张单的定时执行已被接手（不论结果成败），是防重复执行的唯一事实。';

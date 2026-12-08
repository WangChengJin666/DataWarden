-- 修正 scheduled_fired_at 的列注释
--
-- 0027 里那句「平台认领定时执行的时刻」只覆盖了它一半的语义。这一列实际承载
-- 两种结论（见 MarkScheduleMissed）：
--   1. 认领成功：写 now()，表示调度器已接管，语句即将/正在执行；
--   2. 确认漏跑：写哨兵 scheduled_at + 24h + 1 秒，表示平台已放弃这一轮。
-- 两者靠 `fired_at > scheduled_at + 24h` 区分（ReleaseStaleClaims 用的就是这个
-- 结构性判据）。查库的人若按旧注释理解，会把漏跑单读成「正在执行」，
-- 于是白白等一个不会来的执行结果。
--
-- 迁移只增不改：0027 已在生产执行过，改它不会重新生效，所以这里用
-- COMMENT ON COLUMN 单独覆盖一次——它是幂等的，重复执行只是重写同一段文字。
--
-- 幂等脚本，可重复执行。

COMMENT ON COLUMN change_ticket.scheduled_fired_at IS
    '定时执行的结论时刻，两种取值靠 scheduled_at + 24h 区分：写 now() 表示调度器已认领（语句即将/正在执行）；写 scheduled_at + 24h + 1 秒表示平台确认漏跑、不再自动执行。非空即表示这一轮已有结论，是防重复执行的唯一事实。';

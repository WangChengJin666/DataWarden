-- 访问令牌的生命周期：撤销 → 禁用（管理员）/ 删除（本人）
--
-- 背景：原来只有 revoked_at 一个「失效」标记，语义是「本人撤销」。
-- 现在要区分三种，因为界面上能做的事不同、给人的信号也不同：
--   * deleted_at  —— 本人删除，行**物理删除**，这里只是为「禁用」保留列位
--   * disabled_at —— 管理员禁用（保留行，可再启用）
--   * revoked_at  —— 旧的撤销列，保留兼容，读取侧统一当作「已删除」
--
-- ⚠ db.Migrate 没有版本表，每次启动都会重跑本脚本：语句必须幂等。
--   注释只能放在文件开头这一块，语句之间不要夹 `--`。
--   PostgreSQL 9.6+ 才有 ADD COLUMN IF NOT EXISTS；本项目的元数据库按 PG 15 部署。

ALTER TABLE access_token ADD COLUMN IF NOT EXISTS disabled_at TIMESTAMPTZ;

ALTER TABLE access_token ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;

-- 可用令牌的判定从「revoked_at IS NULL」扩成「三个时间戳全空」，
-- 已有的部分索引要一并放宽，否则禁用/删除的令牌会让这个索引失效
-- （查询条件与索引谓词不一致时规划器用不上它）。
DROP INDEX IF EXISTS idx_access_token_user;

CREATE INDEX IF NOT EXISTS idx_access_token_user
    ON access_token (user_id, id DESC)
    WHERE revoked_at IS NULL AND disabled_at IS NULL AND deleted_at IS NULL;

-- 按「归属人 + 状态」给超管排查用：某个用户的令牌里哪些被禁用了。
CREATE INDEX IF NOT EXISTS idx_access_token_disabled
    ON access_token (user_id, disabled_at DESC)
    WHERE disabled_at IS NOT NULL;

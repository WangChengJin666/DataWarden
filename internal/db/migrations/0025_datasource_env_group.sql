-- 数据源环境标识 + 跨环境工单流转
--
-- 两件事：
--   1) 环境（datasource_env）：测试 / 预发 / 生产…，值自定义，由 DBA 维护。
--      sort 只决定下拉与列表排序，**不参与任何校验**——流转目标由操作人自选，
--      平台不判断「哪个环境更该先上」。把它当权限或流程判断用是错的。
--   2) 流转记录（change_ticket_promotion）：一张单只能流转一次，
--      source_ticket_id 上的 UNIQUE 是这件事的唯一事实（见 httpapi 的 promoteTicket）。
--
-- 历史：本脚本原本还建了实例组（ds_group）与 datasource.group_id，用来表达
-- 「同一个应用库的多个环境」并作为流转的前置校验。那层抽象后来被取消了
-- （流转只判数据源类型相同），建表语句已从本脚本删除，由 0026 负责把
-- 已升级库上的残留 drop 掉。**不要再把这两样加回来**。
--
-- ⚠ db.Migrate 没有版本表，每次启动都会重跑本脚本，所以：
--   * 全部语句幂等（IF NOT EXISTS / ON CONFLICT / WHERE 条件）；
--   * 注释只能放在文件开头这一块，语句之间不要夹 `--`
--     （pgx 按分号切分后，以 `--` 开头的一段会被整段当注释丢掉）；
--   * 不要用反斜杠，换行用 chr(10)；
--   * 下面那条「env_id IS NULL 就回填未分类」的 UPDATE 实际语义是
--     「永远不允许存在没有环境的数据源」——这正是想要的。将来若支持环境可空，
--     必须先删掉这条语句，否则新写入的空环境会在下次重启时被悄悄改掉
--     （与 0008 把库级授权收成整源是同一类陷阱）。
--     **注意它也会把 DBA 手工 SET env_id=NULL 改回去**（实测：手工置空后
--     重启，该行变回「未分类」）。这是有意的兜底，不是 bug；列注释里已写明
--     「手工置空只在下一次启动前有效」，不要按「NULL 能长期保留」去设计功能。

CREATE TABLE IF NOT EXISTS datasource_env (
    id         BIGSERIAL PRIMARY KEY,
    name       TEXT        NOT NULL UNIQUE,
    sort       INT         NOT NULL DEFAULT 100,
    builtin    BOOLEAN     NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE datasource ADD COLUMN IF NOT EXISTS env_id BIGINT REFERENCES datasource_env(id);

INSERT INTO datasource_env (name, sort, builtin)
VALUES ('未分类', 0, true)
ON CONFLICT (name) DO NOTHING;

UPDATE datasource
   SET env_id = (SELECT id FROM datasource_env WHERE name = '未分类')
 WHERE env_id IS NULL;

CREATE INDEX IF NOT EXISTS idx_datasource_env_id ON datasource (env_id);

CREATE TABLE IF NOT EXISTS change_ticket_promotion (
    id               BIGSERIAL PRIMARY KEY,
    source_ticket_id BIGINT NOT NULL UNIQUE REFERENCES change_ticket(id),
    target_ticket_id BIGINT NOT NULL UNIQUE REFERENCES change_ticket(id),
    from_env_id      BIGINT REFERENCES datasource_env(id),
    to_env_id        BIGINT REFERENCES datasource_env(id),
    from_env_name    TEXT NOT NULL DEFAULT '',
    to_env_name      TEXT NOT NULL DEFAULT '',
    promoted_by      BIGINT NOT NULL REFERENCES app_user(id),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS promoted_from_ticket_id BIGINT REFERENCES change_ticket(id);

CREATE INDEX IF NOT EXISTS idx_change_ticket_promoted_from
    ON change_ticket (promoted_from_ticket_id)
    WHERE promoted_from_ticket_id IS NOT NULL;

COMMENT ON TABLE datasource_env IS '数据源的环境标签（测试 / 预发 / 生产…），值由 DBA 自定义。';
COMMENT ON COLUMN datasource_env.sort IS '下拉与列表排序用，不参与任何校验。';
COMMENT ON COLUMN datasource_env.builtin IS '内置兜底行（未分类）：不可改名、不可删除。存量数据源由迁移回填到它。';
COMMENT ON COLUMN datasource.env_id IS '环境标签。迁移后不存在 NULL（未分类兜底）。手工置 NULL 只在下一次进程启动前有效：每次启动都会重跑回填语句。';
COMMENT ON TABLE change_ticket_promotion IS '跨环境流转记录：一张工单只能被流转一次（source_ticket_id UNIQUE）。';
COMMENT ON COLUMN change_ticket_promotion.from_env_name IS '环境名快照：环境后来被改名，历史记录仍保留当时的名字。';
COMMENT ON COLUMN change_ticket.promoted_from_ticket_id IS '非空表示这张单是从别环境的工单流转来的。';

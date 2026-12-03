-- 0021：审计日志表结构调整，让「记录了什么事」能按字段查、按字段显示。
--
-- 背景（真实问题）：audit_log 之前只有 action / object / detail 三列，
--   object 混在一个自由格式字符串里（"datasource:14"）；
--   业务上真正被操作的对象（工单号、申请单号、user_id）只存在于 detail 这个
--   JSONB 里，页面要显示就必须等前端拿到整条记录再从 JSON 里捞。
--   结果是一页 50 条记录里，绝大多数「做了什么」列要回退成前两个键值对，
--   剩下没有可显示字段的（如 datasource.databases 只有 count）直接是空的。
--
-- 这次只做**加列**，不改已有列，也不动写入后不可篡改的约束：
--   object_type / object_id —— 把 object 拆成「类型 + 编号」，
--     用于按对象精确筛选（DSL 是 object 前缀匹配，"datasource:" 能命中
--     datasource:1 与 datasource:14，精确查 14 反而查不准）。
--   actor_role —— 记录操作当时的角色。审计要回答「谁以什么身份做的」，
--     而 app_user.role 会被改：一个开发者后来被提成超管，历史记录若按
--     当前角色显示，就会得出「超管当时做了这件事」的错误结论。
--   subject / summary —— 落库时就算好的一句话描述与主体名（工单号 / 用户名 /
--     数据源名）。放在库里而不是页面里算，理由见文件末尾。
--
-- 兼容：三列都允许 NULL / 默认空串，历史记录保持原样（前端对空值回退到
-- 按 action + detail 现算，行为和改表前一致）。新写入的记录由
-- internal/audit.Logger 统一填充，各 handler 不需要改。

ALTER TABLE audit_log
    ADD COLUMN IF NOT EXISTS object_type TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS object_id   BIGINT,
    ADD COLUMN IF NOT EXISTS actor_role  TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS subject     TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS summary     TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN audit_log.object_type IS '被操作对象类型：datasource / user / group / notify / ticket / system；空表示历史记录未拆分。';
COMMENT ON COLUMN audit_log.object_id   IS '被操作对象编号，与 object_type 配对；NULL 表示无编号（system 或历史记录）。';
COMMENT ON COLUMN audit_log.actor_role  IS '操作当时的角色（developer/dba/superadmin），不随账号角色变更而改写。';
COMMENT ON COLUMN audit_log.subject     IS '这条记录的主体名（数据源名 / 用户名 / 工单号），落库时快照；对象之后改名或删除不影响历史。';
COMMENT ON COLUMN audit_log.summary     IS '一句话描述（如「工单 #42 · 库 shop · 影响 3 行」），落库存的是生成后的文本，供列表直接显示。';

-- 按对象精确查：「这个数据源上发生过什么」
CREATE INDEX IF NOT EXISTS idx_audit_object
    ON audit_log (object_type, object_id, id DESC)
    WHERE object_type <> '';

-- 按操作人查：「这个人做过什么」。actor_id 已有部分覆盖需求，
-- 但列表默认按 id 倒序分页，带 actor 过滤时单列索引更好用。
CREATE INDEX IF NOT EXISTS idx_audit_actor
    ON audit_log (actor_id, id DESC);

-- 按动作查：页面上的「操作类型」下拉过滤。
CREATE INDEX IF NOT EXISTS idx_audit_action
    ON audit_log (action, id DESC);

-- 说明：**不新建表、不加外键**。
-- audit_log 的 object_id 指向多条业务表（datasource / user / group / change_ticket），
-- 一是没法加外键；二是审计记录必须在对象删除后仍然可读——
-- 加外键或做级联会直接毁掉「数据源已被删除」这类最关键的历史。

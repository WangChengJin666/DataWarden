-- ============================================================
-- DataWarden 数据库初始化脚本
-- ============================================================
-- 用途：在一个全新的 PostgreSQL 实例上，一次性把 DataWarden 运行所需的
--       数据库、表结构与初始账号准备好。
--
-- 使用方式（二选一）：
--   1) psql -h <host> -p 5432 -U <superuser> -f init.sql
--   2) 在任意 SQL 客户端里整段执行
--
-- 重要说明：
--   * 本脚本以**超级用户**身份执行。普通账号没有 CREATEDB 权限，会报错。
--   * 脚本整体幂等，可重复执行；已存在的库/表/账号不会被重复创建。
--     （唯一例外：初始账号用 ON CONFLICT 覆盖，重跑会重置其密码）
--   * 应用启动时也会自动执行 internal/db/migrations 下的迁移，
--     所以如果你只想要表结构、不想要初始账号，可以跳过第 4 节。
--   * 数据源不在本脚本初始化，请启动服务后在「数据源管理」页面登记。
-- ============================================================


-- ============================================================
-- 1. 创建数据库
-- ============================================================
-- 生产库与应用库分开：datawarden 存业务元数据，datawarden_test 供集成测试用。
-- 测试库会被反复建表删表，绝不能与业务库共用。

-- CREATE DATABASE 不能在事务里执行，也不能用 IF NOT EXISTS（PG 不支持），
-- 所以用 DO 块判断后再动态执行。
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'datawarden') THEN
        -- 请把下面的 OWNER 换成你实际使用的账号名
        EXECUTE 'CREATE DATABASE datawarden OWNER your_db_user ENCODING ''UTF8''';
    END IF;

    IF NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'datawarden_test') THEN
        EXECUTE 'CREATE DATABASE datawarden_test OWNER your_db_user ENCODING ''UTF8''';
    END IF;
END
$$;

-- 切换到业务库。psql 用 \c，其他客户端请手动切库后继续执行第 2 节之后的语句。
-- \c datawarden


-- ============================================================
-- 2. 表结构
-- ============================================================
-- 以下内容与 internal/db/migrations/0001_init.sql、0002_apply_config.sql 保持一致。
-- 应用启动时会自动执行那两个文件，此处是为了让「不启动应用也能建好库」。
-- 两边的结构必须同步修改，改一处就要改另一处。

-- ------------------------------------------------------------
-- 2.1 用户表
-- ------------------------------------------------------------
CREATE TABLE IF NOT EXISTS app_user (
    id            BIGSERIAL   PRIMARY KEY,
    username      TEXT        NOT NULL UNIQUE,
    email         TEXT        NOT NULL DEFAULT '',
    password_hash TEXT        NOT NULL,
    -- 角色：developer / dba / superadmin
    role          TEXT        NOT NULL DEFAULT 'developer',
    -- 状态：只有 active 的账号能登录，其他值等于停用
    status        TEXT        NOT NULL DEFAULT 'active',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ------------------------------------------------------------
-- 2.2 数据源表
-- ------------------------------------------------------------
CREATE TABLE IF NOT EXISTS datasource (
    id           BIGSERIAL   PRIMARY KEY,
    name         TEXT        NOT NULL UNIQUE,
    -- 类型：mysql / postgresql / redis / mongodb
    type         TEXT        NOT NULL,
    host         TEXT        NOT NULL,
    port         INT         NOT NULL,
    -- SQL：库名；Redis：db 号（如 '37'）
    db_name      TEXT        NOT NULL DEFAULT '',
    -- 连接目标库使用的账号，每个数据源独立配置
    username     TEXT        NOT NULL DEFAULT '',
    -- 连接密码（历史明文列）。迁移 0041 起不再写入：密码加密存 password_enc 列
    -- （由迁移 0003/0041 补齐），启动时由 BackfillPasswords 加密历史明文并清空本列，
    -- 因此本表所在库必须有严格的访问控制与备份加密
    password     TEXT        NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- 可申请配置（0002 迁移新增）
    apply_enabled  BOOLEAN NOT NULL DEFAULT false,
    max_apply_days INT     NOT NULL DEFAULT 7,
    -- 形如 [{"database":"public","tables":["orders"]}]
    -- tables 为空数组表示该库下全部表
    apply_scopes   JSONB   NOT NULL DEFAULT '[]'::jsonb,
    description    TEXT    NOT NULL DEFAULT ''
);

-- ------------------------------------------------------------
-- 2.3 生效授权表
-- ------------------------------------------------------------
CREATE TABLE IF NOT EXISTS grant_record (
    id            BIGSERIAL   PRIMARY KEY,
    user_id       BIGINT      NOT NULL REFERENCES app_user(id),
    datasource_id BIGINT      NOT NULL REFERENCES datasource(id),
    -- SQL：db:table；Redis：db号:key前缀
    scope         TEXT        NOT NULL,
    action        TEXT        NOT NULL DEFAULT 'read',
    expires_at    TIMESTAMPTZ NOT NULL,
    revoked_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_grant_user
    ON grant_record (user_id) WHERE revoked_at IS NULL;

-- ------------------------------------------------------------
-- 2.4 授权申请单
-- ------------------------------------------------------------
CREATE TABLE IF NOT EXISTS grant_request (
    id             BIGSERIAL   PRIMARY KEY,
    user_id        BIGINT      NOT NULL REFERENCES app_user(id),
    datasource_id  BIGINT      NOT NULL REFERENCES datasource(id),
    scope          TEXT        NOT NULL,
    days           INT         NOT NULL,
    reason         TEXT        NOT NULL DEFAULT '',
    -- 状态：pending / approved / rejected / canceled
    status         TEXT        NOT NULL DEFAULT 'pending',
    reviewer_id    BIGINT,
    review_comment TEXT        NOT NULL DEFAULT '',
    reviewed_at    TIMESTAMPTZ,
    -- 审批通过后指向生成的 grant_record
    grant_id       BIGINT      REFERENCES grant_record(id),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_grant_request_status
    ON grant_request (status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_grant_request_user
    ON grant_request (user_id, created_at DESC);

-- ------------------------------------------------------------
-- 2.5 审计日志表
-- ------------------------------------------------------------
CREATE TABLE IF NOT EXISTS audit_log (
    id         BIGSERIAL   PRIMARY KEY,
    actor_id   BIGINT      NOT NULL DEFAULT 0,
    actor_name TEXT        NOT NULL DEFAULT '',
    action     TEXT        NOT NULL,
    object     TEXT        NOT NULL DEFAULT '',
    detail     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    ip         TEXT        NOT NULL DEFAULT '',
    user_agent TEXT        NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_log (created_at DESC);

-- ------------------------------------------------------------
-- 2.6 审计日志：不设防篡改触发器
-- ------------------------------------------------------------
-- 早期版本在 audit_log 上建过 BEFORE UPDATE OR DELETE 触发器
-- （audit_log_immutable / audit_log_no_update），已在迁移 0022 移除。
--
-- 不要加回来。理由：
--   1. TRUNCATE 不受行级触发器约束，有删除权限的人一句 TRUNCATE
--      就能清空整张表，触发器拦不住；
--   2. 它让清理测试数据、修正错误记录、按合规要求删除过期数据
--      都得先 DISABLE 再 ENABLE，洞开了保护就已经失效；
--   3. 它给人「审计不会丢」的错误安全感，真正的边界在库账号权限上。
--
-- 审计完整性靠：写入只走 internal/audit.Logger、平台不提供删除接口、
-- 业务库账号不给 audit_log 的 DELETE/TRUNCATE 权限。
-- 下面的 DROP 是为了让本脚本对已建过触发器的老库也幂等。
DROP TRIGGER IF EXISTS audit_log_no_update ON audit_log;
DROP FUNCTION IF EXISTS audit_log_immutable();


-- ============================================================
-- 3. 权限授予
-- ============================================================
-- PostgreSQL 15 起，public schema 默认不再给普通用户 CREATE 权限。
-- 跳过这两句会直接导致迁移报 “permission denied for schema public”。
--
-- 请把 your_db_user 换成你的应用账号；如果你直接用超级用户运行，可以跳过。

GRANT ALL ON SCHEMA public TO your_db_user;
GRANT ALL ON ALL TABLES IN SCHEMA public TO your_db_user;
GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO your_db_user;
GRANT ALL ON ALL FUNCTIONS IN SCHEMA public TO your_db_user;

-- 保证以后新建的表也自动授权
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO your_db_user;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON SEQUENCES TO your_db_user;


-- ============================================================
-- 4. 初始账号
-- ============================================================
-- 三个角色各一个账号，密码均为初始值，**部署到生产前必须修改**。
--
--   用户名   密码        角色
--   admin    admin123    superadmin（可管理一切，可审批）
--   dba      dba123      dba（可登记数据源、审批申请）
--   dev      dev123      developer（只能申请与查询）
--
-- 下面存的是 bcrypt 哈希，对应的就是上面这些明文密码。
-- 验证方式：登录接口会做 bcrypt.CompareHashAndPassword。

INSERT INTO app_user (username, email, password_hash, role, status)
VALUES
    ('admin', 'admin@datawarden.local',
     '$2a$10$Cyv4Hc8a3XybCB6hJbgHD.jtMIu5xBt1LCHnSpwR.FSqatpI2vGFS', 'superadmin', 'active'),
    ('dba',   'dba@datawarden.local',
     '$2a$10$KSz4x8SnCw//KL792ozZFerRQ.nDxbZGAcZJFnC3pvJn2BmkQWEIS', 'dba',        'active'),
    ('dev',   'dev@datawarden.local',
     '$2a$10$bGgo/vMVP4LUt3jaNPz/MOgDPhtaIv6cd0gNo2xyrO0ikqJPO2BL.', 'developer',  'active')
ON CONFLICT (username) DO UPDATE
    SET password_hash = EXCLUDED.password_hash,
        role          = EXCLUDED.role,
        status        = EXCLUDED.status;


-- ============================================================
-- 5. 验证
-- ============================================================
-- 执行以下查询确认结果，期望：
--   app_user        3 行
--   datasource      0 行（数据源请通过界面登记）
--   grant_request   0 行
--   audit_log       0 行

-- SELECT 'app_user' AS tbl, count(*) FROM app_user
-- UNION ALL SELECT 'datasource',    count(*) FROM datasource
-- UNION ALL SELECT 'grant_record',  count(*) FROM grant_record
-- UNION ALL SELECT 'grant_request', count(*) FROM grant_request
-- UNION ALL SELECT 'audit_log',     count(*) FROM audit_log;


-- ============================================================
-- 部署到生产前必做
-- ============================================================
-- 1. 改掉三个初始账号的密码（admin123 / dba123 / dev123 绝对不能留）
-- 2. 把第 1、3 节的 owner / 授权对象换成真实账号
-- 3. 连接串的 sslmode 从 disable 改为 require
-- 4. **业务账号不要授予 audit_log 的 DELETE / TRUNCATE 权限**。
--    审计防篡改已经从「表上触发器」改为「库账号权限」，见 2.6 节；
--    现在没有任何触发器兜底，权限就是唯一的边界：
--      REVOKE DELETE, TRUNCATE ON audit_log FROM your_app_user;
--    （应用只 INSERT 与 SELECT，这两条权限是多余的）
--
-- 数据源不在本脚本里初始化。执行完脚本后启动服务，用 admin 或 dba 账号
-- 登录界面，在「数据源管理」页登记真实的数据源即可。

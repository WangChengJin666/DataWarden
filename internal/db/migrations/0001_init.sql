-- DataWarden 阶段一建表脚本
-- 本脚本必须幂等：可重复执行而不报错（靠 IF NOT EXISTS）

CREATE TABLE IF NOT EXISTS app_user (
    id            BIGSERIAL PRIMARY KEY,
    username      TEXT        NOT NULL UNIQUE,
    email         TEXT        NOT NULL DEFAULT '',
    password_hash TEXT        NOT NULL,
    role          TEXT        NOT NULL DEFAULT 'developer',
    status        TEXT        NOT NULL DEFAULT 'active',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS datasource (
    id         BIGSERIAL PRIMARY KEY,
    name       TEXT        NOT NULL UNIQUE,
    type       TEXT        NOT NULL,
    host       TEXT        NOT NULL,
    port       INT         NOT NULL,
    db_name    TEXT        NOT NULL DEFAULT '',
    secret_ref TEXT        NOT NULL,
    env        TEXT        NOT NULL DEFAULT 'prod',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS grant_record (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT      NOT NULL REFERENCES app_user(id),
    datasource_id BIGINT      NOT NULL REFERENCES datasource(id),
    scope         TEXT        NOT NULL,
    action        TEXT        NOT NULL DEFAULT 'read',
    expires_at    TIMESTAMPTZ NOT NULL,
    revoked_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_grant_user ON grant_record (user_id) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS audit_log (
    id         BIGSERIAL PRIMARY KEY,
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

-- 审计日志的防篡改触发器**已移除**（迁移 0022），这里不再创建。
--
-- 原实现是 BEFORE UPDATE OR DELETE 的行级触发器，直接 RAISE EXCEPTION。
-- 移除的原因：它让运维无法清理测试数据、无法修正写错的记录，
-- 而它提供的保护其实很有限——TRUNCATE 不受行级触发器约束，
-- 有库权限的人一句话就能清空整张表。安全边界在数据库账号权限上，
-- 不在触发器上。详见 0022_audit_log_drop_immutable_trigger.sql。

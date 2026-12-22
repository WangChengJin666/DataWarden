-- 通知配置改为页面管理（单行配置表）
--
-- 背景：阶段三把钉钉 webhook 与加签密钥放在 env（DINGTALK_WEBHOOK /
-- DINGTALK_SECRET / NOTIFY_BASE_URL），改一次要动机器配置并重启。
-- 现在改成由超级管理员在页面上维护，配置落这张表。
--
-- 安全性取舍（这个表是整个库里凭据密度最高的地方，必须写清楚）：
--   * webhook 的 access_token 与加签密钥都**以明文存放**，与 datasource.password
--     同一口径：平台需要把原值交给钉钉签名，没有它就无法发送。
--     保护责任在「元数据库访问控制 + 备份加密」，不是应用层加密——
--     DATAWARDEN_MASTER_KEY 那套应用层加密已经废弃过一次（迁移 0004），
--     而密钥必然与数据库同机，挡不住拿到整机权限的人，只是让运维多一个
--     会丢的密钥。这里不再重走那条路。
--   * 因此：本表的 SELECT 权限要单独收紧，pg_dump 产物必须加密。
--   * 写操作限 superadmin，每次变更写 notify.config 审计（凭据只记
--     「已设置 / 已清空」，不记值）。
--
-- 为什么是单行表而不是 key-value：
--   通知配置是一个整体（开关 + 凭据 + 对外地址要一起生效），
--   拆成多行后「部分字段更新」会变成多次写、可能出现开关已开而凭据还是旧的
--   中间态。单行 + 一条 UPDATE 保证原子性；id 固定为 1，用 CHECK 钉住。
--
-- ⚠ db.Migrate 没有版本表，**每次服务启动都会重跑本脚本**：
--   * CREATE TABLE IF NOT EXISTS 保证幂等；
--   * 种子行用 ON CONFLICT DO NOTHING，绝不覆盖管理员在页面上改过的值——
--     否则每次重启都会把配置重置回默认（这是这类脚本最容易犯的错）。
--
-- 脚本写法受 db.Migrate 限制：注释只放在文件开头这一块，语句之间不要夹 `--`
-- 注释（pgx 按分号切分后，以 `--` 开头的一段会被整段当注释丢掉）。

CREATE TABLE IF NOT EXISTS notify_settings (
    id          SMALLINT    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    enabled     BOOLEAN     NOT NULL DEFAULT FALSE,
    webhook     TEXT        NOT NULL DEFAULT '',
    secret      TEXT        NOT NULL DEFAULT '',
    base_url    TEXT        NOT NULL DEFAULT '',
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by  BIGINT
);

INSERT INTO notify_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING;
--
-- 注记（0041 之后）：本文件提到的「与 datasource.password 同一口径 / 主密钥那套已废弃」
--   只在写这份迁移时成立。0041 起数据源密码已重新加密存储（见 SECURITY 第 7 节），
--   而 notify_settings 的凭据仍然是明文——两者的口径不再相同。

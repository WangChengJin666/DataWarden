-- 钉钉扫码登录：账号绑定列 + 单行配置表 + OAuth state 表
--
-- 背景：登录页增加钉钉二维码，组织架构内的人扫码即自动建号（developer），
-- 账号名取钉钉手机号；同时保留密码登录，新增账号的密码在首次扫码后由本人设置。
--
-- 绑定键为什么是 unionId 而不是手机号：
--   手机号会被二次放号（离职同事的号码被运营商回收后发给别人）。
--   若按手机号认人，号码的新主人扫码就会继承旧主人的账号与全部授权。
--   unionId 在同一企业内稳定且不会复用，所以它才是身份；手机号只用来
--   生成初始 username，且**之后不再跟随钉钉变化**——username 是账号标识，
--   改名会让审计与工单历史里的名字前后不一致，也会撞上别的账号。
--
-- dingtalk_login_settings 的安全性取舍与 notify_settings 同口径：
--   * app_key / app_secret **明文存放**。平台需要原值去换取用户身份，
--     应用层加密挡不住拿到整机权限的人（密钥必然与数据库同机），
--     只会多一个会丢的密钥。保护责任在元数据库访问控制与备份加密。
--   * 接口永不回显凭据，只回 has_app_key / has_app_secret；
--     每次变更写 dingtalk.config 审计，只记「有 / 无 / 是否变更」，不记值。
--   * 写操作限 superadmin。
--
-- 为什么是单行表：登录配置是一个整体（开关 + 凭据 + 回调地址要一起生效），
--   拆成多行会出现「开关已开、凭据还是旧的」这种中间态。id 固定为 1，用 CHECK 钉住。
--
-- last_sync_count 是「上次**成功**同步时的在职人数」。它不是展示字段，
--   而是 fail-safe 的判据：本次拉到的名单若比它骤降一半以上，视为异常
--   （接口返回残缺集合），**一个账号都不禁用**。没有这一列，那条防线无法实现。
--
-- dingtalk_oauth_state 存扫码流程的一次性 state。放库而不是放内存：
--   内存方案在多副本部署下会随机失败，表现为「偶尔扫码提示 state 无效」，
--   属于最难排查的一类问题。state 一次性消费（DELETE … RETURNING），
--   过期行由同步任务顺带清理。
--
-- ⚠ db.Migrate 没有版本表，**每次服务启动都会重跑本脚本**：
--   * CREATE TABLE / ADD COLUMN / CREATE INDEX 全部 IF NOT EXISTS；
--   * 种子行用 ON CONFLICT DO NOTHING，绝不覆盖管理员在页面上改过的值。
--
-- 脚本写法受 db.Migrate 限制：注释只放在文件开头这一块，语句之间不要夹 `--`
-- 注释（pgx 按分号切分后，以 `--` 开头的一段会被整段当注释丢掉）。

ALTER TABLE app_user ADD COLUMN IF NOT EXISTS dingtalk_unionid  TEXT;
ALTER TABLE app_user ADD COLUMN IF NOT EXISTS dingtalk_bound_at TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS idx_app_user_dingtalk_unionid
    ON app_user (dingtalk_unionid) WHERE dingtalk_unionid IS NOT NULL;

COMMENT ON COLUMN app_user.dingtalk_unionid IS
    '绑定的钉钉 unionId。NULL 表示该账号从未走过钉钉登录，同步任务不会碰它';
COMMENT ON COLUMN app_user.dingtalk_bound_at IS
    '绑定钉钉的时刻，用于排查「这个账号是什么时候绑上的」';

CREATE TABLE IF NOT EXISTS dingtalk_login_settings (
    id              SMALLINT    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    enabled         BOOLEAN     NOT NULL DEFAULT FALSE,
    app_key         TEXT        NOT NULL DEFAULT '',
    app_secret      TEXT        NOT NULL DEFAULT '',
    redirect_uri    TEXT        NOT NULL DEFAULT '',
    sync_enabled    BOOLEAN     NOT NULL DEFAULT FALSE,
    sync_hour       SMALLINT    NOT NULL DEFAULT 2 CHECK (sync_hour BETWEEN 0 AND 23),
    last_sync_at    TIMESTAMPTZ,
    last_sync_count INT         NOT NULL DEFAULT 0,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by      BIGINT
);

INSERT INTO dingtalk_login_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE dingtalk_login_settings IS
    '钉钉扫码登录的单行配置（id 恒为 1）。凭据明文存放，接口只回是否已设置';

CREATE TABLE IF NOT EXISTS dingtalk_oauth_state (
    state      TEXT        PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_dingtalk_oauth_state_expires
    ON dingtalk_oauth_state (expires_at);

COMMENT ON TABLE dingtalk_oauth_state IS
    '扫码流程的一次性 state。消费即删除，过期行由同步任务清理';

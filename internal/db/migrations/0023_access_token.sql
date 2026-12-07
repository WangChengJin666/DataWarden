-- 个人访问令牌：给长期驻留的客户端（MCP / 脚本）用的可撤销凭证
--
-- 背景：现有登录 JWT 12 小时过期、且没有版本号/黑名单，改密与停用都不会
-- 立刻让它失效。把这样的令牌塞进常驻的 AI 客户端配置里，等于给了一份
-- 「12 小时内撤不掉」的凭证，而且每次到期都要人手动去网页复制一次。
--
-- 安全性取舍：
--   * 只存 SHA-256(token) 的十六进制，**明文不落库**。令牌是 32 字节随机串，
--     不存在字典攻击面，所以不用 bcrypt——bcrypt 每次 ~100ms，而每条 MCP 调用
--     都要验一次令牌，这个代价不可接受。（密码才是 bcrypt 的对象。）
--   * prefix 是明文前 8 位，只用于列表里让用户认出「哪个是我的」，
--     不足以凭它鉴权。
--   * 撤销是「查库比对」的即时生效，不需要等缓存过期。
--
-- ⚠ db.Migrate 没有版本表，每次启动都会重跑本脚本：
--   全部语句必须幂等（IF NOT EXISTS）。
--   另外：注释只能放在文件开头这一块，语句之间不要夹 `--`
--   （pgx 按分号切分后，以 `--` 开头的一段会被整段当注释丢掉）。

CREATE TABLE IF NOT EXISTS access_token (
    id           BIGSERIAL   PRIMARY KEY,
    user_id      BIGINT      NOT NULL REFERENCES app_user(id),
    name         TEXT        NOT NULL DEFAULT '',
    prefix       TEXT        NOT NULL DEFAULT '',
    token_hash   TEXT        NOT NULL UNIQUE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ NOT NULL,
    revoked_at   TIMESTAMPTZ
);

-- 注意这里只能判 revoked_at：本脚本执行时 **disabled_at / deleted_at 两列还不存在**
-- （它们是 0024 才加的）。写成三列会让全新库在这一步直接报
-- 「column "disabled_at" does not exist」。
-- 放宽成「三个时间戳全空」的升级由 0024 负责，那里会先补列再按需重建索引。
CREATE INDEX IF NOT EXISTS idx_access_token_user
    ON access_token (user_id, id DESC)
    WHERE revoked_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_access_token_last_used
    ON access_token (last_used_at DESC NULLS LAST);

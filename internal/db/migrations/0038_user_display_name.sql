-- 用户姓名（展示名）
--
-- 背景：app_user 原本只有 username（登录名）。钉钉扫码建号时 username 取的是
-- **手机号**，于是列表、审计、工单里看到的全是号码，认不出谁是谁。
-- 钉钉返回的 nickName 一直拿到了（model.DingTalkIdentity.Name）却没落库。
--
-- 语义边界（重要）：
--   * display_name **只是展示名**，不参与登录、不参与鉴权、不参与任何判定。
--     登录凭据仍是 username + 密码（或钉钉 unionId）。
--   * 审计与工单历史里的 actor_name 仍按**当时的 username** 落库（快照口径不变），
--     改姓名不会让历史记录前后对不上。审计列表额外联表带出当前姓名，仅供辨认。
--   * 允许为空：老账号没有姓名来源，页面回落到 username。
--
-- 为什么 NOT NULL DEFAULT '' 而不是可空：
--   展示字段没有「未知」与「空串」两种语义要区分，可空只会让每个读取点
--   多一次 nil 判断，漏一处就是 JSON 里冒出 null。
--
-- ⚠ db.Migrate 没有版本表，**每次服务启动都会重跑本脚本**：
--   ADD COLUMN 必须带 IF NOT EXISTS（不带的话第二次启动直接报错、迁移整体失败）。
--   脚本写法受 db.Migrate 限制：注释只放在文件开头这一块，语句之间不要夹 `--`
--   注释（pgx 按分号切分后，以 `--` 开头的一段会被整段当注释丢掉）。

ALTER TABLE app_user ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN app_user.display_name IS
    '用户姓名（展示名）。不参与登录与鉴权；为空时界面回落显示 username。'
    '钉钉扫码建号时取钉钉 nickName，超管可在账号管理页修改';

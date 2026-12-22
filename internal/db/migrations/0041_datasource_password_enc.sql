-- 数据源连接密码改为加密存储
--
-- 背景：0004 把密码改成了明文（当时主密钥可能丢失、密文解不开），
-- 元数据库被只读访问 / 备份泄露 / 拖库时，全部凭据一次性泄露。
-- 现在重新引入应用层加密：AES-256-GCM，主密钥来自环境变量
-- DATAWARDEN_MASTER_KEY（缺失或长度不对会直接启动失败）。
--
-- 变更内容：
--   * 新增 password_enc 列，存 secret.Cipher 产出的密文
--     （格式 dwenc:v1:<kid>:<base64url(nonce‖ct‖tag)>）。
--   * **不动 password 列**（迁移只增不改）。老数据由启动时的
--     store.DatasourceStore.BackfillPasswords 加密写入 password_enc
--     并清空 password 列；该回填幂等、可重跑，失败即启动失败。
--   * 读取侧按「密文列非空优先，否则回落明文列」分流，
--     因此回填完成前后行为一致，不存在必须先跑回填才能用的窗口。
--
-- 为什么不在迁移里直接 UPDATE 加密：SQL 里没有主密钥，也不该有。
-- 密钥只进进程内存，加解密一律在 Go 侧做。
--
-- 为什么不给 password 列加 NOT NULL 之外的处理 / 不 DROP 它：
--   * DROP 会丢数据，且本项目迁移只增不改；
--   * 保留它才能让「回填失败」时的旧版本仍能读（回填**完成前**可回滚）。
--     ⚠ 回填成功后明文列已清空，**事实上不可回滚到旧版本**（仓库里没有解密回写工具），
--     升级前请先 `pg_dump -t datasource` 留存。
--     回填完成后该列恒为空串，后续可以在确认所有部署都已升级后再单独清理。
--
-- ⚠ db.Migrate 没有版本表，**每次服务启动都会重跑本脚本**：
--   ADD COLUMN 必须带 IF NOT EXISTS。
--   注释集中放在文件开头这一块（沿用 0040 的写法）。
--
-- ⚠ 与 0003 / 0004 的重跑交互（已逐行核对，安全）：
--   0003 每次启动都会 `ADD COLUMN IF NOT EXISTS password_enc`，0004 只在
--   「有 password_enc 且**无** password」时才 RENAME + 清空。0041 之后 password 列
--   始终存在，0004 的守卫挡住改名，**密文不会被 0004 误清空**。
--   老库上本条的 ADD COLUMN 是 no-op（列已由 0003 反复重建），保留是为了让全新
--   安装与只跑增量迁移的环境都有这一列。

ALTER TABLE datasource ADD COLUMN IF NOT EXISTS password_enc TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN datasource.password_enc IS
    '连接目标库的密码，AES-256-GCM 密文（dwenc:v1:<kid>:<base64url>）。'
    '主密钥来自环境变量 DATAWARDEN_MASTER_KEY；换密钥后老密文解不开，需重新填写。';

COMMENT ON COLUMN datasource.password IS
    '连接目标库的密码（历史明文列）。迁移 0041 起不再写入，'
    '启动时由 BackfillPasswords 加密迁移到 password_enc 后清空；'
    '保留该列仅为兼容回填完成前的读取与旧版本回滚。';

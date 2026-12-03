-- 0022：移除 audit_log 的防篡改触发器，并且**不要再加回来**。
--
-- 被移除的东西（原来在 0001_init.sql 里）：
--   FUNCTION audit_log_immutable()  —— RAISE EXCEPTION 'audit_log is append-only'
--   TRIGGER  audit_log_no_update    —— BEFORE UPDATE OR DELETE ON audit_log
--
-- 为什么移除（三个理由，按重要性排序）：
--
-- 1. **它挡不住真正有权限的人。** TRUNCATE 不受行级触发器约束，
--    任何持有 DELETE 权限的账号一条 TRUNCATE 就能清空整张表，
--    触发器一行都拦不住。真正的保护是数据库账号权限（业务账号不给
--    DELETE/TRUNCATE 权限），把它做在表上只是给运维添堵。
--
-- 2. **它让正常的运维动作无法执行。** 清理测试数据、修正写错的记录
--    （比如把 summary 生成有误的历史行批量重算）、按合规要求删除过期数据，
--    全都要先 DISABLE TRIGGER 再 ENABLE。这个洞一旦开了，保护就已经失效，
--    只是把「直接删」变成「先禁用再删」——多一步，不少人反而会忘记恢复。
--
-- 3. **它给了错误的心理安全感。** 读到「audit_log 写入后不可篡改」
--    的人会以为审计完整性有保证，实际上库权限、备份、导出都可能绕开它。
--
-- 现在靠什么保证审计可信（这些不会因为删触发器而失效）：
--   - 写入只走 internal/audit.Logger，业务代码没有 UPDATE/DELETE 审计表的地方；
--   - 平台不提供任何「删除审计记录」的接口，管理页面也是纯只读；
--   - audit_log 只增不查改，读侧（store.AuditStore）连写方法都没有。
--
-- 目录约定：迁移按文件名顺序全部重跑（db.Migrate 无版本表），
-- 所以 0001_init.sql 里创建触发器的段落已同步删除，否则每次启动都会
-- 把它加回来、这个 DROP 成了白做。**新增迁移一律不要创建审计表触发器**。

DROP TRIGGER IF EXISTS audit_log_no_update ON audit_log;
DROP FUNCTION IF EXISTS audit_log_immutable();

COMMENT ON TABLE audit_log IS '审计日志。只由 internal/audit.Logger 追加写入；不设防篡改触发器（理由见迁移 0022），访问控制靠数据库账号权限。';

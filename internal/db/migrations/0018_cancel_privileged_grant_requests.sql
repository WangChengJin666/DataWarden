-- 授权申请：清理管理角色自己提交的待审批单
--
-- 背景：dba / superadmin 对所有数据源本来就免授权（内置策略 ds:*:*:*），
-- 他们提交的授权申请没有意义；而审批侧对「自己审自己」有刻意保留的拦截
-- （见 grant_request_handler.go 的 Approve），所以这类单子自己批不了——
-- 系统里还有其他 active dba 时别人能批，但批出来只是一条多余的授权；
-- 只有一个 dba 时则永远 pending。两种情况下它都会一直挂在待审批列表里，
-- 并通过 AppliedDatasourceIDs 把该数据源对申请人标成「已申请」。
--
-- 提交侧已经在 handler 里拒绝了新单（Role.IsPrivileged 返回 409），
-- 这里只负责把存量清掉。
--
-- ⚠ 时间界不是可选项，而是本脚本正确性的前提。
-- db.Migrate 没有版本表，**每次服务启动都会重跑全部迁移脚本**。
-- 如果不加时间界，那么每一次重启都会按「那一刻的角色」重新裁决历史单据：
-- 某人当开发者时提交的 pending 单，后来被临时提升为 dba，下次重启时
-- 这条本来能正常审批的单子就会被静默作废（迁移不写审计，事后无从发现）。
-- 加 cut_off 后语义变成「只清上线之前就已经存在的管理角色单」，
-- 这正是「清理存量」该有的范围，也是脚本可重复执行而不改变结论的原因。
-- cut_off 取 2026-12-02，即本次改动上线之日：此后的管理角色单由 handler
-- 在提交时挡掉，不需要、也不应该再由迁移去改。
--
-- 其他取舍：
--   * 只清 status='pending'。approved 的申请单（若带 grant_id）对应一条真实
--     grant_record，把它改成别的状态会造成「申请单已取消、授权却还在」的错位；
--     回收那些多余授权属于「授权管理」页的动作，不该由迁移替人做决定。
--   * 额外要求 grant_id IS NULL：pending 单理论上不该有 grant_id，但历史上
--     若有人手工改过状态，带上这个条件可以避免「状态改了、授权没动」。
--   * 置为 'canceled' 而不是物理删除：grant_request 是「谁在什么时候申请过
--     什么」的事实，审计日志里的 request_id 要能对上，删掉就成了悬空引用。
--   * 只改 status，不碰 reviewer_id / reviewed_at / review_comment：
--     这条单没有任何人审过，写上时间是给审计留下假事实。
--
-- 角色清单必须与 model.Role.IsPrivileged() 保持一致（当前是 dba / superadmin）。
-- 迁移脚本没法调用 Go 代码，加管理角色时记得同步改这里，
-- 同时改 internal/db/migrate_test.go 的 TestMigrate_CancelsPrivilegedPendingRequests。
--
-- 脚本写法受 db.Migrate 限制，改这个文件时务必遵守：
--   1) 注释只放在文件开头这一块；语句之间不要夹 `--` 注释——pgx 在简单查询
--      协议下按分号切分整段脚本，切出来以 `--` 开头的一段会被整段当注释丢掉，
--      表现为「脚本执行成功、改动却没生效」；
--   2) 不要用反斜杠（`E'\n'` 之类），换行一律用 chr(10) 拼。

UPDATE grant_request gr
   SET status = 'canceled'
 WHERE gr.status = 'pending'
   AND gr.grant_id IS NULL
   AND gr.created_at < TIMESTAMPTZ '2026-12-02 00:00:00+08'
   AND EXISTS (
       SELECT 1
         FROM app_user u
        WHERE u.id = gr.user_id
          AND u.role IN ('dba', 'superadmin')
   );

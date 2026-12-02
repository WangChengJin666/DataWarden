-- 授权申请：清理管理角色自己提交的待审批单
--
-- 背景：dba / superadmin 对所有数据源本来就免授权（内置策略 ds:*:*:*），
-- 他们提交的授权申请没有意义；而审批侧对「自己审自己」有刻意保留的拦截
-- （见 grant_request_handler.go 的 Approve），所以这类单子永远批不掉——
-- 只会一直挂在授权审批的待审批列表里，还会通过 AppliedDatasourceIDs
-- 把该数据源对申请人标成「已申请」，让他在申请页上再也点不动这一行。
--
-- 提交侧已经在 handler 里拒绝了新单（Role.IsPrivileged 返回 403），
-- 这里只负责把存量清掉。
--
-- 语义选择：
--   * 只清 status='pending'。approved 的申请单对应一条真实 grant_record，
--     把它改成别的状态会造成「申请单已取消、授权却还在」的错位；回收那些
--     多余的授权属于「授权管理」页的动作，不该由迁移替人做决定。
--   * 置为 'canceled' 而不是物理删除：grant_request 是「谁在什么时候申请过
--     什么」的事实，审计日志（grant.approve / grant.cancel 等）里的 request_id
--     要能对上，删掉就成了悬空引用。
--   * 只改 status，不碰 reviewer_id / reviewed_at：reviewed_at 有值意味着
--     「有人审过」，而这条单子实际上没有任何人审批，写上是给审计留下假事实。
--     review_comment 一并留空，同上。
--
-- 幂等脚本，可重复执行（第二次执行时已没有 status='pending' 的管理角色单）。
--
-- 脚本写法受 db.Migrate 限制，改这个文件时务必遵守：
--   1) 注释只放在文件开头这一块；语句之间不要夹 `--` 注释——pgx 在简单查询
--      协议下按分号切分整段脚本，切出来以 `--` 开头的一段会被整段当注释丢掉，
--      表现为「脚本执行成功、改动却没生效」；
--   2) 不要用反斜杠（`E'\n'` 之类），换行一律用 chr(10) 拼。

UPDATE grant_request gr
   SET status = 'canceled'
 WHERE gr.status = 'pending'
   AND EXISTS (
       SELECT 1
         FROM app_user u
        WHERE u.id = gr.user_id
          AND u.role IN ('dba', 'superadmin')
   );

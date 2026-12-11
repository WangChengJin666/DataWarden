-- 钉钉绑定唯一索引：把「空串与纯空白串」从「已绑定」里排除出去
--
-- 背景：0029 建的唯一索引谓词只判 `dingtalk_unionid IS NOT NULL`，而账号侧的
-- 读 / 写口径早已把空串当成「从未绑定」：
--   * resolveOnce 的分支 2 用 `strings.TrimSpace(*bound) != ""` 判「绑过别人没有」；
--   * BoundActiveUsers / DisableByUnionID 用 btrim 判「已绑定」。
-- 索引谓词与这两处不一致的后果：一旦有人手工（或将来加解绑功能）写入空串，
-- 该账号既不受唯一约束保护（两个空串可以并存），又会被同步任务当成已绑定、
-- 因 `members[""]` 查不到而每晚被反复停用。
--
-- ⚠ **btrim 必须带第二参数**：默认的 `btrim(x)` 只裁 ASCII 空格，而 Go 的
--   strings.TrimSpace 还裁 \t \n \v \f \r U+0085 U+00A0 U+1680 U+2000..U+200A
--   U+2028 U+2029 U+202F U+205F U+3000。口径不一致时，只含这些字符的 unionId
--   会在读（Go）与写 / 索引（SQL）之间分叉：Go 判「从未绑定」→ 继续 UPDATE →
--   SQL 守卫判「已绑定」→ 命中 0 行 → 三次重试同样失败 → 永久 500。
--   下面这个字面量与 internal/store/dingtalk_login_store.go 的 dingtalkBlankChars
--   **逐字相同**，改一处必须改另一处。
--
-- ⚠ db.Migrate 没有版本表，每次启动都会重跑本脚本：语句必须幂等。
--   注释只能放在文件开头这一块，语句之间不要夹 `--`。
-- ⚠ **不能写成无条件的 DROP INDEX + CREATE INDEX**（每次启动都白重建一次索引，
--   pg_class 的 OID 单调增长）。必须先看索引现在是什么形状，形状不对才重建，
--   与 0024 同一写法。
-- ⚠ 形状判据**不能依赖 indexdef 的渲染文本**来判断表名与唯一性：
--   `pg_get_indexdef` 走 ruleutils，是否带 schema 取决于该关系对当前 search_path
--   是否可见，PG 版本与连接配置一变渲染形态就变，判据随之失配 → 每次启动重建索引。
--   表与唯一性一律走 `pg_index` / `pg_class` 的目录列（indrelid、indisunique、
--   relnamespace），与渲染形态无关。
-- ⚠ 判据必须能区分「带空白集的 btrim」与「默认 btrim」：两者渲染出来都含
--   `btrim(` 与 `dingtalk_unionid`，只查这两个片段会让**上一版的默认 btrim 索引**
--   被判为形状正确、永不重建（实测踩过：四条只含 Unicode 空白的 unionId 撞 23505）。
--   所以这里查的是 `btrim(dingtalk_unionid, ` 这个**带第二参数**的形态。
--   列类型若从 text 变成 varchar，indexdef 会渲染成 `btrim((dingtalk_unionid)::text, ...)`，
--   两种前缀都登记，避免因此每次启动都重建。
-- ⚠ **空白集的内容不由本判据守**：把 U+00A0 / U+3000 写进判据会让「任何对空白集的
--   合法调整」都变成每次启动重建索引。空白集的正确性由
--   internal/store 的 TestDingTalkBlankChars_* 三条单测守（逐字符比对 unicode.IsSpace
--   全集，并断言本文件里的字面量与 dingtalkBlankChars 逐字相同）。
--   （判据若永远不成立，索引会被每次启动重建一次——由
--    internal/db 的 TestMigrate_UnionIDIndexNotRebuiltEveryRun 守住；
--    「形状不对必须重建」由 TestMigrate_UnionIDIndexRebuiltWhenShapeWrong 守住。）

DO $dw$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM pg_index i
          JOIN pg_class c ON c.oid = i.indexrelid
         WHERE c.relnamespace = 'public'::regnamespace
           AND c.relname = 'idx_app_user_dingtalk_unionid'
           AND NOT (
                i.indisunique
                AND i.indrelid = 'public.app_user'::regclass
                AND (
                     pg_get_indexdef(i.indexrelid) LIKE '%btrim(dingtalk_unionid, %'
                  OR pg_get_indexdef(i.indexrelid) LIKE '%btrim((dingtalk_unionid)::text, %'
                )
           )
    ) THEN
        DROP INDEX public.idx_app_user_dingtalk_unionid;
    END IF;
END
$dw$;

CREATE UNIQUE INDEX IF NOT EXISTS idx_app_user_dingtalk_unionid
    ON public.app_user (dingtalk_unionid)
    WHERE dingtalk_unionid IS NOT NULL AND btrim(dingtalk_unionid, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000') <> '';

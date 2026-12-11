-- 钉钉相关迁移的勘误与补充（本文件含幂等的 COMMENT ON 语句）
--
-- 迁移**只增不改**：0029 / 0030 / 0031 已经发出去，不能就地改，注释也不行。
-- 发现它们的说明有遗漏或不准确时，一律在这里补。
--
-- 1) **「pgx 按分号切分」这个说法是错的**（0029 与 0030 的开头都这么写）
--    internal/db/pool.go 的 Migrate 是 `conn.Exec(ctx, string(sqlBytes))`：
--    没有参数时 pgx 走**简单协议**，整份文件作为**一条**查询发给服务端，
--    由 PostgreSQL 自己解析多语句，客户端不做任何切分。
--    两条现成的证据：
--      * 0030 里那个 `DO $dw$ … END $dw$;` 块内部就有分号，按分号切会直接切碎，
--        而它一直跑得好好的；
--      * 0031 整份只有注释，跑起来得到 EmptyQueryResponse（空查询）而不是报错。
--    所以「语句之间夹 `--` 注释会被整段当注释丢掉」并不成立——简单协议下它是安全的。
--    **但约定本身继续保留**（注释集中在文件开头，语句区保持干净）：
--    理由不是「会坏」，而是读迁移的人不需要在语句中间找说明；
--    而且这条约定不依赖对 pgx 行为的推断，推断错了也不会因此改坏任何东西。
--
-- 2) **0029 的「state 一次性消费（DELETE … RETURNING）」与实现不符**
--    internal/store 的 ConsumeState 是
--    `DELETE … WHERE state = $1 AND expires_at > now()` 加 `tag.RowsAffected() == 0`
--    判「无效 / 过期 / 已被消费」，**没有 RETURNING**。
--    照那句注释去代码里找 RETURNING 会找不到。
--
-- 3) **0030 背景里的「读 / 写口径」清单不全**
--    0030 只列了 resolveOnce 分支 2 的 Go 判据、BoundActiveUsers、DisableByUnionID。
--    实际用到「空串 / 纯空白串 = 从未绑定」这个口径的一共五处代码 + 一处索引：
--      a. resolveOnce 分支 1 的 SELECT —— 带 `btrim(...) <> ''`，目的是让规划器
--         用上 0030 建的部分索引（不带这个条件就全表扫 app_user）；
--      b. resolveOnce 分支 2 的 Go 判据 `strings.TrimSpace(*bound) != ""`；
--      c. resolveOnce 分支 2 绑定 UPDATE 的守卫 `IS NULL OR btrim(...) = ''`
--         （命中 0 行 → errBindRaced → 重试；守卫只认 NULL 会让被手工写成空串的
--          账号永久绑不上）；
--      d. BoundActiveUsers 的 WHERE；
--      e. DisableByUnionID 的 WHERE；
--      f. 0030 自己的索引谓词。
--    改空白集字面量时（见 0031 第 1 条）这六处要一起看。
--
-- 4) **本文件的两条 COMMENT ON 修正库内的旧说明**
--    `COMMENT ON` 天然幂等（每次启动重跑只是把同一段文字再写一遍），
--    不产生任何对象变化，也不会像 DROP + CREATE 那样让 pg_class 的 OID 单调增长。
--
-- ⚠ db.Migrate 没有版本表，每次启动都会重跑本脚本：语句必须幂等。

COMMENT ON TABLE dingtalk_oauth_state IS
    '扫码流程的一次性 state。消费即删除；过期行由 internal/store 的 NewState 每次取 state 时顺带 DELETE（走 expires_at 索引），不依赖同步任务——同步任务在「只开扫码登录、不开离职同步」的部署里根本不跑';

COMMENT ON COLUMN app_user.dingtalk_unionid IS
    '绑定的钉钉 unionId。NULL、空串与纯空白串一律表示该账号从未走过钉钉登录（读、写、唯一索引三处同口径，见迁移 0030 与 0032），同步任务不会碰它';

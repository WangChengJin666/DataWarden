-- PostgreSQL 多库：数据源不再绑定单个 database
--
-- 背景：PostgreSQL 的一条连接只绑定一个 database（DSN 的 dbname），而一个
-- 账号常常对实例上多个 database 有 CONNECT 权限。原先登记数据源必须填库名，
-- 等于逼 DBA 为每个 database 建一条数据源（host/port/账号/密码全部重复）。
--
-- 本次把 PG 数据源从「一个数据源 = 一个 database」改成「一个数据源 = 一个实例」：
--
--   * datasource.db_name 降级为**引导库**，可空，留空时 adapter 用 postgres。
--     它只用于测试连接与探库——pg_database 是共享目录，连上任意一个库就能
--     列出实例上全部库——**不参与查询语义**。
--   * datasource.db_whitelist 是库白名单。留空 = 自动发现实例上该账号可
--     CONNECT 的全部库；非空 = 只允许这些库。
--
-- 鉴权：PG 的鉴权对象从四段 ds:<id>:<schema>:<表> 变成五段
-- ds:<id>:<db>:<schema>:<表>。Casbin 的 keyMatch 取**策略侧**第一个 `*`
-- 之前的部分作为前缀、请求对象必须以它开头，因此：
--   * 内置策略 ds:*:*:* 的前缀是 "ds:"；
--   * 整源授权 ds:<id>:*:* 的前缀是 "ds:<id>:"；
-- 两者对五段对象照样命中，**存量授权不需要任何迁移**。
--
-- 迁移 0008 每次启动都把生效中的 grant_record.scope 收成 '*'，所以库里
-- 不存在库级 / 表级授权——这是「四段策略不会误命中五段请求」的唯一保证。
--
-- 注意手工插库级策略时的实际语义（早先这里写「四段策略对五段请求不匹配、
-- 是 fail-closed」，**不准确**）：带 `*` 的四段策略 ds:<id>:<db>:* 的前缀是
-- "ds:<id>:<db>:"，对五段对象 ds:<id>:<db>:<schema>:<表> **照样命中**
-- （等价于「该库下全部 schema」）；只有不含 `*` 的表级策略才因全等要求而不匹配。
-- 也就是说手工插一条库级授权后、在下次重启把它收成 '*' 之前，它是**生效**的。
--
-- 工单：change_ticket.database 对 PG 存的是 schema（见迁移 0011 的注释），
-- 没有 database 维度。新增 db_name 列存 PG 的目标 database。
-- **存量行留空**，执行时按「没有执行」拒绝并提示重新提交——绝不回落引导库，
-- 那会把语句落在建单时根本没打算改的库上。
--
-- 幂等脚本，可重复执行（db.Migrate 无版本表，每次启动重跑全部脚本）。

ALTER TABLE datasource   ADD COLUMN IF NOT EXISTS db_whitelist TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE change_ticket ADD COLUMN IF NOT EXISTS db_name      TEXT   NOT NULL DEFAULT '';

COMMENT ON COLUMN datasource.db_whitelist IS
    'PostgreSQL 库白名单：留空 = 自动发现实例上该账号可 CONNECT 的全部库；非空 = 只允许这些库。其它数据源类型忽略此列。';
COMMENT ON COLUMN datasource.db_name IS
    'PostgreSQL 的引导库，可空（留空用 postgres）：只用于测试连接与探库，不参与查询语义。MySQL 是默认库（可空），MongoDB 是默认库（必填），Redis 不绑定 db。';
COMMENT ON COLUMN change_ticket.db_name IS
    'PostgreSQL 的目标 database。存量工单为空，执行时按「没有执行」拒绝，需重新提交。其它数据源类型为空。';

-- ============================================================
-- Docker 演示环境的初始账号
-- ============================================================
-- 与 scripts/init.sql 的区别（**职责不同，不要混用**）：
--
--   scripts/init.sql   需要**超级用户**，会 CREATE DATABASE、改 owner。
--                      用于在裸机上一次性准备实例（建库 + 建表 + 建账号）。
--   docker/seed-users.sql（本文件）
--                      只插初始账号，不建库、不改权限、不建表。
--                      配合 docker-compose 使用：库由 compose 的 POSTGRES_DB 建好，
--                      表由**应用启动时的迁移**建好，本脚本只补「迁移不会创建」的
--                      那 3 个演示账号。
--
-- ⚠ 执行前置条件：app_user 表必须已存在。
--   迁移在**应用启动时**跑（cmd/server/main.go 里 db.Migrate 早于
--   srv.ListenAndServe），所以本脚本必须在应用起来之后执行。
--   **绝不能**挂在 postgres 的 /docker-entrypoint-initdb.d 下——那是数据库
--   首次初始化阶段，应用还没启动，app_user 表根本不存在，脚本必报
--   «relation "app_user" does not exist»；而 initdb 阶段的脚本一旦失败，
--   PostgreSQL 会以非零码退出并停在半初始化状态，整个 compose 起不来。
--
--   正确用法：docker-compose.yml 里的 seed 服务，
--   depends_on backend: { condition: service_healthy } —— 后端健康即代表迁移已跑完。
-- ============================================================

-- 幂等且**不覆盖已有账号**：
--   DO NOTHING 而不是 DO UPDATE。
--   这是刻意的——安装者登录后第一件事往往就是改掉 admin123 这种公开弱口令，
--   如果这里是 DO UPDATE，每次 `docker compose up` 都会把密码重置回 admin123，
--   等于把改过的密码悄悄冲掉。而 seed 服务的 restart 是 "no"，正常不会重跑；
--   DO NOTHING 保证即使有人手工重跑（或改成常驻），也不会破坏已改的密码。
--   要在演示环境恢复初始密码，直接 docker compose down -v 清库重来。
INSERT INTO app_user (username, email, password_hash, role, status)
VALUES
    ('admin', 'admin@datawarden.local',
     '$2a$10$Cyv4Hc8a3XybCB6hJbgHD.jtMIu5xBt1LCHnSpwR.FSqatpI2vGFS', 'superadmin', 'active'),
    ('dba',   'dba@datawarden.local',
     '$2a$10$KSz4x8SnCw//KL792ozZFerRQ.nDxbZGAcZJFnC3pvJn2BmkQWEIS', 'dba',        'active'),
    ('dev',   'dev@datawarden.local',
     '$2a$10$bGgo/vMVP4LUt3jaNPz/MOgDPhtaIv6cd0gNo2xyrO0ikqJPO2BL.', 'developer',  'active')
ON CONFLICT (username) DO NOTHING;

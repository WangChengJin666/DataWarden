-- ============================================================
-- Docker 演示环境的初始账号
-- ============================================================
-- 与 scripts/init.sql 的区别（**不要混用**）：
--
--   scripts/init.sql   需要**超级用户**，会 CREATE DATABASE、改 owner。
--                      用于在裸机上一次性准备实例。
--   docker/seed-users.sql（本文件）
--                      只插初始账号，不建库、不改权限。
--                      配合 docker-compose 使用：库由 compose 里的
--                      POSTGRES_DB 建好，表由应用启动时的迁移建好，
--                      本脚本只补「迁移不会创建」的那 3 个演示账号。
--
-- ⚠ 执行前置条件：app_user 表必须已存在。
--   迁移是在**应用启动时**跑的，而本脚本由 compose 的 initdb 阶段执行——
--   那时应用还没起来，表也还没有。
--   所以本脚本**不能**挂在 /docker-entrypoint-initdb.d 下。
--   正确用法见 docker-compose.yml 里 seed 服务的注释：
--   等 backend 健康后再跑一次（compose 的 depends_on 已保证顺序）。
-- ============================================================

-- 幂等：重复执行只会重置这 3 个账号的密码与角色，不影响其他数据
INSERT INTO app_user (username, email, password_hash, role, status)
VALUES
    ('admin', 'admin@datawarden.local',
     '$2a$10$Cyv4Hc8a3XybCB6hJbgHD.jtMIu5xBt1LCHnSpwR.FSqatpI2vGFS', 'superadmin', 'active'),
    ('dba',   'dba@datawarden.local',
     '$2a$10$KSz4x8SnCw//KL792ozZFerRQ.nDxbZGAcZJFnC3pvJn2BmkQWEIS', 'dba',        'active'),
    ('dev',   'dev@datawarden.local',
     '$2a$10$bGgo/vMVP4LUt3jaNPz/MOgDPhtaIv6cd0gNo2xyrO0ikqJPO2BL.', 'developer',  'active')
ON CONFLICT (username) DO UPDATE
    SET password_hash = EXCLUDED.password_hash,
        role          = EXCLUDED.role,
        status        = EXCLUDED.status;

-- 数据源「免申请查询」开关
--
-- 背景：开发者要查某个数据源，必须先在「申请授权」页提交申请、由 DBA 审批，
-- 审批通过后才写 grant_record 并生成 Casbin 策略。对测试库、字典库这类
-- 「谁查都无所谓」的数据源，这套流程是纯负担：DBA 反复批同一类单，
-- 开发者等审批才能查一条 SELECT。
--
-- 语义（重要）：
--   * open_query = true 表示**所有开发者无需申请即可查询该数据源**，
--     效果与「拿到该数据源的整源授权」完全等价：库级/表级/Redis key 级
--     鉴权全部放行，元数据补全、SQL 连库校验、提交变更工单、结果导出
--     一并放行（导出是本开关的显式选择，见 httpapi 导出闸门）。
--   * 只影响 developer。dba / superadmin 本来就靠内置策略 ds:*:*:* 免授权，
--     与本列无关。
--   * **不写 grant_record**：授权表仍然只记录「审批通过」这一种来源。
--     开关是数据源自身的属性，实现上落成一条按角色（developer）授予的
--     Casbin 策略（见 authz.AddOpenDatasourcePolicies / authz.OpenPolicySubject），
--     因此它与普通授权
--     在判定层走同一条路径，不存在第二套事实。
--   * 关掉开关立即失效：策略每次重建都按当前列值重算，不留残留。
--
-- 为什么 NOT NULL DEFAULT false：默认必须是「需要申请」，升级后行为不变；
-- 可空只会让每个读取点多一次 nil 判断，漏一处就是 JSON 里冒出 null。
--
-- ⚠ db.Migrate 没有版本表，**每次服务启动都会重跑本脚本**：
--   ADD COLUMN 必须带 IF NOT EXISTS（不带的话第二次启动直接报错、迁移整体失败）。
--   注释仍集中放在文件开头这一块：db.Migrate 是整文件 conn.Exec（多语句与
--   `--` 注释都能正常执行），但把说明夹在语句之间会让「这条语句到底做什么」
--   在 diff 里难以对应，后续迁移沿用同一写法即可。

ALTER TABLE datasource ADD COLUMN IF NOT EXISTS open_query BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN datasource.open_query IS
    '免申请查询开关。true 时所有 developer 无需申请即可查询该数据源，'
    '效果等同整源授权（含元数据、提交变更工单、结果导出）；'
    '不写 grant_record，实现为按 developer 角色授予的 Casbin 策略。';

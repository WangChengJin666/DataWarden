import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  Button,
  Card,
  DatePicker,
  Descriptions,
  Empty,
  Input,
  Select,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import { ReloadOutlined, SearchOutlined } from '@ant-design/icons'
import dayjs, { type Dayjs } from 'dayjs'
import { listAuditActions, listAuditLogs } from '@/api/client'
import type { AuditLogEntry } from '@/api/types'
import { reportError } from '@/api/reportError'

const { Text, Paragraph } = Typography
const { RangePicker } = DatePicker

const PAGE_SIZE = 50

/** 角色中文名。与 AppLayout 的 roleLabels 同口径。 */
const roleLabels: Record<string, string> = {
  developer: '开发者',
  dba: 'DBA',
  superadmin: '超管',
}

/**
 * 审计动作 → 中文说明 + 标签色 + 一句话摘要模板。
 *
 * `summary` 是这一页可读性的核心：直接把 detail 的 JSON 摊给用户看，
 * 得到的是 `{"ticket_id":12,"database":"shop","statements":2}` 这种
 * 只有写代码的人看得懂的东西。摘要把关键字段挑出来拼成
 * 「工单号 12 · 目标库 shop · 语句条数 2」，一眼能扫过去。
 *
 * 模板里的 {字段名} 引用 detail 的原始 key，取不到就整段略过，
 * 所以同一模板对不同动作的残缺 detail 也不会显出「undefined」。
 */
type ActionMeta = {
  label: string
  color: string
  summary?: string
}

const actionMeta: Record<string, ActionMeta> = {
  // ---- 查询 ----
  'query.execute': { label: '执行查询', color: 'blue', summary: '库 {database} · 返回 {row_count} 行 · 耗时 {elapsed_ms}' },
  'query.failed': { label: '查询失败', color: 'volcano', summary: '库 {database}' },
  'query.denied': { label: '查询被拒', color: 'red', summary: '库 {database} · 无权限' },
  'mongo.execute': { label: '执行 Mongo 查询', color: 'blue', summary: '{op} {collection} · 返回 {row_count} 条 · 耗时 {elapsed_ms}' },
  'mongo.failed': { label: 'Mongo 查询失败', color: 'volcano', summary: '{op} {collection}' },
  'mongo.denied': { label: 'Mongo 查询被拒', color: 'red', summary: '{collection} · 无权限' },
  // 与后端 summaryTemplates 逐字对齐（logger.go 要求两端同步，前端这份还负责
  // 历史记录重算）。key / pattern 写成**带字面量的非独占段**：独占段会查
  // summaryPrefix，key / pattern 在那里没有显式配置，会回落到 detailLabels
  // 渲染成「键名 user:1」，与后端算出的裸值不一致。
  'redis.execute': { label: '执行 Redis 查询', color: 'blue', summary: 'db {db} · key {key} · pattern {pattern} · 返回 {row_count}' },
  'redis.failed': { label: 'Redis 查询失败', color: 'volcano', summary: 'db {db} · key {key} · pattern {pattern} · 实际连上 {target_db}' },
  'redis.denied': { label: 'Redis 查询被拒', color: 'red', summary: 'db {db} · key {key} · pattern {pattern} · 无权限' },
  // 这三条没有 pattern 形态（Key 是必填），但 {key} 同样不能写成独占段。
  'redis.change_preview': { label: '读取工单界面值', color: 'cyan', summary: 'db {db} · key {key}' },
  'redis.change_preview_denied': { label: '读取工单界面值被拒', color: 'red', summary: 'db {db} · key {key}' },
  'redis.change_preview_failed': { label: '读取工单界面值失败', color: 'volcano', summary: 'db {db} · key {key}' },

  // ---- 导出（数据外带，单独一档颜色） ----
  'export.sql': { label: '导出查询结果', color: 'geekblue', summary: '库 {database} · 导出 {row_count} 行 · {bytes}' },
  'export.mongo': { label: '导出 Mongo 结果', color: 'geekblue', summary: '{collection} · 导出 {row_count} 条 · {bytes}' },
  'export.redis': { label: '导出 Redis 结果', color: 'geekblue', summary: 'db {db} · {keys} · {bytes}' },

  // ---- 授权 ----
  // 注意：提交申请本身没有单独的审计 action，它的留痕是那条通知
  // （notify.send + event=grant.submit）。这个条目用于前端把通知记录
  // 也翻译成「提交授权申请」，所以模板只引用确实存在于 detail 里的字段。
  'grant.submit': { label: '提交授权申请', color: 'gold', summary: '{request_id} · {datasource_id}' },
  // detail 里只有 user_id（grant_request_handler.go），没有 target_user——
  // 写成 {target_user} 会取不到值、整段（含「批给」）被 renderSummary 丢弃。
  'grant.approve': { label: '审批通过授权', color: 'green', summary: '申请单 #{request_id} · 批给 {user_id} · {days} · {can_export}' },
  'grant.reject': { label: '驳回授权申请', color: 'orange', summary: '申请单 #{request_id}' },
  'grant.cancel': { label: '撤回授权申请', color: 'default', summary: '申请单 #{request_id}' },
  'grant.revoke': { label: '收回授权', color: 'red', summary: '{grant_id} · 对象 {target_user} · {scope}' },
  'grant.set_export': { label: '调整导出权限', color: 'orange', summary: '授权 #{grant_id} · 对象 {target_user} · {can_export}' },

  // ---- 数据变更工单 ----
  'change.submit': { label: '提交变更工单', color: 'gold', summary: '工单 #{ticket_id} · 库 {database} · {statements}' },
  // 流转：一张单被复制到另一个同类型数据源上。审计里 object 仍是**源单**
  // （auditObjectFor 取 ticket_id），所以摘要以源单号打头，再点出目标单号——
  // 只看 {ticket_id} 的话，人会把这张新单当成原单的又一次提交。
  //
  // 模板里**不给这两个键留独占段**（不写成 `{ticket_id} · {target_ticket_id}`）：
  // 独占段会走 summaryPrefix 套上「工单 #」，结果是「工单 #12 · 工单 #24」，
  // 而这里要区分的是「源单」与「新单」，套同一个前缀反而读不出来。
  // 模板里的 `#` 必须与后端 summaryTemplates 逐字一致（后端 logger.go 那边
  // 也是手写的 `#{...}`）。历史记录 summary 为空、走前端模板重算时，
  // 少了 `#` 就会显示成「源单 12 → 新单 24」，而同列表里新记录是
  // 「源单 #12 → 新单 #24」——同一行两种口径（第 15 轮复核 High 2）。
  // badgePrefix 只有 target_user / datasource_id，管不到工单号。
  // 这条是**主模板**：新单记在 target_ticket_id。历史记录没有这个字段、那时 ticket_id 记的是新单，
  // 由 summaryVariantOf 换成另一条占位符不同的模板——两套是故意的，别统一（会渲染成
  // 「源单 #12 → 新单 #12」）。
  'change.promote': { label: '流转到其他数据源', color: 'cyan', summary: '源单 #{ticket_id} → 新单 #{target_ticket_id} · 库 {database}' },
  // 被拒的流转尝试与成功的流转分开成两个动作：混在一起会让
  // 「按动作统计流转次数」失真。摘要只给主题，理由在详情里。
  'change.promote_denied': { label: '流转被拒', color: 'orange', summary: '工单 #{ticket_id} · {reason}' },
  'change.approve': { label: '审批通过工单', color: 'green', summary: '工单 #{ticket_id} · 库 {database} · {statements}' },
  'change.approve_deferred': { label: '审批通过（待执行）', color: 'green', summary: '工单 #{ticket_id}' },
  'change.reject': { label: '驳回工单', color: 'orange', summary: '工单 #{ticket_id}' },
  'change.cancel': { label: '取消工单', color: 'default', summary: '工单 #{ticket_id}' },
  'change.execute': { label: '执行变更', color: 'purple', summary: '{ticket_id} · 库 {database} · {seq} · 影响 {affected_rows} · 耗时 {elapsed_ms}' },
  'change.executed': { label: '变更执行完成', color: 'green', summary: '{ticket_id} · {seq} · 影响 {affected_rows}' },
  'change.failed': { label: '变更执行失败', color: 'red', summary: '{ticket_id} · 库 {database} · {seq}' },
  'change.partial_failed': { label: '变更部分失败', color: 'volcano', summary: '工单 #{ticket_id}' },
  'change.rollback': { label: '回滚变更', color: 'magenta', summary: '{ticket_id} · 库 {database} · {seq} · 影响 {affected_rows}' },
  'change.rolled_back': { label: '回滚完成', color: 'green', summary: '{ticket_id} · {seq} · 影响 {affected_rows}' },
  'change.rollback_failed': { label: '回滚失败', color: 'red', summary: '{ticket_id} · {seq}' },
  'change.recover': { label: '重试该条语句', color: 'orange', summary: '{ticket_id} · {seq}' },
  'change.skip_rollback': { label: '确认无需回滚', color: 'cyan', summary: '{ticket_id} · {seq}' },
  // 定时执行的两条必须与后端 summaryTemplates 逐字一致（含 `#`）：
  // 历史记录的 summary 为空时前端会用这里的模板重算，
  // 少了 `#` 就会显示成「工单 31」而新记录是「工单 #31」。
  'change.schedule_fired': { label: '定时执行已触发', color: 'geekblue', summary: '工单 #{ticket_id} · 库 {database}' },
  'change.schedule_missed': { label: '定时执行漏跑', color: 'orange', summary: '工单 #{ticket_id} · 库 {database} · 计划时间已过' },

  // ---- 数据源 ----
  'datasource.create': { label: '新增数据源', color: 'geekblue', summary: '「{name}」· {type} · {host}' },
  'datasource.update': { label: '修改数据源', color: 'gold', summary: '「{name}」· {password_reset}' },
  'datasource.delete': { label: '删除数据源', color: 'red' },
  'datasource.test': { label: '测试数据源连接', color: 'cyan', summary: '主机 {host} · {ok}' },
  'datasource.databases': { label: '拉取库列表', color: 'default', summary: '共 {count}' },
  'datasource.schemas': { label: '拉取 schema 列表', color: 'default', summary: '库 {database} · 共 {count}' },
  'datasource.tables': { label: '拉取表列表', color: 'default', summary: '库 {database} · 共 {count}' },
  'datasource.columns': { label: '查看表结构', color: 'default', summary: '库 {database} · 表 {table} · 共 {count}' },
  'datasource.schema': { label: '拉取整库表结构', color: 'default', summary: '库 {database} · 共 {count}' },

  // ---- 账号与用户组 ----
  'user.create': { label: '新增用户', color: 'geekblue', summary: '用户 {username} · {role}' },
  'user.update': { label: '修改用户', color: 'gold', summary: '{user_id}' },
  'user.delete': { label: '删除用户', color: 'red', summary: '{user_id}' },
  'user.status': { label: '启用/停用用户', color: 'orange', summary: '{user_id} · {status}' },
  'user.reset_password': { label: '重置用户密码', color: 'volcano', summary: '{user_id}' },
  'user.change_password': { label: '修改自己的密码', color: 'default' },
  'group.create': { label: '新增用户组', color: 'geekblue', summary: '「{name}」' },
  'group.update': { label: '修改用户组', color: 'gold', summary: '「{name}」' },
  'group.delete': { label: '删除用户组', color: 'red', summary: '「{name}」' },

  // ---- 通知 ----
  'notify.config': { label: '修改通知配置', color: 'purple', summary: '{enabled} · {has_webhook}' },
  'notify.test': { label: '发送测试通知', color: 'default', summary: '{ok}' },
  // 通知记录：把 event 翻成人话（grant.submit → 提交授权申请），
  // 然后附上这次通知有没有发出去。
  'notify.send': { label: '发送通知', color: 'default', summary: '事件 {event} · {ok}' },

  // ---- AI 客户端（MCP）与访问令牌 ----
  'token.create': { label: '创建访问令牌', color: 'geekblue', summary: '「{name}」· {prefix} · {ttl_days}' },
  'token.delete': { label: '删除访问令牌', color: 'red', summary: '「{name}」· {prefix}' },
  'token.disable': { label: '禁用访问令牌', color: 'volcano', summary: '「{name}」· {prefix}' },
  'token.enable': { label: '启用访问令牌', color: 'cyan', summary: '「{name}」· {prefix}' },
  // 旧版本只有「撤销」，存量审计记录仍是这个动作名，保留一条映射让历史可读。
  'token.revoke': { label: '撤销访问令牌（旧）', color: 'default', summary: '令牌 {token_id}' },
  // mcp.call 的 tool 字段是英文工具名，直接显示原值（翻译成中文反而认不出是哪个工具）
  'mcp.call': { label: 'AI 客户端调用', color: 'purple', summary: '{tool} · {ok} · 耗时 {elapsed_ms}' },

  // ---- 钉钉扫码登录 ----
  // summary 必须与后端 internal/audit/logger.go 的 summaryTemplates 逐字一致：
  // 历史记录 summary 为空时前端用这里的模板重算，两边不一致会让同一动作
  // 在同一列表里出现两种口径。
  'auth.dingtalk_login': { label: '钉钉扫码登录', color: 'blue', summary: '钉钉扫码登录' },
  'user.dingtalk_auto_create': { label: '钉钉自动建号', color: 'geekblue', summary: '手机号 {username} · 自动建号' },
  'user.dingtalk_bind': { label: '绑定钉钉', color: 'cyan', summary: '账号 {username} · 绑定钉钉' },
  'user.dingtalk_set_password': { label: '首次设置密码', color: 'default', summary: '首次设置密码' },
  'user.dingtalk_sync_disabled': { label: '钉钉离职停用', color: 'orange', summary: '账号 {username} · 钉钉已离职' },
  // 与后端 logger.go 的模板逐字一致。**不能写成 solo 段**（整段就是一个 {key}）：
  // solo 段后端查 partLabels 补前缀、前端查 summaryPrefix 再回落 detailLabels，
  // 两张表不一致就会让同一动作在新旧记录里读成两句话。
  'dingtalk.config': { label: '修改钉钉登录配置', color: 'purple', summary: '启用 {enabled} · AppKey {has_app_key} · AppSecret {has_app_secret}' },
  // 手动同步单独两个 action：与「改配置」混在一起，按动作筛选会把同步算成配置变更。
  'dingtalk.sync': { label: '钉钉离职同步', color: 'blue', summary: '手动同步 · 停用 {disabled}' },
  'dingtalk.sync_failed': { label: '钉钉离职同步失败', color: 'red', summary: '手动同步失败 · 原因 {reason}' },
  'dingtalk.baseline_reset': { label: '重置钉钉同步基线', color: 'orange', summary: '重置同步基线 · 原在职 {previous_count}' },
}

/**
 * detail 字段名 → 中文标签。
 *
 * 覆盖不到的新字段回落到「原字段名」，**不过滤、不丢弃**：
 * 审计的约定是「写进去什么就能看到什么」，页面自作主张藏字段，
 * 排查时就再也找不到那条线索了。
 */
const detailLabels: Record<string, string> = {
  // 免申请查询开关：权限开关的变更必须一眼能看出来。
  // open_query_before 是变更前的值——只有新值时，「从开到关（收回权限）」
  // 与「本来就是关」在审计里无法区分。
  open_query: '免申请查询',
  open_query_before: '免申请查询（变更前）',
  ticket_id: '工单号',
  target_ticket_id: '目标工单号',
  source_ticket_id: '源工单号',
  from_env: '原环境',
  to_env: '目标环境',
  promotion_recorded: '已落流转记录',
  duplicate_of_promotion: '重复流转残留',
  target_datasource_id: '目标数据源',
  target_database: '目标库名',
  reason: '拒绝原因',
  // 预检阶段被拦下的记录（query.denied / mongo.denied / redis.denied）带 stage=precheck，
  // 用来与「执行到一半失败」区分。
  stage: '拒绝阶段',
  warning: '告警',
  request_id: '申请单号',
  grant_id: '授权编号',
  item_id: '子单编号',
  seq: '第几条语句',
  database: '目标库',
  authz_database: '鉴权判定的库',
  collection: '集合',
  tables: '涉及表',
  // 元数据接口（datasource.tables / columns / schema）、查询预检拒绝与导出都带 schema；
  // table 只有「看某张表的列」那几条带。不登记的话详情面板会显示裸字段名。
  schema: 'Schema 名',
  table: '表名',
  op: '操作',
  args: '参数',
  sql: 'SQL 语句',
  sql_list: '语句清单',
  statements: '语句条数',
  description: '变更说明',
  source: '来源入口',
  comment: '审批意见',
  scope: '授权范围',
  days: '有效天数',
  can_export: '导出权限',
  target_user: '被操作的用户',
  user_id: '目标用户 ID',
  username: '用户名',
  // 账号管理动作带出的姓名。display_name 为空串时详情面板会整条跳过，
  // 所以「清空」由后端单独写一个布尔（见 user_handler.go 的 user.update）。
  display_name: '姓名',
  display_name_cleared: '姓名已清空',
  role: '角色',
  status: '状态',
  name: '名称',
  type: '类型',
  host: '主机地址',
  password_reset: '密码变更',
  apply_enabled: '允许申请',
  max_apply_days: '最长申请天数',
  enabled: '是否启用',
  base_url: '平台地址',
  has_webhook: '机器人配置',
  has_secret: '加签密钥',
  webhook_changed: '机器人地址有变更',
  secret_changed: '加签密钥有变更',
  before_enabled: '变更前是否启用',
  active: '当前会发送',
  cleared: '凭据已清空',
  event: '事件',
  ok: '是否成功',
  error: '错误信息',
  result: '结果',
  elapsed_ms: '耗时（毫秒）',
  row_count: '返回行数',
  affected_rows: '影响行数',
  truncated: '结果被截断',
  row_limit: '行数上限',
  query: '查询内容',
  bytes: '文件大小',
  key: '键名',
  keys: '键数量',
  pattern: '匹配模式',
  db: 'Redis db 号',
  count: '数量',
  index_want: '期望索引名',
  index_used: '实际索引名',
  outcome_unknown: '执行结果未定',
  persist_failed: '状态未写入',
  persist_error: '写入失败原因',
  scheduled_at: '计划执行时间',
  union_id: '钉钉 unionId',
  has_app_key: 'AppKey 配置',
  has_app_secret: 'AppSecret 配置',
  app_key_changed: 'AppKey 有变更',
  app_secret_changed: 'AppSecret 有变更',
  sync_enabled: '离职同步已启用',
  sync_hour: '同步小时',
  // 键名刻意是 login_active 而不是 active：`active` 已被通知配置占用
  // （标签是「当前会发送」），沿用会让钉钉记录读成通知语义。
  login_active: '当前可扫码登录',
  disabled: '本次停用账号数',
  active_count: '本次在职人数',
  previous_count: '重置前在职人数',
  created: '本次新建账号',
  bound: '本次绑定钉钉',
}

/** 常见枚举值的中文化。只是「更好读」，不改语义。 */
const valueLabels: Record<string, string> = {
  developer: '开发者',
  dba: 'DBA',
  superadmin: '超级管理员',
  active: '启用',
  disabled: '停用',
  deleted: '已删除',
  mysql: 'MySQL',
  postgresql: 'PostgreSQL',
  mongodb: 'MongoDB',
  redis: 'Redis',
  pending: '待审批',
  approved: '已通过',
  rejected: '已驳回',
  canceled: '已撤销',
  executing: '执行中',
  rolled_back: '已回滚',
  // stage=precheck：没进到执行阶段就被拦下，与「执行到一半失败」处置不同。
  precheck: '预检',
  // detail.result 的取值（成功记录不写该键，见 audit_store 的 Result 过滤）。
  denied: '被拒绝',
  failed: '失败',
  success: '成功',
  true: '是',
  false: '否',
}

/**
 * 摘要里「裸值」的默认前缀。
 *
 * 模板里只写 `{target_user}` 会渲染成一个光秃秃的「5」，读者不知道 5 是什么。
 * 整段只有一个占位符时，按这张表补上语义；写成「库 {database}」这种
 * 已经带字的段则不重复加（文字已经说明了是什么）。
 */
const badgePrefix: Record<string, string> = {
  target_user: '用户 #',
  // user_id 在行内出现时（grant.approve 的「批给 {user_id}」）也要补前缀：
  // 后端 valueText 对 user_id 自带「用户 #」，前端不加就渲染成「批给 5」。
  user_id: '用户 #',
  datasource_id: '数据源 #',
}

const summaryPrefix: Record<string, string> = {
  ticket_id: '工单 #',
  request_id: '申请单 #',
  grant_id: '授权 #',
  target_user: '用户 #',
  user_id: '用户 #',
  datasource_id: '数据源 #',
  days: '有效期 ',
  name: '',
  // 下面这些字段的值在 friendlyValue 里已经自带语义（「第 1 条」
  // 「允许导出」「发送成功」「同时重置了登录密码」），显式配成空串表示
  // 「不要再套字段名」，否则会读成「第几条语句 第 1 条」。
  seq: '',
  can_export: '',
  ok: '',
  password_reset: '',
}

/**
 * 给数值带上单位。detail 里只有数字，没有单位——单位只存在于写代码的人脑子里。
 *
 * 注意 row_count 在 SQL/Mongo 下是「行」，在 Redis 下是「个 key」——
 * 同一个字段名在不同数据源上语义不同。所以它**不在这里定单位**，
 * 由调用方按 action 传入（见 renderSummary 的 extraUnits 参数）。
 */
const unitOf: Record<string, string> = {
  affected_rows: ' 行',
  elapsed_ms: ' ms',
  statements: ' 条',
  days: ' 天',
  count: ' 个',
  // keys 的模板里已写「键数量」，单位只补「个」
  keys: ' 个',
  row_limit: ' 行',
}

/**
 * 把来源 IP 翻译成人话。
 *
 * `::1` 是 IPv6 的本机回环地址，等价于 127.0.0.1——直连服务器本机时
 * 浏览器 / 反向代理就可能给这一串，管理员看到只会以为出了问题。
 * IPv4 映射成 IPv6 的写法（::ffff:192.168.1.5）也还原成 IPv4，
 * 否则同一个客户端在不同请求里看起来像两台机器。
 *
 * 返回 local 标志：本机操作往往意味着「运维或脚本」，与普通来源不同，
 * 值得单独标一个标签。
 */
function prettyIP(ip: string): { text: string; local: boolean } {
  const v = (ip || '').trim()
  if (!v) return { text: '', local: false }
  const lower = v.toLowerCase()
  if (lower === '::1' || lower === 'localhost' || v.startsWith('127.')) {
    return { text: '本机 (127.0.0.1)', local: true }
  }
  // IPv4-mapped IPv6：::ffff:192.168.1.5 → 192.168.1.5
  if (lower.startsWith('::ffff:') && v.length > 7) {
    return { text: v.slice(7), local: false }
  }
  return { text: v, local: false }
}

/**
 * 一行记录的「对象」文本。
 *
 * 优先用库里的结构化字段（迁移 0021 的 object_type / object_id / subject）：
 *   - subject 是**写入时**的名字快照，对象之后改名或删除都不影响历史记录；
 *   - 历史记录这三列为空，回退到解析 object 字符串并查当前名称。
 *
 * 工单类记录的 object_type 是 ticket（业务主体是工单），而 object 原文仍是
 * datasource:13（实际动的是那个库）——这正是拆列的意义：两个维度都要能看。
 */
function objectText(r: AuditLogEntry, names: Record<number, string>): string {
  const kind = r.object_type || ''
  if (kind === 'ticket' && r.object_id) {
    return `工单 #${r.object_id}`
  }
  if (kind === 'system' || (!kind && (!r.object || r.object === 'system'))) {
    return '系统'
  }
  if (kind && r.object_id > 0) {
    const label = kindLabel(kind)
    return r.subject ? `${label} #${r.object_id}（${r.subject}）` : `${label} #${r.object_id}`
  }
  // 历史记录：只能解析原始 object 字符串
  return legacyObjectText(r.object, names)
}

function kindLabel(kind: string): string {
  switch (kind) {
    case 'datasource':
      return '数据源'
    case 'user':
      return '用户'
    case 'group':
      return '用户组'
    case 'notify':
      return '通知配置'
    // 环境是配置类对象（审计里独立成 datasource_env，不与 datasource 混用，
    // 见后端 auditObjectFor）。不映射会直接显示英文「datasource_env #3」，
    // 与这一列其他中文标签并排看着像没做完。
    case 'datasource_env':
      return '环境'
    // 实例组已经删除（迁移 0026），但**历史审计记录还在**，
    // 且后端 audit_log.object_type 里的值不会跟着改。不映射的话，
    // 这一列会在中文标签之间混进英文「ds_group #7」——
    // 与本文件对 datasource_env 的取舍不一致（见上一分支的注释）。
    case 'ds_group':
      return '实例组（已下线）'
    default:
      return kind
  }
}

/** 解析 "datasource:14" 这类原始标识（历史记录用）。 */
function legacyObjectText(object: string, names: Record<number, string>): string {
  const v = (object || '').trim()
  if (!v || v === 'system') return '系统'
  const [kind, raw] = v.split(':')
  const id = Number(raw)
  switch (kind) {
    case 'datasource':
      // 查不到名字说明数据源已被删除——这恰恰是要看见的历史，不能显示成空
      return names[id] ? `数据源 #${id}（${names[id]}）` : `数据源 #${id}（已删除）`
    case 'user':
      return `用户 #${raw}`
    case 'group':
      return `用户组 #${raw}`
    case 'notify':
      return '通知配置'
    // 同 kindLabel：历史 object 字符串里会有 ds_group:7。
    case 'ds_group':
      return `实例组 #${raw}（已下线）`
    default:
      return v
  }
}

/**
 * 单个值的展示文本。补单位、翻枚举、处理布尔与空值。
 *
 * extraUnits 用于覆盖单位（同一个 row_count 在 Redis 下是「个 key」）。
 */
function friendlyValue(key: string, raw: unknown, extraUnits?: Record<string, string>): string {
  if (raw === null || raw === undefined || raw === '') return ''
  // 布尔值要**先做 key 分支**再看通用兜底：can_export / password_reset /
  // ok 这些字段的语义是「允许导出 / 同时重置了密码 / 发送成功」，
  // 一上来就返回「是」，摘要里就会出现「· 是 ·」这种读不出意思的片段。
  if (typeof raw === 'boolean') {
    return friendlyBool(key, raw)
  }
  // bytes 必须先于数值分支：否则导出记录会显示成「2,334,100」这种字节数，
  // 对读者毫无意义（同一个文件写成 2.3 MB 才有人能判断大小）
  // fileSize 的返回值已经带「文件」前缀，这里不再叠「文件大小」标签
  if (key === 'bytes') return fileSize(raw)
  if (typeof raw === 'number') {
    // seq 是数值，必须在数值分支里处理：放到下面 String(raw) 那段够不着，
    // 结果是摘要里出现一个孤零零的「1」——读者不知道那是「第 1 条语句」。
    if (key === 'seq') return `第 ${raw} 条`
    // **不加千分位**：后端 summary 用 strconv.Itoa（"12345"），前端重算的历史
    // 记录若用 toLocaleString 会渲染成 "12,345"——同一条记录在新旧两条渲染
    // 路径上写法不同。
    const n = String(raw)
    return n + (extraUnits?.[key] ?? unitOf[key] ?? '')
  }
  const s = String(raw)
  // 布尔值在 JSON 里是 true/false，但历史数据里有写成字符串 "true" 的
  // （早期版本写入），两种都认，否则「密码变更」会显示成「是」。
  const truthy = raw === true || s === 'true'
  // scope 这类有专门语义的值单独处理
  if (key === 'scope') return s === '*' ? '整个数据源' : s
  if (key === 'ok') return truthy ? '发送成功' : '发送失败'
  // 只拿到 id、没有名字，就原样给 id。加不加「用户 #」由 summaryPrefix 决定：
  // 独占一段时要加（否则是个裸数字），已经在「批给 {x}」里时不加。
  if (key === 'target_user' || key === 'user_id') return s
  // datasource_id 几乎不会单独成段（模板里都写在「针对 {x}」里），
  // 所以固定带「数据源 #」，避免出现「针对 14」。
  if (key === 'datasource_id') return `数据源 #${s}`
  // source 是「从哪个入口来的」，两个取值是代码里的字符串：
  // 原样显示成「来源入口 mcp」读不出意思，翻成人话。
  if (key === 'source') {
    if (s === 'mcp') return 'AI 客户端'
    if (s === 'web') return '网页'
    return s
  }
  if (key === 'has_webhook') return truthy ? '已配置' : '未配置'
  if (key === 'has_secret') return truthy ? '已配置' : '未配置'
  if (key === 'enabled') return truthy ? '已启用' : '未启用'
  // 只在 true 时有内容：false 表示「这次没改密码」，那是噪音不是信息，
  // 返回空串让模板整段消失（模板写作「{name} · {password_reset}」）
  if (key === 'password_reset') return truthy ? '同时重置了登录密码' : ''
  if (key === 'can_export') return truthy ? '允许导出' : '不可导出'
  // 通知事件名与业务动作同名（notify.Event.Type 的约定），翻成同一句中文，
  // 这样「提交申请」在 notify.send 记录里也能一眼看懂。
  if (key === 'event') return actionMeta[s]?.label ?? s
  return valueLabels[s] ?? s
}

/**
 * 布尔字段的语义化文本。
 *
 * 同一个 true 在不同字段上意思完全不同：can_export 是「允许导出」、
 * password_reset 是「同时重置了登录密码」、ok 是「发送成功」。
 * 没登记过的布尔字段才退回通用的「是 / 否」。
 */
function friendlyBool(key: string, v: boolean): string {
  switch (key) {
    case 'can_export':
      return v ? '允许导出' : '不可导出'
    case 'password_reset':
      return v ? '同时重置了登录密码' : ''
    case 'ok':
      return v ? '发送成功' : '发送失败'
    case 'has_webhook':
    case 'has_secret':
    // 与后端 valueText 逐字一致：钉钉凭据的存在性也读成「已配置 / 未配置」，
    // 退回「是 / 否」会让同一行在列表与详情里两种口径。
    case 'has_app_key':
    case 'has_app_secret':
      return v ? '已配置' : '未配置'
    case 'enabled':
      return v ? '已启用' : '未启用'
    case 'active':
      return v ? '会发送' : '不会发送'
    case 'webhook_changed':
    case 'secret_changed':
    case 'app_key_changed':
    case 'app_secret_changed':
      return v ? '有变更' : ''
    // 钉钉专用：不能沿用 active（「会发送 / 不会发送」），那是通知配置的语义。
    case 'login_active':
      return v ? '可扫码登录' : '不可扫码登录'
    case 'cleared':
      return v ? '已清空凭据' : ''
    // 姓名被清空：后端只在真的清空时写这个键（true），false 不出现。
    // 仍按「只描述发生了什么」的写法，不返回「否」。
    case 'display_name_cleared':
      return v ? '姓名已清空' : ''
    case 'apply_enabled':
      return v ? '允许申请' : '不允许申请'
    // 免申请查询开关：权限开关，读成「已开启 / 已关闭」比「是 / 否」明确。
    // before 键同文案，详情里两行分别是「免申请查询（变更前）」与「免申请查询」。
    case 'open_query':
    case 'open_query_before':
      return v ? '已开启' : '已关闭'
    case 'truncated':
      return v ? '已截断' : ''
    // 流转的两个布尔：v=false 时返回空串让整条消失，而不是读成「否」——
    // 「已落流转记录 否」在详情表里还能读，但同一页其它条目都是
    // 「允许导出」「已清空凭据」这种只描述「发生了什么」的写法，
    // 混进一个是/否会让读者以为这两条是状态字段。
    case 'promotion_recorded':
      // 撞车路径下后端写的是 false，但**不能渲染成空**：
      // 那条假流转记录确实没写成（是另一路写的），事后追查「为什么这张单
      // 被误建了」时，如果这里什么都不显示，就只剩 warning 自由文本可看。
      // 于是 false 也说一句，只是说清它是被谁写的。
      return v ? '已落流转记录' : '本次未写流转记录'
    case 'duplicate_of_promotion':
      return v ? '重复流转残留（另一路已成功）' : ''
    case 'outcome_unknown':
      return v ? '执行结果未定' : ''
    case 'persist_failed':
      return v ? '状态未写入数据库' : ''
    default:
      return v ? '是' : '否'
  }
}

/** 文件大小：字节数对运维毫无意义，换成 KB / MB。 */
function fileSize(bytes: unknown): string {
  const n = Number(bytes)
  if (!Number.isFinite(n) || n <= 0) return ''
  if (n >= 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`
  return `${Math.max(1, Math.round(n / 1024))} KB`
}

/**
 * 渲染摘要模板：{x} 取 detail.x，缺失或空值就让整段消失（连同分隔符）。
 *
 * 分隔符统一用「 · 」，某一段渲染成空时不能留下孤零零的「·」——
 * 残缺的 detail（比如失败记录没有 row_count）会让摘要变得很难看。
 */
function renderSummary(
  tpl: string,
  detail: Record<string, unknown>,
  extraUnits?: Record<string, string>,
): string {
  const parts = tpl.split(/\s*·\s*/)
  const out: string[] = []
  for (const part of parts) {
    // 整段就是一个占位符（形如 "{days}"）：值本身不带语义，必须补个说法，
    // 否则读者看到的是「5 」这种孤零零的数字。模板里已经写成
    // 「库 {database}」这样带字的段不走这里，避免「库名 库 shop」的重复。
    const solo = /^\{(\w+)\}$/.exec(part.trim())
    if (solo) {
      const key = solo[1]
      const v = friendlyValue(key, detail[key], extraUnits)
      if (!v) continue
      // 三档优先级：显式前缀（含空串表示「值已自带语义」）→ 字段名 + 空格。
      // 用 hasOwnProperty 而不是 ?? ，否则显式配置的空串会被当成缺失，
      // 结果给「用户 #5」又套上一层「被操作的用户」，或给「第 1 条」套上「序号」。
      // 用 in 而不是 Object.hasOwn：后者要 ES2022 的 lib，
      // 而这里的 tsconfig 目标是更低的版本。summaryPrefix 是普通对象字面量，
      // 用 in 判断自有键在这份数据上等价。
      const prefix = key in summaryPrefix ? summaryPrefix[key] : `${detailLabels[key] ?? key} `
      out.push(prefix + v)
      continue
    }
    let ok = true
    const text = part.replace(/\{(\w+)\}/g, (_, key: string) => {
      const v = friendlyValue(key, detail[key], extraUnits)
      if (!v) {
        ok = false
        return ''
      }
      // 行内也要补前缀：「批给 {target_user}」的 friendlyValue 只回 id（5），
      // 不补就成「批给 5」。已经自带语义的字段前缀是空串，天然不受影响。
      return (badgePrefix[key] ?? '') + v
    })
    if (ok && text.trim()) out.push(text.trim())
  }
  return out.join(' · ')
}

/**
 * 详情面板的条目：按「人阅读的顺序」重排，跳过空值。
 *
 * 顺序固定为「主体 → 内容 → 结果 → 错误」而不是 JSON 的键序：
 * 排查时人先看「动的是哪个库」，再看「结果如何」，
 * 让 error 混在中间每次都要重新找一遍。
 */
const detailOrder = [
  'ticket_id', 'target_ticket_id', 'source_ticket_id', 'request_id', 'grant_id', 'item_id', 'seq',
  'database', 'authz_database', 'schema', 'collection', 'tables', 'table', 'op', 'scope',
  'from_env', 'to_env',
  'target_user', 'user_id', 'username', 'display_name', 'display_name_cleared', 'name', 'type', 'host', 'role', 'status',
  'days', 'can_export', 'password_reset', 'apply_enabled', 'max_apply_days',
  // 免申请查询开关：权限开关，紧跟申请相关的键；before 在后，读起来是「现在 → 之前」。
  'open_query', 'open_query_before',
  'enabled', 'before_enabled', 'active', 'base_url', 'has_webhook', 'has_secret',
  'webhook_changed', 'secret_changed', 'cleared',
  // 钉钉登录 / 离职同步的键：主体在前、结果在后，读起来才是「谁 → 什么 → 多少」。
  // username / before_enabled 已在上面的主体段登记过：这里再写一遍会让
  // 详情面板渲染出两行同名条目（React key 也冲突）。
  'union_id', 'has_app_key', 'has_app_secret',
  'app_key_changed', 'app_secret_changed', 'login_active',
  'sync_enabled', 'sync_hour',
  'created', 'bound', 'previous_count', 'active_count', 'disabled',
  'description', 'comment',
  'statements', 'sql', 'sql_list', 'args', 'query',
  'row_count', 'affected_rows', 'truncated', 'row_limit', 'elapsed_ms', 'bytes',
  'key', 'keys', 'pattern', 'db', 'count',
  // 结果段：流转的已落记录 / 重复残留、预检拒绝的 stage、拒绝原因，与下面的
  // event/ok/result/error 一路收尾。不登记的话它们会被末尾兜底追加到最末，
  // 读起来像「主体 → 内容 → 错误 → 结果」——顺序反了。
  // （stage 属于 query/mongo/redis 的预检拒绝，与流转无关，只是同属结果性质。）
  'promotion_recorded', 'duplicate_of_promotion', 'target_datasource_id', 'target_database', 'stage', 'reason',
  'event', 'ok', 'result', 'warning', 'error',
]

/**
 * 需要按动作覆盖单位的字段。
 *
 * row_count 在 SQL / Mongo 下是「行」、「条文档」，在 Redis 下是「个 key」：
 * 同一个字段名在不同数据源上根本不是一回事，照搬「行」会直接误导人。
 */
const REVERSED_UNITS: Record<string, Record<string, string>> = {
  // 与后端 summaryUnits 逐字一致（后端原先是「 个」，两端漂移会让同一条记录
  // 在「新记录」与「历史记录」两条路径上读成两句话）。
  'redis.execute': { row_count: ' 个 key' },
  // export.redis **不在这里**：它的模板用的是 {keys}（单位在 unitOf 里），
  // 配 row_count 永远不会生效，是死配置。
  // mongo 的模板已经自带「条」，这里不能再补单位（会变成「12 条 条」）
}

type DetailRow = { key: string; label: string; text: string; mono: boolean }

/**
 * 页面上「正在编辑」的筛选条件。
 *
 * 时间用 Dayjs 而不是字符串：RangePicker 直接吃它，提交时才转 ISO。
 * 其余字段与 AuditLogFilter 同名同义，提交时逐个 trim 后传。
 */
type DraftFilter = {
  action?: string
  actor?: string
  object?: string
  source?: 'web' | 'mcp'
  result?: 'success' | 'failed' | 'denied'
  keyword?: string
  ip?: string
  range: [Dayjs, Dayjs] | null
}

/** 空白条件。抽出来是为了 reset 与初始渲染共用一份，避免漂移。 */
const emptyFilter = (): DraftFilter => ({ range: null })

/**
 * 结果维度的选项。
 *
 * 由前端给固定的三项，而不是让用户在下拉里逐个挑 `*.failed`：
 * 动作名是全站新增最频繁的东西，每加一个就要多挑一次；而
 * 「只看成功的 / 只看失败的 / 只看被拒的」这三个诉求是稳定的。
 * 判定在后端（按动作名后缀），前端不重复实现这套规则。
 */
const resultOptions = [
  { value: 'success', label: '成功' },
  { value: 'failed', label: '执行失败' },
  { value: 'denied', label: '被拒绝' },
] as const

/** 来源入口。label 与 friendlyValue 里 source 的翻译保持一致。 */
const sourceOptions = [
  { value: 'web', label: '网页' },
  { value: 'mcp', label: 'AI 客户端' },
] as const

/** 两个条件是否一致（只看会影响查询的字段，不含 range 的引用比较）。 */
function sameFilter(a: DraftFilter, b: DraftFilter): boolean {
  return (
    (a.action ?? '') === (b.action ?? '') &&
    (a.actor ?? '').trim() === (b.actor ?? '').trim() &&
    (a.object ?? '').trim() === (b.object ?? '').trim() &&
    (a.source ?? '') === (b.source ?? '') &&
    (a.result ?? '') === (b.result ?? '') &&
    (a.keyword ?? '').trim() === (b.keyword ?? '').trim() &&
    (a.ip ?? '').trim() === (b.ip ?? '').trim() &&
    (a.range?.[0]?.valueOf() ?? 0) === (b.range?.[0]?.valueOf() ?? 0) &&
    (a.range?.[1]?.valueOf() ?? 0) === (b.range?.[1]?.valueOf() ?? 0)
  )
}

function detailRows(detail: Record<string, unknown>): DetailRow[] {
  if (!detail || typeof detail !== 'object') return []
  const seen = new Set<string>()
  // done 记「已经渲染过」：detailOrder 里同一个键登记两次时（历史遗留），
  // 没有它详情面板会出现两行同名条目，React 也会报 key 冲突。
  const done = new Set<string>()
  const rows: DetailRow[] = []
  const push = (key: string) => {
    if (done.has(key)) return
    const v = detail[key]
    if (v === null || v === undefined || v === '') return
    const text = typeof v === 'object' ? JSON.stringify(v, null, 2) : friendlyValue(key, v)
    if (!text) return
    done.add(key)
    rows.push({
      key,
      label: detailLabels[key] ?? key,
      text,
      // SQL / 参数 / 清单要等宽：一段 SQL 挤在比例字体里没法读
      mono: ['sql', 'sql_list', 'args', 'query', 'error', 'pattern'].includes(key),
    })
  }
  for (const k of detailOrder) {
    if (k in detail) {
      push(k)
      seen.add(k)
    }
  }
  // 未登记的字段追加在末尾，绝不丢
  for (const k of Object.keys(detail)) {
    if (!seen.has(k)) push(k)
  }
  return rows
}

/**
 * 一行记录里「到底查了什么 / 导出了什么」的原文。
 *
 * **为什么单独一列而不并进摘要**：后端 summaryTemplates 的 query.execute 是
 * 「库 {database} · 返回 {row_count} · 耗时 {elapsed_ms}」，压根没有语句占位符，
 * 所以列表上只看得到「查了哪个库、返回几行」，看不出查的是什么条件——而这恰恰
 * 是审计最常被问的一句话。语句原文一直完整落在 detail 里（querysvc 写 sql /
 * args，导出写 query，工单写 sql_list），只是没有露出来。
 *
 * 取值顺序按「哪个键更可能是完整语句」排：
 *   sql       —— SQL 查询（querysvc 统一写入，成功 / 失败 / 被拒都有）
 *   sql_list  —— 工单的语句清单（数组，join 成多行）
 *   args      —— Mongo 的 filter 或原生命令
 *   query     —— 导出的语句原文（exportQueryText 归一后的）
 *   key / pattern —— Redis 没有语句，条件就是 key 或匹配模式
 *
 * **sql_list 必须排在 sql 前面**：工单提交（change.submit）同时写这两个键，
 * 其中 `sql` 只是**首条**语句、`sql_list` 才是全部（change_ticket_handler.go
 * 的注释明确要求「每条语句都记下来」）。反过来取会让 2..N 条语句在首屏
 * 没有任何入口能看到——tooltip 是同一段文本，展开行也只显示这一列的内容。
 *
 * 其余场景两者不会同时出现（导出写 query、查询写 sql），顺序不影响。
 */
function statementText(detail: Record<string, unknown>): string {
  const pick = (v: unknown): string => {
    if (typeof v === 'string') return v.trim()
    if (Array.isArray(v)) {
      return v
        // null / undefined 不能走 JSON.stringify——那会变成字符串 "null"，
        // 而 filter(Boolean) 滤不掉它（"null" 是真值）。
        .map((x) => (typeof x === 'string' ? x.trim() : x == null ? '' : JSON.stringify(x)))
        .filter(Boolean)
        .join('\n')
    }
    return ''
  }
  for (const k of ['sql_list', 'sql', 'args', 'query']) {
    const t = pick(detail[k])
    if (t) return t
  }
  // Redis：key 与 pattern 二选一（handler 保证），都空则这条记录没有条件可显示。
  const key = pick(detail.key)
  if (key) return key
  const pattern = pick(detail.pattern)
  if (pattern) return pattern
  return ''
}

/**
 * 一行的「做了什么事」文本。
 *
 * 三层回退：后端落的 summary → 按内容换的变体/actionMeta 模板 → detail 前两项。
 * 抽成函数是因为展开行也要用同一份，两处各写一遍必然漂移。
 */
function rowSummary(r: AuditLogEntry): string {
  if (r.summary) return r.summary
  const detail = r.detail ?? {}
  const m = actionMeta[r.action]
  const tpl = summaryVariantOf(r.action, detail) ?? m?.summary
  if (tpl) {
    const s = renderSummary(tpl, detail, REVERSED_UNITS[r.action])
    if (s) return s
  }
  const rows = detailRows(detail)
  if (rows.length === 0) return ''
  return rows
    .slice(0, 2)
    .map((x) => `${x.label} ${x.text}`)
    .join(' · ')
}

/**
 * 一个值能不能被渲染出来。
 *
 * ⚠ **不是**后端 `valueText` 的逐字复刻，别当同一口径用。逐条核对的差异有四处：
 *   1. 纯空白串：后端只判 `v == ""`（可渲染），这里 `trim() !== ''`（渲染不出）；
 *   2. 数字：后端一律可渲染，这里要求 `> 0`；
 *   3. 布尔 false：后端对 `password_reset` / `cleared` / `app_key_changed` /
 *      `app_secret_changed` 返回渲染不出，这里 boolean 一律 true；
 *   4. 对象 / 数组：后端渲染不出，这里一律 true。
 * 差异是**有意的**——`target_ticket_id: 0` 不是合法的工单号，渲染成「新单 #0」
 * 只会让人以为数据坏了。
 *
 * 后端按「能不能渲染」判、不按「键在不在」判（JSON round-trip 之后 `null`
 * 与「键缺失」都读成 null）这一点两边一致：`null` / `undefined` / 空串都算渲染不出。
 *
 * 需要与后端**逐字同口径**的地方（元数据失败变体）用 `errorRenderable`。
 */
function renderable(v: unknown): boolean {
  if (v === null || v === undefined) return false
  if (typeof v === 'string') return v.trim() !== ''
  if (typeof v === 'number') return v > 0
  return true
}

/**
 * 元数据失败变体的判定：**必须**与后端 `failureErrorText` 逐字同口径——只认非空字符串。
 *
 * 为什么不用 `renderable`：它对数字要求 `> 0`、对对象一律 true，而后端
 * `valueText` 对数字一律可渲染、对对象渲染不出——两边在 `error: 0` / `error: {}`
 * 这类输入上结论相反。这个分支的注释曾声称「与后端同一口径」，实测三处不一致。
 * 这些输入今天不可达（写入点全是 `err.Error()` 或固定非空串），但口径必须钉在
 * 一处，不能靠「反正不会发生」。
 *
 * 空串不算：后端对空串判渲染不出，判成失败会让摘要退回主模板、整条记录读起来像成功。
 */
function errorRenderable(v: unknown): boolean {
  return typeof v === 'string' && v !== ''
}

/**
 * 按**同一条记录的内容**换摘要模板。
 *
 * 目前只有 change.promote 需要：正常流转与「并发撞车残留」字段一样，
 * 但读起来必须是两句不同的话——撞车时那张新单不是本次流转的产物，
 * 写「源单 #12 → 新单 #24」会被读成「流转成功了」，而实际记录是
 * 「另一路已经流转成功，这张是撤不掉的残留重复单」。
 *
 * 与后端 internal/audit/logger.go 的 summaryVariant 是**同一套规则**，
 * 两边必须同步改：一处改了另一处不改，现象是「同一行两处显示不一致」。
 *
 * 这里返回的模板**必须与后端一字不差，包括手写的 `#`**。注意它与
 * actionMeta 那批的口径不同：actionMeta 是更早的兜底模板，惯例不写 `#`
 * （靠 renderSummary 的 badgePrefix 补），但 badgePrefix 只有
 * target_user / datasource_id，**管不到工单号**——所以本函数不写 `#` 时，
 * 历史记录显示「源单 12 → 新单 24」，同列表里新记录却是「源单 #12 → 新单 #24」
 * （第 15 轮复核 High 2，实测）。别照抄 actionMeta。
 *
 * ⚠ 还有一处**故意不同、别去统一**的：主模板与这里的历史变体连占位符都
 * 不一样 ——
 *   主模板：   源单 #{ticket_id}          → 新单 #{target_ticket_id}
 *   历史变体： 源单 #{source_ticket_id}   → 新单 #{ticket_id}
 * 因为早期版本写这条审计时，ticket_id 记的是**新单**、也没有
 * target_ticket_id。若按「逐字一致」把历史变体的 #{ticket_id} 改成
 * #{target_ticket_id}，历史记录会渲染成「源单 #12 → 新单 #12」——
 * 两个号一样，读者会以为库里数据坏了（第 16 轮复核 M2）。
 */
function summaryVariantOf(action: string, detail: Record<string, unknown>): string | null {
  // 元数据四件套：成功与失败共用一个 action，失败 detail 只有 error 没有 count，
  // 主模板的「共 {count}」段会被整段丢掉、摘要退化成「库 shop」——读起来像成功。
  // 判定用 errorRenderable（与后端 failureErrorText 逐字同口径：只认非空字符串），
  // **不能**用 renderable——它与后端 valueText 在数字 / 对象上结论相反。
  // 正文必须与后端逐字一致（由 TestVariants_MatchFrontend 守住）。
  if (errorRenderable(detail.error)) {
    // 拒绝与故障共用 error 键，摘要必须靠 detail.result 分开（与后端
    // metadataFailedVariant 同一规则）。缺 result 键（历史记录 / MCP 侧）按失败算：
    // 猜成 denied 会制造假阳性越权告警。
    const denied = detail.result === 'denied'
    switch (action) {
      case 'datasource.databases':
        return denied ? '无权限' : '拉取失败'
      case 'datasource.schemas':
      case 'datasource.tables':
        return denied ? '库 {database} · 无权限' : '库 {database} · 拉取失败'
      case 'datasource.columns':
        return denied ? '库 {database} · 表 {table} · 无权限' : '库 {database} · 表 {table} · 拉取失败'
      case 'datasource.schema':
        return denied ? '库 {database} · 无权限' : '库 {database} · 拉取失败'
    }
  }
  if (action !== 'change.promote') return null;
  // 严格判 `=== true`：后端写的是 bool，而真值判断会把字符串 "false"
  // 也当成真（detail 是自由 JSON，翻旧记录或别的入口写进来时不是不可能）。
  // 后端那边是 `d["duplicate_of_promotion"].(bool)`，类型错了就当没写。
  if (detail.duplicate_of_promotion === true) {
    // 正文必须与后端 summaryTemplates 逐字一致，否则同一行在列表（用
    // r.summary）与「后端没落 summary」两种情况下会显示成两句话。
    return '源单 #{ticket_id} → 重复单 #{target_ticket_id}（撤除未果） · 库 {database}'
  }
  // 写流转记录失败：新单建出来了，但关系没落库。主模板读起来像成功，
  // 摘要必须自己带失败痕迹（与后端 summaryVariant 同一条）。
  if (detail.promotion_recorded === false) {
    return '源单 #{ticket_id} → 新单 #{target_ticket_id} · 库 {database} · 流转记录未写入'
  }
  // 历史记录只有 source_ticket_id、没有 target_ticket_id，而那时 ticket_id
  // 记的是**新单**。主模板缺 target_ticket_id 会整段丢，摘要只剩「库 xxx」，
  // 看着像记录坏了。与后端 summaryVariant 同一条规则，且用同一口径判定。
  if (renderable(detail.source_ticket_id) && !renderable(detail.target_ticket_id)) {
    return '源单 #{source_ticket_id} → 新单 #{ticket_id} · 库 {database}'
  }
  return null
}

/**
 * 审计日志（/audit-logs，仅超级管理员）。
 *
 * 这一页的目标只有一个：**让人看得懂**。原始记录是
 * `object=datasource:14`、`detail={"ticket_id":12,"database":"shop"}`、
 * `ip=::1` 这种机器形态，直接把 JSON 铺到表格里只有写这块代码的人能用。
 * 所以做了三层翻译，全部在展示层，**不改库里存的原始值**：
 *
 * 1. 对象：datasource:14 → 数据源 #14（订单库）；system → 系统
 * 2. 摘要：从 detail 挑关键字段拼成一句话（见 actionMeta.summary）
 * 3. 详情：字段名中文化 + 按阅读顺序重排 + 补单位 / 翻枚举
 *
 * 另有三条硬约束：
 * - **只读**。页面不提供任何删除 / 清理入口，后端接口也只声明了读方法。
 *   注意这不是数据库层的保证（防篡改触发器已在迁移 0022 移除，
 *   因为它拦不住 TRUNCATE、又让清理测试数据必须先禁用），
 *   所以文案不要说「不可篡改」——那是过度承诺。
 * - **原文随时可查**。每行能展开看未翻译的 detail，翻译只是首屏，
 *   不能让「看到的」与「库里存的」脱节。
 * - **分页在服务端**。审计只会越来越多，前端拉全量再切页迟早拖死浏览器。
 */
export default function AuditLogPage() {
  const [items, setItems] = useState<AuditLogEntry[]>([])
  const [names, setNames] = useState<Record<number, string>>({})
  const [total, setTotal] = useState(0)
  const [page, setPage] = useState(1)
  const [loading, setLoading] = useState(false)
  const [actions, setActions] = useState<string[]>([])

  // 表单里「正在编辑」的条件与「已提交」的条件分开：
  // 输入框里打字时不该每敲一个字就发一次请求，也不该让列表反复闪动。
  //
  // 代价是「改了条件但没点查询」时列表仍是旧结果。这个状态必须**看得见**
  // （见下方的 dirty 提示），否则用户改了「操作类型」下拉、看到列表没变，
  // 会以为筛选坏了——它其实是「还没提交」。
  const [draft, setDraft] = useState<DraftFilter>(emptyFilter)
  const [applied, setApplied] = useState<DraftFilter>(emptyFilter)

  const load = useCallback(async (f: DraftFilter, p: number) => {
    setLoading(true)
    try {
      // 时间区间按**整天**解释：用户选 12-01 ~ 12-03 时期望包含 12-03 全天，
      // 所以结束日用次日零点作右开边界（后端 until 不含端点）。
      const since = f.range ? f.range[0].startOf('day').toISOString() : undefined
      const until = f.range ? f.range[1].add(1, 'day').startOf('day').toISOString() : undefined
      const res = await listAuditLogs({
        action: f.action || undefined,
        actor: f.actor?.trim() || undefined,
        object: f.object?.trim() || undefined,
        source: f.source || undefined,
        result: f.result || undefined,
        keyword: f.keyword?.trim() || undefined,
        ip: f.ip?.trim() || undefined,
        since,
        until,
        limit: PAGE_SIZE,
        offset: (p - 1) * PAGE_SIZE,
      })
      setItems(res.items)
      setTotal(res.total)
      setNames(res.datasource_names ?? {})
      // 服务端在 offset 越界时会回退到第一页（total > 0 而这一页是空的）。
      // 分页器必须跟着回到第 1 页，否则显示「第 20 页」实际是第 1 页的内容。
      if (res.offset !== (p - 1) * PAGE_SIZE) {
        setPage(res.offset / PAGE_SIZE + 1)
      }
    } catch (e) {
      // 失败时**清空列表**。留着上一次的结果，用户会把它当成新条件的结果
      // （时间填反时后端回 400，表格却还显示着全量记录 —— 最糟的误导）。
      setItems([])
      setTotal(0)
      reportError(e)
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    const init = emptyFilter()
    void load(init, 1)
    // 动作清单取一次即可：它只随「后端新增动作」变化，
    // 跟着翻页重拉没有意义，失败也不该挡住列表。
    listAuditActions()
      .then(setActions)
      .catch(() => undefined)
  }, [load])

  const search = () => {
    setApplied(draft)
    setPage(1)
    void load(draft, 1)
  }

  const reset = () => {
    const empty = emptyFilter()
    setDraft(empty)
    setApplied(empty)
    setPage(1)
    void load(empty, 1)
  }

  /** 有未提交的修改。用于在筛选区给一句提示，见下方 dirtyHint。 */
  const dirty = !sameFilter(draft, applied)

  const columns: ColumnsType<AuditLogEntry> = useMemo(
    () => [
      {
        title: '时间',
        dataIndex: 'created_at',
        width: 96,
        fixed: 'left',
        // 当天只显示时分秒、跨天才带日期：审计页多是「看最近发生的事」，
        // 日期挤在每一行只是噪音。完整时间在 tooltip 与展开行里。
        render: (v: string) => {
          const t = dayjs(v)
          return (
            <Tooltip title={t.format('YYYY-MM-DD HH:mm:ss')}>
              <span>{t.isSame(dayjs(), 'day') ? t.format('HH:mm:ss') : t.format('MM-DD HH:mm')}</span>
            </Tooltip>
          )
        },
      },
      {
        title: '操作人',
        dataIndex: 'actor_name',
        width: 130,
        render: (v: string, r) => {
          if (!v) return <Text type="secondary">系统</Text>
          // 姓名只是让人认得出号码式的登录名；追责仍以 actor_name（写入时快照）为准。
          const displayName = r.actor_display_name ?? ''
          // 角色显示的是**操作当时**的身份（入库快照），
          // 不查当前账号——否则提权/降权后历史记录会跟着改口。
          const roleText = r.actor_role ? roleLabels[r.actor_role] ?? r.actor_role : ''
          // 登录名必须留在 tooltip 里：这一列显示姓名时它是唯一能对上
          // 「库里 actor_name / 日志 / 账号」的值，藏起来就没法核对追责了。
          const tip = [
            `登录名 ${v}`,
            `用户 ID ${r.actor_id}`,
            roleText ? `当时角色：${roleText}` : '',
          ]
            .filter(Boolean)
            .join(' · ')
          return (
            <Tooltip title={tip}>
              <Space size={4}>
                <Text>{displayName || v}</Text>
                {roleText && (
                  <Tag color={r.actor_role === 'superadmin' ? 'red' : r.actor_role === 'dba' ? 'blue' : 'default'}>
                    {roleText}
                  </Tag>
                )}
              </Space>
            </Tooltip>
          )
        },
      },
      {
        title: '动作',
        dataIndex: 'action',
        width: 140,
        render: (v: string) => {
          const m = actionMeta[v]
          // 未登记的动作原样显示动作名（而不是「未知」）：
          // 真实名字能拿去对照代码，「未知」只会让人以为数据坏了。
          return (
            <Tooltip title={m ? v : undefined}>
              <Tag color={m?.color ?? 'default'}>{m?.label ?? v}</Tag>
            </Tooltip>
          )
        },
      },
      {
        title: '对象',
        dataIndex: 'object',
        width: 190,
        render: (_v: string, r) => {
          const text = objectText(r, names)
          if (text === '系统') return <Text type="secondary">系统</Text>
          // 工单类记录的原始 object 是数据源，把两个维度都摊在 tooltip 里
          const tip = r.object && r.object !== 'system' ? `原始对象：${r.object}` : undefined
          return (
            <Tooltip title={tip}>
              <Text>{text}</Text>
            </Tooltip>
          )
        },
      },
      {
        title: '做了什么事',
        dataIndex: 'summary',
        // 必须给显式宽度：定宽列（时间/操作人/动作/对象/语句/来源 IP）合计已
        // 接近 1000px，不给宽度这一列会被压成零宽，表现出来就是「全是空的」。
        width: 320,
        // 三层回退，顺序不能反：
        //  1. 入库的 summary（迁移 0021 起写入时就算好，最准也最快）
        //  2. 前端按 action 模板现算（迁移前的历史记录没有 summary）
        //  3. 取 detail 的前两个字段（连模板都没有的新动作）
        //
        // 之前只做了第 2、3 层，而且这一列没给宽度：5 个定宽列把宽度吃光后
        // 它被压成零宽，表现出来就是「这一列全是空的」。
        render: (_v: string, r) => {
          const text = rowSummary(r)
          if (!text) return <Text type="secondary">—</Text>
          return (
            <Tooltip title={text}>
              <Paragraph style={{ margin: 0 }} ellipsis={{ rows: 1 }}>
                <Text>{text}</Text>
              </Paragraph>
            </Tooltip>
          )
        },
      },
      {
        title: '语句 / 条件',
        key: 'statement',
        width: 280,
        // 原文在 detail 里完整存着（见 statementText），这里只做「露出来」：
        // 单行省略 + tooltip 全文，完整原文仍在展开行的等宽块里。
        //
        // 为什么不给它 ellipsis 之外的截断：SQL 可能有几百字符，
        // 但「他查了 WHERE phone = ?」这种关键信息往往在句子后半段，
        // 提前截断等于把最要紧的部分藏起来。省略号只影响列宽，不丢内容。
        render: (_v: unknown, r) => {
          const text = statementText(r.detail ?? {})
          if (!text) return <Text type="secondary">—</Text>
          return (
            <Tooltip
              title={
                <pre style={{ margin: 0, whiteSpace: 'pre-wrap', wordBreak: 'break-all', fontSize: 12 }}>
                  {text}
                </pre>
              }
            >
              <Paragraph style={{ margin: 0 }} ellipsis={{ rows: 1 }}>
                <Text code style={{ fontSize: 12 }}>
                  {text}
                </Text>
              </Paragraph>
            </Tooltip>
          )
        },
      },
      {
        title: '来源 IP',
        dataIndex: 'ip',
        width: 140,
        render: (v: string) => {
          const p = prettyIP(v)
          if (!p.text) return <Text type="secondary">—</Text>
          return (
            <Space size={4}>
              <Text>{p.text}</Text>
              {p.local && (
                <Tooltip title="请求来自服务器本机：通常是运维操作或自动化脚本">
                  <Tag color="default">本机</Tag>
                </Tooltip>
              )}
            </Space>
          )
        },
      },
    ],
    [names],
  )

  // 判断用的是 applied 而不是 draft：空结果的文案必须与「这一屏是怎么查出来的」一致。
  const hasFilter =
    !!applied.action ||
    !!applied.actor ||
    !!applied.object ||
    !!applied.source ||
    !!applied.result ||
    !!applied.keyword ||
    !!applied.ip ||
    !!applied.range

  return (
    <Card
      title="审计日志"
      extra={
        <Space>
          <Text type="secondary" style={{ fontSize: 12 }}>
            本页仅支持查看，不提供修改与删除，仅超级管理员可访问
          </Text>
          <Button icon={<ReloadOutlined />} onClick={() => void load(applied, page)}>
            刷新
          </Button>
        </Space>
      }
    >
      {/* 筛选区：全部可选。回车即查询，避免每次都要挪鼠标点按钮。
          Select 只在 onChange 里改 draft，**不直接触发查询**——下拉一改就发
          请求会让「想同时改两个条件」变成两次请求、列表跳两次。代价是要给
          一个「条件已修改，点查询生效」的可见提示（见下方 dirtyHint）。 */}
      <Space wrap style={{ marginBottom: dirty ? 8 : 16 }}>
        <RangePicker
          value={draft.range}
          onChange={(v) => setDraft((d) => ({ ...d, range: v as [Dayjs, Dayjs] | null }))}
          placeholder={['开始日期', '结束日期']}
        />
        <Select
          allowClear
          showSearch
          placeholder="操作类型"
          style={{ width: 180 }}
          value={draft.action}
          onChange={(v) => setDraft((d) => ({ ...d, action: v }))}
          // 下拉显示中文名，搜索也按中文匹配
          optionFilterProp="label"
          options={actions.map((a) => ({
            value: a,
            label: actionMeta[a] ? actionMeta[a].label : a,
          }))}
        />
        <Select
          allowClear
          placeholder="结果"
          style={{ width: 120 }}
          value={draft.result}
          onChange={(v) => setDraft((d) => ({ ...d, result: v }))}
          options={resultOptions.map((o) => ({ value: o.value, label: o.label }))}
        />
        <Select
          allowClear
          placeholder="来源入口"
          style={{ width: 130 }}
          value={draft.source}
          onChange={(v) => setDraft((d) => ({ ...d, source: v }))}
          options={sourceOptions.map((o) => ({ value: o.value, label: o.label }))}
        />
        <Input
          // 文案要与后端实际匹配的三处一致：actor_id（纯数字）、actor_name（登录名）、
          // 操作人当前姓名。列上显示的是姓名，搜姓名搜不到等于筛选坏了。
          placeholder="操作人（登录名 / 姓名 / ID）"
          style={{ width: 190 }}
          value={draft.actor}
          onChange={(e) => setDraft((d) => ({ ...d, actor: e.target.value }))}
          onPressEnter={search}
        />
        <Tooltip title="datasource:14 精确查某个对象；datasource: 查该类全部；直接填数据源名（如 订单库）按名称查">
          <Input
            placeholder="对象：datasource:14 / 名字"
            style={{ width: 190 }}
            value={draft.object}
            onChange={(e) => setDraft((d) => ({ ...d, object: e.target.value }))}
            onPressEnter={search}
          />
        </Tooltip>
        <Input
          placeholder="来源 IP（支持前缀）"
          style={{ width: 160 }}
          value={draft.ip}
          onChange={(e) => setDraft((d) => ({ ...d, ip: e.target.value }))}
          onPressEnter={search}
        />
        <Input
          // 文案要与后端实际搜的地方一致：detail 全文 + 对象标识。
          // 早先写「库名 / 工单号 / SQL 片段」是过度承诺——query.denied
          // 这类记录的 detail 里根本没有库名，搜库名不该被暗示一定能中。
          placeholder="关键字（工单号 / SQL 片段 / 详情内容）"
          style={{ width: 240 }}
          value={draft.keyword}
          onChange={(e) => setDraft((d) => ({ ...d, keyword: e.target.value }))}
          onPressEnter={search}
        />
        <Button type="primary" icon={<SearchOutlined />} loading={loading} onClick={search}>
          查询
        </Button>
        <Button onClick={reset}>重置</Button>
      </Space>
      {dirty && (
        <div style={{ marginBottom: 12 }}>
          <Text type="warning" style={{ fontSize: 12 }}>
            条件已修改，点「查询」才生效（下方仍是上次查询的结果）
          </Text>
        </div>
      )}

      <Table<AuditLogEntry>
        rowKey="id"
        size="small"
        loading={loading}
        columns={columns}
        // 定宽列合计已超过一屏：必须给 scroll.x，否则「做了什么事」会被压成
        // 零宽、后面的列被挤出视口。fixed: 'left' 在没有 scroll.x 时是 no-op。
        scroll={{ x: 1400 }}
        dataSource={items}
        locale={{ emptyText: <Empty description={hasFilter ? '没有符合条件的记录' : '还没有审计记录'} /> }}
        expandable={{
          // 展开行是「核对视图」：翻译后的那一栏用于扫读，这里用于核对。
          // 保留原始标识（object 原值、完整 UA、记录编号）的用意是——
          // 排查时经常要把某个值原封不动贴出来，对着代码或日志比对。
          expandedRowRender: (r) => {
            const rows = detailRows(r.detail ?? {})
            return (
              <Space direction="vertical" size={12} style={{ width: '100%' }}>
                {rows.length > 0 ? (
                  <Descriptions size="small" column={2} bordered>
                    {rows.map((x) => (
                      <Descriptions.Item key={x.key} label={x.label} span={x.mono ? 2 : 1}>
                        {x.mono ? (
                          <pre
                            style={{
                              margin: 0,
                              maxHeight: 220,
                              overflow: 'auto',
                              whiteSpace: 'pre-wrap',
                              wordBreak: 'break-all',
                              fontSize: 12,
                            }}
                          >
                            {x.text}
                          </pre>
                        ) : (
                          <Text>{x.text}</Text>
                        )}
                      </Descriptions.Item>
                    ))}
                  </Descriptions>
                ) : (
                  <Text type="secondary">这条记录没有附加详情</Text>
                )}
                <Descriptions size="small" column={2} bordered>
                  <Descriptions.Item label="记录编号">#{r.id}</Descriptions.Item>
                  <Descriptions.Item label="当时角色">
                    {r.actor_role ? roleLabels[r.actor_role] ?? r.actor_role : '未记录（历史记录）'}
                  </Descriptions.Item>
                  <Descriptions.Item label="完整时间">
                    {dayjs(r.created_at).format('YYYY-MM-DD HH:mm:ss')}
                  </Descriptions.Item>
                  <Descriptions.Item label="来源 IP">
                    {prettyIP(r.ip).text || '—'}
                  </Descriptions.Item>
                  <Descriptions.Item label="对象">
                    {objectText(r, names)}
                  </Descriptions.Item>
                  <Descriptions.Item label="原始对象标识">
                    <Text code>{r.object || 'system'}</Text>
                  </Descriptions.Item>
                  <Descriptions.Item label="浏览器 / 客户端" span={2}>
                    <Text style={{ wordBreak: 'break-all' }} copyable={!!r.user_agent}>
                      {r.user_agent || '—'}
                    </Text>
                  </Descriptions.Item>
                </Descriptions>
              </Space>
            )
          },
        }}
        pagination={{
          current: page,
          pageSize: PAGE_SIZE,
          total,
          showSizeChanger: false,
          // 总数有实际用途：它回答「这一批操作到底有多少条」，
          // 是判断「有没有人在刷接口」的第一步。
          showTotal: (t) => `共 ${t} 条`,
          onChange: (p) => {
            setPage(p)
            void load(applied, p)
          },
        }}
      />
    </Card>
  )
}

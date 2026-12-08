import { Alert, Button, Modal, Popconfirm, Space, Table, Tag, Typography, message } from 'antd'
import type { ColumnsType } from 'antd/es/table'
import type {
  ChangeItemResult,
  ChangeTicket,
  ChangeTicketItem,
  ChangeTicketResult,
  ChangeTicketStatus,
  DatasourceType,
} from '@/api/types'
import dayjs from 'dayjs'
import { isUnconditionalWrite, startsWithKeyword } from '@/sql/parse'
import type { SqlDialect } from '@/sql/parse'

const { Text } = Typography

// 四种数据源都支持变更工单。语句形态不同：SQL 方言 / Redis 命令清单 / MongoDB 操作文档，
// 后端按类型分别校验，前端只按类型换输入提示与是否按分号拆语句。
export const CHANGE_SUPPORTED: DatasourceType[] = ['mysql', 'postgresql', 'mongodb', 'redis']

/** 该类型的内容是不是「多条 SQL 语句」：只有 SQL 才按分号拆成多条子单。 */
export function splittableSql(type?: DatasourceType) {
  return type === 'mysql' || type === 'postgresql'
}

/** 变更语句输入框在非 SQL 数据源下的标题。 */
export function textLabelOf(type?: DatasourceType) {
  switch (type) {
    case 'redis':
    case 'mongodb':
      return '变更命令'
    default:
      return '变更语句'
  }
}

/**
 * 输入框下方的填写提示。
 *
 * 多条语句属于**同一张工单**：一次审批、按书写顺序执行、一次整单回滚，不再拆成多张。
 */
export function sqlInputHint(type?: DatasourceType) {
  switch (type) {
    case 'redis':
      return '这是「高级」方式：一行一条命令（SET / HSET / DEL 等），不支持只读命令与 FLUSHALL / CONFIG。全部命令属于同一张工单，按书写顺序逐条执行。不想手写命令请切回「值编辑」。'
    case 'mongodb':
      return '写 mongosh 风格的命令：db.<集合>.insertOne / insertMany / updateOne / updateMany / replaceOne / deleteOne / deleteMany / drop / createIndex。多条命令**一行一条**（分隔符是分号或换行），每条命令是一个独立子单，分别执行、分别生成回滚；文档内部的换行不会把命令拆开，插入的文档必须显式写 _id。建索引必须显式写 name，两种写法都行：createIndex({"a":1}, {"name":"idx_a"}) 或 createIndex({"a":1,"name":"idx_a"})；不支持第三个参数。回滚按索引名删除。若集合里已有**同名的不同索引**，执行时会改名为 <名字>_dwrollback（工单上会带告警，回滚删的是改名后的那个）；**同名且同键**时不改名，由数据库自行判重。索引选项只支持 name / unique / sparse / hidden / expireAfterSeconds / partialFilterExpression；索引字段的取值只支持 1 / -1 / "text" / "hashed"；要索引的字段名请不要与选项名相同（如 name），这类会提示交给 DBA 建。'
    case 'mysql':
    case 'postgresql':
      return '多条语句用分号分隔，它们属于同一张工单，按书写顺序逐条执行；每条的回滚语句由平台自动生成。支持 INSERT / UPDATE / DELETE，结构变更只支持新增类：ALTER TABLE … ADD COLUMN / ADD INDEX / ADD PRIMARY KEY / ADD CONSTRAINT 名 UNIQUE（回滚按逆序 DROP COLUMN / INDEX / CONSTRAINT）、CREATE TABLE … (…)（回滚 DROP TABLE）与 CREATE [UNIQUE] INDEX 名 ON 表 (…)（回滚 DROP INDEX）；索引、约束必须显式写名字。'
    default:
      return '先选择数据源。'
  }
}

/** 目标库字段在不同数据源下的含义，直接显示给用户，避免填错。 */
export const TARGET_HINT: Record<DatasourceType, string> = {
  mysql: 'MySQL 填库名；SQL 里的表名可直接写裸表名。',
  postgresql: 'PostgreSQL 填 schema（如 public）；SQL 里的表名请自行带上前缀。',
  mongodb: 'MongoDB 填库名。命令形如 db.users.updateOne({"_id": ...}, {"$set": {...}})。',
  redis: '填要变更的 Redis db 号（非负整数，默认 0），可从列表选。数据源不绑定 db，一张工单只落在这一个 db 上。变更命令写 SET / HSET / DEL 等，一行一条。',
}

// 一张工单最多包含的语句数（与后端 maxChangeBatch 一致）。
export const MAX_STATEMENTS = 20

// 工单表格每页行数。
export const PAGE_SIZE = 20

/**
 * 整单可以回滚：已执行、部分成功、回滚失败（可重试）；
 * 「执行失败」只有在某条语句结果未定（可能已生效）时才能回滚——普通失败一定没生效。
 */
export function canRollback(t: ChangeTicket) {
  if (t.status === 'executed' || t.status === 'partial_failed' || t.status === 'rollback_failed') return true
  return t.status === 'failed' && t.items.some((i) => i.exec_unknown)
}

/**
 * 可以「继续执行」：执行失败 / 部分成功，且没有任何一条已回滚。
 * 回滚过的工单不能续跑（后端同样拒绝）：续跑会把刚撤掉的改动再做一遍。
 */
export function canResume(t: ChangeTicket) {
  if (t.status !== 'failed' && t.status !== 'partial_failed') return false
  return !t.items.some((i) => i.rollback_at)
}

/** 续跑的起点：第一条没成功的语句（已执行的跳过）。 */
export function resumeFrom(t: ChangeTicket): ChangeTicketItem | undefined {
  return t.items.find((i) => i.status !== 'executed' && i.status !== 'rolled_back')
}

/** 前向结果未定的失败：回滚语句可能本来就不适用，DBA 核实后可标记「无需回滚」。 */
export function canSkipRollback(it: ChangeTicketItem) {
  return !!it.exec_unknown && (it.status === 'failed' || it.status === 'rollback_failed')
}

/** 有需要人看一眼的语句：停在执行中、执行失败、回滚失败。详情里的「执行明细」对这类工单默认展开。 */
export function hasTrouble(t: ChangeTicket) {
  return t.items.some((i) => i.status === 'executing' || i.status === 'failed' || i.status === 'rollback_failed')
}

/**
 * 定时单详情里「执行时间」那一行后面补的括号说明。
 *
 * 为什么要有：定时单审批通过后停在 approved，详情面板不写清「会不会自动跑」，
 * DBA 只能猜——猜「不会跑」就会去点执行，而在 24h 窗口内点必然撞上执行占位 409。
 *
 * 三条规则，与后端的 approveScheduledBranch 同口径（认领优先于时间）：
 *   - fired_at 为空 → 没有结论可讲，不发说明（由上方状态标签表达）；
 *   - fired_at 非空且计划时间仍在 24h 内 → 平台已接管，人不要动手；
 *   - fired_at 非空且计划时间已出窗 → 平台放弃这一轮。
 *
 * 但后两条只在**仍是 approved** 时才有意义：单子已经离开 approved（被手动执行 /
 * 被撤销 / 已在执行），fired_at 只是历史痕迹，「平台不会再自动执行」或
 * 「不需要再做任何操作」都是句没人需要的话——读者要看的是当前状态，
 * 那是上方状态标签的职责。
 */
export function scheduledHint(t: ChangeTicket): string {
  if (!t.scheduled_at || !t.scheduled_fired_at) return ''
  if (t.status !== 'approved') return ''
  const withinWindow = dayjs(t.scheduled_at).isAfter(dayjs().subtract(24, 'hour'))
  return withinWindow
    ? '（平台已接管，不需要再做任何操作）'
    : '（已过 24 小时补跑窗口，平台不会再自动执行）'
}

const statusMeta: Record<ChangeTicketStatus, { color: string; label: string }> = {
  pending: { color: 'processing', label: '待审批' },
  approved: { color: 'cyan', label: '待执行' },
  executing: { color: 'processing', label: '执行中' },
  executed: { color: 'success', label: '已执行' },
  partial_failed: { color: 'warning', label: '部分成功' },
  failed: { color: 'error', label: '执行失败' },
  rolled_back: { color: 'purple', label: '已回滚' },
  rollback_failed: { color: 'magenta', label: '回滚失败' },
  rejected: { color: 'error', label: '已驳回' },
  canceled: { color: 'default', label: '已撤销' },
}

/**
 * 工单状态标签。
 *
 * scheduledAt / firedAt 只在定时单上有值（见 ChangeTicket.scheduled_at）。
 *
 * 为什么「定时」要在标签上体现：定时单审批通过后同样停在 approved，
 * 与一张可以立刻执行的单长得一模一样 —— DBA 会以为执行按钮失灵、或者
 * 干脆去点「执行」把它提前跑到生产库上。把计划时间写在标签里，
 * 「什么时候会动」就不用再去详情里翻。
 *
 * firedAt 非空意味着「这一轮定时执行已经有结论」（认领成功，或确认漏跑），
 * 所以必须再分两档，光看 firedAt 会把漏跑标成「执行中」：
 *   - 认领后尚未开跑（fired_at 在 24 小时窗口内）：标「定时执行中」，
 *     这一小段窗口里再点执行会撞上占位。
 *   - 计划时间已过 24 小时：平台**不会**执行它（调度器只标记不执行），
 *     标「定时已漏跑」，否则 DBA 会一直等一个不会发生的事。
 */
export function statusTag(status: ChangeTicketStatus, unknown?: boolean, scheduledAt?: string, firedAt?: string) {
  // 执行超时、结果未定的 failed：语句可能已经生效，不能只显示成「执行失败」
  if (status === 'failed' && unknown) return <Tag color="warning">结果未定</Tag>
  // 定时单：仍停在 approved 但要让人看出「什么时候跑」。
  if (status === 'approved' && scheduledAt) {
    const at = dayjs(scheduledAt)
    const label = at.format('MM-DD HH:mm')
    if (firedAt) {
      // fired_at 与 scheduled_at 都非空：可能是「刚认领、正要跑」，也可能是
      // 「确认漏跑、再也不跑」。分界就是后端的 24 小时窗口
      // （store.DueScheduled / MissedScheduled 的左开右闭），这里必须按同一口径分流，
      // 否则漏跑的单会显示成「执行中」，DBA 会一直等下去。
      //
      // 用 `!isAfter` 而不是 `isBefore`：后端 MissedScheduled 的条件是
      // `scheduled_at <= now-24h`（闭区间），`isBefore` 是严格小于，
      // 恰好 24 小时那一刹那两边会分到不同的档——而这一档的后果是
      // 「显示执行中」和「已经没人管了」的区别。
      const missed = !at.isAfter(dayjs().subtract(24, 'hour'))
      return missed
        ? <Tag color="orange">定时已漏跑（{label}）</Tag>
        : <Tag color="geekblue">定时执行中（{label}）</Tag>
    }
    return <Tag color="cyan">待执行 · 定时 {label}</Tag>
  }
  const meta = statusMeta[status] ?? { color: 'default', label: status }
  return <Tag color={meta.color}>{meta.label}</Tag>
}

/**
 * 环境标签：按该环境在排序里的**位置占比**取色，不硬编码「生产=红」。
 *
 * 为什么不按名字判断：环境值是 DBA 自定义的，`if (name === '生产')` 在有人
 * 把它叫 PROD / prod / 线上 时立刻失效，而且这类判断会散落到每个页面。
 * 按位置取色的语义是「越靠后的环境越危险」，与 sort 的实际用法一致
 * （sort 只排序，不参与校验，见 EnvPage）。
 *
 * 环境清单没加载到、或这个环境已被删除时给中性色——**不猜**。
 */
export function envTag(envName: string | undefined | null, envs: { name: string; sort: number }[]) {
  if (!envName) return null
  const sorted = [...envs].sort((a, b) => a.sort - b.sort)
  const idx = sorted.findIndex((e) => e.name === envName)
  if (idx < 0 || sorted.length === 0) return <Tag>{envName}</Tag>
  // 只有一个环境时谈不上位置，给中性色（否则 0/0 = NaN，落到最后一个分支）
  const ratio = sorted.length === 1 ? 0 : idx / (sorted.length - 1)
  const color = ratio >= 2 / 3 ? 'red' : ratio >= 1 / 3 ? 'gold' : 'blue'
  return <Tag color={color}>{envName}</Tag>
}

/**
 * 可以流转到其他数据源：全部语句执行成功、没有任何子单回滚过、
 * 且这张单还没流转出去。
 *
 * 与后端 promoteTicket 的前置校验一一对应，但**前端不参与判定**：
 * 这里只决定按钮显不显示，少让人点到一个必然 409 的按钮。
 * 任何一条不满足后端仍会拒绝。收紧的代价是「按钮不显示，人以为功能不存在」，
 * 所以每一条收紧都必须与后端同一个理由。
 *
 * partial_failed **不放行**（早先放开过，已收回）：流转会把原单的全部语句
 * 照搬到目标环境，其中包含在源环境已经失败的那一条，甚至包含结果未定
 * （exec_unknown）的子单。审批人拿到的新单是一张「完整待审批单」，
 * 从说明里看不出哪条失败过——这不是「把成功的那部分带过去」，是偷偷带上失败的。
 * 要流转这类单子，先在原单上「继续执行」把剩余语句跑完，或回滚后重新提交。
 */
export function canPromote(t: ChangeTicket) {
  if (t.status !== 'executed') return false
  if (t.promoted_to_ticket_id) return false
  // 有任何一条已回滚就不允许：此时原单的数据已经被撤回，
  // 把变更带到生产环境等于绕过了这次回滚。
  return !t.items.some((i) => i.rollback_at)
}

/** 状态筛选项（「全部工单」页）。 */
export const statusOptions: { value: string; label: string }[] = [
  { value: 'pending', label: '待审批' },
  { value: 'approved', label: '待执行' },
  { value: 'executing', label: '执行中' },
  { value: 'executed', label: '已执行' },
  { value: 'partial_failed', label: '部分成功' },
  { value: 'failed', label: '执行失败' },
  { value: 'rolled_back', label: '已回滚' },
  { value: 'rollback_failed', label: '回滚失败' },
  { value: 'rejected', label: '已驳回' },
  { value: '', label: '全部' },
]

// 后端禁止的语句：它们的回滚语句恢复不了数据。
const DENIED_KEYWORDS = ['DROP TABLE', 'DROP DATABASE', 'DROP SCHEMA', 'TRUNCATE']

/**
 * 提交前的本地校验（**一条语句**），返回给用户看的问题列表；为空表示没有问题。
 *
 * 只校验变更语句本身：回滚语句由平台生成，用户不需要（也无法）填写。
 * 「一张工单里有几条」不在这里判，提交页对整段内容单独算。
 */
export function localIssues(sqlText: string, dialect?: SqlDialect): { level: 'warning' | 'error'; text: string }[] {
  const issues: { level: 'warning' | 'error'; text: string }[] = []
  const denied = DENIED_KEYWORDS.find((kw) => startsWithKeyword(sqlText, kw, dialect))
  if (denied) {
    issues.push({ level: 'error', text: `工单不允许执行 ${denied}：这类语句执行后无法恢复数据。` })
  }
  if (isUnconditionalWrite(sqlText, dialect)) {
    issues.push({
      level: 'warning',
      text: '这条 UPDATE / DELETE 没有 WHERE 条件，会作用于整张表。确认这确实是想要的结果再提交。',
    })
  }
  return issues
}

export const issueAlerts = (
  issues: { level: 'warning' | 'error'; text: string }[],
  style?: React.CSSProperties,
) => issues.map((i, idx) => <Alert key={idx} type={i.level} showIcon message={i.text} style={{ marginTop: 8, ...style }} />)

export const preStyle: React.CSSProperties = {
  background: '#fafafa',
  border: '1px solid #f0f0f0',
  borderRadius: 6,
  padding: 12,
  margin: '6px 0 0',
  whiteSpace: 'pre-wrap',
  wordBreak: 'break-all',
  fontSize: 13,
  maxHeight: 260,
  overflow: 'auto',
}

const cellPre: React.CSSProperties = { ...preStyle, margin: 0, padding: 6, maxHeight: 120 }

export function SqlBlock({
  title,
  value,
  datasourceType,
}: {
  title: string
  value: string
  /** Redis 工单按行渲染并高亮首词（命令名），让审批人一眼看清算的是什么 key */
  datasourceType?: DatasourceType
}) {
  if (datasourceType === 'redis') {
    return (
      <div style={{ marginBottom: 12 }}>
        <Text strong>{title}</Text>
        <pre style={preStyle}>
          {value.split('\n').map((line, i) => {
            // 只高亮「第一个空白前的词」：不做语法解析，够看清命令名即可
            const m = /^(\s*)(\S+)([\s\S]*)$/.exec(line)
            if (!m) return <div key={i}>{line || '\u00a0'}</div>
            return (
              <div key={i}>
                {m[1]}
                <Text code style={{ fontWeight: 600 }}>
                  {m[2]}
                </Text>
                {m[3]}
              </div>
            )
          })}
        </pre>
      </div>
    )
  }
  return (
    <div style={{ marginBottom: 12 }}>
      <Text strong>{title}</Text>
      <pre style={preStyle}>{value}</pre>
    </div>
  )
}

/** 回滚语句标题：说明它是平台怎么得到的。 */
export function rollbackTitle(it: ChangeTicketItem) {
  return it.rollback_source === 'auto' ? '回滚语句（平台按执行前的原值自动生成）' : '回滚语句'
}

/** 回滚语句正文：没有时给出原因，不显示一个空白框。 */
export function rollbackText(it: ChangeTicketItem) {
  if (it.rollback_sql.trim()) return it.rollback_sql
  return it.rollback_warning
    ? `（暂时没有回滚语句）${it.rollback_warning}`
    : '（还没有回滚语句：执行成功后平台会按插入结果补上）'
}

export interface ItemColumnHandlers {
  isDBA: boolean
  busy: boolean
  onRecover: (it: ChangeTicketItem) => void
  onSkip: (it: ChangeTicketItem) => void
}

/**
 * 「执行明细」表的列：一条子单一行。recover / 无需回滚只在这张表里出现。
 * 申请人看到的是只读版（没有操作列）。
 */
export function itemColumns(h: ItemColumnHandlers): ColumnsType<ChangeTicketItem> {
  const cols: ColumnsType<ChangeTicketItem> = [
    { title: '序号', dataIndex: 'seq', width: 56 },
    { title: '变更语句', dataIndex: 'sql_text', width: 240, render: (v: string) => <pre style={cellPre}>{v}</pre> },
    {
      title: '回滚语句',
      dataIndex: 'rollback_sql',
      width: 240,
      render: (_: unknown, r) => <pre style={cellPre}>{rollbackText(r)}</pre>,
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 130,
      render: (v: ChangeTicketStatus, r) => (
        <Space size={4} wrap>
          {statusTag(v, r.exec_unknown)}
          {v === 'rollback_failed' && r.exec_unknown ? <Text type="secondary">前向结果未定</Text> : null}
        </Space>
      ),
    },
    { title: '影响行数', dataIndex: 'affected_rows', width: 84, render: (v: number, r) => (r.executed_at ? v : '—') },
    {
      title: '说明',
      render: (_, r) => (
        <>
          {r.exec_error ? <pre style={{ ...cellPre, border: 'none', background: 'transparent' }}>{r.exec_error}</pre> : null}
          {r.rollback_error ? (
            <pre style={{ ...cellPre, border: 'none', background: 'transparent' }}>{r.rollback_error}</pre>
          ) : null}
        </>
      ),
    },
  ]
  if (h.isDBA) {
    cols.push({
      title: '操作',
      width: 170,
      render: (_, r) => (
        <Space size={4} wrap>
          {r.status === 'executing' ? (
            <Popconfirm
              title="重置为待执行？"
              description="仅在确认没有人在执行它时使用（语句跑完了、结果没记上）。它会回到「待执行」并带上「可能已经生效」的提示。"
              onConfirm={() => h.onRecover(r)}
            >
              <Button size="small" loading={h.busy}>
                重置为待执行
              </Button>
            </Popconfirm>
          ) : null}
          {canSkipRollback(r) ? (
            <Button size="small" onClick={() => h.onSkip(r)}>
              无需回滚
            </Button>
          ) : null}
        </Space>
      ),
    })
  }
  return cols
}

/**
 * 审批 / 执行 / 回滚的结果：一条语句一行，中途停止时说明停在哪。
 *
 * `persist_failed`（语句跑了、状态没记上）与 `rollback_unknown`（回滚结果未定）都用 warning 弹窗：
 * 前者要「先刷新确认、不要重试」，后者要「先到目标库核实」，都不能当成功报。
 */
export function showRunResult(label: string, res: ChangeTicketResult, scheduled = false) {
  if (res.deferred) {
    // 标题带上 label：传进来的是「审批通过（定时）」「执行」「回滚」三种，
    // 写死一句「已审批通过」会让「执行 / 回滚」的 deferred 也说到审批上去。
    //
    // 定时单的 deferred 是**正常状态**（审批通过、等计划时间），不是
    // 「本该执行却没执行」。所以不再接「但本次没有执行」：那句话对
    // 立即执行的单是实话（该跑没跑），对定时单是反话，读起来像出了岔子。
    Modal.warning({
      title: scheduled ? label : `${label}，但本次没有执行`,
      width: 720,
      content: <pre style={{ whiteSpace: 'pre-wrap' }}>{res.error}</pre>,
    })
    return
  }
  const persistFailed = !!res.persist_failed || res.results.some((r) => r.persist_failed)
  const rollbackUnknown = !!res.rollback_unknown || res.results.some((r) => r.rollback_unknown)
  const cols: ColumnsType<ChangeItemResult> = [
    { title: '序号', dataIndex: 'seq', width: 60, render: (v: number | undefined) => v ?? '—' },
    {
      title: '结果',
      width: 170,
      // 执行失败后平台会自动回滚：同一条 seq 既有执行行也有自动回滚行，回滚行标出「自动回滚」
      render: (_, r) => {
        const tag = r.persist_failed ? (
          <Tag color="warning">结果未记上</Tag>
        ) : r.skipped ? (
          <Tag>跳过</Tag>
        ) : r.status === 'rollback_failed' && r.rollback_unknown ? (
          <Tag color="warning">回滚结果未定</Tag>
        ) : r.status ? (
          statusTag(r.status, r.exec_unknown)
        ) : (
          <Tag color="error">未处理</Tag>
        )
        return r.auto_rollback ? (
          <Space size={4}>
            <Tag color="processing">自动回滚</Tag>
            {tag}
          </Space>
        ) : (
          tag
        )
      },
    },
    { title: '影响行数', dataIndex: 'affected_rows', width: 90, render: (v: number | undefined) => v ?? '—' },
    {
      title: '说明',
      render: (_, r) => (r.error ? <pre style={{ whiteSpace: 'pre-wrap', margin: 0, fontSize: 12 }}>{r.error}</pre> : ''),
    },
  ]
  const modal = persistFailed || rollbackUnknown || res.stopped ? Modal.warning : Modal.info
  modal({
    title: (
      <span>
        {label}
        {persistFailed
          ? '（有语句的结果未记上，请刷新确认）'
          : rollbackUnknown
            ? '（有回滚结果未定，请先到目标库核实）'
            : res.stopped
              ? '（中途停止）'
              : '（全部完成）'}
      </span>
    ),
    width: 820,
    content: (
      <>
        {persistFailed && (
          <Alert
            type="warning"
            showIcon
            message="有语句已经在目标库执行，但状态没有写进工单表。请刷新确认工单的当前状态；确认之前不要重试，重试会让语句再执行一次。"
            style={{ margin: '8px 0 12px' }}
          />
        )}
        {rollbackUnknown && (
          <Alert
            type="warning"
            showIcon
            message="有回滚语句没有得到目标库的结果，撤回可能已经生效，也可能没有。核实之前不要再次回滚——再次回滚会让回滚语句再执行一遍。"
            style={{ margin: '8px 0 12px' }}
          />
        )}
        <Alert
          type={persistFailed || rollbackUnknown || res.stopped ? 'warning' : 'success'}
          showIcon
          message={res.message}
          style={{ margin: '8px 0 12px' }}
        />
        <Table
          // 同一条 seq 可能同时有执行行与自动回滚行，rowKey 要把两者分开
          rowKey={(r) => `${r.seq ?? r.item_id ?? ''}-${r.auto_rollback ? 'rb' : 'exec'}`}
          size="small"
          pagination={false}
          columns={cols}
          dataSource={res.results}
        />
      </>
    ),
  })
}

/** 请求没有得到响应（超时 / 断网）：语句可能已经在目标库执行，不能提示成普通的失败。 */
export function isNoResponse(err: unknown) {
  const code = (err as { code?: string } | null)?.code
  return code === 'ECONNABORTED' || code === 'ETIMEDOUT' || code === 'ERR_NETWORK'
}

export function noResponseWarning(label: string) {
  Modal.warning({
    title: `${label}没有得到执行结果`,
    content: '等待后端响应超时或网络已断开，不代表没有执行。请刷新列表查看工单的当前状态，不要立即重复操作。',
  })
}

/** 「重置为待执行」成功后的提示：这句话必须带「可能已经生效」，否则 DBA 会直接再执行。 */
export function recoveredMessage(t: ChangeTicket, it: ChangeTicketItem) {
  message.success(`工单 #${t.id} 第 ${it.seq} 条已放回待执行；重新执行之前请先到目标库核实`)
}

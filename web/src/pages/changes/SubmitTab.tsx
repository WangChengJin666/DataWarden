import { useEffect, useMemo, useRef, useState } from 'react'
import { Alert, AutoComplete, Button, Card, DatePicker, Form, Input, message, Radio, Select, Space, Tabs, Tag, Typography } from 'antd'
import dayjs, { type Dayjs } from 'dayjs'
import { Compartment } from '@codemirror/state'
import { EditorView } from '@codemirror/view'
import { MySQL, PostgreSQL, sql, type SQLDialect as CmSQLDialect } from '@codemirror/lang-sql'
import CodeMirror from '@uiw/react-codemirror'
import { createChangeTicket, getSchema, listDatabasesWithMeta, listMyDatasources, listSchemas } from '@/api/client'
import type { DatasourceBrief, DatasourceType } from '@/api/types'
import { splitStatements } from '@/sql/parse'
import type { SqlDialect } from '@/sql/parse'
import { buildSchemaMap, buildSqlExtensions, type SchemaMap } from '@/sql/completion'
import { splitMongoCommands } from '@/sql/mongo'
import {
  CHANGE_SUPPORTED,
  MAX_STATEMENTS,
  TARGET_HINT,
  issueAlerts,
  localIssues,
  splittableSql,
  sqlInputHint,
  textLabelOf,
} from './shared'
import RedisValueEditor from './RedisValueEditor'
import { renderCommands, tooManyCommands, type RedisChange } from './redisCommands'
import { useSqlValidation } from '../sqlValidate'
import { SqlCheckNote } from '../SqlCheckNote'
import { reportError } from '@/api/reportError'

const { Text } = Typography

/**
 * 表结构请求的防抖时长。
 *
 * 目标库是 AutoComplete 受控字段，逐字符变化；300ms 是「用户停顿后再拉」与
 * 「选完库立刻能用提示」之间的平衡，与查询页库名输入的手感一致。
 */
const SCHEMA_DEBOUNCE_MS = 300

/** 表结构提示的文案：把加载状态翻译成「能不能提示、为什么不能」。 */
function schemaHint(state: 'idle' | 'ready' | 'empty' | 'denied') {
  switch (state) {
    case 'ready':
      return '字段结构随所选数据源与目标库自动加载。'
    case 'denied':
      // 申请人是常态：还没有这个库的授权。要明确「不影响提交」，
      // 否则用户会以为没授权就交不了工单，转头去申请一份其实不需要的权限。
      return '你还没有该数据源 / 库的查询授权，暂无字段提示（不影响提交工单；需要时可先申请授权）。'
    case 'empty':
      return '这个库没有取到表信息，暂不提示字段（不影响提交）。'
    default:
      return '选好数据源与目标库后会自动加载字段。'
  }
}

interface SubmitProps {
  onSubmitted: () => void
  /** 从查询页跳转带过来的初始目标（datasourceId / database / key） */
  initial?: { datasourceId?: number; database?: string; key?: string }
}

/**
 * 提交工单表单。
 *
 * SQL / MongoDB 是一个编辑器，点提交直接走；Redis 有两种输入方式：
 * 「值编辑」（默认，取到当前值后在界面上改）与「高级：直接写命令」。
 * 两者二选一：同时有内容的话，「这次到底提交了什么」说不清。
 *
 * 多条语句**不确认顺序**：它们属于同一张工单，按书写顺序执行，用户无需感知拆分。
 */
export default function SubmitTab({ onSubmitted, initial }: SubmitProps) {
  const [form] = Form.useForm()
  const [datasources, setDatasources] = useState<DatasourceBrief[]>([])
  const [dbOptions, setDbOptions] = useState<{ value: string; label: string }[]>([])
  // PostgreSQL 的 schema 候选：PG 的目标要两个维度——database（db_name）与
  // schema（表单的 database 字段，迁移 0042 之后两者在 PG 上是不同层）。
  const [pgSchemaOptions, setPgSchemaOptions] = useState<{ value: string; label: string }[]>([])
  // PG schema 候选请求的序号与防抖定时器（见 loadPgSchemas）
  const pgSchemaReqSeq = useRef(0)
  const pgSchemaTimer = useRef<number | undefined>(undefined)
  // 卸载时清掉排队的定时器：提交成功后本组件会被卸载，
  // 留着它会在卸载后发一次 /schemas 并 setState（无效开销）。
  useEffect(
    () => () => {
      window.clearTimeout(pgSchemaTimer.current)
      // 序号也要推进：定时器清了，但在飞的响应回来时仍会 setState（卸载后无效开销）
      pgSchemaReqSeq.current += 1
    },
    [],
  )
  const [submitting, setSubmitting] = useState(false)
  // submitLock 是**同步**门闩，配合 submitting 一起用。
  // setSubmitting 要等下一次渲染才生效，挡不住同一帧里的第二次点击；
  // 而提交前有一段 await（服务端校验往返），那段时间按钮既没 loading
  // 也没被 submitting 拦住，连点就会建出两份工单。
  const submitLock = useRef(false)
  // Redis 的两种输入模式：值编辑（默认）/ 高级命令
  const [redisMode, setRedisMode] = useState<'form' | 'command'>('form')
  const [redisChange, setRedisChange] = useState<RedisChange | null>(null)
  // 执行方式：立即 / 定时。用 Form 之外的 state 驱动 UI 的显隐，
  // 时间值本身交给 Form.Item（name="scheduled_at"）管理，
  // 这样「切回立即」时 clear 一次就够，不必手工维护两份真相。
  const [scheduleMode, setScheduleMode] = useState<'now' | 'later'>('now')

  const sqlText: string = Form.useWatch('sql_text', form) ?? ''
  // `#` 到行尾是否算注释取决于目标库（仅 MySQL），拆分与校验都要按所选数据源的方言来
  const datasourceId: number | undefined = Form.useWatch('datasource_id', form)
  // 必须在组件顶层调用：`useWatch` 是 hook，若写在 JSX 的 Tabs items 里，
  // 只有切到 Redis 时才会执行 → 与上一次渲染的 hook 数量不一致，React 直接抛
  // "Rendered more hooks than during the previous render"。
  const database: string | undefined = Form.useWatch('database', form)
  // PostgreSQL 专用：目标 database（实例下的库）。PG 的 database 字段填的是 schema。
  const dbName: string | undefined = Form.useWatch('db_name', form)
  const dsType = datasources.find((d) => d.id === datasourceId)?.type as DatasourceType | undefined
  const isPG = dsType === 'postgresql' 
  // Redis / MongoDB 的「语句」不是 SQL：不拆分、不做 SQL 词法校验，由后端按命令白名单校验。
  const isSQL = splittableSql(dsType)
  const dialect: SqlDialect | undefined = isSQL ? (dsType as SqlDialect) : undefined

  // 编辑器里的字段提示（`别名.` → 该表字段、悬停看字段清单）。
  // 与查询页共用 sql/completion.ts：两边各写一套的话，规则会慢慢分叉。
  const [schemaMap, setSchemaMap] = useState<SchemaMap>({})
  // 表结构的加载状态，只用来决定输入框下方那句提示该说什么：
  //   idle   还没选数据源 / 不是 SQL
  //   ready  已加载到字段，可以提示
  //   empty  接口通了但这个库没返回表（空库 / 类型不支持批量读）
  //   denied 没有这个库的读权限（后端 403），需要正向说明，否则用户以为坏了
  const [schemaState, setSchemaState] = useState<'idle' | 'ready' | 'empty' | 'denied'>('idle')
  // 编辑器实例与可热替换的语言 compartment。补全来源每次按键都读 ref，
  // 所以只有「换方言」需要 reconfigure，不重建编辑器（重建会丢光标与滚动位置）。
  const editorView = useRef<EditorView | null>(null)
  const langCompartment = useRef(new Compartment())
  const schemaRef = useRef<SchemaMap>({})
  schemaRef.current = schemaMap
  // 工单的 SQL 可能是 MySQL 也可能是 PostgreSQL：`#` 是否算注释、标识符引号都不同，
  // 方言没选对时补全与语法高亮都会认错，所以按所选数据源切换。
  const dialectRef = useRef<CmSQLDialect>(PostgreSQL)
  dialectRef.current = dsType === 'mysql' ? MySQL : PostgreSQL
  // schema 请求序号：改库 / 改数据源时前一个库的响应可能后到，覆盖掉新的结构
  // 会给出「看起来对但字段全错」的提示，比不提示糟得多。
  const schemaReqSeq = useRef(0)

  // Redis 值编辑模式下提交的内容是拼出来的命令；命令模式走原来的整段文本。
  const formCommands = useMemo(
    () => (redisChange && redisMode === 'form' ? renderCommands(redisChange) : []),
    [redisChange, redisMode],
  )

  // 拆分只认代码部分的分号（字符串 / 注释里的不算），结果就是将要提交的子单与执行顺序。
  // dialect 换了（改选数据源）要重算：`#` 在 MySQL 里是注释、在 PostgreSQL 里是操作符。
  // 拆分只认代码部分的分号（字符串 / 注释里的不算），结果就是将要提交的子单与执行顺序。
  // dialect 换了（改选数据源）要重算：`#` 在 MySQL 里是注释、在 PostgreSQL 里是操作符。
  //
  // MongoDB 单独一路：命令按**分号或换行**拆（mongosh 的惯性是一行一条命令），
  // 与后端 adapter.SplitMongoStatements 同一套规则。不拆的话整块内容会成为一个子单，
  // 而后端只认第一个 db.<集合>.<操作>(…)，第二行既不执行也不回滚。
  const stmts = useMemo(() => {
    if (dsType === 'redis') {
      return redisMode === 'form' ? formCommands : (sqlText ?? '').trim() ? [(sqlText ?? '').trim()] : []
    }
    if (dsType === 'mongodb') return splitMongoCommands(sqlText ?? '')
    return isSQL ? splitStatements(sqlText ?? '', dialect) : (sqlText ?? '').trim() ? [(sqlText ?? '').trim()] : []
  }, [dsType, redisMode, formCommands, sqlText, dialect, isSQL])
  const tooMany = stmts.length > MAX_STATEMENTS
  // 每条各自校验，提示里带上序号：后端拒绝时也是按「第几条」说的
  const issues = useMemo(
    () => stmts.flatMap((s, i) => localIssues(s, dialect).map((x) => ({ ...x, text: stmts.length > 1 ? `第 ${i + 1} 条：${x.text}` : x.text }))),
    [stmts, dialect],
  )
  const hasError = tooMany || issues.some((i) => i.level === 'error')

  // 服务端校验：本地检查只能看出「引号没闭合」这类形态问题，表名列名写错
  // 只有数据库知道。它比本地检查慢（要连库），所以由 hook 停顿后才发。
  //
  // 只在 SQL 类型上启用：Redis 的命令与 Mongo 的脚本走各自的白名单，
  // 交给 SQL 解析器只会得到一串不相关的报错。
  const remote = useSqlValidation(stmts, {
    datasourceId,
    // PG：连库校验必须连到**目标 database**，并带上 schema；
    // 缺 schema 时后端只做本地形态检查（probed=false），面板会如实降级。
    database: isPG ? dbName?.trim() : database?.trim(),
    schema: isPG ? database?.trim() : undefined,
    kind: dsType,
    mode: 'change',
  })
  // 服务端报错也算「不能提交」。checking 时不拦：等结论回来按钮自然会变灰，
  // 否则每次打字都要卡一下按钮。
  const remoteError = remote.remoteHasError
  // 空内容也禁用提交：只有注释 / 空白时 stmts 会是空数组，别让按钮点了才吃后端 400
  const cannotSubmit =
    hasError || remoteError || stmts.length === 0 || (dsType === 'redis' && redisMode === 'form' && tooManyCommands(stmts))

  useEffect(() => {
    listMyDatasources()
      .then((items) => {
        setDatasources(items.filter((d) => CHANGE_SUPPORTED.includes(d.type)))
        // 从查询页跳进来：列表到了才能选中（Select 的 value 必须是已存在的选项）
        if (initial?.datasourceId) {
          form.setFieldsValue({
            datasource_id: initial.datasourceId,
            database: initial.database ?? '0',
          })
          void loadDatabases(initial.datasourceId, true, items)
        }
      })
      .catch((e) => reportError(e))
    // initial 只在首次挂载时生效：之后用户自己改选数据源，不该被它拉回去
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  /**
   * 拉候选库 / db 号。
   *
   * listOverride 用于「数据源列表刚拿到、还没渲染」的场景（从查询页跳进来时）：
   * 那时 setDatasources 还没生效，读 datasources 状态会拿到空数组，
   * isRedis 判成 false → db 候选缺「有数据」标记。传入刚取回的列表即可。
   */
  const loadDatabases = async (id: number, keepDatabase = false, listOverride?: DatasourceBrief[]) => {
    // Redis 的目标库是 db 号，数据源不绑定 db：默认值 0，用户按需改成别的 db。
    const pool = listOverride ?? datasources
    const isRedis = pool.find((d) => d.id === id)?.type === 'redis'
    // keepDatabase：从查询页跳进来时 db 已经带好了，不能在这里重置成 0
    if (!keepDatabase) {
      form.setFieldValue('database', isRedis ? '0' : undefined)
      // 换数据源时 PG 的两个维度都要清：旧 database 下的 schema 名单对新数据源无意义
      form.setFieldValue('db_name', undefined)
      setPgSchemaOptions([])
      // 换数据源必须作废**已排队的防抖定时器**与在飞请求：
      // 定时器是用「旧数据源 id + 旧库名」排的，不作废的话它照常触发，
      // 把 A 的 schema 候选写进 B 的下拉（防抖把「在飞请求」变成了「已排队的定时器」，
      // 作废面比原来更大）。
      pgSchemaReqSeq.current += 1
      window.clearTimeout(pgSchemaTimer.current)
    }
    try {
      const { items, nonEmpty } = await listDatabasesWithMeta(id)
      // Redis 的候选是探测出的 db 号（按授权过滤），非空的标一下；
      // 申请人往往还没有该数据源的授权，候选为空是常态，手填即可。
      setDbOptions(
        isRedis
          ? items.map((d) =>
              nonEmpty.includes(d) ? { value: d, label: `db ${d}（有数据）` } : { value: d, label: `db ${d}` },
            )
          : items.map((d) => ({ value: d, label: d })),
      )
    } catch {
      // 列表拉不到不影响手填：目标库 / db 号允许直接输入
      setDbOptions([])
    }
  }

  /**
   * 拉 PostgreSQL 某个 database 下的 schema 候选。
   *
   * 拉不到不报错：申请人往往还没有该数据源的授权，候选为空是常态，手填即可
   * （与库候选同一降级方向）。
   */
  const loadPgSchemas = (id: number, db: string) => {
    // 序号：db_name 是逐字符变化的受控输入，旧库的响应可能后到并覆盖新库候选
    //（与 loadSchema 的 schemaReqSeq 同一手法）。
    const seq = ++pgSchemaReqSeq.current
    window.clearTimeout(pgSchemaTimer.current)
    if (!id || !db) {
      setPgSchemaOptions([])
      return
    }
    // 防抖：每敲一个字符发一次 /schemas 既慢又会把中间态的报错闪给用户看。
    pgSchemaTimer.current = window.setTimeout(() => {
      void (async () => {
        try {
          // skipAuthRedirect：申请人往往还没有该数据源的授权，后端回 403；
          // 不豁免的话全局拦截器会 clearSession() 跳登录，表单内容全丢。
          const items = await listSchemas(id, db, { skipAuthRedirect: true })
          if (seq !== pgSchemaReqSeq.current) return
          setPgSchemaOptions(items.map((x) => ({ value: x, label: x })))
        } catch {
          if (seq !== pgSchemaReqSeq.current) return
          setPgSchemaOptions([])
        }
      })()
    }, SCHEMA_DEBOUNCE_MS)
  }

  const submit = async () => {
    // 校验是异步的，期间按钮还没进入 loading：没有这道门闩，连点会建出两份工单
    // （后端建单不做幂等）。
    //
    // 门闩必须**在 await 之前**就置上。早期版本把 setSubmitting(true) 放在
    // await remote.checkNow() 之后，于是校验往返的那几百毫秒里按钮既没 loading
    // 也没被 submitting 拦住，连点两下会并发跑两遍 submit → 两份工单。
    // 这里用一个 ref 做同步门闩（state 要等下一次渲染才生效，挡不住同一帧的第二次点击）。
    if (submitLock.current) return
    // 按钮 disabled 只是视觉门闩。命令模式 / 值编辑的一帧延迟都可能让点击穿透，
    // 这里再判一次，给出明确提示而不是默默提交一个空工单。
    if (stmts.length === 0) {
      message.warning(
        dsType === 'redis' && redisMode === 'form'
          ? '还没有任何改动：先在「值编辑」里取值并修改，或切到「高级：直接写命令」'
          : '变更内容不能为空',
      )
      return
    }
    // 按下提交时再同步问一次服务端：按钮的 disabled 可能落后一帧（防抖里的
    // 请求还没回来时按钮是亮的），只靠它会把一条刚改错的语句提交上去。
    //
    // 传 stmts 显式覆盖 hook 里的快照：hook 闭包里的是**上一帧**的语句，
    // 而后面 createChangeTicket 用的是这份 stmts。不传就会出现「校验了 A、
    // 提交了 B」——用户粘贴一大段后立刻点提交时最容易踩到。
    // unverified 记「校验服务故障，本次没验成」。
    // 不在拿到结论时立刻弹提示，而是等表单校验也过了、真要建单之前再弹：
    // 必填项没填时根本不会提交，此时先弹「本次提交未经数据库校验」
    // 会让人以为工单已经发出去了。
    let unverified = false
    if (isSQL) {
      submitLock.current = true
      setSubmitting(true)
      const fresh = await remote.checkNow(stmts)
      if (fresh.stale) {
        // 校验期间语句又变了（结果已过期）。不能当「没问题」放行：
        // 那会提交一份与刚才校验内容无关的语句，而面板显示的是新文本的错。
        submitLock.current = false
        setSubmitting(false)
        message.warning('语句在校验过程中被修改，请确认后再次提交')
        return
      }
      if (fresh.failed) {
        // 校验服务故障：放行，由后端在真正建单时兜底（与查询页同口径）。
        // 不能说「请再次提交」——服务挂着时点多少次都不会成功，
        // 而那会让用户以为是自己语句的问题。
        unverified = true
      }
      if (fresh.issues?.some((x) => x.severity === 'error')) {
        submitLock.current = false
        setSubmitting(false)
        message.error(fresh.issues.find((x) => x.severity === 'error')?.message ?? '语句校验未通过')
        return
      }
    } else {
      submitLock.current = true
      setSubmitting(true)
    }
    const values = await form
      // sql_text 不在这里校验：Redis 值编辑模式下它是空着的（内容在 redisChange 里），
      // 「值编辑有没有改动」由 cannotSubmit 的 stmts.length === 0 兜住。
      //
      // scheduled_at **只在定时模式下**放进校验列表。原因：切回「立即执行」时
      // 那个 Form.Item 已经被卸载，而字段是否仍在校验列表里取决于 antd 内部的
      // preserve 行为 —— 依赖它等于让「能不能提交」取决于库的实现细节。
      // 不列进来反而更准：立即模式下本来就没有这个字段可校验，值也已由
      // 单选 onChange 清空，提交时自然是 undefined。
      //
      // db_name 必须在这个名单里：rc-field-form 的 validateFields 只 resolve
      // 名单内的字段，没列进来的字段在返回值里**恒为 undefined**——
      // 于是 PG 工单会带着 db_name="" 提交，被后端 400 挡回（100% 失败），
      // 而界面上那个必填红框也永远不会出现。非 PG 时该字段没渲染、无规则，
      // 列进来不影响。
      .validateFields(
        scheduleMode === 'later'
          ? ['datasource_id', 'db_name', 'database', 'description', 'scheduled_at']
          : ['datasource_id', 'db_name', 'database', 'description'],
      )
      .then(
        (v) => v,
        () => null,
      )
    if (!values) {
      submitLock.current = false
      setSubmitting(false)
      return
    }
    try {
      if (unverified) {
        message.warning('语句校验服务暂不可用，本次提交未经数据库校验')
      }
      // 只提交变更语句：回滚语句由平台在执行前采集原值后生成，不接受用户输入。
      // 后端不拆分——顺序就是这里给出的顺序。
      await createChangeTicket({
        datasource_id: values.datasource_id as number,
        database: (values.database as string).trim(),
        // PG 必填：目标 database（迁移 0042）。后端缺了会 400
        //「PostgreSQL 工单必须指定目标 database」，不会回落引导库。
        ...(isPG ? { db_name: ((values.db_name as string) ?? '').trim() } : {}),
        description: (values.description as string).trim(),
        statements: stmts.map((s) => ({ sql_text: s })),
        // 用 toISOString（UTC 的 RFC3339）：后端按绝对时刻解析，
        // 不带 +08:00 这种本地偏移，跨时区部署时不会出现半天的偏差。
        // 立即执行时**不带**该字段（undefined 不会被序列化）。
        scheduled_at: values.scheduled_at ? (values.scheduled_at as Dayjs).toISOString() : undefined,
      })
      // 定时单的成功提示必须说出「什么时候执行」：只写「已提交、等待审批」
      // 的话，提交人不知道这张单会不会在审批通过时立刻动生产库。
      const at = values.scheduled_at as Dayjs | undefined
      message.success(
        scheduleMode === 'later' && at
          ? `工单已提交（定时 ${at.format('MM-DD HH:mm')} 执行），等待 DBA 审批，可在「我的工单」查看`
          : stmts.length > 1
            ? `工单已提交（${stmts.length} 条${dsType === 'redis' ? '命令' : '语句'}将按顺序执行），等待 DBA 审批，可在「我的工单」查看`
            : '工单已提交，等待 DBA 审批，可在「我的工单」查看',
      )
      form.resetFields()
      // 模式复位：不清的话下一次提交时单选框还停在「定时执行」，
      // 而时间已被 resetFields 清空，界面上是一个没有时间的定时单。
      setScheduleMode('now')
      setDbOptions([])
      onSubmitted()
    } catch (e) {
      reportError(e)
    } finally {
      submitLock.current = false
      setSubmitting(false)
    }
  }

  /**
   * 拉整库表结构，供编辑器提示字段。
   *
   * 失败静默：没有提示不影响提交，弹窗反而打断输入（与查询页同口径）。
   * 403（还没有这个库的授权）也只是「没有提示」，所以请求带 skipAuthRedirect，
   * 否则拦截器会清会话跳登录——申请人申请中就会反复被踢出去。
   */
  const loadSchema = async (id: number, db: string, schema?: string) => {
    const seq = ++schemaReqSeq.current
    try {
      const items = await getSchema(id, db, { skipAuthRedirect: true, schema })
      if (seq !== schemaReqSeq.current) return
      setSchemaMap(buildSchemaMap(items, db))
      setSchemaState(items.length > 0 ? 'ready' : 'empty')
    } catch {
      if (seq !== schemaReqSeq.current) return
      setSchemaMap({})
      setSchemaState('denied')
    }
  }

  // 数据源或目标库变化就重拉表结构：留着上一个库的 schema 会让编辑器
  // 提示一堆根本不在当前库里的表，比没有提示更误导。
  //
  // 两个细节：
  //   1) 必须防抖。目标库是 AutoComplete **受控**字段，用户每敲一个字符
  //      form 的 database 就变一次，effect 跟着跑一次——不防抖时输入 `shop_db`
  //      会打出 7 个 `/schema` 请求（`s`、`sh`、`sho`… 全是不存在的库，
  //      还会把 schemaState 刷成「没有表信息」）。序号只能保证「最后到的那份
  //      生效」，挡不住请求风暴。
  //   2) 只在库**真的变了**时才清空 schemaMap。同库输入期间保留旧结构，
  //      否则每敲一个字符都 setSchemaMap({})（新对象）→ 多一次渲染，
  //      补全面板还会闪一下。
  const schemaOwner = useRef<string>('')
  useEffect(() => {
    const db = database?.trim() ?? ''
    // PG 多一层：schema（表单的 database 字段）没选时也不拉表结构
    if (!isSQL || !datasourceId || !db || (isPG && !dbName?.trim())) {
      // 序号自增让在途请求的结果被丢弃（否则切回来时会被旧响应覆盖）
      schemaReqSeq.current += 1
      if (schemaOwner.current !== '') {
        schemaOwner.current = ''
        setSchemaMap({})
      }
      setSchemaState('idle')
      return
    }
    const owner = `${datasourceId}:${dbName?.trim() ?? ''}:${db}`
    // 库变了：旧库的表名会给出错误提示，先清掉
    if (schemaOwner.current !== owner) {
      schemaOwner.current = owner
      setSchemaMap({})
    }
    // PG：连到目标 database、按 schema 取表；其它类型 db 就是库，schema 留空
    const targetDb = isPG ? (dbName?.trim() ?? '') : db
    const id = window.setTimeout(
      () => void loadSchema(datasourceId, targetDb, isPG ? db : undefined),
      SCHEMA_DEBOUNCE_MS,
    )
    return () => window.clearTimeout(id)
    // loadSchema 是每次渲染重建的普通函数，依赖里只放真正决定请求的参数
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isSQL, isPG, datasourceId, database, dbName])

  // 方言变化（改选 MySQL / PostgreSQL 数据源）时热替换语言支持。
  // 放在这里而不是扩展数组里：扩展只构造一次，直接写进数组就永远停在首帧的方言上。
  //
  // 必须防「视图已销毁」：Redis 模式下有两个 <CodeMirror>（Tabs 里的命令框与
  // 非 Redis 那处），切数据源时旧编辑器会卸载，而 editorView.current 还攥着它。
  // EditorView.destroyed 是私有字段（TS 不可访问），只能靠 try/catch 兜住——
  // 这里出错没有任何用户可见的必要，吞掉即可。
  useEffect(() => {
    const view = editorView.current
    if (!view) return
    try {
      view.dispatch({
        effects: langCompartment.current.reconfigure(
          sql({ dialect: dialectRef.current, upperCaseKeywords: true }),
        ),
      })
    } catch {
      // 视图已销毁：新编辑器挂载后由 onCreateEditor 覆盖 editorView.current
    }
  }, [dsType])

  const editorExtensions = useMemo(
    () => [
      // 语言支持放在 Compartment 里由上面的 effect 热替换
      langCompartment.current.of(sql({ dialect: dialectRef.current, upperCaseKeywords: true })),
      // 字段补全 + 悬停提示：与查询页同一套来源（关键字补全由它内部串联）
      ...buildSqlExtensions({
        getSchema: () => schemaRef.current,
        getDialect: () => dialectRef.current,
      }),
      EditorView.lineWrapping,
    ],
    [],
  )

  /** 编辑器基础配置。补全由 buildSqlExtensions 接管，这里必须关掉内置的那份，否则两套候选打架。 */
  const basicSetup = {
    lineNumbers: true,
    foldGutter: false,
    highlightActiveLine: true,
    // 与查询页一致：补全只走自定义来源
    autocompletion: false,
    // Ctrl+F 搜索、Ctrl+Space 唤出补全（后者由补全扩展自带）
    searchKeymap: true,
  }

  return (
    <Form form={form} layout="vertical" style={{ maxWidth: 960 }} requiredMark="optional">
      <Space size={16} align="start" style={{ display: 'flex' }}>
        <Form.Item
          label="数据源"
          name="datasource_id"
          rules={[{ required: true, message: '请选择数据源' }]}
          style={{ width: 280 }}
        >
          <Select
            placeholder="选择数据源"
            options={datasources.map((d) => ({
              value: d.id,
              // 带出环境名：测试库和生产库往往同名同类型，只靠 name 选错一次的代价很大
              label: `${d.name}（${d.type}）${d.env_name ? ` · ${d.env_name}` : ''}`,
            }))}
            onChange={(v) => void loadDatabases(v)}
          />
        </Form.Item>
        {isPG ? (
          // PostgreSQL：先选实例下的 database，再选它下面的 schema。
          // 两个维度缺一不可——后端建单时缺 db_name 直接 400（绝不回落引导库，
          // 那会把语句发到建单时根本没打算改的库上）。
          <Form.Item
            label="目标 database"
            name="db_name"
            extra="PostgreSQL 实例下的库名；schema 在右边选。"
            rules={[{ required: true, whitespace: true, message: '请选择或填写目标 database' }]}
            style={{ width: 240 }}
          >
            <AutoComplete
              placeholder="输入关键词筛选，或直接输入库名"
              options={dbOptions}
              allowClear
              filterOption={(input, opt) => {
                const q = input.trim()
                if (q === '') return true
                return String(opt?.value ?? '').toLowerCase().includes(q.toLowerCase())
              }}
              notFoundContent="没有匹配的库，直接输入完整库名即可"
              onChange={(v: string) => {
                // 换 database 就换 schema 候选：旧库下的 schema 名在新库里多半不存在
                form.setFieldValue('database', undefined)
                void loadPgSchemas(datasourceId as number, v)
              }}
            />
          </Form.Item>
        ) : null}

        <Form.Item
          label={dsType === 'redis' ? '目标 db 号' : isPG ? '目标 schema' : '目标库'}
          name="database"
          extra={dsType ? TARGET_HINT[dsType] : '先选择数据源，这里会提示该填什么。'}
          rules={
            dsType === 'redis'
              ? [
                  // db 号是整数：后端会拒掉非数字，但那要等连 Redis 之前；这里先在表单上标红
                  { required: true, whitespace: true, message: '请填写要变更的 db 号' },
                  { pattern: /^\d+$/, message: 'db 号必须是非负整数，例如 0' },
                ]
              : [{ required: true, whitespace: true, message: '请选择或填写目标库' }]
          }
          style={{ width: 280 }}
        >
          <AutoComplete
            placeholder={
              dsType === 'redis'
                ? 'db 号，例如 0；可从列表选'
                : isPG
                  ? 'schema，如 public；可从列表选'
                  : '输入关键词筛选，或直接输入库名'
            }
            options={isPG ? pgSchemaOptions : dbOptions}
            // 输入框里的内容既是搜索词也是最终提交的值：打完字按回车 / 点一下别处即落定。
            // 候选多（几万个库）时筛不出来就手输全名。Redis 的 db 号候选由后端探测
            // （CONFIG 给出的 0..N-1，最好还给非空的标「有数据」），此处只负责筛选。
            allowClear
            filterOption={(input, opt) => {
              // 输入框里的内容就是搜索词：打什么筛什么，下拉只剩匹配项。
              // 不打字时 q 为空 → 全部候选（未筛选）。
              const q = input.trim()
              if (q === '') return true
              const value = String(opt?.value ?? '')
              if (dsType === 'redis') {
                // Redis 必须放行「当前已选中的 db 号」：它是默认值（"0"）而不是搜索词，
                // 候选是 "0".."15"，以 "0" 开头的前缀只有它自己 → 下拉只剩「0」，
                // 看着像「实例上只有一个 db」。查询页的 Redis db 下拉同样这么处理。
                //
                // 这里与下面库名的取舍不同（库名那边恰好相反：命中已选值会跳过筛选，
                // 导致打了关键词下拉纹丝不动）。区别在于两者的「已选值」来源：
                // 库名的已选值来自用户选择/输入，db 号则是自动填的默认值，
                // 用户没打字时它就是候选之一，不该当筛选条件。
                if (q === (database ?? '').trim()) return true
                // 按前缀筛：输入 "1" 不该混进 10 / 21
                return value.startsWith(q)
              }
              // 库名按包含筛（只打中间一段也能命中），不区分大小写
              return value.toLowerCase().includes(q.toLowerCase())
            }}
            // 候选里没有用户要的库时，让他知道「直接输下去就行」，别以为填错了
            notFoundContent={
              dsType === 'redis' ? '没有匹配的 db 号，直接输入数字即可' : '没有匹配的库，直接输入完整库名即可'
            }
          />
        </Form.Item>
      </Space>
      <Form.Item
        label="变更说明"
        name="description"
        rules={[{ required: true, whitespace: true, message: '请填写变更说明' }]}
      >
        <Input.TextArea
          rows={3}
          maxLength={2000}
          showCount
          placeholder="为什么改、改什么、影响范围、是否已通知业务方"
        />
      </Form.Item>
      <Form.Item label="执行时间">
        <Radio.Group
          value={scheduleMode}
          onChange={(e) => {
            const next = e.target.value as 'now' | 'later'
            setScheduleMode(next)
            // 切回「立即执行」必须清掉时间：留着的话，用户以为自己选了立即，
            // 提交的却是一个几小时后的定时单。
            if (next === 'now') form.setFieldValue('scheduled_at', undefined)
          }}
        >
          <Radio value="now">立即执行（审批通过后马上执行）</Radio>
          <Radio value="later">定时执行</Radio>
        </Radio.Group>
      </Form.Item>
      {scheduleMode === 'later' && (
        <Form.Item
          name="scheduled_at"
          rules={[
            { required: true, message: '请选择执行时间' },
            {
              // 后端同样校验（parseScheduledAt，口径是「格式 → 过去 → 超过 30 天」），
              // 这里提前挡一遍只是为了不让人填完一长串语句才吃 400。
              validator: (_, v: Dayjs | undefined) => {
                if (!v) return Promise.resolve()
                const now = dayjs()
                if (!v.isAfter(now)) return Promise.reject(new Error('执行时间必须晚于当前时刻'))
                if (v.isAfter(now.add(30, 'day'))) return Promise.reject(new Error('执行时间不能超过 30 天'))
                return Promise.resolve()
              },
            },
          ]}
          extra="时间为平台服务器时间。审批通过后到点自动执行；到点时仍未审批的不会执行。"
        >
          <DatePicker
            showTime={{ format: 'HH:mm' }}
            format="YYYY-MM-DD HH:mm"
            placeholder="选择执行日期与时间"
            // 前后各放一天余量：跨午夜时「今天 23:59」与「30 天后 00:01」
            // 都可能落在边界日上，光按日期挡会把人挡在外面；精确范围交给上面的 validator。
            disabledDate={(d) => d.isBefore(dayjs().startOf('day')) || d.isAfter(dayjs().add(31, 'day'))}
            style={{ width: 280 }}
          />
        </Form.Item>
      )}
      {dsType === 'redis' ? (
        <Tabs
          activeKey={redisMode}
          onChange={(k) => {
            const next = k as 'form' | 'command'
            setRedisMode(next)
            // 切走时清空另一侧：两边都有内容时，「这次到底提交了什么」说不清
            if (next === 'form') form.setFieldValue('sql_text', '')
            else setRedisChange(null)
          }}
          items={[
            {
              key: 'form',
              label: '值编辑',
              children: (
                <RedisValueEditor
                  datasourceId={datasourceId}
                  database={database}
                  presetKey={initial?.key}
                  active={redisMode === 'form'}
                  onChange={setRedisChange}
                />
              ),
            },
            {
              key: 'command',
              label: '高级：直接写命令',
              children: (
                <Form.Item
                  name="sql_text"
                  extra={sqlInputHint(dsType)}
                  rules={
                    redisMode === 'command'
                      ? [{ required: true, whitespace: true, message: '请填写变更命令' }]
                      : undefined
                  }
                >
                  <CodeMirror
                    height="200px"
                    theme="light"
                    extensions={editorExtensions}
                    basicSetup={basicSetup}
                    onCreateEditor={(view) => {
                      editorView.current = view
                    }}
                  />
                </Form.Item>
              ),
            },
          ]}
        />
      ) : (
        <Form.Item
          label={isSQL ? '变更语句' : textLabelOf(dsType)}
          name="sql_text"
          extra={sqlInputHint(dsType)}
          rules={[{ required: true, whitespace: true, message: '请填写变更语句' }]}
        >
          <CodeMirror
            height="200px"
            theme="light"
            extensions={editorExtensions}
            basicSetup={basicSetup}
            onCreateEditor={(view) => {
              editorView.current = view
            }}
          />
        </Form.Item>
      )}

      {/* 字段提示的说明：与查询页同一套补全，但只有 SQL 有；不写清楚
          「要先打 表名.」的话，用户看不出这里到底会不会提示。
          没有授权时也要说清楚原因——沉默的空提示会被当成功能坏了。 */}
      {isSQL ? (
        <div style={{ marginTop: -12, marginBottom: 12, maxWidth: 960 }}>
          <Text type="secondary" style={{ fontSize: 12 }}>
            <Text code>FROM</Text> / <Text code>JOIN</Text> / <Text code>UPDATE</Text> /
            <Text code>INSERT INTO</Text> 之后补全表名；
            <Text code>别名.</Text> 或 <Text code>表名.</Text> 提示该表的字段（仅限这句语句里
            FROM / JOIN 过的表，鼠标悬停在表名上可看字段清单）；
            {schemaHint(schemaState)}
          </Text>
        </div>
      ) : null}

      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16, maxWidth: 960 }}
        message="回滚语句由平台自动生成"
        description={
          dsType === 'redis'
            ? '提交时平台会读取这次变更涉及的 key 的当前值，生成把它们恢复原样（含原过期时间）的命令，并与变更命令一起交给审批人。你不需要填写回滚命令。'
            : '提交时平台会读取这次变更将要改动的数据，按主键生成撤销语句，并与变更语句一起交给审批人。你不需要填写回滚语句。'
        }
      />

      {stmts.length > 1 && !tooMany && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 8, maxWidth: 960 }}
          message={
            <span>
              将按 <Tag color="blue">{stmts.length}</Tag> 条
              {dsType === 'redis' ? '命令' : '语句'}顺序执行：它们属于同一张工单，一次审批、一次回滚；
              某一条失败则停止，后面的不会执行。
            </span>
          }
        />
      )}
      {tooMany && (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 8, maxWidth: 960 }}
          message={`一张工单最多包含 ${MAX_STATEMENTS} 条${dsType === 'redis' ? '命令' : '语句'}，当前有 ${stmts.length} 条。请删掉一些或分两次提交。`}
        />
      )}
      {dsType === 'redis' && redisMode === 'form' && stmts.length > 0 && (
        <Card size="small" title={`将提交的命令（${stmts.length} 条）`} style={{ marginBottom: 12, maxWidth: 960 }}>
          <pre style={{ margin: 0, fontSize: 13, whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>
            {stmts.join('\n')}
          </pre>
        </Card>
      )}
      {issueAlerts(issues)}
      {/* 服务端结论单独一块：它比本地检查慢、也比本地检查准（能看见表名列名），
          两者混在一起会让用户分不清哪条是自己能改的形态问题。 */}
      {isSQL ? (
        <SqlCheckNote
          issues={remote.remoteIssues}
          checking={remote.checking}
          probed={remote.probed}
          probedReason={remote.probedReason}
          hasInput={stmts.length > 0}
          total={stmts.length}
        />
      ) : null}

      <Button type="primary" onClick={submit} loading={submitting} disabled={cannotSubmit}>
        提交工单
      </Button>
    </Form>
  )
}

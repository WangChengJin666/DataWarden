import { useEffect, useMemo, useState } from 'react'
import { Alert, AutoComplete, Button, Form, Input, message, Select, Space, Tag } from 'antd'
import { EditorView } from '@codemirror/view'
import { sql } from '@codemirror/lang-sql'
import CodeMirror from '@uiw/react-codemirror'
import { createChangeTicket, listDatabasesWithMeta, listMyDatasources } from '@/api/client'
import type { DatasourceBrief, DatasourceType } from '@/api/types'
import { splitStatements } from '@/sql/parse'
import type { SqlDialect } from '@/sql/parse'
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

interface SubmitProps {
  onSubmitted: () => void
}

/**
 * 提交工单表单：一个编辑器，点提交直接走。
 *
 * 多条语句**不再确认顺序**：它们属于同一张工单，按书写顺序执行，用户无需感知拆分。
 * 这里只做两件事：实时提示「将按 N 条顺序执行」、逐条做本地预校验（禁用关键字 / 无 WHERE 的写操作）。
 */
export default function SubmitTab({ onSubmitted }: SubmitProps) {
  const [form] = Form.useForm()
  const [datasources, setDatasources] = useState<DatasourceBrief[]>([])
  const [dbOptions, setDbOptions] = useState<{ value: string; label: string }[]>([])
  const [submitting, setSubmitting] = useState(false)

  const sqlText: string = Form.useWatch('sql_text', form) ?? ''
  // `#` 到行尾是否算注释取决于目标库（仅 MySQL），拆分与校验都要按所选数据源的方言来
  const datasourceId: number | undefined = Form.useWatch('datasource_id', form)
  const dsType = datasources.find((d) => d.id === datasourceId)?.type as DatasourceType | undefined
  // Redis / MongoDB 的「语句」不是 SQL：不拆分、不做 SQL 词法校验，由后端按命令白名单校验。
  const isSQL = splittableSql(dsType)
  const dialect: SqlDialect | undefined = isSQL ? (dsType as SqlDialect) : undefined

  // 拆分只认代码部分的分号（字符串 / 注释里的不算），结果就是将要提交的子单与执行顺序。
  // dialect 换了（改选数据源）要重算：`#` 在 MySQL 里是注释、在 PostgreSQL 里是操作符。
  const stmts = useMemo(
    () => (isSQL ? splitStatements(sqlText ?? '', dialect) : (sqlText ?? '').trim() ? [(sqlText ?? '').trim()] : []),
    [sqlText, dialect, isSQL],
  )
  const tooMany = stmts.length > MAX_STATEMENTS
  // 每条各自校验，提示里带上序号：后端拒绝时也是按「第几条」说的
  const issues = useMemo(
    () => stmts.flatMap((s, i) => localIssues(s, dialect).map((x) => ({ ...x, text: stmts.length > 1 ? `第 ${i + 1} 条：${x.text}` : x.text }))),
    [stmts, dialect],
  )
  const hasError = tooMany || issues.some((i) => i.level === 'error')
  // 空内容也禁用提交：只有注释 / 空白时 stmts 会是空数组，别让按钮点了才吃后端 400
  const cannotSubmit = hasError || stmts.length === 0

  useEffect(() => {
    listMyDatasources()
      .then((items) => setDatasources(items.filter((d) => CHANGE_SUPPORTED.includes(d.type))))
      .catch((e) => message.error((e as Error).message))
  }, [])

  const loadDatabases = async (id: number) => {
    // Redis 的目标库是 db 号，数据源不绑定 db：默认值 0，用户按需改成别的 db。
    const isRedis = datasources.find((d) => d.id === id)?.type === 'redis'
    form.setFieldValue('database', isRedis ? '0' : undefined)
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

  const submit = async () => {
    // 校验是异步的，期间按钮还没进入 loading：没有这道门闩，连点会建出两份工单
    // （后端建单不做幂等）。
    if (submitting) return
    setSubmitting(true)
    const values = await form
      .validateFields(['datasource_id', 'database', 'description', 'sql_text'])
      .then(
        (v) => v,
        () => null,
      )
    if (!values) {
      setSubmitting(false)
      return
    }
    try {
      // 只提交变更语句：回滚语句由平台在执行前采集原值后生成，不接受用户输入。
      // 后端不拆分——顺序就是这里给出的顺序。
      await createChangeTicket({
        datasource_id: values.datasource_id as number,
        database: (values.database as string).trim(),
        description: (values.description as string).trim(),
        statements: stmts.map((s) => ({ sql_text: s })),
      })
      message.success(
        stmts.length > 1
          ? `工单已提交（${stmts.length} 条语句将按顺序执行），等待 DBA 审批，可在「我的工单」查看`
          : '工单已提交，等待 DBA 审批，可在「我的工单」查看',
      )
      form.resetFields()
      setDbOptions([])
      onSubmitted()
    } catch (e) {
      message.error((e as Error).message)
    } finally {
      setSubmitting(false)
    }
  }

  const editorExtensions = useMemo(() => [sql(), EditorView.lineWrapping], [])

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
              label: `${d.name}（${d.type}）`,
            }))}
            onChange={(v) => void loadDatabases(v)}
          />
        </Form.Item>
        <Form.Item
          label={dsType === 'redis' ? '目标 db 号' : '目标库'}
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
            placeholder={dsType === 'redis' ? 'db 号，例如 0；可从列表选' : '输入关键词筛选，或直接输入库名'}
            options={dbOptions}
            // 输入框里的内容既是搜索词也是最终提交的值：打完字按回车 / 点一下别处即落定。
            // 候选多（几万个库）时筛不出来就手输全名。
            allowClear
            filterOption={(input, opt) => {
              // 输入框里的内容就是搜索词：打什么筛什么，下拉只剩匹配项。
              // 不打字时 q 为空 → 全部候选（未筛选）。
              //
              // 修正：此前多加了一个 `q === 已选中的库名` 就跳过筛选的条件，本意是让
              // 候选完整展示，实际它的后果是——输入框里的库名正是已选值，于是**每次
              // 都跳过筛选**，打了关键词下拉纹丝不动。判断「用户有没有在搜索」只能
              // 看输入框空不空，不能拿它跟已选值比。
              const q = input.trim()
              if (q === '') return true
              // Redis 的候选是 db 号，按前缀筛（输入 "1" 不该混进 10 / 21）；
              // 其余库名按包含筛（只打中间一段也能命中），不区分大小写。
              const value = String(opt?.value ?? '')
              return dsType === 'redis' ? value.startsWith(q) : value.toLowerCase().includes(q.toLowerCase())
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
      <Form.Item
        label={isSQL ? '变更语句' : textLabelOf(dsType)}
        name="sql_text"
        extra={sqlInputHint(dsType)}
        rules={[{ required: true, whitespace: true, message: '请填写变更语句' }]}
      >
        <CodeMirror height="200px" theme="light" extensions={editorExtensions} basicSetup={{ lineNumbers: true }} />
      </Form.Item>

      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16, maxWidth: 960 }}
        message="回滚语句由平台自动生成"
        description="提交时平台会读取这次变更将要改动的数据，按主键生成撤销语句，并与变更语句一起交给审批人。你不需要填写回滚语句。"
      />

      {stmts.length > 1 && !tooMany && (
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 8, maxWidth: 960 }}
          message={
            <span>
              将按 <Tag color="blue">{stmts.length}</Tag> 条语句顺序执行：它们属于同一张工单，一次审批、一次回滚；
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
          message={`一张工单最多包含 ${MAX_STATEMENTS} 条语句，当前有 ${stmts.length} 条。请删掉一些或分两次提交。`}
        />
      )}
      {issueAlerts(issues)}

      <Button type="primary" onClick={submit} loading={submitting} disabled={cannotSubmit}>
        提交工单
      </Button>
    </Form>
  )
}

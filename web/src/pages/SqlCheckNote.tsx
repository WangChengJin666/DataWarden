import { Alert, Space, Spin, Tag, Typography } from 'antd'
import { CheckCircleFilled, InfoCircleOutlined } from '@ant-design/icons'
import type { SqlValidateIssue } from '../api/types'
import { issuePrefix } from './sqlValidate'

const { Text } = Typography

/**
 * 语句校验的结论条，查询页与提交工单页共用。
 *
 * 四种状态必须区分开，它们对用户的承诺完全不同：
 *   1. 有 error                  → 挡住执行 / 提交
 *   2. 只有 warning              → 放行，但要说清楚是什么
 *   3. 通过且做过连库校验        → 「校验通过」（数据库解析过了）
 *   4. 通过但**没**做连库校验    → 「基础检查通过」（只看了文字形态）
 *
 * 第 3、4 种混成一句是最容易犯的错：用户会以为表名列名都被确认过了，
 * 真执行时才发现表名写错，于是不再信任这个功能。
 */
export function SqlCheckNote({
  issues,
  checking,
  probed,
  probedReason,
  hasInput,
  total = 1,
}: {
  issues: SqlValidateIssue[]
  checking: boolean
  probed: boolean
  probedReason?: string
  hasInput: boolean
  /**
   * 这一批语句的条数，用于给问题加「第 N 条」前缀。
   *
   * 提交工单页一次可以有多条，不带前缀时用户只知道「表 x 不存在」，
   * 不知道是哪一条——而页面上的本地提示是带前缀的，两套文案会对不上。
   */
  total?: number
}) {
  if (!hasInput) return null

  const errors = issues.filter((i) => i.severity === 'error')
  const warnings = issues.filter((i) => i.severity === 'warning')

  if (errors.length > 0) {
    return (
      <Space direction="vertical" style={{ width: '100%', marginTop: 8, maxHeight: 240, overflowY: 'auto' }}>
        {errors.map((iss, idx) => (
          <Alert
            key={`e${idx}`}
            type="error"
            showIcon
            message={`${issuePrefix(iss.index, total)}${iss.message}`}
            description={iss.detail ? <Text code>{iss.detail}</Text> : undefined}
          />
        ))}
      </Space>
    )
  }

  if (checking) {
    return (
      <div style={{ marginTop: 8 }}>
        <Space size={6}>
          <Spin size="small" />
          <Text type="secondary" style={{ fontSize: 12 }}>
            正在检查语句…
          </Text>
        </Space>
      </div>
    )
  }

  return (
    <Space direction="vertical" style={{ width: '100%', marginTop: 8, maxHeight: 240, overflowY: 'auto' }}>
      {warnings.map((iss, idx) => (
        <Alert key={`w${idx}`} type="warning" showIcon message={`${issuePrefix(iss.index, total)}${iss.message}`} />
      ))}
      {probed ? (
        <Space size={6}>
          <CheckCircleFilled style={{ color: '#52c41a' }} />
          <Text type="secondary" style={{ fontSize: 12 }}>
            校验通过：本地语法检查通过，数据库已接受这条语句
          </Text>
        </Space>
      ) : (
        <Space size={6} wrap>
          <InfoCircleOutlined style={{ color: '#1677ff' }} />
          <Text type="secondary" style={{ fontSize: 12 }}>
            基础检查通过（引号、括号、逗号与语句结构）
          </Text>
          {probedReason ? (
            <Tag color="default" style={{ fontSize: 11 }}>
              {probedReason}
            </Tag>
          ) : null}
        </Space>
      )}
    </Space>
  )
}

/** 只有 error 时才拦：warning 是给用户看的，不阻止操作。 */
export function hasBlockingIssue(issues: SqlValidateIssue[]): boolean {
  return issues.some((i) => i.severity === 'error')
}


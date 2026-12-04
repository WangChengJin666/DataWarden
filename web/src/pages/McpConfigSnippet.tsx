import { useState, type CSSProperties } from 'react'
import { Button, message, Space, Typography } from 'antd'
import { CopyOutlined } from '@ant-design/icons'

const { Paragraph, Text } = Typography

/**
 * 配置片段的容器样式。
 *
 * 用 rgba(127,127,127) 而不是写死 #f5f5f5：它是明暗主题的中间灰，
 * 在浅色下像浅灰底、深色下像深灰底，同一份代码两种主题都不脏。
 * 写死浅色会把深色主题上的文字压得看不清。
 *
 * 提成常量而不是各处重复：令牌页的「创建成功」弹窗里也要用同一块样式，
 * 两处各写一份迟早会不一致（一个圆角 6px、另一个 8px，看起来像 bug）。
 */
export const CONFIG_PRE_STYLE: CSSProperties = {
  margin: 0,
  padding: '12px 14px',
  background: 'rgba(127, 127, 127, 0.08)',
  border: '1px solid rgba(127, 127, 127, 0.2)',
  borderRadius: 6,
  overflowX: 'auto',
  fontSize: 13,
  lineHeight: 1.6,
  // 配置片段是代码：等宽字体且不换行，方便判断缩进有没有被编辑器改坏
  fontFamily:
    'ui-monospace, SFMono-Regular, Menlo, Consolas, "Liberation Mono", monospace',
}

/**
 * MCP 配置片段生成。
 *
 * 为什么放在前端拼而不是后端给：地址里的域名取决于**用户此刻是怎么访问平台的**
 * （反代前缀、内网 IP、临时隧道都会变），前端拿 window.location.origin 天然正确；
 * 后端要做得一样准就得引入「对外地址」配置项，配错了比不配更糟。
 *
 * 为什么令牌留占位符而不是直接填真值：本页拿不到明文（库里只有哈希，明文只在
 * 创建时出现一次）。硬塞一个假值会让人以为复制过去就能用，反而更糟。
 */
const MCP_PATH = '/api/v1/mcp'

/** TOKEN_PLACEHOLDER 是**显然不是真令牌**的占位符，替换时一眼能找出来。 */
const TOKEN_PLACEHOLDER = '<把这里换成你新建的令牌>'

export function mcpEndpoint(): string {
  // origin 已含协议与端口；末尾不加斜杠，避免反代对 //api 的处理差异
  return `${window.location.origin}${MCP_PATH}`
}

/**
 * buildMcpConfig 生成可直接粘进客户端的 JSON。
 *
 * 用 JSON.stringify 而不是手拼字符串：手拼最容易在引号与缩进上出错，
 * 而这段内容是要被用户**原样**粘进配置文件的，错一个引号客户端就起不来。
 */
export function buildMcpConfig(endpoint: string, token = TOKEN_PLACEHOLDER): string {
  return JSON.stringify(
    {
      mcpServers: {
        datawarden: {
          type: 'http',
          url: endpoint,
          headers: { Authorization: `Bearer ${token}` },
        },
      },
    },
    null,
    2,
  )
}

/** 一键复制。不做降级：剪贴板不可用时直接抛错，由调用方提示用户手动选中。 */
async function copyText(text: string): Promise<void> {
  await navigator.clipboard.writeText(text)
}

/**
 * McpConfigSnippet 是令牌页顶部卡片里的「配置片段 + 复制」。
 *
 * 只保留必要的东西：端点地址、一段可直接粘进客户端配置的 JSON、一个复制按钮。
 * 为什么不再展开讲「放哪个文件」「连不上查什么」：那些是一次性信息，
 * 常驻在每次进页面都看得见的位置，读第二遍就是噪声。真正的排查线索在
 * 审计日志（按 mcp.call 过滤）和提交工单的报错里，不在这里。
 */
export default function McpConfigSnippet() {
  const [copied, setCopied] = useState(false)
  const endpoint = mcpEndpoint()
  const snippet = buildMcpConfig(endpoint)

  const onCopy = async () => {
    try {
      await copyText(snippet)
      setCopied(true)
      // 2 秒后复原按钮文字，避免「已复制」一直挂着让人以为又复制了一次
      window.setTimeout(() => setCopied(false), 2000)
    } catch {
      // 剪贴板被浏览器策略拒绝（http 页面 / 无权限）时走到这里。
      // 必须**就地提示**而不是抛错：这个 onClick 没有上层 catch，
      // 抛出去就是一条未捕获异常，用户只看到控制台报错、页面上什么也没有，
      // 而他并不知道「复制其实失败了」。
      message.error('浏览器拒绝了剪贴板访问，请手动选中配置内容复制')
    }
  }

  return (
    <>
      <Paragraph type="secondary" style={{ margin: '12px 0 6px' }}>
        粘贴到 AI 客户端的 MCP 配置里即可（端点 <Text code>{endpoint}</Text>，
        把 <Text code>{TOKEN_PLACEHOLDER}</Text> 换成你新建的令牌）：
      </Paragraph>
      <div style={{ position: 'relative' }}>
        {/* 表达式与 <pre> 同一行，否则全选复制会带走前导空白（实测过） */}
        <pre style={CONFIG_PRE_STYLE}>{snippet}</pre>
        <Space style={{ marginTop: 8 }}>
          <Button size="small" type="primary" icon={<CopyOutlined />} onClick={onCopy}>
            {copied ? '已复制' : '复制配置'}
          </Button>
        </Space>
      </div>
    </>
  )
}

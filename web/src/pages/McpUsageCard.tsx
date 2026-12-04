import { useState, type CSSProperties } from 'react'
import { Alert, Button, Card, Collapse, Space, Typography } from 'antd'
import { CopyOutlined, QuestionCircleOutlined } from '@ant-design/icons'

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
 * McpUsageCard 是「怎么用」的说明卡片。
 *
 * 内容分三层，按用户的实际操作顺序排：
 *   1. 端点是哪个（先让他知道要连到哪）；
 *   2. 常见客户端的配置文件在哪（Claude Desktop / Cursor 的路径差别很大）；
 *   3. 一整段 JSON 直接复制（这是本卡片的主要目的）。
 *
 * 默认收起：老用户第二次进来不想再读一遍，但它必须**可见**——
 * 藏在帮助菜单或文档里，等于没有。
 */
export default function McpUsageCard() {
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
      // 不静默失败：用户会以为复制成功，粘贴出来却是空的。
      setCopied(false)
      throw new Error('浏览器拒绝了剪贴板访问，请手动选中配置内容复制')
    }
  }

  return (
    <Card
      title={
        <Space>
          <QuestionCircleOutlined />
          怎么用（粘贴到 AI 客户端的配置里）
        </Space>
      }
    >
      <Paragraph type="secondary" style={{ marginTop: 0 }}>
        本平台的 MCP 端点是{' '}
        <Text code copyable>
          {endpoint}
        </Text>
        ，使用 MCP Streamable HTTP 传输、用<Text strong>访问令牌</Text>鉴权。
        令牌能做什么完全取决于你自己的数据授权，平台不会因为来自 AI 客户端就放宽任何限制。
      </Paragraph>

      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16 }}
        message="三步走"
        description={
          <ol style={{ margin: 0, paddingLeft: 20 }}>
            <li>
              先在上面「新建令牌」拿到明文（<Text strong>只显示一次</Text>），复制下来。
            </li>
            <li>把下面这段 JSON 加进客户端配置，再把令牌占位符替换成真令牌。</li>
            <li>
              重启客户端，能看到 <Text code>list_datasources</Text> 等工具就说明连上了。
            </li>
          </ol>
        }
      />

      <Paragraph style={{ marginBottom: 8 }}>
        <Text strong>配置内容</Text>
        <Text type="secondary" style={{ marginLeft: 8 }}>
          （把 <Text code>{TOKEN_PLACEHOLDER}</Text> 换成你的令牌）
        </Text>
      </Paragraph>
      <div style={{ position: 'relative' }}>
        {/* 同理：表达式与 <pre> 同一行，否则复制会带走前导空白 */}
        <pre style={CONFIG_PRE_STYLE}>{snippet}</pre>
        <Space style={{ marginTop: 8 }}>
          <Button type="primary" icon={<CopyOutlined />} onClick={onCopy}>
            {copied ? '已复制' : '复制配置'}
          </Button>
        </Space>
      </div>

      <Collapse
        ghost
        style={{ marginTop: 8 }}
        items={[
          {
            key: 'where',
            label: '这段 JSON 放在哪个文件里？',
            children: (
              <Space direction="vertical" size={6} style={{ width: '100%' }}>
                <Text>
                  <Text strong>Claude Desktop</Text>：
                  <Text code>~/Library/Application Support/Claude/claude_desktop_config.json</Text>
                  （macOS）或 <Text code>%APPDATA%\Claude\claude_desktop_config.json</Text>（Windows）。
                  外层如果已有 <Text code>mcpServers</Text>，把 <Text code>datawarden</Text> 这一项合并进去，
                  不要整个文件替换掉。
                </Text>
                <Text>
                  <Text strong>Cursor</Text>：<Text code>~/.cursor/mcp.json</Text>（全局）或项目下的{' '}
                  <Text code>.cursor/mcp.json</Text>。
                </Text>
                <Text>
                  <Text strong>其它客户端</Text>：认「Streamable HTTP / HTTP 传输 + 自定义
                  Authorization 头」的都能用，字段名大同小异。
                </Text>
              </Space>
            ),
          },
          {
            key: 'troubleshoot',
            label: '连不上时先查这几条',
            children: (
              <Space direction="vertical" size={6} style={{ width: '100%' }}>
                <Text>
                  ① <Text strong>401</Text>：令牌被撤销、过期，或者复制时少了/多了字符。
                  到上面的表格里看状态，必要时重建一条。
                </Text>
                <Text>
                  ② <Text strong>404</Text>：地址不对，或这台部署关掉了 MCP（
                  <Text code>MCP_ENABLED=false</Text>）。确认地址与浏览器地址栏同源。
                </Text>
                <Text>
                  ③ 工具能列出来但查询报「数据源不存在或无权限」：说明你对该数据源还没有授权，
                  去「授权申请」里提一张，或换一个自己有权限的数据源。
                </Text>
                <Text>
                  ④ 管理是否生效：在「审计日志」里按操作类型
                  <Text code>mcp.call</Text> 过滤，能看到每次调用的工具名与结果。
                </Text>
              </Space>
            ),
          },
          {
            key: 'scope',
            label: 'AI 客户端能做什么、不能做什么',
            children: (
              <Space direction="vertical" size={6} style={{ width: '100%' }}>
                <Text>
                  <Text strong>能</Text>：列数据源 / 库 / 表 / 字段，在授权范围内执行只读查询
                  （MySQL、PostgreSQL、MongoDB、Redis），以及<Text strong>提交</Text>变更工单。
                </Text>
                <Text>
                  <Text strong>不能</Text>：审批工单、执行工单、回滚。写操作一律要 DBA 在平台上点通过——
                  这条没有开关可关。
                </Text>
              </Space>
            ),
          },
        ]}
      />
    </Card>
  )
}

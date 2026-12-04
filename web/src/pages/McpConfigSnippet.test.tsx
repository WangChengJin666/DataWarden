import { describe, expect, it } from 'vitest'
import { CONFIG_PRE_STYLE, buildMcpConfig } from './McpConfigSnippet'

/**
 * 这段配置是要被用户**原样**粘进客户端的，错一个字段名客户端就起不来、
 * 而且报错通常只有「failed to start server」这类毫无信息量的一句话。
 * 所以这里断言的是「能被 JSON.parse 回来且字段对得上」，而不是字符串相等——
 * 缩进变了不该让测试变红，字段名变了必须红。
 */
describe('buildMcpConfig', () => {
  const endpoint = 'https://dw.example.com/api/v1/mcp'

  it('生成的 JSON 能被解析且字段齐全', () => {
    const parsed = JSON.parse(buildMcpConfig(endpoint, 'dw_abc12345_xyz'))

    expect(parsed.mcpServers.datawarden.type).toBe('http')
    expect(parsed.mcpServers.datawarden.url).toBe(endpoint)
    expect(parsed.mcpServers.datawarden.headers.Authorization).toBe('Bearer dw_abc12345_xyz')
  })

  it('默认用占位符，绝不内置任何看起来像真令牌的值', () => {
    const parsed = JSON.parse(buildMcpConfig(endpoint))
    const auth: string = parsed.mcpServers.datawarden.headers.Authorization

    expect(auth.startsWith('Bearer ')).toBe(true)
    // 占位符必须一眼看出来是占位符，否则用户会以为复制过去就能用
    expect(auth).toContain('把这里换成')
    // 真令牌形如 dw_<8位>_<43位>
    expect(auth).not.toMatch(/^Bearer dw_[A-Za-z0-9_-]{8}_[A-Za-z0-9_-]{43}$/)
  })

  it('令牌里的特殊字符不会破坏 JSON', () => {
    // 令牌是 base64url，理论上不含引号；但配置片段也可能被复用到别的凭证上，
    // 这里验证的是「走 JSON.stringify 而不是拼字符串」这个选择确实有保护作用
    const weird = 'a"b\\c'
    const parsed = JSON.parse(buildMcpConfig(endpoint, weird))
    expect(parsed.mcpServers.datawarden.headers.Authorization).toBe(`Bearer ${weird}`)
  })
})

/**
 * 配置片段的 DOM 渲染必须**没有前导空白**。
 *
 * 这段 JSON 是要被用户全选复制、原样粘进 .json 文件的。JSX 里若把
 * `{snippet}` 单独放一行：
 *
 *     <pre>
 *       {snippet}
 *     </pre>
 *
 * 编译后 children 是 ["\n      ", snippet, "\n    "]，用户全选复制就会把
 * 换行与缩进一起带走——粘进配置文件开头多一行空白，有的客户端会直接起不来。
 *
 * 这条用例是**实测过**才加的：我按上面的写法渲染出来确实带了
 * "\n          " 前缀，所以改成表达式与 <pre> 写在同一行。
 */
describe('配置片段的渲染', () => {
  it('pre 内首字符就是 {，且整体可被 JSON.parse', async () => {
    const { renderToStaticMarkup } = await import('react-dom/server')
    const cfg = buildMcpConfig('https://dw.example.com/api/v1/mcp', 'dw_abc12345_tok')
    // 复刻页面里的写法：表达式与标签同一行
    const html = renderToStaticMarkup(
      <pre style={CONFIG_PRE_STYLE}>{cfg}</pre>,
    )
    const inner = html.match(/<pre[^>]*>([\s\S]*)<\/pre>/)![1]
    expect(inner.startsWith('{')).toBe(true)
    expect(() =>
      JSON.parse(inner.replace(/&quot;/g, '"').replace(/&amp;/g, '&')),
    ).not.toThrow()
  })
})

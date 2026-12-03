package notify

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// Settings 是装配通知渠道所需的全部配置。
//
// 单独定义一个结构而不是直接吃 config.Config：notify 包不该反过来依赖
// config（config 是全应用的配置来源，任何包依赖它都会形成「什么都依赖」的
// 中心节点），而且这样测试里填几个字段就能造一个通知器。
type Settings struct {
	// Enabled 是总开关。false 时 New 直接返回 Noop。
	Enabled  bool
	DingTalk DingTalkConfig
	// BaseURL 是平台对外地址（如 https://datawarden.example.com），
	// 用来拼通知里的跳转链接。空表示链接留空——宁可不带链接，
	// 也不要发出一个 `http://localhost:5173/...` 这种点不开的地址。
	BaseURL string
}

// New 按配置装配通知器。
//
// 返回值恒非 nil：没配任何渠道时返回 Noop，调用方不必到处判空。
// 永远用 Async 包一层——即便将来某个渠道本身很快，也不该让审批请求
// 为它多等一次网络往返。
//
// Enabled 为 false 时直接返回 Noop，**不返回「装了渠道但永不发送」的实现**：
// 一个还在跑的后台协程什么也不做，只会让人以为通知是开着的。
func New(ctx context.Context, s Settings) Notifier {
	if !s.Enabled {
		return Noop{}
	}
	channels := make([]Notifier, 0, 2)
	if ch := NewDingTalk(s.DingTalk); ch != nil {
		channels = append(channels, ch)
	}
	if len(channels) == 0 {
		return Noop{}
	}
	inner := Notifier(NewMulti(channels...))
	return NewAsync(ctx, inner)
}

// SendTest 用给定配置**同步**发一条测试消息，供配置页的「发送测试」按钮使用。
//
// 与 New 的区别是这一条不经过 Async：点按钮的人要的是此刻的真实结果
// （签名对不对、机器人还在不在群里），而不是「已提交」。
// 因此这里自己设超时，避免管理员对着一个卡住的请求干等。
//
// 返回的错误已经脱敏（钉钉实现会把 *url.Error 里的 access_token 去掉），
// 但**仍然只给管理员看**：它可能带钉钉的原始 errmsg。
func SendTest(ctx context.Context, s Settings, e Event) error {
	ch := NewDingTalk(s.DingTalk)
	if ch == nil {
		return ErrTestNotConfigured
	}
	tester, ok := ch.(Tester)
	if !ok {
		return ErrTestNotConfigured
	}
	cctx, cancel := context.WithTimeout(ctx, testSendTimeout)
	defer cancel()
	return tester.Test(cctx, e)
}

// testSendTimeout 是测试消息的上限。比后台发送略宽：管理员在等，慢一点可以接受，
// 但绝不能是「点了没反应」。
const testSendTimeout = 8 * time.Second

// ErrTestNotConfigured 表示还没有可用的渠道（webhook 没填）。
var ErrTestNotConfigured = errTestNotConfigured{}

type errTestNotConfigured struct{}

func (errTestNotConfigured) Error() string {
	return "还没有填写机器人地址，无法发送测试消息"
}

// Link 拼出通知里的跳转链接。
//
// 用 net/url 而不是字符串拼接：链接里同时带 `?` 与 `=`，将来加参数时手拼
// 很容易漏掉转义，而钉钉的 markdown 会把 `&xxx` 当成 HTML 实体吞掉，
// 表现得像「链接少了一段参数」。路径由调用方给（它知道是哪个页面）。
func Link(base, path string, query map[string]string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	// 末尾斜杠要吃掉：运维填 https://dw.example.com/ 很常见，留着会拼出
	// `//changes/review`，浏览器能忍，但钉钉会把整个链接原样显示出来。
	base = strings.TrimRight(base, "/")
	out := base + "/" + strings.TrimLeft(path, "/")
	if len(query) == 0 {
		return out
	}
	vals := url.Values{}
	for k, v := range query {
		if v != "" {
			vals.Set(k, v)
		}
	}
	if len(vals) == 0 {
		return out
	}
	return out + "?" + vals.Encode()
}

package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DingTalkConfig 是钉钉自定义机器人的配置。
//
// 只从环境变量来（见 config.Config），**不入库**：一条 webhook 就是一把凭据，
// 任何人都能往群里发消息；放进 datasource 那样的表里，导出备份就等于泄露。
type DingTalkConfig struct {
	// Webhook 是机器人地址，形如
	// https://oapi.dingtalk.com/robot/send?access_token=xxxxxxxx
	Webhook string
	// Secret 是「加签」密钥。空表示这个机器人没开加签（不推荐：没加签的机器人
	// 地址一旦泄露就能被任意人刷）。
	Secret string
}

// dingTalk 是钉钉自定义机器人渠道。
type dingTalk struct {
	cfg    DingTalkConfig
	client *http.Client
	// now 可注入，便于在测试里固定 timestamp 校验签名串。
	now func() time.Time
}

// NewDingTalk 构造钉钉渠道。Webhook 为空返回 nil（表示「没配就不发」），
// 调用方据此安全地把它交给 NewMulti / NewAsync。
func NewDingTalk(cfg DingTalkConfig) Notifier {
	if strings.TrimSpace(cfg.Webhook) == "" {
		return nil
	}
	return &dingTalk{
		cfg:    cfg,
		client: &http.Client{Timeout: asyncSendTimeout},
		now:    time.Now,
	}
}

// Name 实现 Notifier。
func (*dingTalk) Name() string { return "dingtalk" }

// Tester 是「发一条测试消息」的能力。
//
// 单独一个接口而不是塞进 Notifier：只有真人会点这个按钮，业务事件永远不走它；
// 把它放进 Notifier 会让「哪些调用点可能同步等待网络」变得不清楚。
type Tester interface {
	// Test 同步发送一条消息，返回渠道自己的错误（已脱敏，可直接展示给管理员）。
	Test(ctx context.Context, e Event) error
}

// Test 让钉钉渠道支持「保存前先试一下」。
//
// 同步、不重试、不复用队列：管理员正盯着这个按钮，需要的是**此刻**的真实结果
// （签名对不对、关键词过不过、机器人还在不在群里）。走异步队列只会让人
// 点完看到一个「已提交」却不知道到底发没发出去。
func (d *dingTalk) Test(ctx context.Context, e Event) error {
	return d.Notify(ctx, e)
}

// dingTalkMsg 是钉钉 markdown 消息体。
type dingTalkMsg struct {
	MsgType  string `json:"msgtype"`
	Markdown struct {
		Title string `json:"title"`
		Text  string `json:"text"`
	} `json:"markdown"`
}

// dingTalkResp 是钉钉的响应。errcode 才是真正的成败判定：
// 签名错、限流、关键词不匹配都是 HTTP 200 + 非 0 errcode。
type dingTalkResp struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
}

// Notify 实现 Notifier：签名 → POST markdown → 判 errcode。
func (d *dingTalk) Notify(ctx context.Context, e Event) error {
	body, err := json.Marshal(buildDingTalkMsg(e))
	if err != nil {
		return fmt.Errorf("marshal dingtalk message: %w", err)
	}

	endpoint, err := d.signedURL(d.now())
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build dingtalk request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		// 这里**不能**带上 endpoint：URL 里有 access_token 与 sign，
		// http.Client 的错误串会把完整 URL 塞进 err（*url.Error），
		// 直接返回等于把凭据写进日志。
		return errors.New("请求钉钉失败：" + redactURLErr(err))
	}
	defer resp.Body.Close()

	// 读全并限长：钉钉异常时可能回一段 HTML，读进内存前先截断。
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	var r dingTalkResp
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("钉钉响应不是 JSON（HTTP %d）：%s", resp.StatusCode, truncate(string(raw), 200))
	}
	if r.ErrCode != 0 {
		// 310000 覆盖「签名不匹配 / 关键词不匹配 / IP 不在白名单」，是最常见的配置错误，
		// 直接点出来，省得运维去翻文档。
		hint := ""
		if r.ErrCode == 310000 {
			hint = "（检查加签密钥是否与机器人一致、安全设置是否要求关键词）"
		}
		return fmt.Errorf("钉钉返回 errcode=%d：%s%s", r.ErrCode, r.ErrMsg, hint)
	}
	return nil
}

// signedURL 在 webhook 上拼时间戳与签名。
//
// 钉钉的加签规则是：把 `timestamp + "\n" + secret` 用 HMAC-SHA256 取摘要、
// base64 编码、再 URL 编码放进 query。**不是对消息体签名**——
// 见过把它当成 body 签名导致每条都 310000 的写法，所以这里写清楚。
func (d *dingTalk) signedURL(now time.Time) (string, error) {
	u, err := url.Parse(d.cfg.Webhook)
	if err != nil {
		return "", fmt.Errorf("DINGTALK_WEBHOOK 不是合法 URL: %w", err)
	}
	if d.cfg.Secret == "" {
		return u.String(), nil
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(d.cfg.Secret))
	mac.Write([]byte(ts + "\n" + d.cfg.Secret))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sign)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// buildDingTalkMsg 把事件拼成 markdown。
//
// 正文只放事件自带的 Lines：这个函数不接触工单对象，也就不可能
// 顺手把 SQL 或数据源连接信息塞进消息——把「收敛内容」做成结构上的不可能，
// 比写在注释里靠人自觉可靠。申请人 / 审批人由调用方在 Lines 里给（它们是
// 单据的固有属性，不是这里能猜到的）。
func buildDingTalkMsg(e Event) dingTalkMsg {
	var m dingTalkMsg
	m.MsgType = "markdown"
	title := strings.TrimSpace(e.Title)
	if title == "" {
		title = e.Type
	}
	m.Markdown.Title = title

	var b strings.Builder
	b.WriteString("### ")
	b.WriteString(title)
	b.WriteString("\n\n")
	for _, l := range joinNonEmpty(e.Lines) {
		b.WriteString("- ")
		b.WriteString(l)
		b.WriteString("\n")
	}
	if e.URL != "" {
		b.WriteString("\n[查看详情](")
		b.WriteString(e.URL)
		b.WriteString(")")
	}
	m.Markdown.Text = b.String()
	return m
}

// redactURLErr 去掉 *url.Error 里的 URL（含 access_token 与 sign）。
//
// errors 只是文本，最省事又可靠的做法是只保留底层原因：
// url.Error 的 Err 字段通常就是「dial tcp ...: connect: connection refused」
// 或「context deadline exceeded」，足够定位问题。
func redactURLErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Op + " " + ue.Err.Error()
	}
	// 不是 url.Error 也按文本截断：宁可少说，不要把可能含凭据的串整段写出去。
	return truncate(err.Error(), 200)
}

// truncate 按字节截断并补省略号。用于日志与错误提示里的外部响应。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

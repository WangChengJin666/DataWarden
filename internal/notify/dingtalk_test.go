package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 固定时间与密钥，签名串可手算核对。
var (
	testSecret = "SEC-test-secret"
	testTime   = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
)

func TestDingTalk_DisabledWithoutWebhook(t *testing.T) {
	if got := NewDingTalk(DingTalkConfig{}); got != nil {
		t.Fatalf("空 webhook 应返回 nil，得到 %v", got)
	}
	if got := NewDingTalk(DingTalkConfig{Webhook: "   "}); got != nil {
		t.Fatalf("空白 webhook 应返回 nil，得到 %v", got)
	}
}

// 签名规则：HMAC-SHA256(`timestamp\nsecret`) → base64 → 进 query。
// 这条测试是「签名串拼错就会 310000」的唯一防线。
func TestDingTalk_Signature(t *testing.T) {
	var gotQuery map[string]string
	var gotBody dingTalkMsg
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = map[string]string{}
		for k := range r.URL.Query() {
			gotQuery[k] = r.URL.Query().Get(k)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	d := &dingTalk{
		cfg:    DingTalkConfig{Webhook: srv.URL + "/robot/send?access_token=tok", Secret: testSecret},
		client: srv.Client(),
		now:    func() time.Time { return testTime },
	}
	if err := d.Notify(context.Background(), Event{Type: "change.submit", Title: "新工单"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	ts := strconv.FormatInt(testTime.UnixMilli(), 10)
	if gotQuery["timestamp"] != ts {
		t.Errorf("timestamp = %q, want %q", gotQuery["timestamp"], ts)
	}
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(ts + "\n" + testSecret))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if gotQuery["sign"] != want {
		t.Errorf("sign = %q, want %q", gotQuery["sign"], want)
	}
	// access_token 是原有 query，不能被签名参数冲掉
	if gotQuery["access_token"] != "tok" {
		t.Errorf("access_token = %q, want tok", gotQuery["access_token"])
	}
	if gotBody.MsgType != "markdown" {
		t.Errorf("msgtype = %q, want markdown", gotBody.MsgType)
	}
}

// 没配 secret 时不带 timestamp / sign：此时钉钉机器人没开加签。
func TestDingTalk_NoSecretNoSign(t *testing.T) {
	var q map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = map[string]string{}
		for k := range r.URL.Query() {
			q[k] = r.URL.Query().Get(k)
		}
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	d := NewDingTalk(DingTalkConfig{Webhook: srv.URL + "/robot/send?access_token=t"})
	if d == nil {
		t.Fatal("带 webhook 时应返回实现")
	}
	if err := d.Notify(context.Background(), Event{Type: "x"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if _, ok := q["sign"]; ok {
		t.Error("未配置 secret 时不应带 sign")
	}
	if _, ok := q["timestamp"]; ok {
		t.Error("未配置 secret 时不应带 timestamp")
	}
}

// 钉钉的失败大量是 HTTP 200 + errcode≠0。只看状态码会把「签名错」记成发送成功。
func TestDingTalk_ErrCodeIsFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"sign not match"}`))
	}))
	defer srv.Close()

	d := NewDingTalk(DingTalkConfig{Webhook: srv.URL})
	err := d.Notify(context.Background(), Event{Type: "x"})
	if err == nil {
		t.Fatal("errcode=310000 应返回错误")
	}
	if !strings.Contains(err.Error(), "310000") {
		t.Errorf("错误提示应包含 errcode，得到 %q", err)
	}
	if !strings.Contains(err.Error(), "加签") {
		t.Errorf("310000 应给出「检查加签密钥」的提示，得到 %q", err)
	}
}

// 非 JSON 响应（网关回 HTML）不能当成成功。
func TestDingTalk_NonJSONResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
	}))
	defer srv.Close()

	d := NewDingTalk(DingTalkConfig{Webhook: srv.URL})
	if err := d.Notify(context.Background(), Event{Type: "x"}); err == nil {
		t.Fatal("非 JSON 响应应返回错误")
	}
}

// 连接错误的信息里不能出现 webhook（含 access_token 与 sign）。
func TestDingTalk_ErrorRedactsCredential(t *testing.T) {
	// 127.0.0.1:1 通常没有监听，必然连接被拒
	d := NewDingTalk(DingTalkConfig{
		Webhook: "http://127.0.0.1:1/robot/send?access_token=SECRET_TOKEN",
		Secret:  "abc",
	})
	err := d.Notify(context.Background(), Event{Type: "x"})
	if err == nil {
		t.Fatal("连不上时应返回错误")
	}
	if strings.Contains(err.Error(), "SECRET_TOKEN") {
		t.Fatalf("错误信息泄露了 access_token: %v", err)
	}
	if strings.Contains(err.Error(), "sign=") {
		t.Fatalf("错误信息泄露了签名: %v", err)
	}
}

// 正文只来自 Event.Lines：空行不发，链接追加在最后。
func TestBuildDingTalkMsg(t *testing.T) {
	m := buildDingTalkMsg(Event{
		Type:  "change.submit",
		Title: "【数据变更】新工单 #12",
		Lines: []string{"数据源：shop", "", "   ", "目标库：db1"},
		URL:   "https://dw.example.com/changes/review?ticket=12",
	})
	if m.Markdown.Title != "【数据变更】新工单 #12" {
		t.Errorf("title = %q", m.Markdown.Title)
	}
	if strings.Contains(m.Markdown.Text, "  \n") {
		t.Errorf("空白行应被去掉，得到:\n%s", m.Markdown.Text)
	}
	if !strings.Contains(m.Markdown.Text, "- 目标库：db1") {
		t.Errorf("正文缺少内容行:\n%s", m.Markdown.Text)
	}
	if !strings.Contains(m.Markdown.Text, "[查看详情](https://dw.example.com/changes/review?ticket=12)") {
		t.Errorf("正文缺少链接:\n%s", m.Markdown.Text)
	}
}

// 没有 Title 时用事件名兜底，不能发出一个空标题的消息。
func TestBuildDingTalkMsg_TitleFallback(t *testing.T) {
	m := buildDingTalkMsg(Event{Type: "change.executed"})
	if m.Markdown.Title != "change.executed" {
		t.Errorf("title = %q, want 事件名", m.Markdown.Title)
	}
}

// recordingNotifier 记录收到的通知，可注入失败。
type recordingNotifier struct {
	mu      sync.Mutex
	got     []Event
	failFor string
	block   chan struct{}
}

func (r *recordingNotifier) Name() string { return "recording" }

func (r *recordingNotifier) Notify(ctx context.Context, e Event) error {
	if r.block != nil {
		select {
		case <-r.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, e)
	if r.failFor != "" && e.Type == r.failFor {
		return errors.New("boom")
	}
	return nil
}

func (r *recordingNotifier) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

// 异步投递：Notify 立即返回，发送在后台完成。
func TestAsync_DeliversInBackground(t *testing.T) {
	rec := &recordingNotifier{}
	a := NewAsync(context.Background(), rec)
	if err := a.Notify(context.Background(), Event{Type: "change.submit"}); err != nil {
		t.Fatalf("投递失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rec.count() == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("后台没有完成发送")
}

// 队列满时丢弃并报错，但**不阻塞**——这是一条硬约束：
// 通知发不出去可以让审批慢，绝不能让审批卡死。
func TestAsync_QueueFullDoesNotBlock(t *testing.T) {
	block := make(chan struct{})
	rec := &recordingNotifier{block: block}
	a := NewAsync(context.Background(), rec)

	// 第一条占住后台协程（它会阻塞在 block 上），其余填满队列。
	if err := a.Notify(context.Background(), Event{Type: "first"}); err != nil {
		t.Fatalf("第一条应投递成功: %v", err)
	}
	var lastErr error
	for i := 0; i < asyncQueueSize+8; i++ {
		lastErr = a.Notify(context.Background(), Event{Type: "fill"})
	}
	if !errors.Is(lastErr, ErrQueueFull) {
		t.Fatalf("队列填满后应返回 ErrQueueFull，得到 %v", lastErr)
	}
	close(block)
}

// Multi 里一个渠道失败不影响另一个：多渠道的意义就是冗余。
func TestMulti_PartialFailureStillDelivers(t *testing.T) {
	bad := &recordingNotifier{failFor: "change.submit"}
	good := &recordingNotifier{}
	m := NewMulti(bad, good)
	err := m.Notify(context.Background(), Event{Type: "change.submit"})
	if err == nil {
		t.Fatal("有渠道失败时应返回错误")
	}
	if good.count() != 1 {
		t.Fatalf("另一个渠道应照常收到，得到 %d 条", good.count())
	}
}

// 未配置任何渠道时返回 Noop，且调用它不出错。
func TestNew_NoChannelIsNoop(t *testing.T) {
	n := New(context.Background(), Settings{})
	if n == nil {
		t.Fatal("New 恒不应返回 nil")
	}
	if err := n.Notify(context.Background(), Event{Type: "x"}); err != nil {
		t.Fatalf("Noop 不应返回错误: %v", err)
	}
}

// 配了渠道时被 Async 包住（调用方拿到的 Name 能看出这一层）。
func TestNew_WrapsAsync(t *testing.T) {
	n := New(context.Background(), Settings{
		Enabled:  true,
		DingTalk: DingTalkConfig{Webhook: "https://example.com/robot"},
	})
	if !strings.HasPrefix(n.Name(), "async:") {
		t.Fatalf("应包一层 Async，得到 %q", n.Name())
	}
}

// 总开关关闭时即使凭据齐全也返回 Noop——不要留一个「装了渠道但永不发送」
// 的实现：后台协程还在跑却一条也不发，最容易让人误判「通知是开着的」。
func TestNew_DisabledIsNoop(t *testing.T) {
	n := New(context.Background(), Settings{
		Enabled:  false,
		DingTalk: DingTalkConfig{Webhook: "https://example.com/robot"},
	})
	if _, ok := n.(Noop); !ok {
		t.Fatalf("关闭时 New 应返回 Noop，得到 %T", n)
	}
}

func TestLink(t *testing.T) {
	cases := []struct {
		base  string
		path  string
		query map[string]string
		want  string
	}{
		{"", "/changes/review", map[string]string{"ticket": "7"}, ""},
		{"https://dw.example.com/", "/changes/review", map[string]string{"ticket": "7"},
			"https://dw.example.com/changes/review?ticket=7"},
		{"https://dw.example.com", "review", map[string]string{"request": "3"},
			"https://dw.example.com/review?request=3"},
		// 值里有需要转义的字符（当前只有 id，但契约要站得住）
		{"https://dw.example.com", "/review", map[string]string{"q": "a&b"}, "https://dw.example.com/review?q=a%26b"},
		// 空值参数不拼
		{"https://dw.example.com", "/review", map[string]string{"request": ""}, "https://dw.example.com/review"},
	}
	for _, c := range cases {
		if got := Link(c.base, c.path, c.query); got != c.want {
			t.Errorf("Link(%q,%q,%v) = %q, want %q", c.base, c.path, c.query, got, c.want)
		}
	}
}

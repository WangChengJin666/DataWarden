package notify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// 热替换：装上新实例后，旧实例不再接收新消息，新实例立刻生效。
func TestHub_SwapTakesEffectImmediately(t *testing.T) {
	h := NewHub()
	defer h.Close()

	first := &recordingNotifier{}
	h.Install(NewAsync(context.Background(), first))
	if err := h.Notify(context.Background(), Event{Type: "a"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	waitCount(t, first, 1)

	second := &recordingNotifier{}
	h.Install(NewAsync(context.Background(), second))
	if err := h.Notify(context.Background(), Event{Type: "b"}); err != nil {
		t.Fatalf("notify after swap: %v", err)
	}
	waitCount(t, second, 1)
}

// 未安装任何渠道时 Hub 可用（Noop），Enabled 为 false。
func TestHub_DefaultIsNoop(t *testing.T) {
	h := NewHub()
	defer h.Close()
	if h.Enabled() {
		t.Fatal("默认不应启用")
	}
	if err := h.Notify(context.Background(), Event{Type: "x"}); err != nil {
		t.Fatalf("Noop 不应返回错误: %v", err)
	}
}

// Install(nil) 等于关闭。
func TestHub_InstallNilDisables(t *testing.T) {
	h := NewHub()
	defer h.Close()
	rec := &recordingNotifier{}
	h.Install(NewAsync(context.Background(), rec))
	if !h.Enabled() {
		t.Fatal("装了渠道后应为启用")
	}
	h.Install(nil)
	if h.Enabled() {
		t.Fatal("Install(nil) 应关闭通知")
	}
}

// 保存配置时会反复 Install；旧的后台协程必须被关掉，
// 否则每次保存都永久多一个协程（长跑之后是资源泄漏）。
//
// 注意 Install 对旧实例是**后台**关停（同步关停会让保存按钮卡十秒），
// 所以这里不能立刻断言「已关闭」，要等它关完。
func TestHub_RepeatedInstallClosesOld(t *testing.T) {
	h := NewHub()
	var asyncs []*Async
	for i := 0; i < 5; i++ {
		rec := &recordingNotifier{}
		a := NewAsync(context.Background(), rec)
		asyncs = append(asyncs, a)
		h.Install(a)
	}
	// 前 4 个最终都应关闭，最后一个仍可用
	for i, a := range asyncs[:len(asyncs)-1] {
		if !waitClosed(a, 2*time.Second) {
			t.Fatalf("第 %d 个应被后台关闭", i)
		}
	}
	if asyncs[len(asyncs)-1].Closed() {
		t.Fatal("当前生效的那一代不应被关闭")
	}
	h.Close()
	for i, a := range asyncs {
		if !a.Closed() {
			t.Errorf("Hub.Close 后第 %d 个仍标记为可用", i)
		}
	}
}

// waitClosed 等一个 Async 进入关闭状态（Install 是后台关停，需要等）。
func waitClosed(a *Async, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if a.Closed() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return a.Closed()
}

// Install 必须**立即返回**，不能被旧实例的排干拖住。
//
// 旧实例里压着一条发不出去的慢消息（发送阻塞 5 秒 × N），
// 如果 Install 同步等它排干，保存配置的请求就会跟着卡住——
// 那正是「通知不能拖慢业务」要防的事，而配置保存也是一次业务请求。
func TestHub_InstallDoesNotBlockOnDrain(t *testing.T) {
	h := NewHub()
	defer h.Close()

	block := make(chan struct{})
	slow := &recordingNotifier{block: block}
	old := NewAsync(context.Background(), slow)
	h.Install(old)
	// 塞几条进去，让旧实例的队列有东西可排
	for i := 0; i < 3; i++ {
		if err := old.Notify(context.Background(), Event{Type: "slow"}); err != nil {
			t.Fatalf("notify: %v", err)
		}
	}
	// 等后台协程真正开始处理第一条（它阻塞在 block 上）
	time.Sleep(30 * time.Millisecond)

	start := time.Now()
	h.Install(NewAsync(context.Background(), &recordingNotifier{}))
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("Install 被旧实例排干拖住了 %v（应在毫秒级返回）", d)
	}
	close(block)
}

// 关闭时要把队列里已排上的消息发完，再退出协程。
//
// 这条对应一个真实的坑：管理员保存配置的那一刻，队列里往往正是
// 「刚提交那张工单」的通知——直接丢弃会让最该发的一条静默消失。
func TestHub_CloseDrainsQueue(t *testing.T) {
	rec := &recordingNotifier{}
	a := NewAsync(context.Background(), rec)
	for i := 0; i < 3; i++ {
		if err := a.Notify(context.Background(), Event{Type: "queued"}); err != nil {
			t.Fatalf("投递 %d 失败: %v", i, err)
		}
	}
	a.Close()
	if got := rec.count(); got != 3 {
		t.Fatalf("Close 应把队列排干，实际发出 %d 条", got)
	}
	if err := a.Notify(context.Background(), Event{Type: "after"}); err == nil {
		t.Fatal("Close 之后投递应返回错误，而不是静默丢弃")
	}
}

// 并发 Install 与 Notify：不能出现 nil 取消引用，也不能漏关旧实例。
func TestHub_ConcurrentInstallAndNotify(t *testing.T) {
	h := NewHub()
	defer h.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = h.Notify(context.Background(), Event{Type: "x"})
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		h.Install(NewAsync(context.Background(), &recordingNotifier{}))
	}
	close(stop)
	wg.Wait()
}

func waitCount(t *testing.T, r *recordingNotifier, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.count() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("期望收到 %d 条通知，实际 %d", want, r.count())
}

// SendTest 走同步路径：签名错要立刻拿到错误，而不是「已提交」。
func TestSendTest_ReturnsChannelError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"sign not match"}`))
	}))
	defer srv.Close()

	err := SendTest(context.Background(), Settings{
		Enabled:  true,
		DingTalk: DingTalkConfig{Webhook: srv.URL, Secret: "SECwrong"},
	}, Event{Type: "notify.test", Title: "测试"})
	if err == nil {
		t.Fatal("签名错误应同步返回错误")
	}
	if !strings.Contains(err.Error(), "加签") {
		t.Errorf("应给出可操作的提示，得到 %q", err)
	}
}

// 没填 webhook 时给出明确的「还没配置」，不要发一个空请求。
func TestSendTest_NoWebhook(t *testing.T) {
	err := SendTest(context.Background(), Settings{}, Event{Type: "notify.test"})
	if !errors.Is(err, ErrTestNotConfigured) {
		t.Fatalf("应返回 ErrTestNotConfigured，得到 %v", err)
	}
}

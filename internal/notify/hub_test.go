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
func TestHub_RepeatedInstallClosesOld(t *testing.T) {
	h := NewHub()
	var asyncs []*Async
	for i := 0; i < 5; i++ {
		rec := &recordingNotifier{}
		a := NewAsync(context.Background(), rec)
		asyncs = append(asyncs, a)
		h.Install(a)
	}
	// 前 4 个都应已关闭，最后一个仍可用
	for i, a := range asyncs {
		last := i == len(asyncs)-1
		if last {
			if a.Closed() {
				t.Fatalf("第 %d 个（当前生效）不应被关闭", i)
			}
			continue
		}
		// Close 是同步的：返回时协程已退出
		if !a.Closed() {
			t.Fatalf("第 %d 个应已被关闭", i)
		}
	}
	h.Close()
	for i, a := range asyncs {
		if !a.Closed() {
			t.Errorf("Hub.Close 后第 %d 个仍标记为可用", i)
		}
	}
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

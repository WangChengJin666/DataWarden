package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func fixedLimiterNow(t *testing.T) (*dingtalkConfigLimiter, *time.Time) {
	t.Helper()
	l := newDingTalkConfigLimiter()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	l.now = func() time.Time { return now }
	return l, &now
}

// TestDingTalkConfigLimiter_PerIP 守住单 IP 配额。
//
// 变异哨兵：把 dingtalkConfigPerIPLimit 相关的判断去掉（或把 perIP 表整个删掉），
// 这条会红。
func TestDingTalkConfigLimiter_PerIP(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	for i := 0; i < dingtalkConfigPerIPLimit; i++ {
		if !l.allow("1.1.1.1") {
			t.Fatalf("第 %d 次应放行", i+1)
		}
	}
	if l.allow("1.1.1.1") {
		t.Fatal("同一 IP 超过配额必须拒绝")
	}
	if !l.allow("2.2.2.2") {
		t.Fatal("perIP 配额不该连累别的 IP")
	}
}

// TestDingTalkConfigLimiter_WindowResets 守住窗口滑过去之后重新放行。
//
// 变异哨兵：把 bucket.allow 里的窗口重置去掉，这条会红（永久封死）。
func TestDingTalkConfigLimiter_WindowResets(t *testing.T) {
	l, now := fixedLimiterNow(t)
	for i := 0; i < dingtalkConfigPerIPLimit; i++ {
		l.allow("1.1.1.1")
	}
	if l.allow("1.1.1.1") {
		t.Fatal("窗口内超配额必须拒绝")
	}
	*now = now.Add(dingtalkConfigWindow + time.Second)
	if !l.allow("1.1.1.1") {
		t.Fatal("窗口滑过去后必须重新放行")
	}
}

// TestDingTalkConfigLimiter_GlobalBlocksRotatingIPs 守住全局配额。
//
// gin 的 ClientIP() 认 X-Forwarded-For：只做 perIP 的话，攻击者每个请求换一个头
// 就完全绕开，表也会被无界撑大。全局配额是唯一挡得住这种形态的东西。
//
// 变异哨兵：把 allow 末尾的 `l.global.allow(...)` 去掉，这条会红。
func TestDingTalkConfigLimiter_GlobalBlocksRotatingIPs(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	allowed := 0
	for i := 0; i < dingtalkConfigGlobalLimit+50; i++ {
		if l.allow(fmt.Sprintf("10.0.%d.%d", i/256, i%256)) {
			allowed++
		}
	}
	if allowed != dingtalkConfigGlobalLimit {
		t.Fatalf("全局配额必须封顶：放行 %d 次，期望 %d", allowed, dingtalkConfigGlobalLimit)
	}
}

// TestDingTalkConfigLimiter_MaxKeys 守住 perIP 表不会无界增长。
//
// 来源 IP 可以是伪造的，没有上限时这张表本身就是内存泄漏。
//
// 变异哨兵：把 `len(l.perIP) >= dingtalkConfigMaxKeys` 那个判断去掉，这条会红。
func TestDingTalkConfigLimiter_MaxKeys(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	// 全局配额只有 120，先把它用掉会挡住后面的写入——这里要的是「表不增长」，
	// 所以直接绕过 allow 的全局判据，单独观察 perIP 表。
	l.mu.Lock()
	for i := 0; i < dingtalkConfigMaxKeys; i++ {
		l.perIP[fmt.Sprintf("10.1.%d.%d", i/256, i%256)] = &dingtalkConfigBucket{start: l.now()}
	}
	l.mu.Unlock()

	if l.allow("9.9.9.9") {
		t.Fatal("perIP 表已达上限时必须拒绝新来源，否则表会无界增长")
	}
}

// TestDingTalkConfigLimiter_FullTableStillServesKnownIP 守住「表满只挡新来源」。
//
// 表满是在**新增 key** 时才判的。早先的写法把判断放在查 bucket 之前，
// 后果是：攻击者用伪造 IP 把表挤满之后，**已经在表里、配额还没用完的正常来源
// 也会被永久 429**——全公司的登录二维码都刷不出来，而攻击者只需要一分钟。
//
// 变异哨兵：把 `if len(l.perIP) >= dingtalkConfigMaxKeys` 那个判断挪回
// `b, ok := l.perIP[ip]` 之前，这条会红。
func TestDingTalkConfigLimiter_FullTableStillServesKnownIP(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	l.mu.Lock()
	for i := 0; i < dingtalkConfigMaxKeys; i++ {
		l.perIP[fmt.Sprintf("10.1.%d.%d", i/256, i%256)] = &dingtalkConfigBucket{start: l.now()}
	}
	// 一个「正常来源」：表满之前就已经在表里，且一次都没用过配额。
	l.perIP["9.9.9.9"] = &dingtalkConfigBucket{start: l.now()}
	l.mu.Unlock()

	if !l.allow("9.9.9.9") {
		t.Fatal("表满时已在表内、配额未用完的来源必须继续放行")
	}
	if l.allow("8.8.8.8") {
		t.Fatal("表满时新来源必须被拒，否则这张表会无界增长")
	}
}

// TestDingTalkConfigLimiter_ClockRollback 守住挂钟回拨不会把桶永久封死。
//
// `now.Sub(b.start) >= window` 在 now 早于 start 时（NTP 校时、虚拟机快照恢复）
// 得到的是负数，永远不成立——这个桶再也不会过期，一个已经被限流的人会被永久封死。
//
// 变异哨兵：把 expired 里的 `now.Before(b.start)` 去掉，这条会红。
func TestDingTalkConfigLimiter_ClockRollback(t *testing.T) {
	l, now := fixedLimiterNow(t)
	for i := 0; i < dingtalkConfigPerIPLimit; i++ {
		l.allow("1.1.1.1")
	}
	if l.allow("1.1.1.1") {
		t.Fatal("窗口内超配额必须拒绝")
	}
	// 挂钟往回拨 10 秒：窗口必须视为作废，而不是「还差 70 秒才过期」。
	*now = now.Add(-10 * time.Second)
	if !l.allow("1.1.1.1") {
		t.Fatal("挂钟回拨后桶必须重新计时，否则会被永久封死")
	}
}

// TestDingTalkConfigRateLimit_Returns429 守住中间件真的挡住请求。
//
// 变异哨兵：把 Middleware 里的 AbortWithStatusJSON 换成 c.Next()，这条会红。
func TestDingTalkConfigRateLimit_Returns429(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	hits := 0
	r.GET("/x", dingtalkConfigRateLimit(), func(c *gin.Context) {
		hits++
		c.String(http.StatusOK, "ok")
	})
	for i := 0; i < dingtalkConfigPerIPLimit; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("第 %d 次应放行，实际 %d", i+1, w.Code)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超配额应回 429，实际 %d", w.Code)
	}
	if hits != dingtalkConfigPerIPLimit {
		t.Fatalf("被拒的请求不该进 handler：hits=%d", hits)
	}
	// Retry-After 必须给：没有它，前端与网关只能盲目重试，而窗口是 1 分钟。
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("429 必须带 Retry-After=60，实际 %q", got)
	}
}

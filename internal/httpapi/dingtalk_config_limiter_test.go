package httpapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
)

func fixedLimiterNow(t *testing.T) (*dingtalkConfigLimiter, *time.Time) {
	t.Helper()
	l := newDingTalkConfigLimiter()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	l.now = func() time.Time { return now }
	return l, &now
}

func fixedLoginLimiterNow(t *testing.T) (*dingtalkConfigLimiter, *time.Time) {
	t.Helper()
	l := newDingTalkLoginLimiter()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	l.now = func() time.Time { return now }
	return l, &now
}

// fillPerIP 直接往 perIP 表里塞 n 条**窗口内**的条目，start / last 都从旧到新递增，
// 返回 last 最早那一条的 key（也就是该被淘汰的那条）。
// 绕过 allow 是刻意的：全局配额只有 120，靠 allow 根本填不满 4096 条，
// 而这里要观察的就是「表满」这一个条件。
func fillPerIP(l *dingtalkConfigLimiter, n int) string {
	now := l.now()
	leastRecentlyUsed := ""
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := 0; i < n; i++ {
		// 每条比前一条新 1ms：4096 条共约 4 秒，全部落在 1 分钟窗口内，
		// 所以 sweepExpired 一条都不会清掉，淘汰顺序完全由 last 决定。
		key := fmt.Sprintf("10.1.%d.%d", i/256, i%256)
		at := now.Add(-time.Duration(n-i) * time.Millisecond)
		if i == 0 {
			leastRecentlyUsed = key
		}
		l.perIP[key] = &dingtalkConfigBucket{start: at, n: 1, last: at}
	}
	return leastRecentlyUsed
}

// TestDingTalkConfigLimiter_PerIP 守住单 IP 配额。
//
// 变异哨兵：把 perIP 判断去掉（或把 perIP 表整个删掉），这条会红。
func TestDingTalkConfigLimiter_PerIP(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	for i := 0; i < dingtalkConfigPerIPLimit; i++ {
		if ok, _ := l.allow("1.1.1.1"); !ok {
			t.Fatalf("第 %d 次应放行", i+1)
		}
	}
	if ok, _ := l.allow("1.1.1.1"); ok {
		t.Fatal("同一 IP 超过配额必须拒绝")
	}
	if ok, _ := l.allow("2.2.2.2"); !ok {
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
	if ok, _ := l.allow("1.1.1.1"); ok {
		t.Fatal("窗口内超配额必须拒绝")
	}
	*now = now.Add(dingtalkConfigWindow + time.Second)
	if ok, _ := l.allow("1.1.1.1"); !ok {
		t.Fatal("窗口滑过去后必须重新放行")
	}
}

// TestDingTalkConfigLimiter_GlobalBlocksRotatingIPs 守住全局配额。
//
// 只做 perIP 的话，攻击者每个请求换一个来源 IP 就完全绕开，表也会被无界撑大。
// 全局配额是唯一挡得住这种形态的东西。
//
// 变异哨兵：把 allow 末尾的 `l.global.allow(...)` 去掉，这条会红。
func TestDingTalkConfigLimiter_GlobalBlocksRotatingIPs(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	allowed := 0
	for i := 0; i < dingtalkConfigGlobalLimit+50; i++ {
		if ok, _ := l.allow(fmt.Sprintf("10.0.%d.%d", i/256, i%256)); ok {
			allowed++
		}
	}
	if allowed != dingtalkConfigGlobalLimit {
		t.Fatalf("全局配额必须封顶：放行 %d 次，期望 %d", allowed, dingtalkConfigGlobalLimit)
	}
}

// TestDingTalkConfigLimiter_FullTableEvictsLeastRecentlyUsed 守住「表满淘汰最久未用，
// 而不是拒绝新来源」，并且淘汰判据是**最后一次请求**而不是窗口起点。
//
// 早先的写法是表满就拒绝新 key。代价由**正常用户第一次出现**承担：
// 攻击者把表占满之后，全公司第一次打开登录页的人都会 429，而且只要他持续补位
// 就能一直维持这个状态。表本身仍然必须有上限（否则是内存泄漏），
// 所以正确做法是淘汰最久没用的一条腾位置。
//
// 判据必须是 last 而不是 start：按 start 淘汰会把「窗口开得早、但一直有人在用」
// 的正常来源先赶走，留下真正占着位置不再来的那些。
//
// 变异哨兵：
//   - 把 `l.evictLeastRecentlyUsed()` 换回「表满即 return false」，这条会红；
//   - 把 evict 里的 `at := b.last` 改回 `at := b.start`，这条也会红
//     （activeEarly 那条会被误杀）。
func TestDingTalkConfigLimiter_FullTableEvictsLeastRecentlyUsed(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	// 填到 maxKeys-1：下面还要再塞一条 activeEarly，合计才**恰好**是满表。
	// 直接填 maxKeys 再加一条会让表一开始就超上限，后面淘汰一条也还是超，
	// 于是「表长不得超过上限」这条断言跟实现对的是另一件事。
	lru := fillPerIP(l, dingtalkConfigMaxKeys-1)

	// 一个「窗口开得最早、但刚刚还在用」的来源：它的 start 比谁都早，
	// last 却是最新的。按 start 淘汰会先杀它，按 last 淘汰则不会。
	l.mu.Lock()
	activeEarly := &dingtalkConfigBucket{
		start: l.now().Add(-50 * time.Second),
		n:     1,
		last:  l.now(),
	}
	l.perIP["8.8.8.8"] = activeEarly
	l.mu.Unlock()

	if ok, _ := l.allow("9.9.9.9"); !ok {
		t.Fatal("表满时新来源必须仍然放行，否则正常用户第一次访问会被永久饿死")
	}

	l.mu.Lock()
	size := len(l.perIP)
	_, lruStillThere := l.perIP[lru]
	_, activeStillThere := l.perIP["8.8.8.8"]
	_, newThere := l.perIP["9.9.9.9"]
	l.mu.Unlock()

	if size > dingtalkConfigMaxKeys {
		t.Fatalf("表长不得超过上限：实际 %d，期望 <= %d", size, dingtalkConfigMaxKeys)
	}
	if lruStillThere {
		t.Fatalf("被淘汰的必须是最久未用的条目（%s）", lru)
	}
	if !activeStillThere {
		t.Fatal("窗口开得早但刚用过的来源不该被淘汰：判据必须是最后一次请求（last）")
	}
	if !newThere {
		t.Fatal("新来源必须已经入表，否则它每次请求都会重新走一遍淘汰")
	}
}

// TestDingTalkConfigLimiter_GlobalRejectDoesNotTouchTable 守住「全局配额用尽后，
// 被拒的请求一个 map 操作都不做」。
//
// 若扫表 / 淘汰 / 入表排在全局判定之前，攻击者只需不停轮换来源 IP，
// 就能让**每个被拒的请求**都走最贵的那条路径（O(4096) 迭代 + 一次 map 写入，
// 且全在互斥锁里）——限流器「廉价地拒绝」这件事就失效了。
//
// 变异哨兵：把 allow 开头那段全局短路（`l.global.exhausted(...)`）删掉，这条会红
// （新来源会被写进表里）。
func TestDingTalkConfigLimiter_GlobalRejectDoesNotTouchTable(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	for i := 0; i < dingtalkConfigGlobalLimit; i++ {
		if ok, _ := l.allow(fmt.Sprintf("10.0.%d.%d", i/256, i%256)); !ok {
			t.Fatalf("第 %d 次应放行", i+1)
		}
	}
	l.mu.Lock()
	before := len(l.perIP)
	l.mu.Unlock()

	// 全局已用尽：换十个从没见过的来源继续打。
	for i := 0; i < 10; i++ {
		if ok, _ := l.allow(fmt.Sprintf("10.5.%d.%d", i/256, i%256)); ok {
			t.Fatal("全局配额用尽后必须拒绝")
		}
	}

	l.mu.Lock()
	after := len(l.perIP)
	l.mu.Unlock()
	if after != before {
		t.Fatalf("全局拒绝的请求不该碰 perIP 表：before=%d after=%d", before, after)
	}
}

// TestDingTalkConfigLimiter_FullTableStillServesKnownIP 守住「表满不影响已在表内的来源」。
//
// 变异哨兵：把 `if len(l.perIP) >= l.maxKeys` 那个判断挪回 `b, ok := l.perIP[ip]`
// 之前（或在已知来源路径上顺手淘汰），这条会红。
func TestDingTalkConfigLimiter_FullTableStillServesKnownIP(t *testing.T) {
	l, _ := fixedLimiterNow(t)
	lru := fillPerIP(l, dingtalkConfigMaxKeys-1)
	// 一个「正常来源」：表满之前就已经在表里，且配额一点没用过。
	l.mu.Lock()
	l.perIP["8.8.8.8"] = &dingtalkConfigBucket{start: l.now()}
	l.mu.Unlock()

	if ok, _ := l.allow("8.8.8.8"); !ok {
		t.Fatal("表满时已在表内、配额未用完的来源必须继续放行")
	}

	l.mu.Lock()
	_, lruStillThere := l.perIP[lru]
	l.mu.Unlock()
	if !lruStillThere {
		t.Fatal("已知来源的请求不该触发淘汰：淘汰只应发生在新增来源路径上")
	}
}

// TestDingTalkConfigLimiter_RejectedPathDoesNotSweep 守住「扫表只发生在新增来源路径」。
//
// 每次请求都先扫一遍全表（最多 4096 条）意味着：已经被限流的来源，
// 它后续每个请求仍然要先付一次 O(n) 的 map 迭代，而且是在全局互斥锁里。
// 限流器的职责是「廉价地拒绝」，那样写等于让拒绝路径比放行路径更贵，
// 给公开端点加了一个单 IP 就能无限放大的 CPU 放大器。
//
// 变异哨兵：把 sweepExpired 提到 allow 开头无条件调用，这条会红。
func TestDingTalkConfigLimiter_RejectedPathDoesNotSweep(t *testing.T) {
	l, now := fixedLimiterNow(t)
	l.mu.Lock()
	// 三条窗口早已作废的条目：如果这一轮做了扫表，它们会全部消失。
	for i := 0; i < 3; i++ {
		l.perIP[fmt.Sprintf("10.9.0.%d", i)] = &dingtalkConfigBucket{
			start: now.Add(-2 * dingtalkConfigWindow),
			n:     1,
		}
	}
	// 一个配额已用尽的已知来源。
	l.perIP["1.1.1.1"] = &dingtalkConfigBucket{start: *now, n: dingtalkConfigPerIPLimit}
	l.mu.Unlock()

	if ok, _ := l.allow("1.1.1.1"); ok {
		t.Fatal("配额已用尽的来源必须被拒")
	}

	l.mu.Lock()
	size := len(l.perIP)
	l.mu.Unlock()
	if size != 4 {
		t.Fatalf("被拒的请求不该触发扫表：表长应为 4，实际 %d", size)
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
	if ok, _ := l.allow("1.1.1.1"); ok {
		t.Fatal("窗口内超配额必须拒绝")
	}
	// 挂钟往回拨 10 秒：窗口必须视为作废，而不是「还差 70 秒才过期」。
	*now = now.Add(-10 * time.Second)
	if ok, _ := l.allow("1.1.1.1"); !ok {
		t.Fatal("挂钟回拨后桶必须重新计时，否则会被永久封死")
	}
}

// TestDingTalkRateLimit_Returns429WithRemainingWindow 守住中间件真的挡住请求，
// 且 Retry-After 给的是**剩余**窗口而不是恒定 60。
//
// 窗口刚开始就被限流的人其实只需再等几秒；恒定 60 会让前端与网关白白多等一轮。
//
// 变异哨兵：把 retryAfter 改回返回整个 window（或干脆不设 Retry-After），这条会红。
func TestDingTalkRateLimit_Returns429WithRemainingWindow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l, now := fixedLimiterNow(t)
	r := gin.New()
	hits := 0
	r.GET("/x", dingtalkRateLimit(l), func(c *gin.Context) {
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
	// 窗口已经过去 25 秒：剩下 35 秒。
	*now = now.Add(25 * time.Second)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超配额应回 429，实际 %d", w.Code)
	}
	if hits != dingtalkConfigPerIPLimit {
		t.Fatalf("被拒的请求不该进 handler：hits=%d", hits)
	}
	if got := w.Header().Get("Retry-After"); got != "35" {
		t.Fatalf("429 必须带剩余窗口 Retry-After=35，实际 %q", got)
	}
}

// TestDingTalkLoginLimiter_IsIndependent 守住 login 用的是一只**独立**的限流器。
//
// 与 config 共用的话，攻击者刷 config 就能把正常用户的扫码换码一起饿死，
// 而这两条接口的正常调用量根本不在一个量级上。
//
// 变异哨兵：把 dingtalkLoginRateLimit 改成复用 config 那一只，这条会红。
func TestDingTalkLoginLimiter_IsIndependent(t *testing.T) {
	cfg, _ := fixedLimiterNow(t)
	login, _ := fixedLoginLimiterNow(t)
	for i := 0; i < dingtalkConfigPerIPLimit+5; i++ {
		cfg.allow("1.1.1.1")
	}
	if ok, _ := cfg.allow("1.1.1.1"); ok {
		t.Fatal("config 配额此时必须已用尽")
	}
	if ok, _ := login.allow("1.1.1.1"); !ok {
		t.Fatal("config 被刷爆不该连累 login 接口")
	}
	// login 自己的配额也要真的生效，否则挂上去等于没挂。
	for i := 0; i < dingtalkLoginPerIPLimit-1; i++ {
		if ok, _ := login.allow("1.1.1.1"); !ok {
			t.Fatalf("login 第 %d 次应放行", i+2)
		}
	}
	if ok, _ := login.allow("1.1.1.1"); ok {
		t.Fatalf("login 单 IP 配额必须封顶在 %d", dingtalkLoginPerIPLimit)
	}
}

// TestDingTalkLoginRateLimit_Middleware 守住 login 中间件真的挡得住。
//
// 变异哨兵：把 dingtalkLoginRateLimit 改成返回 `func(c *gin.Context) { c.Next() }`，
// 这条会红。
func TestDingTalkLoginRateLimit_Middleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	hits := 0
	r.POST("/x", dingtalkLoginRateLimit(), func(c *gin.Context) {
		hits++
		c.String(http.StatusOK, "ok")
	})
	for i := 0; i < dingtalkLoginPerIPLimit; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("第 %d 次应放行，实际 %d", i+1, w.Code)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/x", nil))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超配额应回 429，实际 %d", w.Code)
	}
	if hits != dingtalkLoginPerIPLimit {
		t.Fatalf("被拒的请求不该进 handler：hits=%d", hits)
	}
}

// TestRouter_LoginRouteIsRateLimited 守住**装配**这一层：公开的 login 路由真的挂了限流。
//
// 中间件本身有 TestDingTalkLoginRateLimit_Middleware 守着，但那条用的是手工挂的引擎。
// 「限流器写好了却忘了挂到路由上」是最容易发生、也最难在评审里看出来的漏法：
// 表现是这条公开接口在生产里完全不限流，而所有单测全绿。
//
// handler 用「未启用」的配置：它会立刻回 409，限流中间件在它之前执行，
// 所以前 N 次是 409、第 N+1 次是 429。
//
// 变异哨兵：把 router.go 里 login 路由上的 `dingtalkLoginRateLimit()` 去掉，这条会红。
func TestRouter_LoginRouteIsRateLimited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	h := &DingTalkAuthHandler{
		Settings: fakeDTSettings{cfg: model.DingTalkLoginSettings{}}, // 未启用
		States:   &fakeDTStates{},
		Accounts: &fakeDTAccounts{},
		Issuer:   issuer,
	}
	r := NewRouter(Deps{Issuer: issuer, DingTalkAuth: h})

	for i := 0; i < dingtalkLoginPerIPLimit; i++ {
		w := postDingTalkJSON(t, r, "/api/v1/auth/dingtalk/login",
			map[string]string{"code": "c", "state": "s"})
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次不该被限流（配额是 %d）：%s", i+1, dingtalkLoginPerIPLimit, w.Body.String())
		}
	}
	w := postDingTalkJSON(t, r, "/api/v1/auth/dingtalk/login",
		map[string]string{"code": "c", "state": "s"})
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超出配额必须 429，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestPasswordLoginLimiter_IsIndependent 守住密码登录用的是**第三只**独立限流器。
//
// 与钉钉那两只共用的话，一个人刷扫码就会把全公司的密码登录一起饿死，
// 而这两条入口本来互不相干。
//
// 变异哨兵：把 passwordLoginRateLimit 改成复用 dingtalk 的那两只，这条会红。
func TestPasswordLoginLimiter_IsIndependent(t *testing.T) {
	login, _ := fixedLimiterNow(t)
	pwd := newPasswordLoginLimiter()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	pwd.now = func() time.Time { return now }

	for i := 0; i < dingtalkConfigPerIPLimit+5; i++ {
		login.allow("1.1.1.1")
	}
	if ok, _ := login.allow("1.1.1.1"); ok {
		t.Fatal("config 配额此时必须已用尽")
	}
	if ok, _ := pwd.allow("1.1.1.1"); !ok {
		t.Fatal("钉钉接口被刷爆不该连累密码登录")
	}
	for i := 0; i < dingtalkPasswordPerIPLimit-1; i++ {
		if ok, _ := pwd.allow("1.1.1.1"); !ok {
			t.Fatalf("密码登录第 %d 次应放行", i+2)
		}
	}
	if ok, _ := pwd.allow("1.1.1.1"); ok {
		t.Fatalf("密码登录单 IP 配额必须封顶在 %d", dingtalkPasswordPerIPLimit)
	}
}

// TestRouter_PasswordLoginIsRateLimited 守住**装配**这一层：公开的密码登录真的挂了限流。
//
// 密码登录每个请求都要跑一次 bcrypt，是最经典的暴力破解入口；
// 「限流器写好了却忘了挂到路由上」在评审里最难看出来，而所有单测照样全绿。
//
// 变异哨兵：把 router.go 里 `/login` 路由上的 `passwordLoginRateLimit()` 去掉，这条会红。
func TestRouter_PasswordLoginIsRateLimited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer: issuer,
		AuthHandler: &AuthHandler{
			// 查不到用户：handler 立刻回 401，限流中间件在它之前执行。
			Users:  &failingLookup{err: errors.New("no such user")},
			Issuer: issuer,
		},
	})

	for i := 0; i < dingtalkPasswordPerIPLimit; i++ {
		w := postDingTalkJSON(t, r, "/api/v1/login",
			map[string]string{"username": "u", "password": "p"})
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次不该被限流（配额是 %d）：%s", i+1, dingtalkPasswordPerIPLimit, w.Body.String())
		}
	}
	w := postDingTalkJSON(t, r, "/api/v1/login",
		map[string]string{"username": "u", "password": "p"})
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超出配额必须 429，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestPasswordLoginRateLimit_SameIPDifferentUsernamesDoNotStarve 守住密码登录的桶
// 键是「来源 IP + 用户名」而不是只有 IP。
//
// 只按 IP 分桶时，公司出口 NAT 后面的所有人共用 10 次/分钟：上午 9 点 11 个人
// 登录就有 1 个被 429；同出口的任何人发 10 个假登录请求，就能让该 IP 上一整分钟
// 谁都登不进。更要紧的是 TRUSTED_PROXIES 配错时 ClientIP 会退化成反代 IP，
// 纯 IP 分桶等于「全组织共用一个 10 次/分钟的桶」——而那正是本项目最常见的故障形态。
//
// 变异哨兵：把 passwordLoginRateLimit 的 keyOf 改回 `c.ClientIP()`，这条会红
// （bob 会被 alice 用光的额度连累）。
func TestPasswordLoginRateLimit_SameIPDifferentUsernamesDoNotStarve(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer: issuer,
		AuthHandler: &AuthHandler{
			Users:  &failingLookup{err: errors.New("no such user")},
			Issuer: issuer,
		},
	})

	// postDingTalkJSON 的直连方固定是 192.0.2.1：下面全程是**同一个 IP**。
	for i := 0; i < dingtalkPasswordPerIPLimit; i++ {
		w := postDingTalkJSON(t, r, "/api/v1/login",
			map[string]string{"username": "alice", "password": "p"})
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("alice 第 %d 次不该被限流：%s", i+1, w.Body.String())
		}
	}
	if w := postDingTalkJSON(t, r, "/api/v1/login",
		map[string]string{"username": "alice", "password": "p"}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("alice 超出配额必须 429，实际 %d", w.Code)
	}
	// 同一 IP 的另一个人必须照常放行。
	if w := postDingTalkJSON(t, r, "/api/v1/login",
		map[string]string{"username": "bob", "password": "p"}); w.Code == http.StatusTooManyRequests {
		t.Fatalf("同一 IP 的不同用户名不该互相饿死：%s", w.Body.String())
	}
}

// TestLoginUsernamePeek_RestoresBody 守住限流中间件读完请求体之后**原样放回**。
//
// 这是复合键方案里最容易出事的一处：读掉不还，登录接口会凭白 400——
// 相当于为了一个限流器换掉了一个接口。
//
// 变异哨兵：把 `c.Request.Body = io.NopCloser(io.MultiReader(...))` 那行删掉，
// 这条会红（第二次读到的是空 body）。
func TestLoginUsernamePeek_RestoresBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const body = `{"username":"  alice  ","password":"secret"}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/login", strings.NewReader(body))

	if got := loginUsernamePeek(c); got != "alice" {
		t.Fatalf("应取出并 trim 用户名，实际 %q", got)
	}
	rest, err := io.ReadAll(c.Request.Body)
	if err != nil {
		t.Fatalf("放回的 body 必须可读：%v", err)
	}
	if string(rest) != body {
		t.Fatalf("body 必须原样放回（handler 还要读）：实际 %q", rest)
	}
}

// TestLoginUsernamePeek_DegradesToEmptyKey 守住「取不到用户名时退化成只有 IP」
// 的每一条分支，而且**每一条都不能把 body 弄坏**。
//
// 取不到一律返回空串而不是报错：宁可少一个维度，也不能让登录接口凭白 400。
func TestLoginUsernamePeek_DegradesToEmptyKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oversize := `{"username":"alice","password":"` + strings.Repeat("x", passwordLoginMaxBodyPeek) + `"}`

	cases := []struct {
		name string
		body string
		// nilBody 模拟完全没有 body 的请求（中间件必须判空，不能 panic）。
		nilBody bool
	}{
		{name: "非 JSON", body: "not json at all"},
		{name: "没有 username 字段", body: `{"password":"p"}`},
		{name: "username 不是字符串", body: `{"username":123}`},
		{name: "body 超过 peek 上限", body: oversize},
		{name: "完全没有 body", nilBody: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/login", strings.NewReader(tc.body))
			if tc.nilBody {
				c.Request.Body = nil
			}
			if got := loginUsernamePeek(c); got != "" {
				t.Fatalf("应退化成空串，实际 %q", got)
			}
			if tc.nilBody {
				return
			}
			rest, err := io.ReadAll(c.Request.Body)
			if err != nil {
				t.Fatalf("放回的 body 必须可读：%v", err)
			}
			if string(rest) != tc.body {
				t.Fatalf("body 必须原样放回：实际 %d 字节，原文 %d 字节", len(rest), len(tc.body))
			}
		})
	}
}

// TestRouter_PasswordLoginSurvivesDingTalkExhaustion 守住**装配**这一层：
// 把钉钉 config 的**全局**配额彻底打满之后，密码登录必须照常放行。
//
// TestPasswordLoginLimiter_IsIndependent 验的是两只限流器的数据结构互不相干，
// 但它从不经过 passwordLoginRateLimit() 工厂、更不经过路由——
// 「写好了却挂错/共用同一只」这类装配错误它一条都抓不到。
// 这条走真实 NewRouter，从路由表上钉住两件事：
//   - 钉钉 config 的全局配额真的被用尽了（否则「仍放行」是空转）；
//   - 此刻密码登录仍然不是 429。
//
// **这条抓不到「/login 上挂错限流器」**：路由注册时每调一次工厂都新建一只实例，
// config 那只是它自己的，打满它碰不到 /login 上的那只。真正守住「挂的是密码登录
// 那一只」的是 TestPasswordLoginRateLimit_SameIPDifferentUsernamesDoNotStarve——
// 三只限流器里只有密码登录用「IP + 用户名」复合键，挂了别的那只 bob 会被连累。
// 本条守的是另一件事：两条入口的限流状态互不影响。
func TestRouter_PasswordLoginSurvivesDingTalkExhaustion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer: issuer,
		AuthHandler: &AuthHandler{
			Users:  &failingLookup{err: errors.New("no such user")},
			Issuer: issuer,
		},
		DingTalkAuth: &DingTalkAuthHandler{
			Settings: fakeDTSettings{cfg: model.DingTalkLoginSettings{}},
			States:   &fakeDTStates{},
			Accounts: &fakeDTAccounts{},
			Issuer:   issuer,
		},
	})

	// 每个请求换一个来源 IP：只按 perIP 根本打不满全局配额，
	// 而这条用例要验的正是「全局被打满」之后的状态。
	getConfig := func(ip string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dingtalk/config", nil)
		req.RemoteAddr = ip
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	for i := 0; i < dingtalkConfigGlobalLimit; i++ {
		if w := getConfig(fmt.Sprintf("10.2.0.%d:1234", i)); w.Code == http.StatusTooManyRequests {
			t.Fatalf("钉钉 config 第 %d 次不该被限流（全局配额 %d）：%s",
				i+1, dingtalkConfigGlobalLimit, w.Body.String())
		}
	}
	if w := getConfig("10.3.0.1:1234"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("钉钉 config 全局配额此刻必须已用尽，否则本用例是空转：实际 %d", w.Code)
	}

	if w := postDingTalkJSON(t, r, "/api/v1/login",
		map[string]string{"username": "u", "password": "p"}); w.Code == http.StatusTooManyRequests {
		t.Fatalf("钉钉接口被打满不该连累密码登录：%s", w.Body.String())
	}
}

// countingBody 记录自己被读过多少次、读了多少字节。
//
// 用来验证「全局配额用尽时，限流中间件连 body 都不碰」——
// 没有这条，慢速连接（发完头之后 1 字节/分钟滴 body）能把任意多个 goroutine
// 钉在限流中间件里，而配额一个都没消耗。
type countingBody struct {
	r      *strings.Reader
	reads  int
	nbytes int
}

func (b *countingBody) Read(p []byte) (int, error) {
	b.reads++
	n, err := b.r.Read(p)
	b.nbytes += n
	return n, err
}

func (b *countingBody) Close() error { return nil }

// TestPasswordLoginRateLimit_GlobalExhaustedSkipsBodyRead 守住「全局配额用尽时
// 直接 429，连请求体都不读」。
//
// 密码登录的桶键要读 body（取用户名），而读 body 是这条链上唯一会被慢速连接
// 卡住的一步。cmd/server 的 http.Server 只设了 ReadHeaderTimeout、没有 ReadTimeout，
// 所以一个「发完头之后按 1 字节/分钟滴 body」的连接能把一个 goroutine 无限期
// 钉在 io.ReadAll 里——而且它**不消耗任何配额**，perIP 与全局都拦不住它。
// 全局预检（globalExhausted）必须在 keyOf 之前跑。
//
// 变异哨兵：把 rateLimitWithKey 里那段 `if exhausted, wait := l.globalExhausted()`
// 删掉，这条会红（reads != 0）。
func TestPasswordLoginRateLimit_GlobalExhaustedSkipsBodyRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := newPasswordLoginLimiter()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	l.now = func() time.Time { return now }

	// 把全局配额直接打满（绕过 allow 是刻意的：要验的是「用尽之后」的行为）。
	l.mu.Lock()
	l.global = dingtalkConfigBucket{start: now, n: dingtalkPasswordGlobalLimit, last: now}
	l.mu.Unlock()

	r := gin.New()
	r.POST("/login", rateLimitWithKey(l, func(c *gin.Context) string {
		return c.ClientIP() + "|" + loginUsernamePeek(c)
	}), func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	body := &countingBody{r: strings.NewReader(`{"username":"u","password":"p"}`)}
	req := httptest.NewRequest(http.MethodPost, "/login", body)
	req.ContentLength = int64(body.r.Len())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("全局配额用尽必须 429，实际 %d", w.Code)
	}
	if body.reads != 0 {
		t.Fatalf("被全局配额挡下的请求不该读请求体：读了 %d 次共 %d 字节", body.reads, body.nbytes)
	}
}

// TestLoginUsernamePeek_UnknownLengthIsNotRead 守住「长度未知（chunked）或超限的
// 请求体连读都不读」。
//
// chunked 传输没有 Content-Length：攻击者可以声明一个很小的长度再慢慢滴，
// 而没有这个判断的话它会落到 io.ReadAll 上（读超时是第二道，不是第一道）。
//
// **这条用例带包级副作用，必须自己收干净**：早退路径现在会设读 deadline，
// 而 `httptest.ResponseRecorder` 没有 `Unwrap()`，于是 `SetReadDeadline` 返回
// ErrNotSupported → 触发 `warnReadDeadlineUnsupported`，它会写包级
// `readDeadlineWarnAt` 并打一条默认日志。两样都会污染别的用例，
// 所以这里显式复位时间戳、并注入一个空 logf 把告警吞掉。
func TestLoginUsernamePeek_UnknownLengthIsNotRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	readDeadlineWarnAt.Store(0)
	t.Cleanup(func() { readDeadlineWarnAt.Store(0) })
	sink := func(string, ...any) {}
	prevLogf := readDeadlineLogf.Load()
	readDeadlineLogf.Store(&sink)
	t.Cleanup(func() { readDeadlineLogf.Store(prevLogf) })
	for _, tc := range []struct {
		name   string
		length int64
	}{
		{name: "chunked（长度未知）", length: -1},
		{name: "声明长度超过 peek 上限", length: passwordLoginMaxBodyPeek + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{r: strings.NewReader(`{"username":"alice","password":"p"}`)}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/login", body)
			c.Request.ContentLength = tc.length

			if got := loginUsernamePeek(c); got != "" {
				t.Fatalf("应退化成空串，实际 %q", got)
			}
			if body.reads != 0 {
				t.Fatalf("长度未知或超限时不该读请求体：读了 %d 次", body.reads)
			}
		})
	}
}

// TestLoginUsernamePeek_TruncatesLongUsername 守住桶键里的用户名被截到固定长度。
//
// 用户名取自未鉴权的请求体，可以长达 4 KiB；直接当 map key 会让 perIP 表
// （硬上限 4096 条）最坏驻留从 ~60 KiB 涨到 ~16 MiB，扫表与淘汰的代价同比放大。
//
// 断言写成「前 64 字节相同的两个超长用户名共用一个桶」——这是截断的直接后果，
// 也只有截断才会产生。
//
// 变异哨兵：把 `if len(name) > passwordLoginMaxUsernameLen` 那段删掉，这条会红
// （第二个用户名会落到另一个桶、被放行）。
func TestLoginUsernamePeek_TruncatesLongUsername(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prefix := strings.Repeat("a", passwordLoginMaxUsernameLen)

	l := newPasswordLoginLimiter()
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.Local)
	l.now = func() time.Time { return now }
	r := gin.New()
	r.POST("/login", rateLimitWithKey(l, func(c *gin.Context) string {
		return c.ClientIP() + "|" + loginUsernamePeek(c)
	}), func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	post := func(username string) int {
		raw := `{"username":"` + username + `","password":"p"}`
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(raw))
		req.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	// 把「前缀 + 1」的桶打满。
	for i := 0; i < dingtalkPasswordPerIPLimit; i++ {
		if code := post(prefix + "1"); code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次不该被限流：%d", i+1, code)
		}
	}
	if code := post(prefix + "1"); code != http.StatusTooManyRequests {
		t.Fatalf("超出配额必须 429，实际 %d", code)
	}
	// 前缀相同的另一个超长用户名必须落在**同一个桶**里：只有截断才会这样。
	if code := post(prefix + "2"); code != http.StatusTooManyRequests {
		t.Fatalf("截断后前 %d 字节相同的用户名必须共用一个桶，实际 %d", passwordLoginMaxUsernameLen, code)
	}
	// 正常长度的用户名不受影响。
	if code := post("alice"); code == http.StatusTooManyRequests {
		t.Fatal("短用户名不该被超长用户名连累")
	}
}

// TestPasswordLoginRateLimit_PeekTimesOutOnSlowBody 钉住第三层：读超时。
//
// 前两层（全局预检 / Content-Length 预判）只在「不读 body」时生效；长度已知、
// 配额充足的请求仍然会进 io.ReadAll，而那正是慢速连接唯一能钉住 goroutine 的地方。
// 这条用 httptest.NewServer 起一个**真实 conn**，发完头之后只滴 1 字节就不再写，
// 断言中间件必须在 passwordLoginPeekTimeout + 5 秒内放行到 handler。
//
// 为什么必须用真实服务器：httptest.ResponseRecorder 没有 Unwrap()，
// SetReadDeadline 在它上面恒返回 ErrNotSupported，测出来的只能是「这层不生效」。
//
// 为什么**不能断言客户端拿到响应**（实测踩过）：读超时命中之后，connReader 取消了
// 请求的 context，但服务端并不会因此主动断开连接，客户端的 Do 会一直阻塞在
// 「Body 长度不足 ContentLength」上，直到写端关闭。所以判据只能是
// **服务端那个 goroutine 从 io.ReadAll 里被放出来了**——这恰好就是安全属性本身。
//
// **必须同时有下界断言**：只判「handler 被调用」的话，一旦某次改动让这条请求
// 绕开了读 body（Content-Length 预判收紧 / keyOf 改成不读 body / 全局预检改动），
// 用例会立刻变绿，而它声称守的第三层已经没人守了——正是本批要消灭的
// 「静默失效」，只是换了个方向。
//
// 下界为什么安全：`start` 取在**发请求之前**，而服务端是在它自己的
// `SetReadDeadline` 那一刻（T_d）才开始算 2 秒，T_d 必然 >= start，
// 所以 elapsed >= passwordLoginPeekTimeout 恒成立。
//
// 上界余量给到 5 秒：T_d 可能晚于 start 几百毫秒（请求头还没读完），
// 慢 CI 上留 3 秒有误红风险。
//
// 变异哨兵：把 loginUsernamePeek 里 SetReadDeadline 那段删掉，这条会超时变红
// （peek 永远卡在 io.ReadAll，handler 永远不会被调用）。
func TestPasswordLoginRateLimit_PeekTimesOutOnSlowBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reached := make(chan struct{}, 1)
	bodyRead := make(chan error, 1)
	r := gin.New()
	r.POST("/login", passwordLoginRateLimit(), func(c *gin.Context) {
		// 走到这里 = 中间件已经从 peek 的 io.ReadAll 里出来了。
		reached <- struct{}{}
		// **handler 必须真读一次 body**：只把中间件放出来是不够的——
		// net/http 的 body 读错误不是粘性的，peek 清零 deadline 之后 handler
		// 会重新阻塞在同一个慢速连接上，goroutine 只是从中间件挪到了 handler。
		_, rerr := io.ReadAll(c.Request.Body)
		bodyRead <- rerr
		c.String(http.StatusOK, "ok")
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	pr, pw := io.Pipe()
	// 先关写端再关服务器：客户端的 Do 会一直阻塞到写端关闭，
	// t.Fatal 提前返回时靠它收尾，srv.Close() 才不会卡在未完成的请求上。
	defer pw.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/login", pr)
	if err != nil {
		t.Fatalf("构造请求: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// 长度已知且在 peek 上限内：前两层都不会挡它，一定会进 io.ReadAll。
	req.ContentLength = 64

	// **起表必须在发请求之前**：transport 对 io.Pipe 这种非内存 body 会在写 body
	// 之前先把请求头 flush 上网络（transfer.go 的 FlushHeaders），服务端只凭头就能
	// 进 gin 中间件并调 SetReadDeadline——与客户端 writeLoop 从 pipe 取字节是并行的。
	// 起在 pw.Write 之后是竞态，T0 早于 T1 时 elapsed < 2s 会误红。
	start := time.Now()
	go func() {
		resp, derr := srv.Client().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		_ = derr
	}()

	// 只滴一个字节就停手：服务端会一直等剩下的 63 字节。
	if _, err := pw.Write([]byte("{")); err != nil {
		t.Fatalf("写入首字节: %v", err)
	}

	select {
	case <-reached:
		// 下界：请求绕开读 body（Content-Length 预判收紧 / keyOf 改成不读 body）
		// 时 handler 会毫秒级被放行，这条立刻变红。
		if elapsed := time.Since(start); elapsed < passwordLoginPeekTimeout {
			t.Fatalf("handler 在 %v 就被放行（< %v）：请求根本没走到读超时路径，这条哨兵已空转",
				elapsed, passwordLoginPeekTimeout)
		}
	case <-time.After(passwordLoginPeekTimeout + 5*time.Second):
		t.Fatal("慢速 body 必须被读超时赶走：中间件在 peek 超时 + 5 秒内仍未放行到 handler")
	}

	// **handler 读 body 必须立刻失败**：超时命中后 deadline 必须仍然生效。
	// 变异哨兵：把 `if deadlineSet && err == nil` 那段清零改成无条件清零，这条会红
	// （handler 会重新阻塞在同一个慢速连接上）。
	select {
	case rerr := <-bodyRead:
		if rerr == nil {
			t.Fatal("handler 读 body 应当立刻失败（deadline 已过期），实际读成功了")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler 读 body 再次被慢速连接钉住：读超时命中后必须保留已过期的 deadline")
	}
}

// TestPasswordLoginRateLimit_WarnsWhenReadDeadlineUnsupported 钉住
// 「读超时这一层失效时必须留痕」。
//
// 这一层是**静默**失效的：中间件链里只要多包一层没有实现 Unwrap() 的 writer
// （metrics / access-log / 压缩），SetReadDeadline 就恒返回 ErrNotSupported，
// 2 秒上限整层消失，而编译与全部测试照样通过。没有这条断言，
// 把 loginUsernamePeek 里的 warnReadDeadlineUnsupported(err) 那一行删掉，
// 不会有任何测试变红——告警本身就是这一层唯一的失效信号。
//
// 用 httptest.ResponseRecorder：它没有 Unwrap()，正好就是「这层失效」的现场。
//
// 变异哨兵：删掉 warnReadDeadlineUnsupported(err) 那一行，这条会红。
func TestPasswordLoginRateLimit_WarnsWhenReadDeadlineUnsupported(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 限频是包级状态，测试之间必须显式复位，否则跑在别的用例后面就被静默跳过。
	readDeadlineWarnAt.Store(0)
	t.Cleanup(func() { readDeadlineWarnAt.Store(0) })

	// 注入 logf 而不是改进程级标准 logger（同包 warnUntrustedForwardedFor 的先例）：
	// 后者会顺带把上一条用例泄漏的 httptest goroutine 的日志也收进 buf，
	// 只会让断言更容易通过，不会更严。
	var buf bytes.Buffer
	capture := func(format string, args ...any) {
		fmt.Fprintf(&buf, format, args...)
		buf.WriteString("\n")
	}
	prevLogf := readDeadlineLogf.Load()
	readDeadlineLogf.Store(&capture)
	t.Cleanup(func() { readDeadlineLogf.Store(prevLogf) })

	r := gin.New()
	r.POST("/login", passwordLoginRateLimit(), func(c *gin.Context) {
		c.String(http.StatusOK, "ok")
	})
	raw := `{"username":"alice","password":"p"}`
	post := func() int {
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(raw))
		req.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	// 告警不能反过来影响可用性：读超时设不上，登录照样要放行。
	if code := post(); code != http.StatusOK {
		t.Fatalf("请求本身必须放行，实际 %d", code)
	}
	if !strings.Contains(buf.String(), "SetReadDeadline") {
		t.Fatalf("读超时这一层失效时必须留痕，实际日志为 %q", buf.String())
	}

	// **抑制分支**：限频若失效，告警会变成每个登录请求一条（全局配额 240 次/分钟
	// 再乘并发），把日志刷满、反而淹没它要保护的信号。
	before := strings.Count(buf.String(), "SetReadDeadline")
	if code := post(); code != http.StatusOK {
		t.Fatalf("第二次请求同样必须放行，实际 %d", code)
	}
	after := strings.Count(buf.String(), "SetReadDeadline")
	if after != before {
		t.Fatalf("限频必须生效：第二次请求不该再告警（%d → %d 行）", before, after)
	}
}

// TestReadDeadlineWarnIntervalIsDistinct 钉住两条告警的间隔**取值不同**。
//
// 两条告警共用 warnIntervalElapsed，间隔由调用方传。两个常量同值时，调用点传错
// （把反代那条的间隔传给读超时告警，或反之）不会改变任何可观测行为，
// 「间隔是参数」这条约束就完全没有测试钉得住——TestWarnIntervalElapsed 里那两条
// 「同一对 (prev, now) 在不同间隔下结论相反」用的都是字面量，钉不住调用点。
//
// 变异哨兵：把 readDeadlineWarnInterval 改回 10 * time.Minute，这条会红。
func TestReadDeadlineWarnIntervalIsDistinct(t *testing.T) {
	if readDeadlineWarnInterval == untrustedForwardedForWarnInterval {
		t.Fatalf("两条告警的间隔必须取不同值，否则调用点传错参数查不出来（都是 %v）",
			readDeadlineWarnInterval)
	}
}

// TestWarnReadDeadlineUnsupported_UsesItsOwnInterval 钉住调用点真的传了
// **自己那条**间隔，而不是另一条告警的。
//
// 有了上一条（两个常量不同值）之后这条才成立：把 readDeadlineWarnAt 拨到
// 「6 分钟前」，在 5 分钟间隔下必须告警、在 10 分钟间隔下必须被压制。
// 所以调用点若改成传 untrustedForwardedForWarnInterval，这条立刻变红。
//
// 变异哨兵：把 warnReadDeadlineUnsupported 里的 readDeadlineWarnInterval
// 换成 untrustedForwardedForWarnInterval，这条会红。
func TestWarnReadDeadlineUnsupported_UsesItsOwnInterval(t *testing.T) {
	readDeadlineWarnAt.Store(0)
	t.Cleanup(func() { readDeadlineWarnAt.Store(0) })

	var buf bytes.Buffer
	capture := func(format string, args ...any) {
		fmt.Fprintf(&buf, format, args...)
		buf.WriteString("\n")
	}
	prevLogf := readDeadlineLogf.Load()
	readDeadlineLogf.Store(&capture)
	t.Cleanup(func() { readDeadlineLogf.Store(prevLogf) })

	// 6 分钟前：readDeadlineWarnInterval（5 分钟）已过，另一条的 10 分钟未过。
	readDeadlineWarnAt.Store(time.Now().Add(-6 * time.Minute).UnixNano())
	warnReadDeadlineUnsupported(errors.New("boom"))
	if !strings.Contains(buf.String(), "SetReadDeadline") {
		t.Fatalf("6 分钟前告警过、间隔是 %v：必须再告警一次，实际日志为 %q",
			readDeadlineWarnInterval, buf.String())
	}

	// 4 分钟前：两条间隔都没过，必须压制。
	before := strings.Count(buf.String(), "SetReadDeadline")
	readDeadlineWarnAt.Store(time.Now().Add(-4 * time.Minute).UnixNano())
	warnReadDeadlineUnsupported(errors.New("boom"))
	after := strings.Count(buf.String(), "SetReadDeadline")
	if after != before {
		t.Fatalf("4 分钟前刚告警过、间隔是 %v：必须压制（%d → %d 行）",
			readDeadlineWarnInterval, before, after)
	}
}

// TestPasswordLoginRateLimit_ChunkedBodyReadIsBounded 钉住第四层：
// **早退路径（长度未知 / 超限）上 handler 的那次读也必须有上限**。
//
// 中间件在 ContentLength < 0 或 > passwordLoginMaxBodyPeek 时一个字节都不读。
// 早退之前如果一个 deadline 都不设，goroutine 只是从限流中间件挪到了 handler：
// cmd/server 的 http.Server 只设了 ReadHeaderTimeout、没有 ReadTimeout，而
// net/http 的 readRequest 在读完请求头之后会
// `c.rwc.SetReadDeadline(wholeReqDeadline)`——ReadTimeout 为 0 时它是零值，
// 也就是**把读 deadline 清掉**。于是 handler 的 io.ReadAll 会无期限等一个慢速 body。
//
// 判据仍然是「服务端 goroutine 从读里被放出来」，而不是「客户端拿到响应」：
// 读超时命中后服务端并不主动断开连接，客户端的 Do 会一直阻塞在
// 「chunked body 没收到结束块」上（与 PeekTimesOutOnSlowBody 同一个坑）。
//
// **必须同时有下界断言**：只判「handler 读返回了」的话，一旦某次改动让这条请求
// 绕开了读 body（handler 改成不读 / 早退路径改成直接 400），用例会立刻变绿，
// 而它声称守的第四层已经没人守了。start 取在发请求之前，服务端在 T_d >= start
// 才开始算 passwordLoginBodyReadTimeout，所以下界恒成立。
//
// 变异哨兵：把早退路径上的 SetReadDeadline 那一段删掉，这条会超时变红
// （handler 的读永远不返回）。
func TestPasswordLoginRateLimit_ChunkedBodyReadIsBounded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	bodyRead := make(chan error, 1)
	r := gin.New()
	r.POST("/login", passwordLoginRateLimit(), func(c *gin.Context) {
		_, rerr := io.ReadAll(c.Request.Body)
		bodyRead <- rerr
		c.String(http.StatusOK, "ok")
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	pr, pw := io.Pipe()
	// 先关写端再关服务器：客户端的 Do 会一直阻塞到写端关闭，
	// t.Fatal 提前返回时靠它收尾，srv.Close() 才不会卡在未完成的请求上。
	defer pw.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/login", pr)
	if err != nil {
		t.Fatalf("构造请求: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// **长度未知**：中间件走早退路径，一个字节都不读，也就没有 peek 那一层兜底。
	req.ContentLength = -1

	start := time.Now()
	go func() {
		resp, derr := srv.Client().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		_ = derr
	}()

	// 只滴一个字节就停手：chunked 没有长度声明，服务端会一直等结束块。
	if _, err := pw.Write([]byte("{")); err != nil {
		t.Fatalf("写入首字节: %v", err)
	}

	select {
	case rerr := <-bodyRead:
		if rerr == nil {
			t.Fatal("handler 读 chunked body 应当因读超时失败，实际读成功了")
		}
		if elapsed := time.Since(start); elapsed < passwordLoginBodyReadTimeout {
			t.Fatalf("handler 在 %v 就读完了（< %v）：请求根本没走到读超时路径，这条哨兵已空转",
				elapsed, passwordLoginBodyReadTimeout)
		}
	case <-time.After(passwordLoginBodyReadTimeout + 5*time.Second):
		t.Fatal("chunked 慢速 body 必须被读超时赶走：早退路径上必须给 handler 的读留上限")
	}
}

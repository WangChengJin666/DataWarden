package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// 公开无鉴权接口的限流参数。
//
// /auth/dingtalk/config：每次成功调用都往库里写一条一次性 OAuth state。
// 不限流等于把「无限往表里插行」的能力交给任何人：过期 state 的存活时间是
// 5 分钟，一个脚本就能让这张表长期挂着几十万行。
//
// /auth/dingtalk/login：每个请求至少打两次库（读配置 + 消费 state 的 DELETE）。
// state 是 32 字节随机、猜不中，所以没有越权风险，但攻击者可以零成本地把任意 QPS
// 直接打到数据库上——同模块里 config 已经因为「公开 + 会写库」被限流，
// login 同样是「公开 + 会打库」，不能漏掉。
//
// /login（密码登录）：同样是公开无鉴权，而且每个请求都要跑一次 bcrypt，
// 比上面两条更贵。它是本项目最经典的暴力破解入口，不能只靠「密码够长」。
//
// 两道配额缺一不可：
//   - perIP：挡住「一个人开脚本刷」。
//   - 全局：挡住「换来源 IP 轮换」——只做 perIP 的话，攻击者每个请求换一个
//     来源就完全绕开（X-Forwarded-For 伪造已被 SetTrustedProxies 堵住，
//     但真实的多机 / NAT 出口仍然存在）。
//
// 数值刻意宽松：登录页正常只会调一次 config；login 一次扫码只调一次，
// 失败重扫两三次也够用；密码输错几次也很正常。
const (
	dingtalkConfigPerIPLimit  = 10
	dingtalkConfigGlobalLimit = 120
	dingtalkConfigWindow      = time.Minute
	// dingtalkLoginPerIPLimit 比 config 宽：一次扫码会先调 config 再调 login，
	// 而「扫码失败 → 重扫」是正常路径，不能被 config 的额度顺带卡死。
	dingtalkLoginPerIPLimit  = 20
	dingtalkLoginGlobalLimit = 240
	dingtalkLoginWindow      = time.Minute
	// 密码登录每请求一次 bcrypt（~100ms 量级）：单个「来源 IP + 用户名」10 次/分钟
	// 足够一个人认真重试，全局 240 次/分钟把「全组织同时撞库」的 CPU 开销封在每秒 4 次。
	//
	// **密码登录的桶是「来源 IP + 用户名」而不是只有 IP**（见 passwordLoginRateLimit）：
	// 只按 IP 分桶时，公司出口 NAT 后面的所有人共用 10 次/分钟——上午 9 点 11 个人
	// 登录就有 1 个被 429；同出口的任何人发 10 个假登录请求，就能让该 IP 上一整分钟
	// 谁都登不进。更要紧的是 TRUSTED_PROXIES 配错时 ClientIP 会退化成反代 IP，
	// 纯 IP 分桶等于「全组织共用一个 10 次/分钟的桶」，而那正是本项目最常见的故障形态。
	dingtalkPasswordPerIPLimit  = 10
	dingtalkPasswordGlobalLimit = 240
	dingtalkPasswordWindow      = time.Minute
	// /mcp：公开无鉴权、每个请求都要查一次元数据库（令牌有效时还会 UPDATE
	// last_used_at），与钉钉那两条同类。额度刻意比登录宽得多——MCP 客户端
	// （AI 代理）一次任务会连发好几条 JSON-RPC，60 次/分钟会被正常用法打满。
	mcpPerIPLimit  = 120
	mcpGlobalLimit = 600
	mcpWindow      = time.Minute
	// dingtalkConfigMaxKeys 给 perIP 表一个硬上限：来源 IP 可以有很多个，
	// 没有上限时这张表本身就成了内存泄漏。
	dingtalkConfigMaxKeys = 4096
)

type dingtalkConfigBucket struct {
	start time.Time
	n     int
	// last 是这个来源**最后一次请求**的时刻，淘汰时按它取最久未用的那条。
	//
	// 不能用 start 代替：start 是窗口起点，一个「窗口开得早、但一直有人在用」的
	// 正常来源会被当成最该淘汰的，而真正该淘汰的是那些占着位置不再来的来源。
	last time.Time
}

func (b *dingtalkConfigBucket) allow(now time.Time, limit int, window time.Duration) bool {
	// 无论放不放行都记一次 last：被拒的请求同样是「刚用过」，不该优先被淘汰。
	b.last = now
	if b.expired(now, window) {
		b.start, b.n = now, 0
	}
	if b.n >= limit {
		return false
	}
	b.n++
	return true
}

// exhausted 只回答「此刻这个桶还能不能放行」，**不计数、不改状态**。
//
// 全局配额靠它在最前面做 O(1) 短路：一旦全局已经用尽，后面的扫表 / 淘汰 /
// 入表一律不做——否则攻击者轮换来源 IP 时，每个**被拒**的请求仍然要先付一次
// O(4096) 的 map 迭代与一次 map 写入，而且全在互斥锁里。
func (b *dingtalkConfigBucket) exhausted(now time.Time, limit int, window time.Duration) bool {
	if b.expired(now, window) {
		return false
	}
	return b.n >= limit
}

// expired 判断这个桶的窗口是否已经作废。
//
// **必须显式处理挂钟回拨**：`now.Sub(b.start) >= window` 在 now 早于 start 时
// （NTP 校时、虚拟机快照恢复）得到的是**负数**，永远不成立——这个桶就再也不会
// 过期，一个已经被限流的人会被永久封死，而时间其实在正常往前走。
func (b *dingtalkConfigBucket) expired(now time.Time, window time.Duration) bool {
	return b.start.IsZero() || now.Before(b.start) || now.Sub(b.start) >= window
}

// retryAfter 是「还要等多久这个桶才会重新放行」。
func (b *dingtalkConfigBucket) retryAfter(now time.Time, window time.Duration) time.Duration {
	d := window - now.Sub(b.start)
	if d <= 0 {
		return time.Second
	}
	return d
}

type dingtalkConfigLimiter struct {
	mu     sync.Mutex
	perIP  map[string]*dingtalkConfigBucket
	global dingtalkConfigBucket
	// now 可注入，便于测试固定时间。
	now func() time.Time

	perIPLimit  int
	globalLimit int
	window      time.Duration
	maxKeys     int
}

func newDingTalkLimiter(perIP, global int, window time.Duration, maxKeys int) *dingtalkConfigLimiter {
	return &dingtalkConfigLimiter{
		perIP:       map[string]*dingtalkConfigBucket{},
		now:         time.Now,
		perIPLimit:  perIP,
		globalLimit: global,
		window:      window,
		maxKeys:     maxKeys,
	}
}

func newDingTalkConfigLimiter() *dingtalkConfigLimiter {
	return newDingTalkLimiter(dingtalkConfigPerIPLimit, dingtalkConfigGlobalLimit,
		dingtalkConfigWindow, dingtalkConfigMaxKeys)
}

func newDingTalkLoginLimiter() *dingtalkConfigLimiter {
	return newDingTalkLimiter(dingtalkLoginPerIPLimit, dingtalkLoginGlobalLimit,
		dingtalkLoginWindow, dingtalkConfigMaxKeys)
}

func newPasswordLoginLimiter() *dingtalkConfigLimiter {
	return newDingTalkLimiter(dingtalkPasswordPerIPLimit, dingtalkPasswordGlobalLimit,
		dingtalkPasswordWindow, dingtalkConfigMaxKeys)
}

func newMCPLimiter() *dingtalkConfigLimiter {
	return newDingTalkLimiter(mcpPerIPLimit, mcpGlobalLimit, mcpWindow, dingtalkConfigMaxKeys)
}

// allow 判断这次请求放不放行；被拒时同时给出还要等多久。
func (l *dingtalkConfigLimiter) allow(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	// **全局配额先做 O(1) 短路**，而且必须排在所有 map 操作之前。
	//
	// 全局配额是唯一挡得住「轮换来源 IP」的东西，而它一旦用尽，后面每一刀
	// （扫表 / 淘汰 / 入表）都没有意义：那些请求反正都会被拒。若仍然先付一遍
	// O(4096) 再被全局挡下，攻击者只需不停换来源 IP，就能让**每个被拒的请求**
	// 都走最贵的那条路径——限流器「廉价地拒绝」这件事就失效了。
	//
	// 短路只判不计数（见 bucket.exhausted）；真正计数在下面 perIP 通过之后。
	if l.global.exhausted(now, l.globalLimit, l.window) {
		return false, l.global.retryAfter(now, l.window)
	}

	b, ok := l.perIP[ip]
	if !ok {
		// **扫表只发生在「新增来源」这条路径上**。
		//
		// 每次请求都先扫一遍全表（最多 4096 条）意味着：已经被限流的来源，
		// 它后续每个请求仍然要先付一次 O(n) 的 map 迭代，而且是在全局互斥锁里。
		// 限流器的职责是「廉价地拒绝」，那样写等于让拒绝路径比放行路径更贵，
		// 给公开端点加了一个单 IP 就能无限放大的 CPU 放大器。
		// 新增来源的频率被全局配额封顶（每分钟至多 globalLimit 次），
		// 所以扫表的代价天然有界。
		l.sweepExpired(now)
		if len(l.perIP) >= l.maxKeys {
			// 表满时**淘汰最久没用的一条**，而不是直接拒绝新来源。
			//
			// 「塞新 key 的能力」和「正常用户第一次出现」在代码里是同一个分支：
			// 直接拒绝的代价由后者承担——攻击者把表占满之后，全公司第一次打开
			// 登录页的人都会被 429，而且只要他持续补位就能一直维持。
			// 淘汰不会带来无界写入：state 的写入总量仍由全局配额封顶。
			l.evictLeastRecentlyUsed()
		}
		b = &dingtalkConfigBucket{}
		l.perIP[ip] = b
	}
	if !b.allow(now, l.perIPLimit, l.window) {
		return false, b.retryAfter(now, l.window)
	}
	// 全局配额在这里计数。短路已经判过它没用尽，而本函数全程持锁、全局状态不会变，
	// 所以这一行实际上恒为真；保留它是为了让「计数只发生一次、且只在放行路径上」
	// 这件事留在代码里，而不是散成一个没人敢动的隐含前提。
	if !l.global.allow(now, l.globalLimit, l.window) {
		return false, l.global.retryAfter(now, l.window)
	}
	return true, 0
}

// sweepExpired 清掉窗口已经作废的条目。只在新增来源时调用（见 allow 的注释）。
func (l *dingtalkConfigLimiter) sweepExpired(now time.Time) {
	for k, b := range l.perIP {
		if b.expired(now, l.window) {
			delete(l.perIP, k)
		}
	}
}

// evictLeastRecentlyUsed 淘汰**最久没有请求过**的一条，给新来源腾位置。
//
// 判据是 bucket.last（最后一次请求的时刻），不是窗口起点 start：
// 按 start 淘汰会把「窗口开得早、但一直有人在用」的正常来源先赶走，
// 留下真正占着位置不再来的那些。
//
// 哨兵用 found 而不是 `key == ""`：gin 的 ClientIP() 在 RemoteIP 解析失败时会返回
// 空串，空串本身就是一个合法的 map key；拿空串当「没找到」的标志，
// 会让这个 key 永远淘汰不掉，表长突破上限。
func (l *dingtalkConfigLimiter) evictLeastRecentlyUsed() {
	var victimKey string
	var victimAt time.Time
	found := false
	for k, b := range l.perIP {
		at := b.last
		if at.IsZero() {
			// 测试里手工塞的桶可能没写 last；退回到窗口起点。
			at = b.start
		}
		if !found || at.Before(victimAt) {
			victimKey, victimAt, found = k, at, true
		}
	}
	if found {
		delete(l.perIP, victimKey)
	}
}

// globalExhausted 只回答「此刻全局配额还能不能放行」，**不计数、不改状态、不扫表**。
//
// rateLimitWithKey 用它在「可能要读请求体」之前先做一次 O(1) 预检：密码登录的桶键
// 要读 body（见 loginUsernamePeek），而读 body 是这条链上唯一会被**慢速连接**卡住
// 的一步。全局配额用尽时直接 429、连 body 都不碰——
// 否则「廉价地拒绝」这条不变量对 /login 就不成立了：
// 攻击者开 N 条连接、发完头之后按 1 字节/分钟滴 body，每条都卡在限流中间件的
// io.ReadAll 里，而配额一个都没消耗，也不会 429（cmd/server 的 http.Server 只设了
// ReadHeaderTimeout，没有 ReadTimeout）。
//
// 预检与 allow 之间有 TOCTOU（并发的另一个请求可能刚好把全局用尽），但 allow 内部
// 会再判一次，所以它只影响「少拒绝一次」，不影响正确性。
func (l *dingtalkConfigLimiter) globalExhausted() (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if !l.global.exhausted(now, l.globalLimit, l.window) {
		return false, 0
	}
	return true, l.global.retryAfter(now, l.window)
}

// abortRateLimited 回 429，并带上**剩余**窗口的 Retry-After 而不是恒定 60 秒：
// 窗口刚开始就被限流的人其实只需再等几秒，恒定 60 会让前端与网关白白多等一轮。
func abortRateLimited(c *gin.Context, wait time.Duration) {
	secs := int(wait / time.Second)
	if secs < 1 {
		secs = 1
	}
	c.Header("Retry-After", strconv.Itoa(secs))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
		"error": "请求过于频繁，请稍后再试",
	})
}

// rateLimitWithKey 把一个限流器包成中间件，keyOf 决定这次请求落在哪个桶里。
func rateLimitWithKey(l *dingtalkConfigLimiter, keyOf func(*gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// **全局预检排在 keyOf 之前**：keyOf 可能要读请求体（密码登录取用户名），
		// 而读 body 是这条链上唯一会被慢速连接钉住的一步。全局配额用尽时直接 429，
		// 连 body 都不碰。
		if exhausted, wait := l.globalExhausted(); exhausted {
			abortRateLimited(c, wait)
			return
		}
		ok, wait := l.allow(keyOf(c))
		if !ok {
			abortRateLimited(c, wait)
			return
		}
		c.Next()
	}
}

// dingtalkRateLimit 按来源 IP 分桶。
func dingtalkRateLimit(l *dingtalkConfigLimiter) gin.HandlerFunc {
	return rateLimitWithKey(l, func(c *gin.Context) string { return c.ClientIP() })
}

// dingtalkConfigRateLimit 返回挂在公开 config 接口上的限流中间件。
//
// 每次装配建一个独立的限流器（进程内单例即可，路由只装配一次）。
func dingtalkConfigRateLimit() gin.HandlerFunc {
	return dingtalkRateLimit(newDingTalkConfigLimiter())
}

// dingtalkLoginRateLimit 返回挂在公开 login 接口上的限流中间件。
//
// **必须是独立的一只**：与 config 共用的话，攻击者刷 config 就能把正常用户的
// 扫码换码一起饿死——而这两条接口的正常调用量根本不在一个量级上。
func dingtalkLoginRateLimit() gin.HandlerFunc {
	return dingtalkRateLimit(newDingTalkLoginLimiter())
}

// passwordLoginMaxBodyPeek 是限流中间件为了取用户名最多读多少字节的请求体。
//
// 登录请求体只有用户名与密码两条，4 KiB 绰绰有余；超过就说明这不是正常请求，
// 不解析它（限流键退化成只有 IP），但读掉的部分必须原样放回去。
const passwordLoginMaxBodyPeek = 4 << 10

// passwordLoginPeekTimeout 是限流中间件为了取用户名最多等多久。
//
// 没有它，一个「发完头之后按 1 字节/分钟滴 body」的连接能把一个 goroutine
// 无限期钉在 io.ReadAll 里——cmd/server 的 http.Server 只设了 ReadHeaderTimeout，
// 没有 ReadTimeout，而限流中间件在 handler 之前，没有任何别的东西会把它赶走。
// 2 秒对「读一个几十字节的登录请求体」绰绰有余。
//
// ⚠ **超时一旦命中，整个请求就废了**：net/http 的 connReader 对**任何**读错误
// （包括 deadline exceeded）都会 cancelCtx()，于是 c.Request.Context() 已经被取消。
//
// 而且 net/http 的 body 读错误**不是粘性的**：`transfer.go` 只在 err == io.EOF 时
// 置 sawEOF，非 EOF 错误之后下一次读会重新落到 `conn.rwc.Read`，而 `connReader`
// 也没有错误记忆位。所以**超时命中后绝不能清零 deadline**——清零之后 handler 的
// 下一次读会重新阻塞在同一个慢速连接上，goroutine 只是从中间件挪到了 handler，
// 「慢速 body 钉不住」这条属性根本不成立（实测踩过，见测试注释）。
// 保留已过期的 deadline 之后，handler 的读会立刻返回 ErrDeadlineExceeded：
// 多数情况在 ShouldBindJSON（auth_handler.go）就回 400「请输入用户名和密码」，
// 只有 raw 恰好已构成完整 JSON 的罕见时序才会带着已取消的 context 查库回 500。
// **无论哪种都拿不到登录结果**——这是有意的 fail-closed。
const passwordLoginPeekTimeout = 2 * time.Second

// passwordLoginBodyReadTimeout 是「限流中间件不读 body、但 handler 仍要读」时
// 给 handler 那次读设的上限。
//
// 早退路径（Content-Length 未知 / 超过 peek 上限）上中间件一个字节都不读。
// 这条路径上如果一个 deadline 都不设，goroutine 只是**从限流中间件挪到了 handler**：
// cmd/server 的 http.Server 只设了 ReadHeaderTimeout、没有 ReadTimeout，而
// net/http 的 readRequest 在读完请求头之后会
// `c.rwc.SetReadDeadline(wholeReqDeadline)`（server.go），ReadTimeout 为 0 时
// wholeReqDeadline 是零值——也就是**把读 deadline 清掉**。
// 于是 handler 的 ShouldBindJSON 会无期限等一个慢速 body，
// 「慢速连接钉不住 goroutine」这条属性在早退路径上根本不成立。
//
// 10 秒比 peek 的 2 秒宽得多：这里不读 body，body 的合法大小也不受 4 KiB 约束。
// **刻意不清零**，理由与 peek 路径相同（body 读错误不是粘性的，清零等于撤销防护）。
// 留着的 deadline 不会污染 keep-alive，三条路径都会覆盖它：
//   - body 读到 EOF 时 `registerOnHitEOF` 起的 startBackgroundRead 会清零
//     （server.go:737）——这是最早兜底的一条；
//   - handler 结束后 conn.serve 的 idle 分支：`idleTimeout()` 返回 0 时走
//     **else** 清零（server.go:2188-2190）；
//   - 读下一个请求之前按 `readHeaderTimeout()`（本项目 = 10s）重设
//     （server.go:2062 / 2201）。
const passwordLoginBodyReadTimeout = 10 * time.Second

// passwordLoginMaxUsernameLen 是桶键里用户名部分的上限。
//
// 用户名取自**未鉴权**的请求体，可以长达 4 KiB，直接当 map key 会让 perIP 表
// （硬上限 4096 条）最坏驻留从 ~60 KiB 涨到 ~16 MiB，sweepExpired 与
// evictLeastRecentlyUsed 的全表迭代代价同比放大。截到 64 字节远超正常长度
// （账号名是 11 位手机号），代价只是「前 64 字节相同的超长用户名共用一个桶」。
const passwordLoginMaxUsernameLen = 64

// readDeadlineWarnInterval 是这条告警的最小间隔。
//
// **刻意与 untrustedForwardedForWarnInterval 取不同值**（5 分钟 vs 10 分钟）：
// 两条告警共用 warnIntervalElapsed 这份判定，间隔由调用方传入。两个常量同值时，
// 调用点传错参数（把反代那条的间隔传进来，或反之）不会改变任何可观测行为，
// 「间隔是参数」这条约束就没有任何测试钉得住。取值不同之后，
// TestReadDeadlineWarnIntervalIsDistinct 与
// TestWarnReadDeadlineUnsupported_UsesItsOwnInterval 才真的能查出传错。
const readDeadlineWarnInterval = 5 * time.Minute

// readDeadlineWarnAt 是上一次为「读超时设置失败」打日志的时刻（UnixNano，
// 与 warnUntrustedForwardedFor 同一口径）。
var readDeadlineWarnAt atomic.Int64

// readDeadlineLogf 可注入，让用例捕获告警而不必改进程级标准 logger
// （同包的 warnUntrustedForwardedFor 走 logf 注入，是同一套先例）。
//
// 用 atomic.Pointer 而不是裸包级 var：告警跑在并发登录的多个 goroutine 上，
// 而用例是在别的 goroutine 之外替换它——裸 var 就是数据竞争，
// `go test -race` 会直接红。nil 表示没人注入过，logReadDeadline 按默认处理。
var readDeadlineLogf atomic.Pointer[func(string, ...any)]

func init() {
	logf := log.Printf
	readDeadlineLogf.Store(&logf)
}

// logReadDeadline 是这条告警的**唯一**出口：调用方一律走它，
// 注入点只有一处，将来换成结构化日志不必改调用点。
func logReadDeadline(format string, args ...any) {
	f := readDeadlineLogf.Load()
	if f == nil || *f == nil {
		log.Printf(format, args...)
		return
	}
	(*f)(format, args...)
}

// warnReadDeadlineUnsupported 在 SetReadDeadline 不可用时打一条限频告警。
//
// **这一层是静默失效的**：http.NewResponseController 要靠 ResponseWriter 逐层
// Unwrap() 才能拿到 *http.response。将来只要在 router.go 的中间件链里插入一个
// 没有实现 Unwrap() 的 writer（metrics / access-log / 压缩），SetReadDeadline 就
// 恒返回 ErrNotSupported，2 秒 peek 与 10 秒 handler 两条读超时整层消失，
// 而编译与全部测试照样通过。所以 err 不能直接忽略：必须留一条日志，让
// 「慢速 body 又能钉住登录链路上的 goroutine」这件事在部署后还看得见。
//
// 限频判定**复用** warnIntervalElapsed（与反代告警同一口径：prev==0 放行、
// 挂钟回拨按「已过间隔」处理），而不是就地重写一遍——那份纯函数已有用例钉住
// 四条分支（prev==0 / 未到 / 正好到 / 回拨）。写入用 CAS 而不是 Load+Store：
// 并发登录时多个 goroutine 会同时通过判定，把告警刷成每个请求一条
// （全局配额 240 次/分钟再乘并发），反而淹没它要保护的信号。
// CAS 失败意味着另一个 goroutine 刚写进去并已告警，不重试是对的。
func warnReadDeadlineUnsupported(err error) {
	now := time.Now().UnixNano()
	prev := readDeadlineWarnAt.Load()
	if !warnIntervalElapsed(prev, now, readDeadlineWarnInterval) {
		return
	}
	if !readDeadlineWarnAt.CompareAndSwap(prev, now) {
		return
	}
	logReadDeadline("password login rate limiter: SetReadDeadline unsupported (%v); "+
		"读超时这一层已失效，慢速 body 可以重新钉住登录链路上的 goroutine", err)
}

// loginUsernamePeek 从请求体里取用户名，读完把 body 原样放回去（handler 还要读）。
//
// 取不到（不是 JSON / 没有 username / body 过大 / 长度未知 / 读失败）一律返回空串：
// 限流键退化成「只有 IP」——宁可少一个维度，也不能把请求体读坏导致登录接口
// 凭白 400，那是用一个限流器换掉了一个接口。
func loginUsernamePeek(c *gin.Context) string {
	if c.Request.Body == nil {
		return ""
	}
	// 读 body（无论 peek 读不读）都可能被慢速连接钉住，所以先把 controller 拿出来。
	//
	// **本层依赖 ResponseWriter 能逐层 Unwrap() 到 *http.response**：
	// 中间件链里只要多包一层没有实现 Unwrap() 的 writer（metrics / access-log /
	// 压缩），SetReadDeadline 就恒返回 ErrNotSupported，读超时整层静默消失，
	// 而编译与全部测试照样通过。所以 err 不能直接忽略，见 warnReadDeadlineUnsupported。
	rc := http.NewResponseController(c.Writer)

	// **长度未知（chunked）或超限时放弃 peek，连读都不读**：
	// 这类请求本来就不是正常登录，为它读 body 只会给慢速连接多一个落点。
	// 代价是限流键退化成纯 IP，正好回到引入复合键之前的 NAT 共享弱点
	// （同出口的所有人共用一个 10 次/分钟的桶）。这条退化只影响正常登录被误伤，
	// 不影响「廉价地拒绝」——长度未知时我们连 body 都不碰。
	//
	// **但必须给 handler 的那次读留一个上限**（见 passwordLoginBodyReadTimeout）：
	// 不设的话 goroutine 只是从中间件挪到了 handler，慢速 body 照样能钉住它。
	// 刻意不清零。
	if c.Request.ContentLength < 0 || c.Request.ContentLength > passwordLoginMaxBodyPeek {
		if err := rc.SetReadDeadline(time.Now().Add(passwordLoginBodyReadTimeout)); err != nil {
			warnReadDeadlineUnsupported(err)
		}
		return ""
	}
	// 长度已知且在上限内：peek 自己读，给这一步单独设读超时。
	deadlineSet := false
	if err := rc.SetReadDeadline(time.Now().Add(passwordLoginPeekTimeout)); err == nil {
		deadlineSet = true
	} else {
		warnReadDeadlineUnsupported(err)
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, passwordLoginMaxBodyPeek+1))
	if deadlineSet && err == nil {
		// **只有真的读完才清零**。超时命中后必须把已过期的 deadline 留在连接上：
		// net/http 的 body 读错误不是粘性的（见 passwordLoginPeekTimeout 的注释），
		// 清零之后 handler 的下一次读会重新阻塞在同一个慢速连接上——
		// goroutine 只是从中间件挪到了 handler，防护等于没做。
		_ = rc.SetReadDeadline(time.Time{})
	}
	// 无论解析成不成功都要把读掉的部分放回去：handler 用的是 ShouldBindJSON。
	c.Request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), c.Request.Body))
	if err != nil || len(raw) > passwordLoginMaxBodyPeek {
		return ""
	}
	var req struct {
		Username string `json:"username"`
	}
	if json.Unmarshal(raw, &req) != nil {
		return ""
	}
	name := strings.TrimSpace(req.Username)
	if len(name) > passwordLoginMaxUsernameLen {
		name = name[:passwordLoginMaxUsernameLen]
	}
	return name
}

// passwordLoginRateLimit 返回挂在密码登录接口上的限流中间件。
//
// 同样是独立的一只：与钉钉那两只共用的话，一个人刷扫码就会把全公司的密码登录
// 一起饿死，而这两条入口本来互不相干。
//
// **桶的键是「来源 IP + 用户名」**：
//   - 只按 IP 分桶会让公司出口 NAT 后面的所有人共用 10 次/分钟，也会让
//     TRUSTED_PROXIES 配错时的退化变成「全组织共用一个桶」（见常量处的说明）。
//   - 加上用户名之后，同一出口的不同人不互相饿死，配错时也退化成「每人一个桶」。
//   - 代价是攻击者换一个用户名就换一个桶，per-IP 这道防线对密码登录不再成立。
//     挡住「换用户名轮换」的仍然只有全局配额（240 次/分钟 ≈ 每秒 4 次 bcrypt），
//     与钉钉那两只的取舍一致。
//   - 另一个固有代价：**攻击者与受害者共用出口 NAT（或 TRUSTED_PROXIES 配错、
//     ClientIP 退化成反代 IP）时，攻击者对 `username=<管理员>` 发 10 个假登录就能
//     精准锁住该管理员并持续续期**，而改动前这类攻击锁的是整个 IP
//     （连攻击者自己一起锁）。**不采用「只对失败计数」来缓解**：限流中间件在
//     handler 之前，拿不到结果；改成 handler 之后计数，等于让每个本该被拒的请求
//     先跑完一次 bcrypt——那正是限流器要避免的事。
func passwordLoginRateLimit() gin.HandlerFunc {
	return rateLimitWithKey(newPasswordLoginLimiter(), func(c *gin.Context) string {
		return c.ClientIP() + "|" + loginUsernamePeek(c)
	})
}

// mcpRateLimit 返回挂在 MCP 端点上的限流中间件。
//
// 独立的一只：MCP 的正常调用量与登录完全不在一个量级，与登录共用的话，
// 一次撞库就会把 AI 代理的正常调用一起饿死。
func mcpRateLimit() gin.HandlerFunc {
	return dingtalkRateLimit(newMCPLimiter())
}

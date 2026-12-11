package httpapi

import (
	"net/http"
	"strconv"
	"sync"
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
	// 密码登录每请求一次 bcrypt（~100ms 量级）：perIP 10 次/分钟足够一个人
	// 认真重试，全局 240 次/分钟把「全组织同时撞库」的 CPU 开销封在每秒 4 次。
	dingtalkPasswordPerIPLimit  = 10
	dingtalkPasswordGlobalLimit = 240
	dingtalkPasswordWindow      = time.Minute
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

// dingtalkRateLimit 把一个限流器包成中间件。
func dingtalkRateLimit(l *dingtalkConfigLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		ok, wait := l.allow(c.ClientIP())
		if !ok {
			// Retry-After 必须给，而且要给**剩余**窗口而不是恒定 60 秒：
			// 窗口刚开始就被限流的人其实只需再等几秒，恒定 60 会让前端与网关
			// 白白多等一轮。
			secs := int(wait / time.Second)
			if secs < 1 {
				secs = 1
			}
			c.Header("Retry-After", strconv.Itoa(secs))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error": "请求过于频繁，请稍后再试",
			})
			return
		}
		c.Next()
	}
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

// passwordLoginRateLimit 返回挂在密码登录接口上的限流中间件。
//
// 同样是独立的一只：与钉钉那两只共用的话，一个人刷扫码就会把全公司的密码登录
// 一起饿死，而这两条入口本来互不相干。
func passwordLoginRateLimit() gin.HandlerFunc {
	return dingtalkRateLimit(newPasswordLoginLimiter())
}

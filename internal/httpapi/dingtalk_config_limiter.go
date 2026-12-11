package httpapi

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 钉钉两条**公开无鉴权**接口的限流参数。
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
// 两道配额缺一不可：
//   - perIP：挡住「一个人开脚本刷」。
//   - 全局：挡住「换来源 IP 轮换」——只做 perIP 的话，攻击者每个请求换一个
//     来源就完全绕开（X-Forwarded-For 伪造已被 SetTrustedProxies 堵住，
//     但真实的多机 / NAT 出口仍然存在）。
//
// 数值刻意宽松：登录页正常只会调一次 config；login 一次扫码只调一次，
// 失败重扫两三次也够用。
const (
	dingtalkConfigPerIPLimit  = 10
	dingtalkConfigGlobalLimit = 120
	dingtalkConfigWindow      = time.Minute
	// dingtalkLoginPerIPLimit 比 config 宽：一次扫码会先调 config 再调 login，
	// 而「扫码失败 → 重扫」是正常路径，不能被 config 的额度顺带卡死。
	dingtalkLoginPerIPLimit  = 20
	dingtalkLoginGlobalLimit = 240
	dingtalkLoginWindow      = time.Minute
	// dingtalkConfigMaxKeys 给 perIP 表一个硬上限：来源 IP 可以有很多个，
	// 没有上限时这张表本身就成了内存泄漏。
	dingtalkConfigMaxKeys = 4096
)

type dingtalkConfigBucket struct {
	start time.Time
	n     int
}

func (b *dingtalkConfigBucket) allow(now time.Time, limit int, window time.Duration) bool {
	if b.expired(now, window) {
		b.start, b.n = now, 0
	}
	if b.n >= limit {
		return false
	}
	b.n++
	return true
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

// allow 判断这次请求放不放行；被拒时同时给出还要等多久。
func (l *dingtalkConfigLimiter) allow(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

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
			l.evictOldest()
		}
		b = &dingtalkConfigBucket{}
		l.perIP[ip] = b
	}
	if !b.allow(now, l.perIPLimit, l.window) {
		return false, b.retryAfter(now, l.window)
	}
	// 全局配额放最后判：perIP 已经计过数了，被全局挡下时这一条仍然算在 perIP 头上，
	// 否则「全局拒绝 → perIP 不计数 → 无限重试」会把 perIP 变成摆设。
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

// evictOldest 淘汰窗口起始时间最早的一条，给新来源腾位置。
func (l *dingtalkConfigLimiter) evictOldest() {
	var oldestKey string
	var oldest time.Time
	for k, b := range l.perIP {
		if oldestKey == "" || b.start.Before(oldest) {
			oldestKey, oldest = k, b.start
		}
	}
	if oldestKey != "" {
		delete(l.perIP, oldestKey)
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

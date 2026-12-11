package httpapi

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 公开接口 /auth/dingtalk/config 的限流参数。
//
// 这个接口**没有鉴权**，而每次成功调用都会往库里写一条一次性 OAuth state。
// 不限流等于把「无限往表里插行」的能力交给任何人：过期 state 的存活时间是
// 5 分钟，一个脚本就能让这张表长期挂着几十万行。
//
// 两道配额缺一不可：
//   - perIP：挡住「一个人开脚本刷」。
//   - 全局：挡住「伪造 X-Forwarded-For 轮换来源 IP」——gin 的 ClientIP() 认这个头，
//     只做 perIP 的话，攻击者每个请求换一个头就完全绕开。
//
// 数值刻意宽松：登录页正常只会调一次，10 次/分钟给「几个人同时打开登录页 +
// 扫码失败后重刷」留足余量；全局 120 次/分钟对任何真实组织都够用。
const (
	dingtalkConfigPerIPLimit  = 10
	dingtalkConfigGlobalLimit = 120
	dingtalkConfigWindow      = time.Minute
	// dingtalkConfigMaxKeys 给 perIP 表一个硬上限：来源 IP 可以是伪造的，
	// 没有上限时这张表本身就成了内存泄漏。
	dingtalkConfigMaxKeys = 4096
)

type dingtalkConfigBucket struct {
	start time.Time
	n     int
}

func (b *dingtalkConfigBucket) allow(now time.Time, limit int) bool {
	if b.expired(now) {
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
func (b *dingtalkConfigBucket) expired(now time.Time) bool {
	return b.start.IsZero() || now.Before(b.start) || now.Sub(b.start) >= dingtalkConfigWindow
}

type dingtalkConfigLimiter struct {
	mu     sync.Mutex
	perIP  map[string]*dingtalkConfigBucket
	global dingtalkConfigBucket
	// now 可注入，便于测试固定时间。
	now func() time.Time
}

func newDingTalkConfigLimiter() *dingtalkConfigLimiter {
	return &dingtalkConfigLimiter{
		perIP: map[string]*dingtalkConfigBucket{},
		now:   time.Now,
	}
}

// allow 判断这次请求放不放行。
func (l *dingtalkConfigLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	// 先扫掉过期条目：来源 IP 可以是伪造的，不清理这张表会一直长。
	for k, b := range l.perIP {
		if b.expired(now) {
			delete(l.perIP, k)
		}
	}
	b, ok := l.perIP[ip]
	if !ok {
		// **表满只在「要新增一个来源」时才拒绝**。
		//
		// 早先的写法是在查 bucket 之前就判 `len >= maxKeys`，后果是：一旦攻击者
		// 用伪造 IP 把表挤满，**表里已有的正常来源也会被永久 429**——登录页的
		// 二维码对全公司都刷不出来了，而攻击者只需要一分钟。表满只该挡住
		// 「继续往里塞新 key」，不该连累已经在表里、且配额还没用完的人。
		if len(l.perIP) >= dingtalkConfigMaxKeys {
			return false
		}
		b = &dingtalkConfigBucket{}
		l.perIP[ip] = b
	}
	if !b.allow(now, dingtalkConfigPerIPLimit) {
		return false
	}
	// 全局配额放最后判：perIP 已经计过数了，被全局挡下时这一条仍然算在 perIP 头上，
	// 否则「全局拒绝 → perIP 不计数 → 无限重试」会把 perIP 变成摆设。
	return l.global.allow(now, dingtalkConfigGlobalLimit)
}

// dingtalkConfigRateLimit 返回挂在公开 config 接口上的限流中间件。
//
// 每次装配建一个独立的限流器（进程内单例即可，路由只装配一次）。
func dingtalkConfigRateLimit() gin.HandlerFunc {
	l := newDingTalkConfigLimiter()
	return func(c *gin.Context) {
		if !l.allow(c.ClientIP()) {
			// Retry-After 必须给：没有它，前端与网关只能盲目重试，
			// 而这个接口的窗口是 1 分钟，盲目重试只会把配额继续占满。
			c.Header("Retry-After", strconv.Itoa(int(dingtalkConfigWindow/time.Second)))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error": "请求过于频繁，请稍后再试",
			})
			return
		}
		c.Next()
	}
}

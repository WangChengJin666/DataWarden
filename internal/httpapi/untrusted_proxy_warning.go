package httpapi

import (
	"log"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// untrustedForwardedForWarnInterval 是「反代不在受信名单里」这条告警的最小间隔。
//
// 这条告警按请求触发（只有真的收到带 X-Forwarded-For 的请求才说明前面有反代），
// 不限频的话，一个正常用户点几下就会把日志刷满，反而看不见真正的问题。
const untrustedForwardedForWarnInterval = 10 * time.Minute

// warnIntervalElapsed 判断「现在能不能再打一条告警」。
//
// 抽成纯函数是为了让**挂钟回拨**这条分支测得到：中间件自己取 time.Now()，
// 用例造不出一个稳定的「now 早于 prev」，只能靠把判定提成参数化函数来钉住。
//
// 回拨时 now-prev 是负数，`now-prev < 间隔` 恒成立，告警会被静默压制到时钟
// 追上来为止——而那一刻正是最需要告警的时候（刚恢复快照 / 刚校时）。
// 负数一律按「已过间隔」处理，与限流器 bucket.expired 显式处理回拨同一口径。
//
// **间隔由调用方传**，不写死某个常量：这条判定被两条互不相干的告警共用
// （反代头告警 / 密码登录读超时告警），写死会让「调其中一个的间隔」连带改掉另一个。
func warnIntervalElapsed(prev, now int64, interval time.Duration) bool {
	if interval <= 0 {
		// 防御：间隔为 0 / 负数时 `now-prev >= interval` 恒真，限频会**静默失效**。
		// 两个调用点都传正常常量，这里只是把「传错」变成显式行为（照常告警）。
		//
		// ⚠ 如实说明：这一段**没有变异哨兵**。删掉它行为完全不变——
		// interval <= 0 时下面三条分支（prev==0 / now<prev / now-prev>=interval）
		// 同样全部返回 true。它是文档化的防御，不是被测试钉住的行为；
		// 「调用点传对间隔」由两条告警的间隔取不同值来钉
		// （TestReadDeadlineWarnIntervalIsDistinct /
		// TestWarnReadDeadlineUnsupported_UsesItsOwnInterval）。
		return true
	}
	if prev == 0 {
		return true
	}
	if now < prev {
		return true
	}
	return now-prev >= int64(interval)
}

// parseTrustedProxyNets 把 TRUSTED_PROXIES 的条目解析成网段。
//
// 解析失败（非法 CIDR / 非法 IP）的条目**直接丢弃**：router 那边对整份配置
// 失败时会退回「一个都不可信」，这里的语义必须与它一致——宁可少信，不可多信。
func parseTrustedProxyNets(entries []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(entries))
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(s); err == nil {
			out = append(out, n)
			continue
		}
		if ip := net.ParseIP(s); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return out
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// peerIP 取直连方（TCP 对端）的 IP，不带端口。
func peerIP(remoteAddr string) net.IP {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	return net.ParseIP(strings.TrimSpace(host))
}

// warnUntrustedForwardedFor 在「请求带了 X-Forwarded-For，但直连方不在
// TRUSTED_PROXIES 里」时打一条限频告警。
//
// 为什么需要它：`TRUSTED_PROXIES` 配错的后果是**静默**的——进程正常起来、
// 没有任何报错，只是 ClientIP() 永远退回反代那一跳的 IP：
//   - 公开接口的 per-IP 限流退化成「全组织共用一个桶」；
//   - 审计里的来源 IP 全部退化成反代 IP，「谁在操作」查不出来。
//
// 启动期的告警只能覆盖「压根没配」这一种。**配了但对不上**（最常见的是升级
// 老环境没重建 docker 网络，实际网段与默认值不同）同样是静默的，而它恰恰是
// 配错时最常见的样子。这条中间件把「有没有反代在前面」变成运行时可观测的事实。
func warnUntrustedForwardedFor(nets []*net.IPNet, logf func(string, ...any)) gin.HandlerFunc {
	if logf == nil {
		logf = log.Printf
	}
	var lastWarn atomic.Int64
	return func(c *gin.Context) {
		defer c.Next()
		// gin 的 RemoteIPHeaders 默认是 ["X-Forwarded-For", "X-Real-IP"]：
		// 只设 X-Real-IP 的转发层（部分 k8s ingress / LB）同样会让 ClientIP 退化，
		// 只看 XFF 会漏报这一整类部署。
		if c.Request.Header.Get("X-Forwarded-For") == "" &&
			c.Request.Header.Get("X-Real-IP") == "" {
			return
		}
		ip := peerIP(c.Request.RemoteAddr)
		if ip != nil && ipInNets(ip, nets) {
			return
		}
		now := time.Now().UnixNano()
		prev := lastWarn.Load()
		if !warnIntervalElapsed(prev, now, untrustedForwardedForWarnInterval) {
			return
		}
		if !lastWarn.CompareAndSwap(prev, now) {
			return
		}
		// 对端地址解析不出 IP 时同样要告警：那一刻我们**无法判断**它在不在受信
		// 名单里，而它偏偏带着 X-Forwarded-For——这正是「前面有个我们不认识的转发层」
		// 的信号。静默放过等于把这条路径变成永远看不见的黑洞。
		// 文案刻意**不下结论**。收到转发头只有两种可能：前面真的有反代而它不在
		// 受信名单里（此时 ClientIP 会退化成反代那一跳，限流与审计的来源 IP 都失真），
		// 或者根本没有反代、是客户端自己伪造的头（此时它被忽略，什么都没坏）。
		// 早先的文案把这两种都写成「per-IP 限流会退化成全组织共用一个桶」，
		// 运维看到后的第一反应很可能就是把 TRUSTED_PROXIES 放宽成网段——
		// 恰好是本项目要堵的那个伪造面。
		if ip == nil {
			logf("WARNING: 收到转发头（X-Forwarded-For / X-Real-IP），但直连方地址 %q "+
				"无法解析为 IP，无法判断它是否在 TRUSTED_PROXIES 里：该头已被忽略。"+
				"请核对 TRUSTED_PROXIES（docker 部署还要确认网络是否已按新配置重建）。",
				c.Request.RemoteAddr)
			return
		}
		logf("WARNING: 收到转发头（X-Forwarded-For / X-Real-IP），但直连方 %s 不在 "+
			"TRUSTED_PROXIES 里，该头已被忽略。无法确认前面是否真的有反向代理：请核对 "+
			"TRUSTED_PROXIES（docker 部署还要确认网络是否已按新配置重建）。若确实有反代"+
			"而它不在名单里，ClientIP 会退化成反代那一跳的 IP，限流与审计的来源 IP 都会失真。",
			ip.String())
	}
}

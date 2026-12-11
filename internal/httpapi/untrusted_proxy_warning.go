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
		if c.Request.Header.Get("X-Forwarded-For") == "" {
			return
		}
		ip := peerIP(c.Request.RemoteAddr)
		if ip != nil && ipInNets(ip, nets) {
			return
		}
		now := time.Now().UnixNano()
		prev := lastWarn.Load()
		if prev != 0 && now-prev < int64(untrustedForwardedForWarnInterval) {
			return
		}
		if !lastWarn.CompareAndSwap(prev, now) {
			return
		}
		// 对端地址解析不出 IP 时同样要告警：那一刻我们**无法判断**它在不在受信
		// 名单里，而它偏偏带着 X-Forwarded-For——这正是「前面有个我们不认识的转发层」
		// 的信号。静默放过等于把这条路径变成永远看不见的黑洞。
		if ip == nil {
			logf("WARNING: 收到带 X-Forwarded-For 的请求，但直连方地址 %q 无法解析为 IP，"+
				"无法判断它是否在 TRUSTED_PROXIES 里：该头被忽略，per-IP 限流会退化成"+
				"全组织共用一个桶，审计来源 IP 会退化为反代 IP。请核对 TRUSTED_PROXIES。",
				c.Request.RemoteAddr)
			return
		}
		logf("WARNING: 收到带 X-Forwarded-For 的请求，但直连方 %s 不在 TRUSTED_PROXIES 里，"+
			"该头被忽略：per-IP 限流会退化成全组织共用一个桶，审计来源 IP 会退化为反代 IP。"+
			"请核对 TRUSTED_PROXIES（docker 部署还要确认网络是否已按新配置重建）。", ip.String())
	}
}

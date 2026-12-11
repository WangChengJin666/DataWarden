package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
)

// recordingLookup 记录 handler 是否真的被调用过。
//
// 中间件用 `defer c.Next()` 实现「只观察、不拦截」：一旦有人把它改成
// AbortWithStatus 或者把 c.Next() 漏掉，光看状态码是发现不了的。
type recordingLookup struct {
	called bool
}

func (r *recordingLookup) FindByUsername(context.Context, string) (int64, string, string, error) {
	r.called = true
	return 0, "", "", errors.New("no such user")
}

// newWarnEngine 装一个只挂告警中间件的最小引擎，返回捕获到的日志。
func newWarnEngine(nets []*net.IPNet) (*gin.Engine, *[]string) {
	gin.SetMode(gin.TestMode)
	logs := &[]string{}
	r := gin.New()
	r.Use(warnUntrustedForwardedFor(nets, func(f string, a ...any) {
		*logs = append(*logs, fmt.Sprintf(f, a...))
	}))
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	return r, logs
}

// requestWithXFF 用**不受信的直连方**（httptest 默认 192.0.2.1）打一发带 XFF 的请求。
func requestWithXFF(r *gin.Engine, xff string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestWarnUntrustedForwardedFor_WarnsWhenPeerUntrusted 守住「配了但对不上」这条
// 静默故障能被发现。
//
// TRUSTED_PROXIES 配错的后果是完全静默的：进程正常起来、没有任何报错，
// 只是 ClientIP() 永远退回反代那一跳的 IP——公开接口的 per-IP 限流退化成
// 「全组织共用一个桶」，审计里的来源 IP 全部退化成反代 IP。
// 启动期告警只覆盖「压根没配」；「配了但对不上」（升级老环境没重建 docker 网络）
// 才是配错时最常见的样子。
//
// 变异哨兵：把中间件整体从 r.Use 里去掉（或把 ipInNets 判反），这条会红。
func TestWarnUntrustedForwardedFor_WarnsWhenPeerUntrusted(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"172.28.0.10/32"})
	r, logs := newWarnEngine(nets)

	w := requestWithXFF(r, "1.2.3.4")
	if w.Code != http.StatusOK {
		t.Fatalf("告警中间件绝不能拦截请求：实际 %d", w.Code)
	}
	if len(*logs) != 1 {
		t.Fatalf("不受信对端带 XFF 必须打一条告警，实际 %d 条：%v", len(*logs), *logs)
	}
	msg := (*logs)[0]
	if !strings.Contains(msg, "不在 TRUSTED_PROXIES 里") {
		t.Fatalf("告警必须点明原因，实际：%s", msg)
	}
	// 必须带上**直连方**的 IP：运维要靠它去核对 docker 网段，只说「配错了」没法查。
	if !strings.Contains(msg, "192.0.2.1") {
		t.Fatalf("告警必须带直连方 IP，否则运维无从核对网段：%s", msg)
	}
}

// TestWarnUntrustedForwardedFor_SilentWhenPeerTrusted 守住正常部署不刷告警。
//
// 变异哨兵：把 `ipInNets(ip, nets)` 判反（或整段去掉），这条会红——
// 每次正常请求都打一条 WARNING，噪音会把真正的故障淹掉。
func TestWarnUntrustedForwardedFor_SilentWhenPeerTrusted(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"192.0.2.0/24"})
	r, logs := newWarnEngine(nets)

	if w := requestWithXFF(r, "1.2.3.4"); w.Code != http.StatusOK {
		t.Fatalf("请求必须正常放行：%d", w.Code)
	}
	if len(*logs) != 0 {
		t.Fatalf("受信对端不该告警，实际：%v", *logs)
	}
}

// TestWarnUntrustedForwardedFor_SilentWithoutHeader 守住「没有反代在前面」时不告警。
//
// 告警的触发条件是**收到 X-Forwarded-For**：没有这个头就说明前面根本没有反代，
// 此时 TRUSTED_PROXIES 配成什么都不会生效，也就没什么可告警的。
//
// 变异哨兵：把 `if c.Request.Header.Get("X-Forwarded-For") == ""` 这段去掉，
// 这条会红（直连用户每个请求都触发一条告警）。
func TestWarnUntrustedForwardedFor_SilentWithoutHeader(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"172.28.0.10/32"})
	r, logs := newWarnEngine(nets)

	if w := requestWithXFF(r, ""); w.Code != http.StatusOK {
		t.Fatalf("请求必须正常放行：%d", w.Code)
	}
	if len(*logs) != 0 {
		t.Fatalf("没带 XFF 不该告警，实际：%v", *logs)
	}
}

// TestWarnUntrustedForwardedFor_RateLimited 守住告警限频。
//
// 这条告警按请求触发，不限频的话一个正常用户点几下就把日志刷满，
// 反而看不见真正的问题。
//
// 变异哨兵：把 `now-prev < int64(untrustedForwardedForWarnInterval)` 那段去掉，
// 这条会红（5 个请求打 5 条）。
func TestWarnUntrustedForwardedFor_RateLimited(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"172.28.0.10/32"})
	r, logs := newWarnEngine(nets)

	for i := 0; i < 5; i++ {
		requestWithXFF(r, "1.2.3.4")
	}
	if len(*logs) != 1 {
		t.Fatalf("告警必须限频：5 个请求只该打 1 条，实际 %d 条", len(*logs))
	}
}

// TestWarnUntrustedForwardedFor_UnparsablePeerWarns 守住「对端 IP 解析不出来」时
// 仍然告警，而不是静默放过。
//
// 解析失败时 ip 为 nil，`ip == nil` 直接 return 会让这条路径彻底静默——
// 而它恰恰是「前面有个我们不认识的转发层」的信号。
//
// 变异哨兵：把 `ip == nil ||` 去掉，这条会红。
func TestWarnUntrustedForwardedFor_UnparsablePeerWarns(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := &[]string{}
	r := gin.New()
	r.Use(warnUntrustedForwardedFor(parseTrustedProxyNets([]string{"172.28.0.10/32"}),
		func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) }))
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.RemoteAddr = "unix-socket" // 解析不出 IP
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("告警中间件绝不能拦截请求：实际 %d", w.Code)
	}
	if len(*logs) != 1 {
		t.Fatalf("对端 IP 解析不出来时仍须告警，实际 %d 条：%v", len(*logs), *logs)
	}
}

// TestParseTrustedProxyNets_DropsUnparsable 守住「宁可少信，不可多信」。
//
// 解析失败的条目必须**直接丢弃**，而不是让整份配置失败或退化成 gin 的出厂默认
// （信任所有人）。多信一个网段等于把 XFF 伪造面重新打开。
//
// 变异哨兵：把解析失败的条目也塞进结果（或改成「有一个失败就全信」），这条会红。
func TestParseTrustedProxyNets_DropsUnparsable(t *testing.T) {
	nets := parseTrustedProxyNets([]string{
		" 10.0.0.0/8 ", // 前后空格要容忍
		"",             // 空串
		"   ",          // 纯空白
		"not-an-ip",    // 非法 IP
		"10.0.0.0/33",  // 非法掩码
		"172.28.0.10",  // 裸 IP
	})
	if len(nets) != 2 {
		t.Fatalf("只该留下 2 个可解析的条目，实际 %d 个：%v", len(nets), nets)
	}
	if !ipInNets(net.ParseIP("10.1.2.3"), nets) {
		t.Fatal("10.0.0.0/8 必须覆盖 10.1.2.3")
	}
	if !ipInNets(net.ParseIP("172.28.0.10"), nets) {
		t.Fatal("裸 IP 必须被识别")
	}
	// 裸 IP 必须当成 /32：连带信任同网段的其他地址等于把伪造面放大到整个网段。
	if ipInNets(net.ParseIP("172.28.0.11"), nets) {
		t.Fatal("裸 IP 只能信它自己，不能连带信任同网段的其他地址")
	}
	if ipInNets(net.ParseIP("192.168.0.1"), nets) {
		t.Fatal("不在任何条目里的地址必须判为不受信")
	}
}

// TestParseTrustedProxyNets_AgreesWithGin 守住「本包的解析与 gin 的 SetTrustedProxies
// 对同一份配置给出同一个结论」。
//
// router.go 在 SetTrustedProxies 失败时把 trustedNets 清空，看上去是白写的一行：
// 两边都只认 CIDR 与裸 IP，一份配置要么两边都过、要么两边都不过。
// 但「看上去等价」正是最容易悄悄分叉的地方——将来有人给本包的解析加宽容
// （比如顺手接受主机名），失败回退就会留下一个 gin 不认、我们却信的网段，
// 而 XFF 伪造面就重新打开了。这条用例把「两边一致」钉成断言。
//
// 变异哨兵：让 parseTrustedProxyNets 接受任意非空字符串（或干脆不丢弃解析失败的
// 条目），这条会红。
func TestParseTrustedProxyNets_AgreesWithGin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	entries := []string{
		"10.0.0.0/8", "172.28.0.10", "::1", "2001:db8::/32", // 两边都该接受
		"10.0.0.0/33", "not-an-ip", "", "  ", "1.2.3.4/", "localhost", // 两边都该拒绝
	}
	for _, e := range entries {
		ginErr := gin.New().SetTrustedProxies([]string{e})
		mine := parseTrustedProxyNets([]string{e})
		if (ginErr != nil) != (len(mine) == 0) {
			t.Fatalf("条目 %q：gin 报错=%v，本包解析出 %d 个网段——两边结论必须一致",
				e, ginErr != nil, len(mine))
		}
	}
}

// TestParseTrustedProxyNets_BareIPv6 守住 IPv6 裸地址按 /128 处理。
//
// 变异哨兵：把 bits 固定成 32（或让 IPv6 条目整个被丢掉），这条会红。
func TestParseTrustedProxyNets_BareIPv6(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"::1"})
	if len(nets) != 1 {
		t.Fatalf("IPv6 裸地址必须被保留，实际 %d 个", len(nets))
	}
	if !ipInNets(net.ParseIP("::1"), nets) {
		t.Fatal("::1 必须被识别")
	}
	if ipInNets(net.ParseIP("::2"), nets) {
		t.Fatal("IPv6 裸地址必须按 /128 处理，不能连带信任相邻地址")
	}
}

// TestPeerIP 守住直连方 IP 的解析（含 IPv6 带端口与无端口两种形态）。
func TestPeerIP(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"192.0.2.1:1234", "192.0.2.1"},
		{"192.0.2.1", "192.0.2.1"},
		{"[::1]:80", "::1"},
		{" 192.0.2.9 ", "192.0.2.9"},
	}
	for _, c := range cases {
		ip := peerIP(c.in)
		if ip == nil || ip.String() != c.want {
			t.Fatalf("peerIP(%q) = %v，期望 %s", c.in, ip, c.want)
		}
	}
	if ip := peerIP("unix-socket"); ip != nil {
		t.Fatalf("解析不出 IP 时必须返回 nil，实际 %v", ip)
	}
}

// TestRouter_WarnsUntrustedForwardedFor 守住**装配**这一层：告警中间件真的挂在了
// 真实请求路径上，而且不会把请求拦掉。
//
// 中间件本身有单测，但那条用的是手工挂的引擎。「写好了却忘了挂到路由上」是最容易
// 发生、也最难在评审里看出来的漏法：表现是这条告警在生产里永远不打，而所有单测全绿。
//
// 变异哨兵：把 router.go 里的 `r.Use(warnUntrustedForwardedFor(...))` 删掉，这条会红。
func TestRouter_WarnsUntrustedForwardedFor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	logs := &[]string{}
	lookup := &recordingLookup{}
	r := NewRouter(Deps{
		Issuer:         issuer,
		TrustedProxies: []string{"172.28.0.10/32"},
		Logf:           func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) },
		AuthHandler:    &AuthHandler{Users: lookup, Issuer: issuer},
	})

	// 启动回显必须把**实际生效**的受信网段打出来：配错时运维第一眼要看的就是它。
	joined := strings.Join(*logs, "\n")
	if !strings.Contains(joined, "TRUSTED_PROXIES = [172.28.0.10/32]") {
		t.Fatalf("启动必须回显生效的 TRUSTED_PROXIES，实际日志：%s", joined)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/login",
		strings.NewReader(`{"username":"u","password":"p"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if !lookup.called {
		t.Fatal("告警中间件绝不能拦截请求：handler 必须仍然被执行")
	}
	if !strings.Contains(strings.Join(*logs, "\n"), "不在 TRUSTED_PROXIES 里") {
		t.Fatalf("真实路由上必须打出告警，实际日志：%v", *logs)
	}
}

// TestRouter_TrustingNoneIsEchoed 守住「一个都不信」这条退化路径也会被回显。
//
// 它是最安全的默认，但也是最容易被「配了但没生效」悄悄替换掉的状态，
// 启动日志里必须能看出当前到底是哪一种。
func TestRouter_TrustingNoneIsEchoed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	logs := &[]string{}
	_ = NewRouter(Deps{
		Issuer:      issuer,
		Logf:        func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) },
		AuthHandler: &AuthHandler{Users: &recordingLookup{}, Issuer: issuer},
	})
	if !strings.Contains(strings.Join(*logs, "\n"), "不信任任何反向代理") {
		t.Fatalf("未配置 TRUSTED_PROXIES 时必须回显「不信任任何反向代理」，实际：%v", *logs)
	}
}

// TestRouter_InvalidTrustedProxiesFallsBackToNone 守住非法配置退回到「一个都不信」，
// 而不是保留 gin 的出厂默认（信任所有人）。
//
// 变异哨兵：把 `r.SetTrustedProxies(nil)` 那行删掉（或让 trustedNets 保留解析结果），
// 这条会红。
func TestRouter_InvalidTrustedProxiesFallsBackToNone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	logs := &[]string{}
	r := NewRouter(Deps{
		Issuer:         issuer,
		TrustedProxies: []string{"10.0.0.0/33"},
		Logf:           func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) },
		AuthHandler:    &AuthHandler{Users: &recordingLookup{}, Issuer: issuer},
	})

	joined := strings.Join(*logs, "\n")
	if !strings.Contains(joined, "invalid TRUSTED_PROXIES") {
		t.Fatalf("非法配置必须留痕，实际日志：%s", joined)
	}
	if !strings.Contains(joined, "不信任任何反向代理") {
		t.Fatalf("非法配置必须退回到「不信任任何反向代理」，实际日志：%s", joined)
	}

	// 退回必须是真的：此刻任何对端都不受信，带 XFF 的请求要照常告警。
	//
	// 注意这条断言**抓不到** router.go 里 `trustedNets = nil` 那一行被删：
	// 两个解析器结论一致时，那一行清的必然已经是空切片。真正守住那条前提的是
	// TestParseTrustedProxyNets_AgreesWithGin（两个解析器不许分叉）。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/login",
		strings.NewReader(`{"username":"u","password":"p"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	r.ServeHTTP(httptest.NewRecorder(), req)
	if !strings.Contains(strings.Join(*logs, "\n"), "不在 TRUSTED_PROXIES 里") {
		t.Fatalf("退回「一个都不信」之后，任何对端都必须判为不受信，实际日志：%v", *logs)
	}
}

// TestWarnUntrustedForwardedFor_WarnsOnRealIPOnly 守住只带 X-Real-IP 的部署也会告警。
//
// gin 的 RemoteIPHeaders 默认是 ["X-Forwarded-For", "X-Real-IP"]：只设 X-Real-IP 的
// 转发层（部分 k8s ingress / LB）同样会让 ClientIP 退化，只看 XFF 会漏报这一整类部署。
//
// 变异哨兵：把中间件里的 `c.Request.Header.Get("X-Real-IP") == ""` 那个条件去掉，
// 这条会红。
func TestWarnUntrustedForwardedFor_WarnsOnRealIPOnly(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"172.28.0.10/32"})
	r, logs := newWarnEngine(nets)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Real-IP", "1.2.3.4")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("告警中间件绝不能拦截请求：实际 %d", w.Code)
	}
	if len(*logs) != 1 {
		t.Fatalf("只带 X-Real-IP 同样必须告警，实际 %d 条：%v", len(*logs), *logs)
	}
}

// TestWarnUntrustedForwardedFor_NeitherHeaderIsSilent 守住两个头都没有时仍然静默。
//
// 变异哨兵：把 `&&` 改成 `||`（任一头存在就告警的反面）不会红，但把整段
// 判空去掉会红——这条与 WarnsOnRealIPOnly 一起把「两个头都看」钉死。
func TestWarnUntrustedForwardedFor_NeitherHeaderIsSilent(t *testing.T) {
	nets := parseTrustedProxyNets([]string{"172.28.0.10/32"})
	r, logs := newWarnEngine(nets)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("请求必须正常放行：%d", w.Code)
	}
	if len(*logs) != 0 {
		t.Fatalf("两个转发头都没有时不该告警，实际：%v", *logs)
	}
}

// TestWarnIntervalElapsed 守住告警限频的四条分支，尤其是**挂钟回拨**。
//
// 中间件自己取 time.Now()，用例造不出一个稳定的「now 早于 prev」，
// 所以判定必须提成参数化函数才能钉住——见 warnIntervalElapsed 的注释。
//
// 变异哨兵：把 `if now < prev { return true }` 去掉，这条会红。
func TestWarnIntervalElapsed(t *testing.T) {
	iv := int64(untrustedForwardedForWarnInterval)
	if !warnIntervalElapsed(0, 100, untrustedForwardedForWarnInterval) {
		t.Fatal("从未告警过（prev=0）必须放行")
	}
	if warnIntervalElapsed(100, 100+iv-1, untrustedForwardedForWarnInterval) {
		t.Fatal("间隔未到必须压制")
	}
	if !warnIntervalElapsed(100, 100+iv, untrustedForwardedForWarnInterval) {
		t.Fatal("间隔正好到了必须放行")
	}
	if !warnIntervalElapsed(100, 50, untrustedForwardedForWarnInterval) {
		t.Fatal("挂钟回拨（now < prev）必须放行，否则告警会被静默压制到时钟追上来为止")
	}
	// **间隔必须由调用方传**：两条互不相干的告警共用这个纯函数，写死常量会让
	// 「调其中一个的间隔」连带改掉另一个。同一对 (prev, now) 在不同间隔下结论必须不同。
	if warnIntervalElapsed(100, 100+int64(time.Minute), 10*time.Minute) {
		t.Fatal("10 分钟间隔下只过了 1 分钟：必须压制")
	}
	if !warnIntervalElapsed(100, 100+int64(time.Minute), time.Minute) {
		t.Fatal("1 分钟间隔下正好到了：必须放行")
	}
	// interval <= 0 的防御分支：**回归保护，不是变异哨兵**——删掉那段行为不变
	// （见函数注释）。这里只钉住「传错间隔的后果是照常告警，而不是永不告警」，
	// 免得将来有人把这条防御改成 `return false`。
	if !warnIntervalElapsed(100, 100, 0) {
		t.Fatal("间隔为 0 必须放行，否则限频会静默失效")
	}
	if !warnIntervalElapsed(100, 100, -time.Minute) {
		t.Fatal("间隔为负数必须放行，否则限频会静默失效")
	}
}

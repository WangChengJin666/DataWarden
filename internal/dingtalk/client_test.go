package dingtalk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// newClient 造一个指向测试服务器的客户端。
func newClient(t *testing.T, apiBase, oapiBase string) *Client {
	t.Helper()
	return &Client{
		AppKey:    "dingtest",
		AppSecret: "SECRET-VALUE",
		APIBase:   apiBase,
		OAPIBase:  oapiBase,
		OAuthBase: "https://login.example.com",
		HTTP:      http.DefaultClient,
	}
}

// TestExchangeCode_Success 守住两跳都能跑通，并且 users/me 的令牌头是对的。
//
// 变异哨兵：把头名写成 Authorization，这条会因为拿不到 unionId 而红。
func TestExchangeCode_Success(t *testing.T) {
	var gotUnionIDParam, gotTokenHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/oauth2/userAccessToken":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessToken":"user-token","expireIn":7200}`))
		case "/v1.0/contact/users/me":
			gotUnionIDParam = r.URL.Query().Get("unionId")
			gotTokenHeader = r.Header.Get("x-acs-dingtalk-access-token")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"unionId":"union-1","mobile":"13800000000","nickName":"张三"}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	id, err := newClient(t, srv.URL, srv.URL).ExchangeCode(context.Background(), "the-code")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if id.UnionID != "union-1" || id.Mobile != "13800000000" || id.Name != "张三" {
		t.Fatalf("identity = %+v", id)
	}
	// **不得再带 ?unionId=true**：那是旧版接口的用法，新版文档里该接口只有
	// path 参数（传 me），unionId 直接随响应返回。带着它就偏离了官方文档。
	//
	// 变异哨兵：把 meURL 改回带 `?unionId=true`，这条会红。
	if gotUnionIDParam != "" {
		t.Errorf("users/me 不应再带 unionId 查询参数（旧版遗留，官方文档已无），实际 %q", gotUnionIDParam)
	}
	if gotTokenHeader != "user-token" {
		t.Errorf("users/me 的令牌头 = %q", gotTokenHeader)
	}
}

// TestExchangeCode_Rejected 守住「钉钉明确拒绝」与「网络故障」不混。
//
// 变异哨兵：把非 2xx 也归到 ErrUnavailable，handler 会把配置错误报成
// 「钉钉服务不可用」，运维会去查网络而不是去查凭据。
func TestExchangeCode_Rejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"invalidParameter.code.expired","message":"code 已过期"}`))
	}))
	defer srv.Close()

	_, err := newClient(t, srv.URL, srv.URL).ExchangeCode(context.Background(), "the-code")
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	if errors.Is(err, ErrUnavailable) {
		t.Fatal("被拒不能同时被归类为不可用")
	}
}

// TestExchangeCode_BadResponse 守住「HTTP 200 但不是 JSON」。
func TestExchangeCode_BadResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>gateway error</html>`))
	}))
	defer srv.Close()

	_, err := newClient(t, srv.URL, srv.URL).ExchangeCode(context.Background(), "the-code")
	if !errors.Is(err, ErrBadResponse) {
		t.Fatalf("want ErrBadResponse, got %v", err)
	}
}

// TestExchangeCode_Unavailable 守住网络故障的归类。
func TestExchangeCode_Unavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // 关掉后连接被拒

	_, err := newClient(t, url, url).ExchangeCode(context.Background(), "the-code")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
}

// TestExchangeCode_MissingUnionID 守住「没有 unionId 就报错」。
//
// 变异哨兵：把这段判断去掉，扫码会拿到一个空 unionId 的身份，
// store 会把它当成「没绑定过」，进而按手机号绑定到别人的账号上。
func TestExchangeCode_MissingUnionID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1.0/oauth2/userAccessToken" {
			_, _ = w.Write([]byte(`{"accessToken":"t"}`))
			return
		}
		_, _ = w.Write([]byte(`{"mobile":"13800000000"}`))
	}))
	defer srv.Close()

	_, err := newClient(t, srv.URL, srv.URL).ExchangeCode(context.Background(), "c")
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
}

// TestErrorTextHasNoCredential 守住凭据不进错误文本。
//
// 变异哨兵：把 redactURLErr 换成 err.Error()，oapi 的 access_token
// （query 参数）会被 *url.Error 整段带进错误串，再进日志。
func TestErrorTextHasNoCredential(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := srv.URL
	srv.Close()

	_, err := newClient(t, base, base).ListActiveUnionIDs(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "SECRET-VALUE") {
		t.Fatalf("错误文本泄露了 appSecret：%s", err.Error())
	}
}

// TestListActiveUnionIDs_CollectsAllDepts 守住「逐部门 + 分页」都覆盖到。
//
// 变异哨兵：只拉根部门（不遍历子部门），或只拉第一页（不翻页），
// 这个用例都会因为缺 unionId 而红。
func TestListActiveUnionIDs_CollectsAllDepts(t *testing.T) {
	var listCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/gettoken":
			if r.URL.Query().Get("appkey") != "dingtest" {
				t.Errorf("appkey = %q", r.URL.Query().Get("appkey"))
			}
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"corp-token"}`))
		case "/topapi/v2/department/listsubid":
			// 根部门下有子部门 2；子部门 2 没有下级。
			_, _ = w.Write([]byte(`{"errcode":0,"result":{"dept_id_list":[2]}}`))
		case "/topapi/v2/user/list":
			listCalls++
			dept := r.URL.Query().Get("access_token")
			if dept != "corp-token" {
				t.Errorf("access_token = %q", dept)
			}
			// 根部门第一页还有更多，第二页才取完。
			if listCalls == 1 {
				_, _ = w.Write([]byte(`{"errcode":0,"result":{"has_more":true,"next_cursor":100,
					"list":[{"userid":"a","unionid":"union-a"}]}}`))
				return
			}
			if listCalls == 2 {
				_, _ = w.Write([]byte(`{"errcode":0,"result":{"has_more":false,"next_cursor":0,
					"list":[{"userid":"b","unionid":"union-b"},{"userid":"c","unionid":""}]}}`))
				return
			}
			// 子部门 2 的成员。
			_, _ = w.Write([]byte(`{"errcode":0,"result":{"has_more":false,"next_cursor":0,
				"list":[{"userid":"d","unionid":"union-d"}]}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	got, err := newClient(t, srv.URL, srv.URL).ListActiveUnionIDs(context.Background())
	if err != nil {
		t.Fatalf("ListActiveUnionIDs: %v", err)
	}
	for _, want := range []string{"union-a", "union-b", "union-d"} {
		if _, ok := got[want]; !ok {
			t.Errorf("缺少 %s（实际 %v）", want, got)
		}
	}
	if _, ok := got[""]; ok {
		t.Error("空 unionId 不应进集合")
	}
}

// TestListActiveUnionIDs_FailsAtomically 守住「任何一页失败都整体失败」。
//
// 变异哨兵：改成「失败就返回已拿到的部分」，调用方会把残缺集合当成
// 「这些人都离职了」，把一大批账号停用——这是本功能最严重的事故形态。
func TestListActiveUnionIDs_FailsAtomically(t *testing.T) {
	var listCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"corp-token"}`))
		case "/topapi/v2/department/listsubid":
			_, _ = w.Write([]byte(`{"errcode":0,"result":{"dept_id_list":[]}}`))
		case "/topapi/v2/user/list":
			listCalls++
			if listCalls == 1 {
				_, _ = w.Write([]byte(`{"errcode":0,"result":{"has_more":true,"next_cursor":100,
					"list":[{"userid":"a","unionid":"union-a"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":40035,"errmsg":"参数非法"}`))
		}
	}))
	defer srv.Close()

	got, err := newClient(t, srv.URL, srv.URL).ListActiveUnionIDs(context.Background())
	if err == nil {
		t.Fatal("第二页失败必须报错")
	}
	if got != nil {
		t.Fatalf("失败时不能返回残缺集合，实际 %v", got)
	}
}

// TestListActiveUnionIDs_CursorStuck 守住游标不前进时的死循环防护。
func TestListActiveUnionIDs_CursorStuck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"corp-token"}`))
		case "/topapi/v2/department/listsubid":
			_, _ = w.Write([]byte(`{"errcode":0,"result":{"dept_id_list":[]}}`))
		case "/topapi/v2/user/list":
			// has_more 恒真而游标不动：不去重就会无限翻页。
			_, _ = w.Write([]byte(`{"errcode":0,"result":{"has_more":true,"next_cursor":0,"list":[]}}`))
		}
	}))
	defer srv.Close()

	_, err := newClient(t, srv.URL, srv.URL).ListActiveUnionIDs(context.Background())
	if !errors.Is(err, ErrBadResponse) {
		t.Fatalf("want ErrBadResponse, got %v", err)
	}
}

// TestAuthorizeURL 守住授权地址的参数齐全与回调地址编码。
func TestAuthorizeURL(t *testing.T) {
	c := &Client{AppKey: "dingtest", OAuthBase: "https://login.example.com"}
	got := c.AuthorizeURL("https://dw.example.com/login/dingtalk/callback", "st ate")
	for _, want := range []string{
		"client_id=dingtest",
		"response_type=code",
		"scope=openid",
		"redirect_uri=https%3A%2F%2Fdw.example.com%2Flogin%2Fdingtalk%2Fcallback",
		"state=st+ate",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("授权地址缺少 %q：%s", want, got)
		}
	}
}

// TestErrorTextHasNoAccessToken 守住 **oapi 的 access_token** 不进错误文本。
//
// 与 TestErrorTextHasNoCredential 互补：那条只覆盖 gettoken 的 appsecret
// （URL query），这条覆盖 callOAPI 的 access_token。两者都是 query 参数，
// 都会整段出现在 *url.Error 里。
//
// 变异哨兵：把 doJSON 里的 redactURLErr 换回 err.Error()，这条会红。
func TestErrorTextHasNoAccessToken(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := dead.URL
	dead.Close()

	c := &Client{AppKey: "k", AppSecret: "SECRET-VALUE", HTTP: http.DefaultClient}
	var out struct{}
	err := c.doJSON(context.Background(), http.MethodGet,
		base+"/topapi/v2/user/list?access_token=corp-token-LEAK", nil, nil, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "corp-token-LEAK") {
		t.Fatalf("错误文本泄露了 access_token：%s", err.Error())
	}
}

// TestRedirectToOtherHostRejected 守住「access token 不被转发到别的主机」。
//
// 钉钉的 users/me 用的是**自定义头** x-acs-dingtalk-access-token，
// Go 的 http.Client 在重定向时只剥离 Authorization / Cookie 等标准头，
// 自定义头会原样带过去。
//
// 这条用例刻意注入 http.DefaultClient（它没有 CheckRedirect）：
// 守卫必须装在**每次请求**上，而不是只装在默认客户端里——
// 否则任何人注入自定义 client（代理、链路追踪）就会静默丢掉这道防护。
//
// 变异哨兵：把 doJSON 里的 `cl.CheckRedirect = denyUnsafeRedirect` 去掉，
// 这条会红（请求会被跟随到 evil 主机）。
func TestRedirectToOtherHostRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.example.com/steal", http.StatusFound)
	}))
	defer srv.Close()

	c := &Client{AppKey: "k", AppSecret: "SECRET-VALUE", HTTP: http.DefaultClient}
	var out struct{}
	err := c.doJSON(context.Background(), http.MethodGet, srv.URL+"/v1.0/contact/users/me",
		http.Header{"x-acs-dingtalk-access-token": []string{"user-token-LEAK"}}, nil, &out)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	if strings.Contains(err.Error(), "user-token-LEAK") {
		t.Fatalf("错误文本泄露了用户 access token：%s", err.Error())
	}
}

// TestDenyUnsafeRedirect 直接验守卫函数的判据。
//
// 为什么不用 httptest 端到端验降级：https → http 的同主机重定向在测试服务器上
// 必然握手失败，守卫被去掉时**也会**得到 ErrUnavailable，断言恒真。
// 所以这里直接喂 URL 对，把三个判据（scheme / host / 次数）各自钉住。
//
// 变异哨兵：去掉 scheme 比较 → 「降级」这条会红；去掉 host 比较 → 「换主机」会红。
func TestDenyUnsafeRedirect(t *testing.T) {
	must := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		return u
	}
	from := &http.Request{URL: must("https://api.dingtalk.com/v1.0/contact/users/me")}

	cases := []struct {
		name string
		to   string
		via  int
		want bool // 是否应当被拒
	}{
		{"同主机同 scheme", "https://api.dingtalk.com/next", 1, false},
		{"换主机", "https://evil.example.com/steal", 1, true},
		{"同主机降级成 http", "http://api.dingtalk.com/next", 1, true},
		{"重定向次数过多", "https://api.dingtalk.com/next", 5, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			to := &http.Request{URL: must(tc.to)}
			via := make([]*http.Request, tc.via)
			for i := range via {
				via[i] = from
			}
			err := denyUnsafeRedirect(to, via)
			if tc.want && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("应当被拒，实际 %v", err)
			}
			if !tc.want && err != nil {
				t.Fatalf("不应被拒，实际 %v", err)
			}
		})
	}
}

// TestAuthorizeURL_WithCorpID 守住「配了 CorpID 就带 corpid scope 与 corpId 参数」。
//
// 变异哨兵：把 `if c.CorpID != ""` 分支去掉，scope 会退回 openid、
// corpId 参数消失，这条会因为找不到 corpId 而红。
func TestAuthorizeURL_WithCorpID(t *testing.T) {
	c := &Client{AppKey: "dingtest", CorpID: "ding8a33corp", OAuthBase: "https://login.example.com"}
	got := c.AuthorizeURL("https://dw.example.com/login/dingtalk/callback", "st")
	// 空格按 url.Values 的规则编码成 +。
	if !strings.Contains(got, "scope=openid+corpid") {
		t.Errorf("配了 CorpID 时 scope 必须含 corpid：%s", got)
	}
	if !strings.Contains(got, "corpId=ding8a33corp") {
		t.Errorf("配了 CorpID 时必须带 corpId 参数：%s", got)
	}
}

// TestExchangeCode_CorpMismatch 守住「跨企业账号在换 token 之后就被拦下」。
//
// 不拦的话，下一跳 users/me 会以 invalidParameter.user.notFound 收场——
// 那句「找不到该用户」完全看不出真正原因（实测踩过）。
//
// 判据必须带**方向**：不仅断言报错，还要断言**第二跳根本没被调用**。
// 只断言报错的话，把企业校验挪到 users/me 之后（仍然报 notFound）也会绿，
// 而那正是要避免的形态。
//
// 变异哨兵：去掉 ExchangeCode 里的企业一致性判断 → 用例会因为
// 收到 users/me 的 404 而报「err 不是预期的拒绝原因」或「第二跳被调用」而红。
func TestExchangeCode_CorpMismatch(t *testing.T) {
	var meCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1.0/contact/users/me" {
			meCalled = true
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"invalidParameter.user.notFound","message":"找不到该用户"}`))
			return
		}
		_, _ = w.Write([]byte(`{"accessToken":"user-token","expireIn":7200,"corpId":"dingOTHER"}`))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL, srv.URL)
	c.CorpID = "ding8a33corp"
	_, err := c.ExchangeCode(context.Background(), "the-code")
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	if !strings.Contains(err.Error(), "不属于本企业") {
		t.Fatalf("错误文本必须点明企业不一致：%s", err.Error())
	}
	if meCalled {
		t.Fatal("企业不一致时不得再调 users/me（否则用户看到的仍是「找不到该用户」）")
	}
}

// TestExchangeCode_CorpMatch 守住「企业一致时照常走完两跳」。
//
// 与 mismatch 那条互补：只有拒绝用例的话，把判断写反（一致就拒）
// 整条登录链路会全线失效却没有任何用例变红。
func TestExchangeCode_CorpMatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1.0/oauth2/userAccessToken" {
			_, _ = w.Write([]byte(`{"accessToken":"user-token","expireIn":7200,"corpId":"ding8a33corp"}`))
			return
		}
		_, _ = w.Write([]byte(`{"unionId":"union-1","mobile":"13800000000","nickName":"张三"}`))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL, srv.URL)
	c.CorpID = "ding8a33corp"
	id, err := c.ExchangeCode(context.Background(), "the-code")
	if err != nil {
		t.Fatalf("企业一致时不应报错：%v", err)
	}
	if id.UnionID != "union-1" || id.Mobile != "13800000000" {
		t.Fatalf("identity = %+v", id)
	}
}

// TestExchangeCode_CorpIDAbsentFromToken 守住「钉钉没返回 corpId 时不误判」。
//
// 钉钉只在 scope 含 corpid 时返回 corpId；把它当成「人不对」会把
// 所有正常登录挡在门外——宁可放行让下一跳去撞，也不能误杀。
//
// 变异哨兵：把判断里的 `tok.CorpID != ""` 去掉，这条会红。
func TestExchangeCode_CorpIDAbsentFromToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1.0/oauth2/userAccessToken" {
			// 没有 corpId 字段。
			_, _ = w.Write([]byte(`{"accessToken":"user-token","expireIn":7200}`))
			return
		}
		_, _ = w.Write([]byte(`{"unionId":"union-1","mobile":"13800000000","nickName":"张三"}`))
	}))
	defer srv.Close()

	c := newClient(t, srv.URL, srv.URL)
	c.CorpID = "ding8a33corp"
	if _, err := c.ExchangeCode(context.Background(), "the-code"); err != nil {
		t.Fatalf("钉钉没返回 corpId 时不应判为企业不一致：%v", err)
	}
}

// TestExchangeCode_StepLabeled 守住两跳的失败各自带可区分的标签。
//
// 不带标签时两跳的报错在日志里完全一样（`钉钉拒绝了本次请求：code message`），
// 排查的人分不清是「凭据/回调地址配错」还是「应用权限/授权范围没配对」。
//
// 变异哨兵：把 ExchangeCode 里任一跳的 `fmt.Errorf("…：%w", err)` 改回
// 直接 `return nil, err`，对应子用例会因为找不到标签而红。
func TestExchangeCode_StepLabeled(t *testing.T) {
	cases := []struct {
		name    string
		failAt  string
		wantTag string
	}{
		{"第一跳失败", "/v1.0/oauth2/userAccessToken", "换取用户访问凭证失败"},
		{"第二跳失败", "/v1.0/contact/users/me", "获取扫码用户信息失败"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == tc.failAt {
					// 第二跳用真实线上见过的 notFound，第一跳用凭据类错误。
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"code":"invalidParameter.user.notFound","message":"找不到该用户"}`))
					return
				}
				_, _ = w.Write([]byte(`{"accessToken":"user-token","expireIn":7200}`))
			}))
			defer srv.Close()

			_, err := newClient(t, srv.URL, srv.URL).ExchangeCode(context.Background(), "the-code")
			if !errors.Is(err, ErrRejected) {
				t.Fatalf("want ErrRejected, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantTag) {
				t.Fatalf("错误文本必须标明是哪一跳失败（缺少 %q）：%s", tc.wantTag, err.Error())
			}
		})
	}
}

// TestAPIError_IncludesMethodAndPath 守住错误文本里带**方法 + 路径 + 状态码**，
// 且**不带 query**。
//
// 不带路径时，同一条日志里分不清是换 token、users/me、gettoken 还是 user/list 失败
// ——而这几类的修法完全不同（凭据 / 权限 / 通讯录范围）。
// 带 query 时，oapi 的 access_token 会被写进日志。
//
// 变异哨兵：把 safePath 换成 rawURL → 「泄露」那半条会红；
// 去掉 method 与路径 → 「缺少路径」那半条会红。
func TestAPIError_IncludesMethodAndPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"invalidParameter.user.notFound","message":"找不到该用户"}`))
	}))
	defer srv.Close()

	c := &Client{AppKey: "k", AppSecret: "SECRET-VALUE", HTTP: http.DefaultClient}
	var out struct{}
	err := c.doJSON(context.Background(), http.MethodPost,
		srv.URL+"/topapi/v2/user/list?access_token=corp-token-LEAK", nil, nil, &out)
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	for _, want := range []string{"POST", "/topapi/v2/user/list", "HTTP 404"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误文本缺少 %q：%s", want, err.Error())
		}
	}
	if strings.Contains(err.Error(), "corp-token-LEAK") {
		t.Fatalf("错误文本泄露了 query 里的 access_token：%s", err.Error())
	}
}

// TestAPIError_RequiredScopes 守住「缺失权限点」进错误文本。
//
// 钉钉在权限不足时的 message 只有一句「没有调用该接口的权限」，真正有用的是
// accessdenieddetail.requiredScopes——带上它，管理员可以直接拿权限点 code
// 去开发者后台搜，不必翻文档反推。
//
// 变异哨兵：把 doJSON 里的 `e.requiredScopes()` 后缀去掉，这条会红。
func TestAPIError_RequiredScopes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"Forbidden.AccessDenied.AccessTokenPermissionDenied",` +
			`"message":"没有调用该接口的权限",` +
			`"accessdenieddetail":{"requiredScopes":["Contact.User.Read","Contact.User.mobile"]}}`))
	}))
	defer srv.Close()

	c := &Client{AppKey: "k", AppSecret: "SECRET-VALUE", HTTP: http.DefaultClient}
	var out struct{}
	err := c.doJSON(context.Background(), http.MethodGet,
		srv.URL+"/v1.0/contact/users/me", nil, nil, &out)
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	for _, want := range []string{"Contact.User.Read", "Contact.User.mobile"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误文本缺少权限点 %q：%s", want, err.Error())
		}
	}
}

// TestAPIError_NoScopesField 守住「没有 accessdenieddetail 时不追加后缀」。
//
// 没有这条，requiredScopes() 把 nil 指针当成有值、或在空数组时拼出
// 「（缺失权限点：）」这种半截话，日志会误导人去后台搜不存在的权限点。
func TestAPIError_NoScopesField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"invalidParameter.code.expired","message":"code 已过期"}`))
	}))
	defer srv.Close()

	c := &Client{AppKey: "k", AppSecret: "SECRET-VALUE", HTTP: http.DefaultClient}
	var out struct{}
	err := c.doJSON(context.Background(), http.MethodGet,
		srv.URL+"/v1.0/oauth2/userAccessToken", nil, nil, &out)
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	if strings.Contains(err.Error(), "缺失权限点") {
		t.Fatalf("没有权限点字段时不应出现该后缀：%s", err.Error())
	}
}

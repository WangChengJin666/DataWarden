package dingtalk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

// TestExchangeCode_Success 守住两跳都能跑通，并且真的带上了 unionId=true。
//
// 变异哨兵：去掉 unionId=true 请求参数、或把头名写成 Authorization，
// 这个用例会因为 unionId 缺失而红。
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
	if gotUnionIDParam != "true" {
		t.Error("users/me 必须带 unionId=true，否则钉钉默认不返回 unionId")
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

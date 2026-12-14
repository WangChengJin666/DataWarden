package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/opensourceprj/datawarden/internal/model"
)

// 钉钉开放平台的三个端点前缀。
//
// 拆成三个而不是一个，是因为它们分属不同代的接口：
//   - login.dingtalk.com 是扫码授权页（浏览器访问）
//   - api.dingtalk.com  是新版 v1.0 接口（JSON、错误体带 code/message）
//   - oapi.dingtalk.com 是旧版 topapi 接口（通讯录在役接口仍在这里）
//
// 全部可注入，测试用 httptest 顶替。
const (
	DefaultAPIBase   = "https://api.dingtalk.com"
	DefaultOAuthBase = "https://login.dingtalk.com"
	DefaultOAPIBase  = "https://oapi.dingtalk.com"
)

// 请求超时。扫码登录是用户正在等的事，不能太长；
// 同步任务一次要拉很多页，用同一个值是为了不引入两套语义。
const defaultTimeout = 15 * time.Second

// 分页大小。钉钉 user/list 的 size 上限是 100。
const pageSize = 100

// 根部门 ID。钉钉的根部门恒为 1。
const rootDeptID = 1

// 分类错误。调用方据此决定 HTTP 状态码：
// 被拒（配置或权限问题）回 401/409，服务不可用回 502。
//
// **错误文本里绝不能带 access_token**：oapi 的 token 是 query 参数，
// http.Client 的错误串会把完整 URL 塞进 *url.Error，直接透传等于把凭据写进日志。
var (
	// ErrRejected 表示钉钉明确拒绝了这次请求（凭据错、code 过期、权限不足）。
	ErrRejected = errors.New("钉钉拒绝了本次请求")
	// ErrUnavailable 表示连不上钉钉（网络、超时、DNS）。
	ErrUnavailable = errors.New("钉钉服务暂时不可用")
	// ErrBadResponse 表示钉钉回了 HTTP 200 但内容不是预期 JSON。
	ErrBadResponse = errors.New("钉钉响应格式异常")
)

// Client 是钉钉开放平台客户端。
//
// 只做 HTTP 与数据搬运，**不做任何权限判定**（与 internal/adapter 同口径）：
// 能不能登录、这个手机号能不能建号，都由 store 与 handler 决定。
// 凭据由调用方构造时传入，客户端自己不读库、不读环境变量。
type Client struct {
	AppKey    string
	AppSecret string

	// CorpID 是企业标识（形如 ding8a33…）。**为空时行为与旧版完全一致**：
	// scope 只带 openid、授权页不限定组织、换 token 后不校验企业。
	//
	// 非空时授权地址会变成 scope=openid corpid + corpId=<本企业>，
	// 作用有两个：把授权页限定在本企业（跨企业账号扫码在授权页就被挡掉），
	// 以及让 userAccessToken 的响应带上 corpId，供 ExchangeCode 做企业一致性校验。
	CorpID string

	// HTTP 为空时用默认超时客户端。
	HTTP *http.Client

	// 三个端点前缀为空时用上面的默认值。
	APIBase   string
	OAuthBase string
	OAPIBase  string
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{
		Timeout:       defaultTimeout,
		CheckRedirect: denyUnsafeRedirect,
	}
}

// denyUnsafeRedirect 拒绝跨主机与降级重定向。
//
// Go 的 http.Client 只在重定向时剥离 Authorization / Cookie 等标准头，
// **不会**剥离自定义头，而 users/me 用的正是自定义头
// `x-acs-dingtalk-access-token`。钉钉若把请求 30x 到别的主机（或同主机降级成
// http），用户的 access token 会被原样、明文转发出去。
//
// scheme 也要比：只比 Host 拦不住 https → http 的同主机降级。
func denyUnsafeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 0 {
		first := via[0].URL
		if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
			return fmt.Errorf("%w：拒绝重定向到 %s://%s", ErrUnavailable, req.URL.Scheme, req.URL.Host)
		}
	}
	if len(via) >= 5 {
		return fmt.Errorf("%w：重定向次数过多", ErrUnavailable)
	}
	return nil
}

func (c *Client) apiBase() string   { return orDefault(c.APIBase, DefaultAPIBase) }
func (c *Client) oauthBase() string { return orDefault(c.OAuthBase, DefaultOAuthBase) }
func (c *Client) oapiBase() string  { return orDefault(c.OAPIBase, DefaultOAPIBase) }

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return strings.TrimRight(v, "/")
}

// AuthorizeURL 拼出扫码授权地址，前端拿它渲染二维码。
//
// scope 只要 openid：unionId / 手机号由 users/me 返回。
//
// **配了 CorpID 时 scope 追加 corpid 并带上 corpId 参数**（钉钉文档：
// 「corpId 用于指定用户需要选择的组织，scope 包含 corpid 时该参数存在意义」）。
// 这样跨企业的账号在授权页就被限定住，不会走到 users/me 才以
// invalidParameter.user.notFound 收场——那个错误文本完全看不出真正原因。
func (c *Client) AuthorizeURL(redirectURI, state string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.AppKey)
	q.Set("redirect_uri", redirectURI)
	scope := "openid"
	if c.CorpID != "" {
		scope = "openid corpid"
		q.Set("corpId", c.CorpID)
	}
	q.Set("scope", scope)
	q.Set("state", state)
	q.Set("prompt", "consent")
	return c.oauthBase() + "/oauth2/auth?" + q.Encode()
}

// tokenResp 是 /v1.0/oauth2/userAccessToken 的成功响应。
type tokenResp struct {
	AccessToken string `json:"accessToken"`
	ExpireIn    int    `json:"expireIn"`
	// CorpID 只在授权 scope 含 corpid 时返回（钉钉文档明确写了这一点）。
	// 它是企业标识，不是凭据，进日志安全。
	CorpID string `json:"corpId"`
}

// apiErrResp 是 v1.0 接口的错误体：非 2xx + {"code","message"}。
//
// accessdenieddetail.requiredScopes 是钉钉在「没有调用该接口的权限」时给出的
// **缺失权限点清单**。不带它，管理员只能看到一句「没有调用该接口的权限」，
// 得自己去翻文档反推缺的是哪一个；带上之后可以直接拿权限点 code 去后台搜。
//
// 权限点只是标识（如 Contact.User.Read），不是凭据，进日志是安全的。
type apiErrResp struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// 指针而不是值：钉钉大多数错误体里没有这个字段，用值结构体时
	// 判空要写成 `len(AccessDeniedDetail.RequiredScopes) == 0`，
	// 语义上与「根本没这个字段」混在一起，读的人分不清。
	AccessDeniedDetail *struct {
		RequiredScopes []string `json:"requiredScopes"`
	} `json:"accessdenieddetail"`
}

// maxRequiredScopes 限制回显的权限点个数。
//
// 钉钉异常时可能回一段超长内容；不加上限会把它们整段写进日志与用户可见的错误提示。
const maxRequiredScopes = 8

// requiredScopes 把缺失权限点整理成可直接追加到错误文本的后缀，没有时返回空串。
func (e apiErrResp) requiredScopes() string {
	if e.AccessDeniedDetail == nil {
		return ""
	}
	names := make([]string, 0, len(e.AccessDeniedDetail.RequiredScopes))
	for _, s := range e.AccessDeniedDetail.RequiredScopes {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if len(names) >= maxRequiredScopes {
			break
		}
		names = append(names, truncate(s, 100))
	}
	if len(names) == 0 {
		return ""
	}
	return "（缺失权限点：" + strings.Join(names, "、") + "）"
}

// userMeResp 是 /v1.0/contact/users/me 的响应。
type userMeResp struct {
	UnionID  string `json:"unionId"`
	Mobile   string `json:"mobile"`
	NickName string `json:"nickName"`
	OpenID   string `json:"openId"`
}

// ExchangeCode 用授权码换取扫码用户的身份。
//
// 两跳：code 换 userAccessToken，再用它调 users/me。
// **任何一跳失败都整体失败**，不返回半截身份——半截身份会被当成
// 「这个人没有 unionId」或「没有手机号」，进而走成拒绝或建号错误。
//
// 第二跳的地址是 `GET /v1.0/contact/users/{unionId}`，**路径参数传 `me`**：
// 钉钉文档写明「如需获取当前授权人的信息，unionId 参数可以传 me」。
// 扫码那一刻我们还不知道这个人的 unionId——它正是这个接口要返回的东西，
// 所以只能用 `me` 表示「就查当前 token 对应的授权人」。
//
// **不传 `?unionId=true`**：那是旧版接口的用法（当时 unionId 是布尔 query）。
// 新版文档里该接口只有 path 参数，unionId 直接随响应返回，没有这个 query。
// 留着它是我们代码里唯一还偏离官方文档的地方；去掉之后若钉钉真的不返回 unionId，
// 会明确报「未返回 unionId」，不会静默错绑——失败模式是安全的。
//
// **两跳的失败各自带标签**（「换取用户访问凭证失败」/「获取扫码用户信息失败」）。
// 不加标签时，两跳的报错在日志里长得一模一样（都是 `钉钉拒绝了本次请求：code message`），
// 排查的人得靠猜是凭据/回调地址错了，还是应用权限/授权范围没配对——这两类问题的修法完全不同。
// 标签用 %w 包住原错误，`errors.Is(err, ErrRejected)` 等分类判据不受影响。
func (c *Client) ExchangeCode(ctx context.Context, code string) (*model.DingTalkIdentity, error) {
	if strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("%w：缺少授权码", ErrRejected)
	}

	body, _ := json.Marshal(map[string]string{
		"clientId":     c.AppKey,
		"clientSecret": c.AppSecret,
		"code":         code,
		"grantType":    "authorization_code",
	})
	var tok tokenResp
	if err := c.doJSON(ctx, http.MethodPost, c.apiBase()+"/v1.0/oauth2/userAccessToken",
		nil, body, &tok); err != nil {
		return nil, fmt.Errorf("换取用户访问凭证失败：%w", err)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("换取用户访问凭证失败：%w：未返回访问凭证", ErrBadResponse)
	}
	// 企业一致性：配了 CorpID 而钉钉返回了另一个企业，说明扫码账号不属于本企业。
	//
	// 不在这里拦下的话，下一跳 users/me 会以 invalidParameter.user.notFound 收场，
	// 而那句「找不到该用户」完全看不出真正原因（实测踩过）。
	//
	// 钉钉没返回 corpId 时**不判**（scope 没带 corpid、或旧版行为）：
	// 宁可放行让下一跳去撞，也不要把「钉钉没给字段」误判成「人不对」。
	if c.CorpID != "" && tok.CorpID != "" && tok.CorpID != c.CorpID {
		return nil, fmt.Errorf("换取用户访问凭证失败：%w：扫码账号不属于本企业（钉钉返回 corpId=%s，平台配置 corpId=%s）",
			ErrRejected, truncate(tok.CorpID, 100), truncate(c.CorpID, 100))
	}

	// 头名是自定义的 x-acs-dingtalk-access-token，不是 Authorization: Bearer。
	meURL := c.apiBase() + "/v1.0/contact/users/me"
	var me userMeResp
	if err := c.doJSON(ctx, http.MethodGet, meURL,
		http.Header{"x-acs-dingtalk-access-token": []string{tok.AccessToken}}, nil, &me); err != nil {
		return nil, fmt.Errorf("获取扫码用户信息失败：%w", err)
	}
	if strings.TrimSpace(me.UnionID) == "" {
		// 没有 unionId 就没法绑定：宁可报错，也不能退化成按 openId 或手机号认人。
		return nil, fmt.Errorf("获取扫码用户信息失败：%w：未返回 unionId（请确认应用已开通通讯录个人信息读权限）", ErrRejected)
	}
	return &model.DingTalkIdentity{
		UnionID: strings.TrimSpace(me.UnionID),
		Mobile:  strings.TrimSpace(me.Mobile),
		Name:    strings.TrimSpace(me.NickName),
	}, nil
}

// oapiResp 是旧版 topapi 接口的统一外壳。
type oapiResp struct {
	ErrCode int             `json:"errcode"`
	ErrMsg  string          `json:"errmsg"`
	Result  json.RawMessage `json:"result"`
}

// getToken 取企业应用 access_token。
func (c *Client) getToken(ctx context.Context) (string, error) {
	q := url.Values{}
	q.Set("appkey", c.AppKey)
	q.Set("appsecret", c.AppSecret)
	var raw struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
	}
	if err := c.doJSON(ctx, http.MethodGet, c.oapiBase()+"/gettoken?"+q.Encode(), nil, nil, &raw); err != nil {
		return "", err
	}
	if raw.ErrCode != 0 {
		return "", fmt.Errorf("%w：gettoken errcode=%d %s", ErrRejected, raw.ErrCode, truncate(raw.ErrMsg, 200))
	}
	if raw.AccessToken == "" {
		return "", fmt.Errorf("%w：gettoken 未返回 access_token", ErrBadResponse)
	}
	return raw.AccessToken, nil
}

// subDeptResp 是 topapi/v2/department/listsubid 的 result。
type subDeptResp struct {
	DeptIDList []int64 `json:"dept_id_list"`
}

// userListResp 是 topapi/v2/user/list 的 result。
type userListResp struct {
	HasMore    bool  `json:"has_more"`
	NextCursor int64 `json:"next_cursor"`
	List       []struct {
		UserID  string `json:"userid"`
		UnionID string `json:"unionid"`
		Name    string `json:"name"`
	} `json:"list"`
}

// ListActiveUnionIDs 拉取组织架构内全部成员的 unionId。
//
// 逐部门分页遍历（根部门 1 + 各级子部门），因为 user/list 只返回本部门直属成员。
//
// **任何一页、任何一个部门失败都整体失败，不返回残缺集合**：
// 残缺集合在调用方眼里等价于「这些人都离职了」，会把他们全部停用。
// 「宁可今晚不同步，也不能误停一批人」是这条链路唯一正确的取舍。
//
// 不按 active 字段过滤：离职员工会被移出组织、不再出现在部门列表里；
// 而留在组织里的「未激活」成员从未登录过钉钉，也就不可能扫码建过号。
func (c *Client) ListActiveUnionIDs(ctx context.Context) (map[string]struct{}, error) {
	token, err := c.getToken(ctx)
	if err != nil {
		return nil, err
	}

	out := make(map[string]struct{})
	// 广度优先遍历部门树。用 visited 兜底：接口若返回环或重复部门，
	// 不加它会无限循环把整晚耗在这里。
	queue := []int64{rootDeptID}
	visited := map[int64]bool{rootDeptID: true}

	for len(queue) > 0 {
		dept := queue[0]
		queue = queue[1:]

		if err := c.collectDeptUsers(ctx, token, dept, out); err != nil {
			return nil, err
		}

		var subs subDeptResp
		if err := c.callOAPI(ctx, token, "/topapi/v2/department/listsubid",
			map[string]any{"dept_id": dept}, &subs); err != nil {
			return nil, err
		}
		for _, id := range subs.DeptIDList {
			if visited[id] {
				continue
			}
			visited[id] = true
			queue = append(queue, id)
		}
	}
	return out, nil
}

// collectDeptUsers 把一个部门下全部成员翻页加进 out。
func (c *Client) collectDeptUsers(ctx context.Context, token string, dept int64, out map[string]struct{}) error {
	cursor := int64(0)
	for {
		var page userListResp
		if err := c.callOAPI(ctx, token, "/topapi/v2/user/list", map[string]any{
			"dept_id": dept,
			"cursor":  cursor,
			"size":    pageSize,
			// **必须包含受限成员**：这个名单的用途是判断「谁离职了」，
			// 受限成员并没有离职。传 false 会把他们排除在外，于是这些人在平台上
			// 建过的账号会被当成离职停用——而他们明天还要用。
			"contain_access_limit": true,
		}, &page); err != nil {
			return err
		}
		for _, u := range page.List {
			id := strings.TrimSpace(u.UnionID)
			// 没有 unionId 的成员不可能在平台上绑定过账号，跳过即可。
			// 真正危险的「误停用」由调用方的「名单骤降」fail-safe 兜住。
			if id == "" {
				continue
			}
			out[id] = struct{}{}
		}
		if !page.HasMore {
			return nil
		}
		// 游标不前进就说明接口在原地打转，继续翻页会死循环。
		if page.NextCursor == cursor {
			return fmt.Errorf("%w：部门 %d 的分页游标没有前进", ErrBadResponse, dept)
		}
		cursor = page.NextCursor
	}
}

// callOAPI 调一次旧版 topapi 接口并解开 result。
func (c *Client) callOAPI(ctx context.Context, token, path string, body any, result any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal dingtalk request: %w", err)
	}
	var outer oapiResp
	u := c.oapiBase() + path + "?access_token=" + url.QueryEscape(token)
	if err := c.doJSON(ctx, http.MethodPost, u, nil, payload, &outer); err != nil {
		return err
	}
	if outer.ErrCode != 0 {
		return fmt.Errorf("%w：%s errcode=%d %s", ErrRejected, path, outer.ErrCode, truncate(outer.ErrMsg, 200))
	}
	// `len == 0` 远远不够：`"result": null` 的长度是 4，而 json.Unmarshal("null", &x)
	// **不报错也不改动 x**——于是「没有子部门」「本部门没有成员」会被当成正常结果，
	// ListActiveUnionIDs 拿到一份残缺名单却返回成功。残缺名单在调用方眼里等价于
	// 「这些人离职了」，会把他们全部停用，只剩「骤降一半」一道兜底。
	// 空对象 {} 同理：它不可能是任何 topapi 接口的合法 result。
	raw := bytes.TrimSpace(outer.Result)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte("{}")) {
		return fmt.Errorf("%w：%s 未返回 result", ErrBadResponse, path)
	}
	if err := json.Unmarshal(outer.Result, result); err != nil {
		return fmt.Errorf("%w：%s 的 result 无法解析", ErrBadResponse, path)
	}
	return nil
}

// doJSON 发一次请求并把响应体解进 out。
//
// 错误分类：
//   - 网络 / 超时 → ErrUnavailable
//   - 非 2xx      → ErrRejected（带钉钉的 code 与 message）
//   - 2xx 但不是 JSON → ErrBadResponse
//
// 响应体限长读取：钉钉异常时可能回一段 HTML，不截断会把它整段读进内存。
func (c *Client) doJSON(ctx context.Context, method, rawURL string, header http.Header, body []byte, out any) error {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		// 这里的错误是 *url.Error{Op:"parse", URL: rawURL}，Error() 会打印完整 URL：
		// getToken 的带 appsecret=，callOAPI 的带 access_token=。redactURLErr 必须覆盖这条路径。
		return fmt.Errorf("%w：build request: %s", ErrUnavailable, redactURLErr(err))
	}
	req.Header.Set("Content-Type", "application/json")
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}

	// **每次请求都装上重定向守卫**，而不是只在默认客户端上装：
	// 调用方注入自定义 http.Client（代理、链路追踪、测试替身）时，
	// 默认客户端里的 CheckRedirect 会被整个绕过，而 access token 走的是自定义头，
	// Go 不会替我们剥离——防护静默消失。浅拷贝一份再覆盖 CheckRedirect。
	cl := *c.httpClient()
	cl.CheckRedirect = denyUnsafeRedirect

	resp, err := cl.Do(req)
	if err != nil {
		// 不能带上 rawURL：oapi 的 token 是 query 参数，
		// http.Client 的错误串会把完整 URL 塞进 *url.Error。
		return fmt.Errorf("%w：%s", ErrUnavailable, redactURLErr(err))
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e apiErrResp
		_ = json.Unmarshal(raw, &e)
		// 带上**方法 + 路径 + 状态码**：同一个 handler 里可能调三四个钉钉接口
		// （换 token / users/me / gettoken / user/list），只打钉钉的 code 与 message 时，
		// 日志里分不清是哪一次调用失败的——而「凭据错」「权限没开」「人不在通讯录」
		// 的修法完全不同。
		//
		// 路径用 safePath 取，**绝不带 query**：oapi 的 access_token 与 gettoken 的
		// appsecret 都在 query 里，整段 URL 进日志等于把凭据写进日志。
		if e.Code == "" && e.Message == "" {
			return fmt.Errorf("%w：%s %s：HTTP %d", ErrRejected, method, safePath(rawURL), resp.StatusCode)
		}
		return fmt.Errorf("%w：%s %s（HTTP %d）：%s %s%s", ErrRejected, method, safePath(rawURL),
			resp.StatusCode, truncate(e.Code, 100), truncate(e.Message, 200), e.requiredScopes())
	}
	if err := json.Unmarshal(raw, out); err != nil {
		// **不回显响应体**：gettoken 的响应体里是企业 access_token，
		// userAccessToken 的响应体里是用户 access token。被网关截断或回半截 JSON 时，
		// 把 body 塞进错误文本等于把凭据写进日志（文件头注释承诺过不发生）。
		// 状态码、路径与 Content-Type 已经足够定位「谁在中间拦了一道」。
		return fmt.Errorf("%w：%s %s：HTTP %d 的响应不是合法 JSON（Content-Type=%s）",
			ErrBadResponse, method, safePath(rawURL), resp.StatusCode,
			truncate(resp.Header.Get("Content-Type"), 60))
	}
	return nil
}

// safePath 只取 URL 的路径部分，**绝不带 query**。
//
// oapi 的 access_token、gettoken 的 appsecret 都是 query 参数；
// users/me 的用户 token 走自定义头，不在 URL 里，所以路径本身是安全的。
// 解析失败时返回占位串而不是原始 URL——解析失败不代表原串里没有凭据。
func safePath(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Path == "" {
		return "(路径无法解析)"
	}
	return u.Path
}

// redactURLErr 只保留底层原因，去掉可能带凭据的 URL。
func redactURLErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Op + " " + ue.Err.Error()
	}
	return truncate(err.Error(), 200)
}

// truncate 按字节截断外部响应，避免把整段 HTML 带进日志与错误提示。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

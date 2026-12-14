package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/dingtalk"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// DingTalkSettingsReader 读取钉钉登录配置。
type DingTalkSettingsReader interface {
	GetSettings(ctx context.Context) (*model.DingTalkLoginSettings, error)
}

// DingTalkStateStore 管理扫码流程的一次性 state。
type DingTalkStateStore interface {
	NewState(ctx context.Context) (string, error)
	ConsumeState(ctx context.Context, state string) error
}

// DingTalkExchanger 是钉钉开放平台的最小能力面。
//
// 抽成接口是为了让 handler 的测试不依赖真实网络：钉钉拒绝、不可用、
// 响应异常这三类失败各要有用例单独覆盖。
type DingTalkExchanger interface {
	AuthorizeURL(redirectURI, state string) string
	ExchangeCode(ctx context.Context, code string) (*model.DingTalkIdentity, error)
}

// DingTalkAccountStore 是扫码登录在账号侧的落点。
type DingTalkAccountStore interface {
	ResolveLogin(ctx context.Context, id model.DingTalkIdentity) (*store.DingTalkLoginResult, error)
	SetInitialPassword(ctx context.Context, userID int64, hash string) (bool, error)
}

// DingTalkAuthHandler 提供扫码登录的三个接口。
//
// 登录链路**每次都现读配置**：管理员在页面上改凭据后立即生效，不必重启；
// 也因此配置不可用时只影响扫码，不影响密码登录。
type DingTalkAuthHandler struct {
	Settings DingTalkSettingsReader
	States   DingTalkStateStore
	Accounts DingTalkAccountStore
	Issuer   *auth.TokenIssuer
	// NewClient 按配置构造钉钉客户端。nil 表示未装配（扫码整体不可用）。
	NewClient func(appKey, appSecret string) DingTalkExchanger
}

type dingtalkLoginReq struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

type dingtalkSetPasswordReq struct {
	NewPassword string `json:"new_password"`
}

// Config 返回扫码登录是否可用，以及二维码地址与一次性 state。
//
// 公开接口（此时还没有身份）。**绝不回显 app_secret**：授权地址里只有
// app_key，那是公开的客户端标识。
func (h *DingTalkAuthHandler) Config(c *gin.Context) {
	cfg, err := h.Settings.GetSettings(c.Request.Context())
	if err != nil {
		log.Printf("dingtalk config: read settings: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取钉钉登录配置失败"})
		return
	}
	if !cfg.Active() {
		// 未启用就只回一个 false，登录页据此不渲染二维码。
		// 不回错误：这不是「出错了」，而是「本平台没开这个功能」。
		c.JSON(http.StatusOK, gin.H{"enabled": false})
		return
	}
	if h.NewClient == nil {
		// 「没装配工厂」是服务端装配缺失，不是「本平台没开这个功能」：
		// 回 200 {enabled:false} 会让登录页安静地不渲染二维码，管理员以为是
		// 自己没配好，去配置页反复检查，而真正的原因在装配里。
		// 与 Login 侧同一口径：装配缺失一律 503 + 日志。
		// 用 503 而不是 500：这是「功能暂时不可用」，不是「这次请求处理失败」，
		// 运维按 5xx 分档时能一眼分出来，前端也可以据此提示「稍后重试」。
		log.Printf("dingtalk config: client factory not wired")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "钉钉登录客户端未装配，请查看服务端日志"})
		return
	}

	client := h.NewClient(cfg.AppKey, cfg.AppSecret)
	if isNilExchanger(client) {
		// 工厂返回 nil（含「带类型的 nil 指针」）：authorize_url 拼不出来。
		// 不判空就是登录页照常显示二维码、扫完必然失败，而配置页一切正常——
		// 没人知道该去看装配。
		log.Printf("dingtalk config: client factory returned nil")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "钉钉登录客户端未装配，请查看服务端日志"})
		return
	}

	state, err := h.States.NewState(c.Request.Context())
	if err != nil {
		log.Printf("dingtalk config: new state: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成登录状态失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"enabled":       true,
		"authorize_url": client.AuthorizeURL(cfg.RedirectURI, state),
		"state":         state,
	})
}

// Login 用授权码换取平台令牌。
//
// 失败分档（状态码不能混）：
//   - 400 state 无效 / 缺参数：客户端该刷新二维码
//   - 401 钉钉拒绝授权码、账号已停用：用户该重扫或找管理员
//   - 409 手机号缺失 / 已被另一个钉钉身份绑定：需要管理员介入
//   - 502 钉钉服务不可用或响应异常：外部故障，稍后重试
//
// **任何分支都不回 403**：前端对 403 会 clearSession() 跳登录页，
// 业务性拒绝统一用 409。
func (h *DingTalkAuthHandler) Login(c *gin.Context) {
	var req dingtalkLoginReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式不正确，应为 JSON 对象"})
		return
	}
	code := strings.TrimSpace(req.Code)
	state := strings.TrimSpace(req.State)
	if code == "" || state == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少授权码或登录状态，请刷新二维码重试"})
		return
	}

	ctx := c.Request.Context()
	cfg, err := h.Settings.GetSettings(ctx)
	if err != nil {
		log.Printf("dingtalk login: read settings: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取钉钉登录配置失败"})
		return
	}
	if !cfg.Active() {
		c.JSON(http.StatusConflict, gin.H{"error": "钉钉登录未启用，请使用用户名密码登录"})
		return
	}
	if h.NewClient == nil {
		// 装配缺失一律 503：与 Config 同口径（见 Config 里的说明）。
		// 混在「未启用」里回 409，会让管理员去查钉钉后台，而不是查装配。
		log.Printf("dingtalk login: client factory not wired")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "钉钉登录客户端未装配，请稍后重试"})
		return
	}
	// 客户端必须**在消费 state 之前**构造并判空：state 是一次性的，
	// 构造失败时若已经消费过，用户刷新二维码也拿不到新的可用 state——
	// 一次装配故障会白烧掉一次登录机会。
	client := h.NewClient(cfg.AppKey, cfg.AppSecret)
	if isNilExchanger(client) {
		log.Printf("dingtalk login: client factory returned nil")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "钉钉登录客户端未装配，请稍后重试"})
		return
	}

	// 先消费 state 再换 code：state 无效时不必去打扰钉钉。
	//
	// 消费的是**trim 后**的值，与上面的空值校验同一口径：校验放过带首尾空白的
	// state、消费却用原值，会让请求白白通过校验再拿一个必然的 400。
	if err := h.States.ConsumeState(ctx, state); err != nil {
		if errors.Is(err, model.ErrOAuthStateInvalid) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "二维码已失效，请刷新后重试"})
			return
		}
		log.Printf("dingtalk login: consume state: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登录状态校验失败"})
		return
	}

	identity, err := client.ExchangeCode(ctx, code)
	if err != nil {
		switch {
		case errors.Is(err, dingtalk.ErrRejected):
			// 钉钉的原始 errmsg 可能带内部信息，只留在日志里。
			log.Printf("dingtalk login: rejected: %v", err)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "钉钉授权失败，请重新扫码"})
		case errors.Is(err, dingtalk.ErrUnavailable), errors.Is(err, dingtalk.ErrBadResponse):
			log.Printf("dingtalk login: upstream: %v", err)
			c.JSON(http.StatusBadGateway, gin.H{"error": "钉钉服务暂时不可用，请稍后重试"})
		default:
			log.Printf("dingtalk login: exchange: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "钉钉登录失败，请稍后重试"})
		}
		return
	}

	// 钉钉没给昵称时留一条日志：姓名只是展示字段，拿不到不该拒绝登录，
	// 但「所有人扫码后都没姓名」这种问题必须能在日志里一眼看到——
	// 上一次就是解析错了字段名（官方是 nick 不是 nickName），全程零报错。
	//
	// **不要把手机号 / unionId 写进这条日志**：手机号是个人信息，unionId 是
	// 跨应用稳定标识，两者都不该出现在会长期保留、可能被整体导出的服务日志里。
	// 而且此刻账号还不一定存在（新建分支在下面才落库），记「账号 X 将没有姓名」
	// 本身就是误导。要定位具体是谁，去审计日志按 actor 查那次 `auth.dingtalk_login`
	// （审计的 action 过滤是精确匹配，写别的名字一条都查不到）。
	if strings.TrimSpace(identity.Name) == "" {
		log.Printf("dingtalk login: 钉钉未返回昵称（users/me 的 nick 为空），该账号将没有姓名")
	}

	res, err := h.Accounts.ResolveLogin(ctx, *identity)
	if err != nil {
		switch {
		case errors.Is(err, model.ErrDingTalkUnionIDRequired):
			// 与手机号缺失分开：两者的修法完全不同，共用一个哨兵会让管理员
			// 照着错误的提示去钉钉后台排查。
			c.JSON(http.StatusConflict, gin.H{
				"error": "未能从钉钉获取到 unionId，无法识别身份，请联系管理员确认应用已开通通讯录权限",
			})
		case errors.Is(err, model.ErrDingTalkMobileRequired):
			c.JSON(http.StatusConflict, gin.H{
				"error": "未能从钉钉获取到手机号，无法创建账号，请联系管理员确认应用已开通通讯录个人信息读权限",
			})
		case errors.Is(err, model.ErrDingTalkMobileBoundToOther):
			c.JSON(http.StatusConflict, gin.H{
				"error": "该手机号已绑定另一个钉钉账号，请联系管理员处理",
			})
		case errors.Is(err, model.ErrLoginAccountInactive):
			c.JSON(http.StatusUnauthorized, gin.H{"error": "账号已停用，请联系管理员"})
		default:
			log.Printf("dingtalk login: resolve account: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "登录服务暂时不可用"})
		}
		return
	}

	tok, err := h.Issuer.Issue(res.UserID, res.Username, res.Role)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "issue token failed"})
		return
	}

	// 审计只在成功时写：登录失败可以无限重试，写进审计表会被刷爆。
	// 三条 action 各自留痕，建号与绑定是安全事件，不能只藏在登录记录里。
	obj := "user:" + itoaInt64(res.UserID)
	auditAccountEvent(c, res.UserID, res.Username, "auth.dingtalk_login", obj, map[string]any{
		"union_id": identity.UnionID,
		"created":  res.Created,
		"bound":    res.Bound,
	})
	if res.Created {
		auditAccountEvent(c, res.UserID, res.Username, "user.dingtalk_auto_create", obj, map[string]any{
			"username": res.Username,
			"union_id": identity.UnionID,
		})
	}
	if res.Bound {
		auditAccountEvent(c, res.UserID, res.Username, "user.dingtalk_bind", obj, map[string]any{
			"username": res.Username,
			"union_id": identity.UnionID,
		})
	}

	// username 必须回给前端：登录页的 setSession(token, username, role) 要写
	// 本地身份，菜单与路由守卫都靠它。扫码登录拿不到用户名（用户没输过），
	// 只能由后端给——少这个字段，登录成功后会话是「有 token 无身份」，
	// 菜单会坍缩成只有「日常查询」。
	c.JSON(http.StatusOK, gin.H{
		"token":             tok,
		"username":          res.Username,
		"role":              res.Role,
		"need_set_password": !res.PasswordSet,
	})
}

// SetPassword 给「尚未设置密码」的账号设置首个密码。
//
// 只对钉钉建出来、还没设过密码的账号开放：store 的 WHERE 里带着哨兵条件，
// 已有密码的账号命中 0 行，这里回 409 提示走「修改密码」——
// 绝不能让它变成一个绕开旧密码校验的改密入口。
func (h *DingTalkAuthHandler) SetPassword(c *gin.Context) {
	uid, username, _ := currentUser(c)
	if uid == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
		return
	}

	var req dingtalkSetPasswordReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式不正确，应为 JSON 对象"})
		return
	}
	if msg := validNewPassword(req.NewPassword); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	hash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		// 走到这里只可能是内部故障：长度与首尾空白已由 validNewPassword 拦过，
		// 而它现在按**字节**卡上限，bcrypt 的 72 字节硬限不会再被绕过。
		// 文案用中文：万一还是触发，管理员至少知道该看日志而不是让用户重试。
		log.Printf("dingtalk set password: hash: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "设置密码失败，请稍后重试"})
		return
	}

	ok, err := h.Accounts.SetInitialPassword(c.Request.Context(), uid, hash)
	if err != nil {
		log.Printf("dingtalk set password: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "设置密码失败，请稍后重试"})
		return
	}
	if !ok {
		c.JSON(http.StatusConflict, gin.H{"error": "该账号已设置过密码，请使用「修改密码」"})
		return
	}

	// detail 不能为 nil：BuildSummary 在空 map 时直接返回空串（查库 / 导出的 DBA
	// 会看到一条没有摘要的记录），而这条模板本身没有占位符，给个 username 就能渲染。
	auditAccountEvent(c, uid, username, "user.dingtalk_set_password", "user:"+itoaInt64(uid),
		map[string]any{"username": username})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// isNilExchanger 同时挡住 nil 接口与「带类型的 nil 指针」。
//
// `client == nil` 只对**接口本身**为 nil 成立；工厂返回 `(*impl)(nil)` 时接口里
// 带着类型信息，比较结果是非 nil，随后调用方法会直接 panic。扫码入口是公开
// 接口，panic 会被 gin.Recovery 兜成 500，但那条一次性 state 已经被烧掉了。
func isNilExchanger(c DingTalkExchanger) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return v.IsNil()
	}
	return false
}

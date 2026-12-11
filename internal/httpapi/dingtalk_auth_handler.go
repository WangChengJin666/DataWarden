package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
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
	if !cfg.Active() || h.NewClient == nil {
		// 未启用就只回一个 false，登录页据此不渲染二维码。
		// 不回错误：这不是「出错了」，而是「本平台没开这个功能」。
		c.JSON(http.StatusOK, gin.H{"enabled": false})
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
		"authorize_url": h.NewClient(cfg.AppKey, cfg.AppSecret).AuthorizeURL(cfg.RedirectURI, state),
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
	if strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.State) == "" {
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
	if !cfg.Active() || h.NewClient == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "钉钉登录未启用，请使用用户名密码登录"})
		return
	}

	// 先消费 state 再换 code：state 无效时不必去打扰钉钉。
	if err := h.States.ConsumeState(ctx, req.State); err != nil {
		if errors.Is(err, model.ErrOAuthStateInvalid) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "二维码已失效，请刷新后重试"})
			return
		}
		log.Printf("dingtalk login: consume state: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登录状态校验失败"})
		return
	}

	identity, err := h.NewClient(cfg.AppKey, cfg.AppSecret).ExchangeCode(ctx, req.Code)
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

	res, err := h.Accounts.ResolveLogin(ctx, *identity)
	if err != nil {
		switch {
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
		c.JSON(http.StatusInternalServerError, gin.H{"error": "hash password failed"})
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

	auditAccountEvent(c, uid, username, "user.dingtalk_set_password", "user:"+itoaInt64(uid), nil)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// TokenStore 是令牌接口需要的最小存储能力。
type TokenStore interface {
	Create(ctx context.Context, t *model.AccessToken, hash string) (int64, error)
	ListByUser(ctx context.Context, userID int64) ([]model.AccessToken, error)
	// ListAll 返回全平台令牌与归属人（登录名 + 姓名），仅超管路径调用。
	ListAll(ctx context.Context, limit int) ([]model.AccessToken, map[int64]model.TokenOwner, error)
	// Get 取一条未删除的令牌；userID=0 表示不校验归属（超管用）。
	Get(ctx context.Context, id, userID int64) (*model.AccessToken, error)
	// Delete 物理删除一条令牌。userID=0 表示不校验归属（超管代删）。
	Delete(ctx context.Context, id, userID int64) error
	// SetDisabled 禁用 / 启用一条令牌，仅超管路径调用。
	SetDisabled(ctx context.Context, id int64, disabled bool) error
}

// TokenUserLookup 是令牌接口需要的用户查询（创建令牌要验当前密码）。
type TokenUserLookup interface {
	FindByUsername(ctx context.Context, username string) (id int64, hash, role string, err error)
}

// TokenHandler 提供个人访问令牌的管理接口。
//
// 为什么不并进 UserHandler：UserHandler 的所有路由都挂 requireSuperAdminMiddleware，
// 而令牌是**每个人管理自己的**。放进去的话，要么超管之外的人用不了，
// 要么有人给它开一个不加中间件的口子——两种都容易在后续改动里出错。
//
// 权限口径（两层：路由中间件 + handler 内再判一次）：
//   - /tokens/mine 系列：只能碰自己的令牌，别人的 id 一律 404（不是 403，
//     前端拦截器会把 403 当掉线并清会话）；
//   - /admin/tokens 系列：仅 superadmin，可以禁用/启用、删除**任何人的**令牌。
//
// 注意超管那张表**不能**复用 /tokens/:id 的语义：那条路径把 userID 绑死在
// 当前登录人身上，超管点别人的令牌只会得到 404。
type TokenHandler struct {
	Store TokenStore
	Users TokenUserLookup
	// TTLDays 是创建时若未指定有效天数所用的默认值。0 表示用模型默认值。
	TTLDays int
}

type createTokenReq struct {
	Name     string `json:"name" binding:"required"`
	TTLDays  int    `json:"ttl_days"`
	Password string `json:"password" binding:"required"`
}

// Create 创建一条令牌。**响应里的明文只会出现这一次**，之后任何接口都拿不到。
//
// 必须校验当前密码：令牌是长期凭证（默认 90 天），一个被别人短暂借用过的
// 浏览器会话不应该能直接签发一份长期后门。这与「改密码要验旧密码」同口径。
func (h *TokenHandler) Create(c *gin.Context) {
	uid, username, _ := currentUser(c)
	if uid == 0 || username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var req createTokenReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !model.ValidTokenName(req.Name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "令牌名称必填，且不超过 64 个字符"})
		return
	}
	days := req.TTLDays
	if days == 0 {
		days = h.TTLDays
	}
	if days == 0 {
		days = model.DefaultTokenTTLDays
	}
	if !model.ValidTokenTTLDays(days) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "有效期必须在 1 到 365 天之间"})
		return
	}

	id, hash, _, err := h.Users.FindByUsername(c.Request.Context(), username)
	if err != nil || id != uid {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	if !auth.VerifyPassword(hash, req.Password) {
		// 密码错误用 400 而不是 401：这里是已登录会话里的二次确认，
		// 401 会让前端拦截器把用户踢回登录页（client.ts 对 401 同样清会话）。
		c.JSON(http.StatusBadRequest, gin.H{"error": "密码错误"})
		return
	}

	raw, prefix, tokenHash, err := auth.GenerateAccessToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	tok := &model.AccessToken{
		UserID:    uid,
		Name:      req.Name,
		Prefix:    prefix,
		ExpiresAt: time.Now().Add(time.Duration(days) * 24 * time.Hour),
	}
	newID, err := h.Store.Create(c.Request.Context(), tok, tokenHash)
	if err != nil {
		if errors.Is(err, store.ErrTokenLimitReached) {
			// 409 而不是 403：这是业务性拒绝（数量到上限），不是身份问题。
			c.JSON(http.StatusConflict, gin.H{"error": "可用的令牌已达 10 个，请先删除不用的"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	auditEvent(c, uid, username, "token.create", 0, map[string]any{
		"name":       req.Name,
		"prefix":     prefix,
		"expires_at": tok.ExpiresAt.Format(time.RFC3339),
		"ttl_days":   days,
	})
	// token 字段只在这次响应里出现
	c.JSON(http.StatusCreated, gin.H{
		"id":         newID,
		"name":       req.Name,
		"prefix":     prefix,
		"token":      raw,
		"expires_at": tok.ExpiresAt,
	})
}

// ListMine 返回自己的令牌，按「可用在前、新在前」排序。
//
// 已删除的不在列表里（行已经删掉了），已禁用的在——本人需要看到
// 「这条被管理员停了」，否则会以为是自己配置坏了。
func (h *TokenHandler) ListMine(c *gin.Context) {
	uid, _, _ := currentUser(c)
	items, err := h.Store.ListByUser(c.Request.Context(), uid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	// store 已经按 disabled_at / revoked_at NULLS FIRST 排过，这里只做展示稳定化：
	// 可用的按 id 倒序，失效的（禁用/撤销）按 id 倒序排在后面。
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		ai, bi := !a.Active(time.Now()), !b.Active(time.Now())
		if ai != bi {
			return !ai
		}
		return a.ID > b.ID
	})
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// DeleteMine 删除自己的令牌（物理删除）。别人的 id 返回 404。
//
// 删除前先 Get 一次：DELETE 不返回被删的行，而审计需要记下
// 「删掉的是哪一条（名字、前缀）」。查不到就是 404，也顺带完成归属校验。
func (h *TokenHandler) DeleteMine(c *gin.Context) {
	uid, username, _ := currentUser(c)
	id, ok := parseTokenID(c)
	if !ok {
		return
	}
	tok, err := h.Store.Get(c.Request.Context(), id, uid)
	if err != nil {
		writeTokenStoreError(c, err)
		return
	}
	if err := h.Store.Delete(c.Request.Context(), id, uid); err != nil {
		writeTokenStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "token.delete", 0, map[string]any{
		"token_id": id,
		"name":     tok.Name,
		"prefix":   tok.Prefix,
	})
	c.Status(http.StatusNoContent)
}

// AdminDelete 超管删除任意令牌。不存在返回 404，重复删除也返回 404
// （行真的没了，与「已删除」的状态无从区分，这是物理删除的必然结果）。
func (h *TokenHandler) AdminDelete(c *gin.Context) {
	_, actor, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	id, ok := parseTokenID(c)
	if !ok {
		return
	}
	tok, err := h.Store.Get(c.Request.Context(), id, 0)
	if err != nil {
		writeTokenStoreError(c, err)
		return
	}
	if err := h.Store.Delete(c.Request.Context(), id, 0); err != nil {
		writeTokenStoreError(c, err)
		return
	}
	// 记下**归属人**：超管代删别人的令牌是敏感动作，
	// 只记「删了 token 7」无法回答「停了谁的外挂」。
	auditAccountEvent(c, tok.UserID, actor, "token.delete",
		"user:"+itoaInt64(tok.UserID), map[string]any{
			"token_id": tok.ID,
			"name":     tok.Name,
			"prefix":   tok.Prefix,
			"by_admin": true,
		})
	c.Status(http.StatusNoContent)
}

// AdminDisable 超管禁用 / 启用任意令牌。body: {"disabled": true|false}
//
// 为什么不给本人开放「启用」：本人看到被禁用就该知道要换一个令牌，
// 允许他一点又点回来，等于把管理员的处置架空。
func (h *TokenHandler) AdminDisable(c *gin.Context) {
	_, actor, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	id, ok := parseTokenID(c)
	if !ok {
		return
	}
	var req struct {
		Disabled *bool `json:"disabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	// 用指针：字段缺失与显式 false 是两件事，前者是调用方写错了，
	// 静默当成「启用」会让一次误发的请求把禁用悄悄解除。
	if req.Disabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "disabled 字段必填"})
		return
	}
	tok, err := h.Store.Get(c.Request.Context(), id, 0)
	if err != nil {
		writeTokenStoreError(c, err)
		return
	}
	if err := h.Store.SetDisabled(c.Request.Context(), id, *req.Disabled); err != nil {
		writeTokenStoreError(c, err)
		return
	}
	action := "token.enable"
	if *req.Disabled {
		action = "token.disable"
	}
	auditAccountEvent(c, tok.UserID, actor, action,
		"user:"+itoaInt64(tok.UserID), map[string]any{
			"token_id": tok.ID,
			"name":     tok.Name,
			"prefix":   tok.Prefix,
		})
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// adminTokenItem 在令牌之上补归属人，供全平台列表直接显示「谁的令牌」。
//
// 归属人必须**行内**带出：早期版本是把 usernames 作为一张并列的 map 一起返回，
// 前端只取了 items、丢掉了那张表，界面上就只剩 `#<user_id>`（实测）。
// 并列结构天然鼓励「忘记合并」，所以改成每行自带。
type adminTokenItem struct {
	model.AccessToken
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}

// ListAll 列出全平台令牌，仅 superadmin（路由与 handler 双校验）。
func (h *TokenHandler) ListAll(c *gin.Context) {
	if _, _, ok := requireSuperAdmin(c); !ok {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, owners, err := h.Store.ListAll(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	// 变异哨兵：把行内的 username / display_name 去掉（退回并列 map 或只回 items），
	// TestToken_AdminListAllCarriesOwner 会红。
	out := make([]adminTokenItem, 0, len(items))
	names := make(map[int64]string, len(owners))
	for _, t := range items {
		owner := owners[t.UserID]
		out = append(out, adminTokenItem{
			AccessToken: t,
			Username:    owner.Username,
			DisplayName: owner.DisplayName,
		})
		names[t.UserID] = owner.Username
	}
	// usernames 保留只为兼容旧版前端；新的口径一律读 items[i].username / display_name。
	c.JSON(http.StatusOK, gin.H{"items": out, "usernames": names})
}

// parseTokenID 解析路径里的令牌 id，失败时已写好 400。
func parseTokenID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return 0, false
	}
	return id, true
}

// writeTokenStoreError 把令牌存储错误翻成 HTTP 响应。
//
// 一律 404 而不是 403：别人的令牌与不存在的令牌必须给同一个答案，
// 否则「这个 id 存在但不是你的」本身就是一条情报。
func writeTokenStoreError(c *gin.Context, err error) {
	if errors.Is(err, store.ErrTokenNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "令牌不存在"})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
}

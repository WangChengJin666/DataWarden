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
	ListAll(ctx context.Context, limit int) ([]model.AccessToken, map[int64]string, error)
	Revoke(ctx context.Context, id, userID int64) error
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
// 权限口径：
//   - /tokens/mine 系列：只能碰自己的令牌，别人的 id 一律 404（不是 403，
//     前端拦截器会把 403 当掉线并清会话）；
//   - /admin/tokens：仅 superadmin，只读，用于排查「谁签了几个令牌」。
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
			c.JSON(http.StatusConflict, gin.H{"error": "未撤销的令牌已达 10 个，请先撤销不用的"})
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

// ListMine 返回自己的令牌（含已撤销），按「未撤销在前、新在前」排序。
func (h *TokenHandler) ListMine(c *gin.Context) {
	uid, _, _ := currentUser(c)
	items, err := h.Store.ListByUser(c.Request.Context(), uid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	// store 已经按 revoked_at NULLS FIRST 排过，这里只做展示稳定化：
	// 已撤销的按撤销时间倒序，未撤销的按 id 倒序。
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if (a.RevokedAt == nil) != (b.RevokedAt == nil) {
			return a.RevokedAt == nil
		}
		if a.RevokedAt != nil && b.RevokedAt != nil {
			return a.RevokedAt.After(*b.RevokedAt)
		}
		return a.ID > b.ID
	})
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// Revoke 撤销自己的令牌。别人的 id 返回 404。
func (h *TokenHandler) Revoke(c *gin.Context) {
	uid, username, _ := currentUser(c)
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if err := h.Store.Revoke(c.Request.Context(), id, uid); err != nil {
		if errors.Is(err, store.ErrTokenNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "令牌不存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	auditEvent(c, uid, username, "token.revoke", 0, map[string]any{"token_id": id})
	c.Status(http.StatusNoContent)
}

// ListAll 列出全平台令牌，仅 superadmin（路由与 handler 双校验）。
func (h *TokenHandler) ListAll(c *gin.Context) {
	if _, _, ok := requireSuperAdmin(c); !ok {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	items, names, err := h.Store.ListAll(c.Request.Context(), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "usernames": names})
}

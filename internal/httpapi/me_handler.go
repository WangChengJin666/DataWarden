package httpapi

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
)

// ProfileLookup 是「我是谁」需要的最小存储能力。
//
// 单独定义而不用整个 UserStore：这条路径对**所有角色**开放，
// 只依赖一个方法能让「它读了什么」在签名上一目了然，
// 测试里也不必为它实现整套账号管理接口。
type ProfileLookup interface {
	Get(ctx context.Context, id int64) (*model.UserView, error)
}

// MeHandler 提供「当前登录者是谁」。
//
// 为什么不让前端继续用登录时写进 localStorage 的 username：
// 姓名是会被超管改的展示字段，登录那一刻的快照会过期——
// 管理员改了名字，侧边栏还显示旧的，直到用户重新登录。
// 现查现用，姓名改了立刻生效。
//
// 角色以**库里当前值**为准返回，但前端菜单仍按本地会话渲染：
// 这条接口只负责展示，不承担鉴权（鉴权在后端每一处判定里）。
type MeHandler struct {
	Users ProfileLookup
}

// Get 返回当前登录者的 id / 用户名 / 姓名 / 角色。
func (h *MeHandler) Get(c *gin.Context) {
	uid, _, _ := currentUser(c)
	if uid == 0 {
		// 走到这里说明路由没挂 AuthMiddleware。按未鉴权处理，
		// 不要用一个 0 去查库——那会得到一句莫名其妙的 404。
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
		return
	}

	v, err := h.Users.Get(c.Request.Context(), uid)
	if err != nil {
		writeStoreError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":           v.ID,
		"username":     v.Username,
		"display_name": v.DisplayName,
		"role":         string(v.Role),
	})
}

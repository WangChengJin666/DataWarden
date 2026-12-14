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
// **刻意不返回 role**：这条接口只负责展示，鉴权在后端每一处判定里，
// 而前端菜单按登录时写进本地会话的角色渲染。返回库里当前的角色会造出
// 第二个口径——它与 token 里的角色可能不同（超管刚把人降级），却看不出
// 哪个才是菜单该用的，将来有人拿它渲染菜单就会得到一个「菜单变了、
// 权限没变」的半吊子状态。要让角色现查现用，得连鉴权一起改，不是这里加个字段。
type MeHandler struct {
	Users ProfileLookup
}

// Get 返回当前登录者的 id / 用户名 / 姓名。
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
	})
}

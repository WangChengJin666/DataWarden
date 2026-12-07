package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// EnvStore 是环境持久化的最小接口（便于 handler 测试用内存替身）。
type EnvStore interface {
	List(ctx context.Context) ([]model.DatasourceEnv, error)
	Get(ctx context.Context, id int64) (*model.DatasourceEnv, error)
	Create(ctx context.Context, e *model.DatasourceEnv) (int64, error)
	Update(ctx context.Context, id int64, name string, sort int) error
	Delete(ctx context.Context, id int64) error
}

// DatasourceEnvHandler 维护数据源的环境标签，仅 DBA / superadmin。
type DatasourceEnvHandler struct {
	Store EnvStore
}

type envReq struct {
	Name string `json:"name" binding:"required"`
	Sort int    `json:"sort"`
}

// maxEnvNameRunes 是环境名的字数上限。
//
// 这个名字会出现在数据源列表、工单列表、通知正文里，太长会把列撑坏；
// 而且它们本质上只是一个标签。用 rune 数而不是字节数：
// 「预发布」三个汉字是 9 字节，按字节算会在 7 个字时就拒掉。
const maxEnvNameRunes = 20

func (h *DatasourceEnvHandler) List(c *gin.Context) {
	items, err := h.Store.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (h *DatasourceEnvHandler) Create(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	var req envReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > maxEnvNameRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "环境名必填，且不超过 20 字"})
		return
	}
	id, err := h.Store.Create(c.Request.Context(), &model.DatasourceEnv{Name: name, Sort: req.Sort})
	if err != nil {
		writeEnvStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "env.create", 0, map[string]any{
		"env_id": id, "name": name, "sort": req.Sort,
	})
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

func (h *DatasourceEnvHandler) Update(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var req envReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > maxEnvNameRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "环境名必填，且不超过 20 字"})
		return
	}
	if err := h.Store.Update(c.Request.Context(), id, name, req.Sort); err != nil {
		writeEnvStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "env.update", 0, map[string]any{
		"env_id": id, "name": name, "sort": req.Sort,
	})
	c.JSON(http.StatusOK, gin.H{"id": id})
}

func (h *DatasourceEnvHandler) Delete(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	if err := h.Store.Delete(c.Request.Context(), id); err != nil {
		writeEnvStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "env.delete", 0, map[string]any{"env_id": id})
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

// writeEnvStoreError 把环境 store 的哨兵错误映射成状态码。
//
// **业务性拒绝一律 409，不用 403**：web/src/api/client.ts 对 403 会
// clearSession() 跳登录，把「这个环境还有数据源在用」报成 403 等于把 DBA 踢下线。
// 与工单侧、授权申请侧同一口径。
func writeEnvStoreError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrEnvNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "环境不存在"})
	case errors.Is(err, store.ErrEnvNameTaken):
		c.JSON(http.StatusConflict, gin.H{"error": "环境名已存在，请换一个"})
	case errors.Is(err, store.ErrEnvInUse):
		// 不写「还有数据源在用」：count 只统计 datasource，而
		// change_ticket_promotion.from_env_id / to_env_id 同样引用环境表
		// （迁移 0025），流转记录也会让删除撞外键。说死是哪一种会把用户
		// 引去一个查不到问题的方向。
		c.JSON(http.StatusConflict, gin.H{"error": "还有数据源或流转记录在用这个环境，请先把它们改到别的环境"})
	case errors.Is(err, store.ErrEnvBuiltin):
		c.JSON(http.StatusConflict, gin.H{"error": "「未分类」是内置环境，不能改名或删除（可以改排序）"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	}
}

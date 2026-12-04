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

// DSGroupStore 是实例组持久化的最小接口。
type DSGroupStore interface {
	List(ctx context.Context) ([]model.DSGroup, error)
	Create(ctx context.Context, g *model.DSGroup) (int64, error)
	Update(ctx context.Context, id int64, name, description string) error
	Delete(ctx context.Context, id int64) error
}

// DSGroupHandler 维护实例组（「同一个应用库的多个环境」），仅 DBA / superadmin。
type DSGroupHandler struct {
	Store DSGroupStore
}

type dsGroupReq struct {
	Name        string `json:"name" binding:"required"`
	Description string `json:"description"`
}

func (h *DSGroupHandler) List(c *gin.Context) {
	items, err := h.Store.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (h *DSGroupHandler) Create(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	var req dsGroupReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > maxEnvNameRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "实例组名必填，且不超过 20 字"})
		return
	}
	id, err := h.Store.Create(c.Request.Context(), &model.DSGroup{
		Name: name, Description: strings.TrimSpace(req.Description),
	})
	if err != nil {
		writeDSGroupStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "dsgroup.create", 0, map[string]any{
		"group_id": id, "name": name,
	})
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

func (h *DSGroupHandler) Update(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	var req dsGroupReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > maxEnvNameRunes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "实例组名必填，且不超过 20 字"})
		return
	}
	if err := h.Store.Update(c.Request.Context(), id, name, strings.TrimSpace(req.Description)); err != nil {
		writeDSGroupStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "dsgroup.update", 0, map[string]any{
		"group_id": id, "name": name,
	})
	c.JSON(http.StatusOK, gin.H{"id": id})
}

func (h *DSGroupHandler) Delete(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	if err := h.Store.Delete(c.Request.Context(), id); err != nil {
		writeDSGroupStoreError(c, err)
		return
	}
	auditEvent(c, uid, username, "dsgroup.delete", 0, map[string]any{"group_id": id})
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

// writeDSGroupStoreError 同 writeEnvStoreError：业务拒绝一律 409。
func writeDSGroupStoreError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrDSGroupNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "实例组不存在"})
	case errors.Is(err, store.ErrDSGroupNameTaken):
		c.JSON(http.StatusConflict, gin.H{"error": "实例组名已存在，请换一个"})
	case errors.Is(err, store.ErrDSGroupInUse):
		c.JSON(http.StatusConflict, gin.H{"error": "还有数据源属于这个实例组，请先解除它们的归属"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	}
}

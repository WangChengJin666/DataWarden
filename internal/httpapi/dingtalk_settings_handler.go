package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// DingTalkSettingsUpdater 是配置写路径需要的最小能力。
type DingTalkSettingsUpdater interface {
	UpdateSettings(ctx context.Context, cfg *model.DingTalkLoginSettings, by int64) error
	ClearCredentials(ctx context.Context, by int64) error
}

// DingTalkSyncRunner 是手动触发同步的能力（可为 nil）。
type DingTalkSyncRunner interface {
	RunOnce(ctx context.Context) (int, error)
}

// DingTalkSettingsHandler 管理钉钉登录配置与手动同步。
//
// 权限刻意只给 superadmin，与通知配置同口径：这对凭据能直接换取企业成员身份，
// 比群机器人 webhook 更敏感；dba 已经是「审批人 + 数据源管理者」，
// 再掌握登录入口的凭据，等于让他能决定「谁进得来」。
//
// 凭据永不出接口：GET 只回 has_app_key / has_app_secret，
// 明文只在保存时进入、换取身份时读取。页面上的输入框永远是空的，
// 空值表示「不修改」——与 notify_config_handler 完全同一套约定。
type DingTalkSettingsHandler struct {
	Settings DingTalkSettingsReader
	Updater  DingTalkSettingsUpdater
	Syncer   DingTalkSyncRunner
}

// dingtalkSettingsReq 是保存请求。
//
// **刻意不加 binding:"required"**：凭据留空是合法语义（不修改），
// 加 required 会让「只改一下回调地址」变成 400。
type dingtalkSettingsReq struct {
	Enabled bool `json:"enabled"`
	// AppKey / AppSecret 留空表示不修改。
	AppKey    string `json:"app_key"`
	AppSecret string `json:"app_secret"`
	// RedirectURI 不是秘密，页面上回显着，空串就是清空。
	RedirectURI string `json:"redirect_uri"`
	SyncEnabled bool   `json:"sync_enabled"`
	SyncHour    int    `json:"sync_hour"`
	// Clear 为 true 时清空凭据并关闭登录。
	Clear bool `json:"clear"`
}

type dingtalkSettingsResp struct {
	Enabled      bool   `json:"enabled"`
	RedirectURI  string `json:"redirect_uri"`
	SyncEnabled  bool   `json:"sync_enabled"`
	SyncHour     int    `json:"sync_hour"`
	HasAppKey    bool   `json:"has_app_key"`
	HasAppSecret bool   `json:"has_app_secret"`
	// Active 表示「此刻真的能扫码登录」，页面据此提示「已保存但不可用」。
	Active        bool       `json:"active"`
	LastSyncAt    *time.Time `json:"last_sync_at,omitempty"`
	LastSyncCount int        `json:"last_sync_count"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

func dingtalkSettingsView(s *model.DingTalkLoginSettings) dingtalkSettingsResp {
	return dingtalkSettingsResp{
		Enabled:       s.Enabled,
		RedirectURI:   s.RedirectURI,
		SyncEnabled:   s.SyncEnabled,
		SyncHour:      s.SyncHour,
		HasAppKey:     s.AppKey != "",
		HasAppSecret:  s.AppSecret != "",
		Active:        s.Active(),
		LastSyncAt:    s.LastSyncAt,
		LastSyncCount: s.LastSyncCount,
		UpdatedAt:     s.UpdatedAt,
	}
}

// Get 返回当前配置（不含凭据值）。
func (h *DingTalkSettingsHandler) Get(c *gin.Context) {
	if _, _, ok := requireSuperAdmin(c); !ok {
		return
	}
	s, err := h.Settings.GetSettings(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取钉钉登录配置失败"})
		return
	}
	c.JSON(http.StatusOK, dingtalkSettingsView(s))
}

// Update 保存配置。
//
// 地址与小时数在落库前校验：填错的回调地址只会让每次扫码都失败，
// 而「保存成功」会让管理员以为配好了。
func (h *DingTalkSettingsHandler) Update(c *gin.Context) {
	uid, username, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	var req dingtalkSettingsReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}

	appKey := strings.TrimSpace(req.AppKey)
	appSecret := strings.TrimSpace(req.AppSecret)
	redirect := strings.TrimSpace(req.RedirectURI)
	if redirect != "" {
		if err := checkHTTPURL("回调地址", redirect); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if req.SyncHour < 0 || req.SyncHour > 23 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "同步时间必须是 0 到 23 之间的整数小时"})
		return
	}

	ctx := c.Request.Context()
	before, err := h.Settings.GetSettings(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取钉钉登录配置失败"})
		return
	}

	if req.Clear {
		if err := h.Updater.ClearCredentials(ctx, uid); err != nil {
			writeDingTalkStoreError(c, err, "清空钉钉凭据失败")
			return
		}
	} else {
		if err := h.Updater.UpdateSettings(ctx, &model.DingTalkLoginSettings{
			Enabled:     req.Enabled,
			AppKey:      appKey,
			AppSecret:   appSecret,
			RedirectURI: redirect,
			SyncEnabled: req.SyncEnabled,
			SyncHour:    req.SyncHour,
		}, uid); err != nil {
			writeDingTalkStoreError(c, err, "保存钉钉登录配置失败")
			return
		}
	}

	after, err := h.Settings.GetSettings(ctx)
	if err != nil {
		// 落库已成功、只是读不回来：按请求里的值回一个视图，别让页面显示旧值。
		after = &model.DingTalkLoginSettings{
			Enabled: req.Enabled && !req.Clear, AppKey: appKey, AppSecret: appSecret,
			RedirectURI: redirect, SyncEnabled: req.SyncEnabled, SyncHour: req.SyncHour,
		}
	}

	// 审计只记「有没有 / 变没变」，绝不记值：审计日志的读取者比配置页宽得多，
	// 一条 app_secret 写进去就再也收不回来。
	auditAccountEvent(c, uid, username, "dingtalk.config", "dingtalk:1", map[string]any{
		"enabled":            after.Enabled,
		"has_app_key":        after.AppKey != "",
		"has_app_secret":     after.AppSecret != "",
		"app_key_changed":    appKey != "",
		"app_secret_changed": appSecret != "",
		"cleared":            req.Clear,
		"sync_enabled":       after.SyncEnabled,
		"sync_hour":          after.SyncHour,
		"active":             after.Active(),
		"before_enabled":     before.Enabled,
	})

	c.JSON(http.StatusOK, dingtalkSettingsView(after))
}

// Sync 手动触发一次离职同步（仅 superadmin）。
//
// 存在的意义是让管理员**不必等到晚上**就能验证配置是否正确：
// 凭据错、权限没开通这类问题只有在真正拉一次名单时才会暴露。
func (h *DingTalkSettingsHandler) Sync(c *gin.Context) {
	uid, username, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	if h.Syncer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "同步任务未装配"})
		return
	}
	n, err := h.Syncer.RunOnce(c.Request.Context())
	if err != nil {
		log.Printf("dingtalk manual sync: %v", err)
		auditAccountEvent(c, uid, username, "dingtalk.config", "dingtalk:1", map[string]any{
			"manual_sync": true,
			"ok":          false,
		})
		// 名单异常与拉取失败都不是「服务端坏了」，但对管理员来说都是「这次没同步」，
		// 用 502 表示外部依赖不可用，文案里带上原因（已脱敏）。
		c.JSON(http.StatusBadGateway, gin.H{"error": "同步未执行：" + err.Error()})
		return
	}
	auditAccountEvent(c, uid, username, "dingtalk.config", "dingtalk:1", map[string]any{
		"manual_sync": true,
		"ok":          true,
		"disabled":    n,
	})
	c.JSON(http.StatusOK, gin.H{"disabled": n})
}

// writeDingTalkStoreError 把配置存储的错误翻成可读提示。
func writeDingTalkStoreError(c *gin.Context, err error, fallback string) {
	if errors.Is(err, store.ErrDingTalkSettingsRowMissing) {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "钉钉登录配置行不存在（dingtalk_login_settings 的种子行缺失），本次没有保存。请检查数据库迁移是否执行完整",
		})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": fallback})
}

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/dingtalk"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// defaultDingTalkManualSyncTimeout 是手动同步的独立超时。
//
// 全组织分页遍历（每页 15s 超时）可能跑几分钟。**不能用请求的 ctx**：
// 管理员关掉页面或网关超时就会 cancel，循环中途退出，留下「一部分停了、
// 一部分没停」且没有结论的状态（RunOnce 中途失败不写 SaveSyncResult），
// 而 handler 还对着一条已经断掉的连接写 502。
//
// **前端必须把超时设得比它长**：axios 默认 60s，前端先断会把一次成功的同步
// 报成失败，而后台照跑不误、账号照停不误（见 web/src/api/client.ts 的
// DINGTALK_SYNC_TIMEOUT_MS）。
const defaultDingTalkManualSyncTimeout = 10 * time.Minute

// dingtalkAuditTimeout 是给「同步结束后写审计」用的独立短超时。
//
// **不能用同步自己的 ctx**：它在这条路径上很可能已经是 DeadlineExceeded
// （同步正是超时才失败的），拿它写审计必然失败，而 auditAccountEventCtx 用
// `_ =` 吞掉错误——最需要留痕的那一次恰好零审计。
const dingtalkAuditTimeout = 5 * time.Second

// DingTalkSettingsUpdater 是配置写路径需要的最小能力。
type DingTalkSettingsUpdater interface {
	UpdateSettings(ctx context.Context, cfg *model.DingTalkLoginSettings, by int64) error
	// ClearCredentials 必须能一并落库非凭据字段（见 store 的注释）：
	// 页面的「清空凭据」发的是完整表单，只清凭据会把同请求的回调地址与
	// 同步配置静默回滚。
	ClearCredentials(ctx context.Context, cfg *model.DingTalkLoginSettings, by int64) error
	// ResetSyncBaseline 清空「上次同步」判据。
	//
	// 判据失效（last_sync_at 有值而 last_sync_count 为 0）与「名单骤降」被拦下时，
	// SaveSyncResult 永远不会写，而它是 last_sync_* 的唯一写者——没有这条恢复
	// 路径，同步会永久停摆，管理员只能手工连库 UPDATE 才知道要改什么。
	ResetSyncBaseline(ctx context.Context, by int64) error
}

// DingTalkSyncRunner 是手动触发同步的能力（可为 nil）。
//
// 用 RunNow 而不是 RunOnce：手动入口必须**忽略「每天同步」开关**。
// 它的唯一目的是让管理员不必等到晚上就能验证凭据与通讯录权限，
// 若受开关管，关着开关点一下会拿到 200 {"disabled":0}——
// 「成功且什么都没做」，会被读成「配置已验证通过」，而其实一个请求都没发出去。
type DingTalkSyncRunner interface {
	RunNow(ctx context.Context) (dingtalk.SyncResult, error)
}

// dingtalkSyncState 让 GET 能如实回答「后台是否还有一轮同步在跑」。
//
// 用可选接口而不是塞进 DingTalkSyncRunner：替身只需要实现 RunNow 就能测同步
// 路径，不必为了一个只读字段去实现第二个方法。
type dingtalkSyncState interface {
	SyncRunning() (bool, time.Time)
}

// dingtalkResetState 回答「此刻是不是一次**基线重置**在持锁」（可选能力）。
//
// 重置与同步共用同一把锁，SyncRunning 对两者都回答 true。没有这个查询，
// 页面与 409 文案都会把「正在重置」说成「已有一次离职同步正在进行」，
// 管理员会跑去审计里找一条根本不存在的同步记录。
type dingtalkResetState interface {
	Resetting() bool
}

// dingtalkSettingsRowProbe 回答「配置种子行在不在」（可选能力）。
//
// 读路径对缺失的行是容忍的（回全关闭的默认值），所以 handler 读到的 before
// 无法区分「从未同步过」与「配置行根本不存在」。后者是迁移没跑完整，
// 报成「当前没有同步基线，无需重置」会让管理员以为一切正常。
type dingtalkSettingsRowProbe interface {
	SettingsRowExists(ctx context.Context) (bool, error)
}

// dingtalkBaselineResetter 把「重置基线」下沉到 Syncer，与同步共用同一把锁。
//
// 只做「先查 SyncRunning 再写库」是不够的：那是 check-then-act，定时 tick
// 可以插在查询与 UPDATE 之间启动，把刚清掉的基线用旧名单写回去——
// 管理员看到「重置成功」，下一轮却仍然按旧基线被拦下。
type dingtalkBaselineResetter interface {
	ResetBaseline(ctx context.Context, reset func(context.Context) error) error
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
	// SyncTimeout 覆盖手动同步的独立超时；零值用默认 10 分钟。
	// 抽成字段只是为了能写「同步自己的 ctx 已经超时」这条用例。
	SyncTimeout time.Duration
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
	RedirectURI  string `json:"redirect_uri"`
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
	// BaselineBroken 为真表示「骤降一半」这条 fail-safe 的判据已经失效
	// （last_sync_at 有值而 last_sync_count <= 0）。此时同步会**一直**被拒，
	// 页面必须给出「重置同步基线」这个出口，而不是让管理员去连库改数据。
	BaselineBroken bool `json:"baseline_broken"`
	// SyncRunning / SyncStartedAt 如实回答「后台是否还有一轮同步在跑」。
	// 手动同步用的是独立 ctx，前端超时断开并不会取消它；没有这两个字段，
	// 第二个管理员只会拿到 409「已有同步正在进行」，而他看到的界面是「没在跑」。
	SyncRunning   bool       `json:"sync_running"`
	SyncStartedAt *time.Time `json:"sync_started_at,omitempty"`
	// ResetRunning 为真表示 sync_running 的那个 true 是**基线重置**占着锁，
	// 而不是一轮同步。两者对按钮的禁用效果一样，但给管理员的指引不同。
	ResetRunning bool `json:"reset_running"`
	// 指针 + omitempty：种子行被手工删掉时 GetSettings 返回零值结构，
	// 直接回 time.Time 会让页面显示「0001-01-01 00:00:00」，像是数据坏了。
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

func dingtalkSettingsView(s *model.DingTalkLoginSettings) dingtalkSettingsResp {
	out := dingtalkSettingsResp{
		Enabled:        s.Enabled,
		RedirectURI:    s.RedirectURI,
		SyncEnabled:    s.SyncEnabled,
		SyncHour:       s.SyncHour,
		HasAppKey:      s.AppKey != "",
		HasAppSecret:   s.AppSecret != "",
		Active:         s.Active(),
		LastSyncAt:     s.LastSyncAt,
		LastSyncCount:  s.LastSyncCount,
		BaselineBroken: s.LastSyncAt != nil && s.LastSyncCount <= 0,
	}
	if !s.UpdatedAt.IsZero() {
		at := s.UpdatedAt
		out.UpdatedAt = &at
	}
	return out
}

// fillSyncState 把「后台是否还有同步在跑」补进视图。
func (h *DingTalkSettingsHandler) fillSyncState(v *dingtalkSettingsResp) {
	st, ok := h.Syncer.(dingtalkSyncState)
	if !ok {
		return
	}
	running, at := st.SyncRunning()
	v.SyncRunning = running
	if running {
		started := at
		v.SyncStartedAt = &started
	}
	if rs, ok := h.Syncer.(dingtalkResetState); ok {
		v.ResetRunning = running && rs.Resetting()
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
	v := dingtalkSettingsView(s)
	h.fillSyncState(&v)
	c.JSON(http.StatusOK, v)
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
		// 清空凭据时同请求的回调地址 / 同步配置必须一起落库：页面上「清空凭据」
		// 发的是完整表单，只清凭据会把管理员刚改过的其它字段静默回滚。
		// 同时**忽略**同一请求里带来的 app_key / app_secret：清空与写入凭据是
		// 两个互斥的意图，同时成立时按破坏性更强的那个执行（清空），绝不出现
		// 「以为清掉了其实又写进去了」。
		if err := h.Updater.ClearCredentials(ctx, &model.DingTalkLoginSettings{
			RedirectURI: redirect,
			SyncEnabled: req.SyncEnabled,
			SyncHour:    req.SyncHour,
		}, uid); err != nil {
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
		//
		// 凭据要**沿用 before 的存在性**：留空 = 不修改，若这里把空串当成「没有凭据」，
		// 页面会显示「未配置 / 不可用」，而库里凭据其实还在——管理员会以为把凭据弄丢了。
		//
		// last_sync_* / updated_at 也必须沿用 before：它们不在这次请求的表单里，
		// 兜底若丢掉，页面会把「上次同步 120 人」显示成「从未同步 / 0 人」，
		// 管理员据此判断「基线还在不在」就错了。
		after = &model.DingTalkLoginSettings{
			Enabled: req.Enabled && !req.Clear, AppKey: appKey, AppSecret: appSecret,
			RedirectURI: redirect, SyncEnabled: req.SyncEnabled, SyncHour: req.SyncHour,
			LastSyncAt: before.LastSyncAt, LastSyncCount: before.LastSyncCount,
			UpdatedAt: before.UpdatedAt, UpdatedBy: before.UpdatedBy,
		}
		if req.Clear {
			// 清空分支：凭据确实没了，不能沿用 before。
			after.Enabled, after.AppKey, after.AppSecret = false, "", ""
		} else {
			if appKey == "" {
				after.AppKey = before.AppKey
			}
			if appSecret == "" {
				after.AppSecret = before.AppSecret
			}
		}
	}

	// 审计只记「有没有 / 变没变」，绝不记值：审计日志的读取者比配置页宽得多，
	// 一条 app_secret 写进去就再也收不回来。
	auditAccountEvent(c, uid, username, "dingtalk.config", "dingtalk:1", map[string]any{
		"enabled":        after.Enabled,
		"has_app_key":    after.AppKey != "",
		"has_app_secret": after.AppSecret != "",
		// 判据是「**值真的变了**」而不是「本次有没有提交」：重复提交同一个 app_key
		// 会被记成「有变更」，审计里就多出一条不存在的凭据变更记录。
		// 清空分支恒为 false：凭据是被抹掉的，不存在「改成了新值」这回事，
		// 这件事由 cleared 字段记录。
		"app_key_changed":    !req.Clear && appKey != "" && appKey != before.AppKey,
		"app_secret_changed": !req.Clear && appSecret != "" && appSecret != before.AppSecret,
		"cleared":            req.Clear,
		"sync_enabled":       after.SyncEnabled,
		"sync_hour":          after.SyncHour,
		// 键名刻意叫 login_active 而不是 active：`active` 在审计里已被通知配置占用
		// （前端渲染成「会发送 / 不会发送」），沿用会让钉钉记录读成通知语义。
		"login_active":   after.Active(),
		"before_enabled": before.Enabled,
	})

	v := dingtalkSettingsView(after)
	h.fillSyncState(&v)
	c.JSON(http.StatusOK, v)
}

// ResetBaseline 清空「上次同步」判据（仅 superadmin）。
//
// 判据失效或名单骤降被拦下之后，同步会**永久**停摆：SaveSyncResult 只在成功时
// 写，而这两条路径永远不成功。没有这个动作，管理员只能手工连库 UPDATE。
//
// 重置不做任何停用：置成「从未同步过」后，下一轮走 fail-safe 3，只记录在职名单。
// 有同步在跑时必须拒绝——否则重置与那一轮写 last_sync_* 会互相覆盖。
func (h *DingTalkSettingsHandler) ResetBaseline(c *gin.Context) {
	uid, username, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	// 与 Sync 同口径：没装配同步任务就没有锁可持，下面会退化成完全无互斥的
	// 「先查再写」，那正是 ResetBaseline 存在的理由要挡住的东西。
	if h.Syncer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "同步任务未装配"})
		return
	}
	ctx := c.Request.Context()
	before, err := h.Settings.GetSettings(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取钉钉登录配置失败"})
		return
	}
	if probe, ok := h.Settings.(dingtalkSettingsRowProbe); ok {
		// 种子行缺失必须**先**判：GetSettings 对它返回的是零值配置，
		// 落到下面的 `before.LastSyncAt == nil` 会回 409「无需重置」——
		// 管理员以为一切正常，而配置行根本不在，之后的保存与同步都会失败。
		exists, err := probe.SettingsRowExists(ctx)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取钉钉登录配置失败"})
			return
		}
		if !exists {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "钉钉登录配置行不存在（配置表的种子行缺失），无法重置基线。请检查数据库迁移是否执行完整",
			})
			return
		}
	}
	if before.LastSyncAt == nil {
		// 没有基线就没什么可重置的：此时下一轮本来就按首次同步处理。
		// 照样放行会让审计里多出一条「重置基线 · 原在职 0 人」，
		// 而它并不对应任何一次真实的恢复动作。
		c.JSON(http.StatusConflict, gin.H{"error": "当前没有同步基线，无需重置"})
		return
	}

	reset := func(rc context.Context) error { return h.Updater.ResetSyncBaseline(rc, uid) }
	var resetErr error
	if r, ok := h.Syncer.(dingtalkBaselineResetter); ok {
		// 持锁执行：与定时 / 手动同步互斥，不会被中途把旧基线写回去。
		resetErr = r.ResetBaseline(ctx, reset)
	} else {
		// 没有可持的锁（Syncer 未装配或替身没实现）：退化成「先查再写」。
		// 仍要挡住「此刻正在跑的那一轮」，否则重置与它会互相覆盖。
		if st, ok := h.Syncer.(dingtalkSyncState); ok {
			if running, at := st.SyncRunning(); running {
				if rs, ok := h.Syncer.(dingtalkResetState); ok && rs.Resetting() {
					c.JSON(http.StatusConflict, gin.H{
						"error": "已有另一次基线重置正在进行，请稍后重试",
					})
					return
				}
				c.JSON(http.StatusConflict, gin.H{
					"error": "已有一次离职同步正在进行（起始于 " + at.Format(time.RFC3339) +
						"），请等它结束后再重置基线",
				})
				return
			}
		}
		resetErr = reset(ctx)
	}
	if errors.Is(resetErr, dingtalk.ErrResetBusy) {
		// 锁被另一个**重置**占着：不是同步，说成「已有一次离职同步正在进行」
		// 会让管理员去审计里找一条根本不存在的同步记录。
		c.JSON(http.StatusConflict, gin.H{
			"error": "已有另一次基线重置正在进行，请稍后重试",
		})
		return
	}
	if errors.Is(resetErr, dingtalk.ErrSyncBusy) {
		c.JSON(http.StatusConflict, gin.H{
			"error": "已有一次离职同步正在进行（定时或手动），请等它结束后再重置基线",
		})
		return
	}
	// 没有基线：判定在 store 的 WHERE 里（见 store.ErrDingTalkBaselineMissing），
	// 上面的前置检查只是省掉一次无谓的写库与审计，并发窗口由 store 兜住。
	if errors.Is(resetErr, store.ErrDingTalkBaselineMissing) {
		c.JSON(http.StatusConflict, gin.H{"error": "当前没有同步基线，无需重置"})
		return
	}
	// 种子行在并发窗口里消失了（或前置探针没实现、store 自己判出来的）：
	// 这是迁移/数据问题，不能报成「无需重置」。
	if errors.Is(resetErr, store.ErrDingTalkSettingsRowMissing) {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "钉钉登录配置行不存在（配置表的种子行缺失），无法重置基线。请检查数据库迁移是否执行完整",
		})
		return
	}
	if resetErr != nil {
		writeDingTalkStoreError(c, resetErr, "重置同步基线失败")
		return
	}

	after, err := h.Settings.GetSettings(ctx)
	if err != nil {
		// 落库已成功、只是读不回来：基线确实被清掉了，其余字段沿用 before。
		// 绝不能把 before 的 last_sync_* 带出去——那会让页面显示「基线还在」。
		fallback := *before
		fallback.LastSyncAt, fallback.LastSyncCount = nil, 0
		after = &fallback
	}

	// 审计另起 ctx：重置此刻**已经提交**，客户端一断开（关页面 / 网关超时）
	// 请求 ctx 就被取消，这条「谁重置了基线」会静默丢掉——而它正是事后追
	// 「为什么同步又按首次处理」的唯一线索。与 Sync 同口径。
	auditCtx, auditCancel := context.WithTimeout(context.Background(), dingtalkAuditTimeout)
	defer auditCancel()
	auditAccountEventCtx(auditCtx, c, uid, username, "dingtalk.baseline_reset", "dingtalk:1", map[string]any{
		"previous_count": before.LastSyncCount,
	})

	v := dingtalkSettingsView(after)
	h.fillSyncState(&v)
	c.JSON(http.StatusOK, v)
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

	timeout := h.SyncTimeout
	if timeout <= 0 {
		timeout = defaultDingTalkManualSyncTimeout
	}
	// 独立 ctx + 超时：见 defaultDingTalkManualSyncTimeout 的注释。
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := h.Syncer.RunNow(ctx)
	if err != nil {
		if errors.Is(err, dingtalk.ErrSyncBusy) {
			// 互斥下沉在 Syncer.run() 里（手动 vs 定时才是唯一会自动发生的并发组合）。
			// 这一档**不写审计**：什么都没有发生，写一条 sync_failed 只会让
			// 「按失败筛选」多出一条不存在的失败。
			if rs, ok := h.Syncer.(dingtalkResetState); ok && rs.Resetting() {
				// 锁是被一次基线重置占着的：说成「已有一次离职同步正在进行」
				// 会让管理员去审计里找一条根本不存在的同步记录。
				c.JSON(http.StatusConflict, gin.H{
					"error": "同步基线正在被重置，请稍后重试",
				})
				return
			}
			c.JSON(http.StatusConflict, gin.H{
				"error": "已有一次离职同步正在进行（定时或手动），请等它结束后再试",
			})
			return
		}

		reason := classifySyncError(err)
		log.Printf("dingtalk manual sync: %v", err)

		// 审计另起 ctx：同步自己的 ctx 在这条路径上很可能已经 DeadlineExceeded，
		// 拿它写审计必然失败，而 auditAccountEventCtx 用 `_ =` 吞掉错误——
		// 「停了人却没有任何记录」正是最需要避免的形态。
		auditCtx, auditCancel := context.WithTimeout(context.Background(), dingtalkAuditTimeout)
		defer auditCancel()
		// 失败单独一个 action：与「改配置」混在一起，按动作筛选/统计时
		// 会把同步算成配置变更，而且 dingtalk.config 的模板引用的三个字段
		// 这里一个都没有，summary 会渲染成空串。
		//
		// disabled 也一并记下：失败时可能已经停用了一部分人。
		auditAccountEventCtx(auditCtx, c, uid, username, "dingtalk.sync_failed", "dingtalk:1", map[string]any{
			"reason":       reason,
			"disabled":     res.Disabled,
			"active_count": res.ActiveCount,
		})

		// **响应体必须与审计同口径**：审计里记了「停用了 N 个」，接口却只说
		// 「同步未执行」，管理员会据此认为一个账号都没动过，而库里已经停了一批。
		msg := "同步未执行：" + reason
		if res.Disabled > 0 {
			msg = fmt.Sprintf("同步中断，已停用 %d 个账号：%s", res.Disabled, reason)
		}
		// 只回分类后的固定文案：原始错误里带着 pgx 的列名与钉钉的 errmsg
		// （设计文档明确要求不回显）。
		c.JSON(syncErrorStatus(err), gin.H{
			"error":        msg,
			"disabled":     res.Disabled,
			"active_count": res.ActiveCount,
		})
		return
	}

	auditCtx, auditCancel := context.WithTimeout(context.Background(), dingtalkAuditTimeout)
	defer auditCancel()
	// active_count 也要落库：首次同步时 disabled 恒为 0，光看「停用 0」
	// 与「真的没人离职」无法区分，而响应体里的 first_sync 不会留在审计里。
	auditAccountEventCtx(auditCtx, c, uid, username, "dingtalk.sync", "dingtalk:1", map[string]any{
		"disabled":     res.Disabled,
		"active_count": res.ActiveCount,
	})
	c.JSON(http.StatusOK, gin.H{
		"disabled":     res.Disabled,
		"first_sync":   res.FirstRun,
		"active_count": res.ActiveCount,
	})
}

// classifySyncError 把同步失败归类成一句**固定文案**，原始原因只进日志。
//
// 绝不把 err.Error() 回前端：它可能带 pgx 的表名/列名，以及钉钉的原始 errmsg。
// 也绝不直接用哨兵的 Error() 文本——那是给日志看的英文标识。
func classifySyncError(err error) string {
	switch {
	case errors.Is(err, dingtalk.ErrSyncSuspicious):
		return "在职名单异常，本次未执行任何改动"
	case errors.Is(err, dingtalk.ErrRejected):
		return "钉钉拒绝了本次请求，请检查 AppKey / AppSecret 与通讯录权限"
	case errors.Is(err, dingtalk.ErrUnavailable):
		return "钉钉服务暂时不可用"
	case errors.Is(err, dingtalk.ErrBadResponse):
		return "钉钉响应格式异常"
	default:
		return "平台内部错误，请查看服务端日志"
	}
}

// syncErrorStatus 把同步失败归到状态码。
//
// 只有「外部依赖不可用 / 名单不可信」才回 502：我们自己的故障（读配置失败、
// 写库失败、ctx 超时）回 500——运维按 502 去查钉钉，凭据与权限都没问题，
// 真正的原因在服务端日志里。
func syncErrorStatus(err error) int {
	switch {
	case errors.Is(err, dingtalk.ErrSyncSuspicious),
		errors.Is(err, dingtalk.ErrRejected),
		errors.Is(err, dingtalk.ErrUnavailable),
		errors.Is(err, dingtalk.ErrBadResponse):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

// writeDingTalkStoreError 把配置存储的错误翻成可读提示。
func writeDingTalkStoreError(c *gin.Context, err error, fallback string) {
	if errors.Is(err, store.ErrDingTalkSettingsRowMissing) {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "钉钉登录配置行不存在（配置表的种子行缺失），本次操作没有保存。请检查数据库迁移是否执行完整",
		})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": fallback})
}

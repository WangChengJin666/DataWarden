package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/notify"
	"github.com/opensourceprj/datawarden/internal/store"
)

// NotifySettingsStore 是通知配置的持久化接口。
type NotifySettingsStore interface {
	Get(ctx context.Context) (*model.NotifySettings, error)
	// Update 的约定：Webhook / Secret 为空表示「不修改」。
	Update(ctx context.Context, cfg *model.NotifySettings, by int64) error
	ClearCredentials(ctx context.Context, by int64) error
}

// NotifyConfigHandler 管理消息通知配置：谁在什么时候把机器人换成了哪个群。
//
// 权限刻意只给 superadmin，与账号管理同口径：
// 通知是「审批必须被看见」这条流程约束的一部分——能把 webhook 指向自己的群、
// 或直接关掉通知的人，等于可以私下处理掉一张工单而不留痕（虽然数据访问仍有审计）。
// dba 已经是「审批人 + 数据源管理者」，再掌握通知通道，等于让他同时决定
// 「谁看得到待办」，这个组合没有必要也说不清。
//
// 凭据永不出接口：GET 只回 has_webhook / has_secret，
// 明文只在保存时进入、发送时读取。页面上的输入框永远是空的，
// 空值表示「不修改」——这是与 datasource.password 同一套约定。
type NotifyConfigHandler struct {
	Store NotifySettingsStore
	// Hub 是可热替换的通知器；保存后立刻 Install，不需要重启。
	Hub *notify.Hub
	// auditor 由 NewRouter 注入（包级 auditDeps），errorf 用于把失败翻译成人话。
	// 不新造依赖，配置变更的审计与其它管理动作走同一条链路。
}

// notifyConfigReq 是保存请求。
//
// **刻意不加 binding:"required"**：凭据留空是合法语义（不修改），
// 加 required 会让「只改一下对外地址」变成 400。
type notifyConfigReq struct {
	Enabled bool `json:"enabled"`
	// Webhook / Secret 留空表示不修改。
	//
	// 这两个字段**必须是**「空 = 不修改」：它们不回显给前端，输入框永远是空的，
	// 若把空当清空，管理员改一下对外地址就会抹掉机器人凭据。
	Webhook string `json:"webhook"`
	Secret  string `json:"secret"`
	// BaseURL 用指针区分「没传」与「传空」：
	//   nil      → 不修改（老客户端 / 只改开关的请求）
	//   非 nil   → 以该值为准，**空串就是清空**
	// 它和凭据相反，是因为它不是秘密、页面上回显着，
	// 「把输入框删空再保存」对管理员来说就是「不要这个地址」，
	// 而用普通 string 时这两件事在 JSON 里无法区分（早先靠「后端恰好无条件覆盖」
	// 碰巧工作，前端还在传 undefined——两边语义是反的）。
	BaseURL *string `json:"base_url"`
	// Clear 为 true 时清空凭据（并自动关闭通知）。
	// 不做成「传空 webhook 就等于清空」：那样与「不修改」无法区分，
	// 而这个区别决定了管理员改一次地址会不会把机器人凭据抹掉。
	Clear bool `json:"clear"`
}

type notifyConfigResp struct {
	Enabled bool `json:"enabled"`
	// BaseURL 不是凭据，可以回显——管理员要能看见自己填了什么。
	BaseURL    string `json:"base_url"`
	HasWebhook bool   `json:"has_webhook"`
	HasSecret  bool   `json:"has_secret"`
	// Active 表示「此刻真的会发」：已启用且凭据齐全。页面据此给出
	// 「配置已保存但不会发送」这类提示，而不是让人以为开了就一定发。
	Active    bool       `json:"active"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

func notifyConfigView(s *model.NotifySettings) notifyConfigResp {
	out := notifyConfigResp{
		Enabled:    s.Enabled,
		BaseURL:    s.BaseURL,
		HasWebhook: s.Webhook != "",
		HasSecret:  s.Secret != "",
	}
	out.Active = out.Enabled && out.HasWebhook
	if !s.UpdatedAt.IsZero() {
		at := s.UpdatedAt
		out.UpdatedAt = &at
	}
	return out
}

// Get 返回当前配置（不含凭据值）。
func (h *NotifyConfigHandler) Get(c *gin.Context) {
	if _, _, ok := requireSuperAdmin(c); !ok {
		return
	}
	s, err := h.Store.Get(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取通知配置失败"})
		return
	}
	c.JSON(http.StatusOK, notifyConfigView(s))
}

// Update 保存配置并热替换通知器。
//
// 顺序是「先落库、再装配」：装失败了（比如 URL 拼不出来）库里至少是管理员
// 刚填的值，页面刷新能看到真实情况；反过来先装配再落库，会出现
// 「生效了但没存下来」，重启后配置回滚、并且没人知道为什么。
func (h *NotifyConfigHandler) Update(c *gin.Context) {
	uid, username, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	var req notifyConfigReq
	if err := c.ShouldBindJSON(&req); err != nil {
		writeBindError(c, err)
		return
	}

	webhook := strings.TrimSpace(req.Webhook)
	secret := strings.TrimSpace(req.Secret)
	// baseURL 只在请求明确给了值时才参与更新；nil 表示「不动」。
	var baseURL *string
	if req.BaseURL != nil {
		v := strings.TrimRight(strings.TrimSpace(*req.BaseURL), "/")
		baseURL = &v
	}

	// 地址校验放在落库之前：填错的 URL 拿去签名只会得到 310000，
	// 而「保存成功」会让管理员以为已经配好了。
	if webhook != "" {
		if err := checkHTTPURL("机器人地址", webhook); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if baseURL != nil && *baseURL != "" {
		if err := checkHTTPURL("平台地址", *baseURL); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	// 开开关却没凭据：允许保存（可能只是先把值填上），但必须说清楚不会发送。
	// 这里**不拒绝**：管理员常常先填地址、再去钉钉建机器人，卡住反而更烦。

	before, err := h.Store.Get(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取通知配置失败"})
		return
	}

	if req.Clear {
		if err := h.Store.ClearCredentials(c.Request.Context(), uid); err != nil {
			writeNotifyStoreError(c, err, "清空通知凭据失败")
			return
		}
	} else {
		// base_url 的处理分两种情况：请求给了（含空串，表示清空）就直写；
		// 没给就沿用现值——store.Update 对它是无条件覆盖，不能让它被 nil 误清。
		nextBase := before.BaseURL
		if baseURL != nil {
			nextBase = *baseURL
		}
		if err := h.Store.Update(c.Request.Context(), &model.NotifySettings{
			Enabled: req.Enabled,
			Webhook: webhook,
			Secret:  secret,
			BaseURL: nextBase,
		}, uid); err != nil {
			writeNotifyStoreError(c, err, "保存通知配置失败")
			return
		}
	}

	after, err := h.Store.Get(c.Request.Context())
	if err != nil {
		// 落库已成功，只是读不回来：仍然按新值装配，别让配置「保存成功但不生效」。
		fallbackBase := before.BaseURL
		if baseURL != nil {
			fallbackBase = *baseURL
		}
		after = &model.NotifySettings{Enabled: req.Enabled, Webhook: webhook, Secret: secret, BaseURL: fallbackBase}
	}
	h.apply(after)

	// 审计只记**变更项**与凭据的「有 / 无」，绝不记值：
	// 审计日志的读取者比配置页宽得多，一条 access_token 写进去就再也收不回来。
	auditAccountEvent(c, uid, username, "notify.config", "notify:1", map[string]any{
		"enabled":         after.Enabled,
		"base_url":        after.BaseURL,
		"has_webhook":     after.Webhook != "",
		"has_secret":      after.Secret != "",
		"webhook_changed": webhook != "",
		"secret_changed":  secret != "",
		"cleared":         req.Clear,
		"before_enabled":  before.Enabled,
		"active":          after.Enabled && after.Webhook != "",
	})

	c.JSON(http.StatusOK, notifyConfigView(after))
}

// writeNotifyStoreError 把配置存储的错误翻成可读提示。
//
// 「配置行不存在」单独处理：它不是用户的问题，但必须说清楚——
// 否则页面显示「保存成功」而库里什么都没写，重启后配置凭空消失。
func writeNotifyStoreError(c *gin.Context, err error, fallback string) {
	if errors.Is(err, store.ErrSettingsRowMissing) {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "通知配置行不存在（notify_settings 的种子行缺失），本次没有保存。请检查数据库迁移是否执行完整",
		})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": fallback})
}

// Test 同步发一条测试消息，把渠道的错误原样（已脱敏）返回给管理员。
//
// 这是唯一会同步等网络的入口，且只给 superadmin：点按钮的人在等结果，
// 慢一点可以接受，「点了没反应」不可以。
func (h *NotifyConfigHandler) Test(c *gin.Context) {
	uid, username, ok := requireSuperAdmin(c)
	if !ok {
		return
	}
	var req notifyConfigReq
	_ = c.ShouldBindJSON(&req)

	// 用「页面上填的值」优先、空则用库里已存的：管理员常常只改了一半就去点测试，
	// 这时应该测的是他刚要保存的那套，而不是库里旧的。
	stored, err := h.Store.Get(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取通知配置失败"})
		return
	}
	webhook := strings.TrimSpace(req.Webhook)
	if webhook == "" {
		webhook = stored.Webhook
	}
	secret := strings.TrimSpace(req.Secret)
	if secret == "" {
		secret = stored.Secret
	}
	if webhook != "" {
		if err := checkHTTPURL("机器人地址", webhook); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	tctx, cancel := context.WithTimeout(context.Background(), notifyTestTimeout)
	defer cancel()
	serr := notify.SendTest(tctx, notify.Settings{
		Enabled:  true,
		DingTalk: notify.DingTalkConfig{Webhook: webhook, Secret: secret},
	}, notify.Event{
		Type:  "notify.test",
		Title: "【DataWarden】测试消息",
		Lines: []string{"这是一条测试消息，收到即表示机器人配置可用。", "如果你不认识这个平台，请联系管理员。"},
	})

	auditAccountEvent(c, uid, username, "notify.test", "notify:1", map[string]any{
		"ok":   serr == nil,
		"used": "form_or_stored",
	})
	if serr != nil {
		// 原始 errmsg 可能带英文细节，但它是钉钉侧的可操作信息（签名 / 关键词 / IP 白名单），
		// 抹掉反而让人只能去猜。这里只给 superadmin 看，且已去掉 access_token。
		c.JSON(http.StatusBadGateway, gin.H{"error": serr.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// notifyTestTimeout 是测试消息的 HTTP 层上限（略大于 notify 内部超时，
// 让渠道自己的超时先触发，提示更具体）。
const notifyTestTimeout = 12 * time.Second

// apply 按配置装配并热替换通知器。
//
// Enabled 为 false 或没填 webhook 时一律装成「什么都不做」：
// 让 Hub 里永远是「配置一致」的一代，而不是「还挂着上一次的渠道」——
// 后者在管理员点了关闭之后仍会继续发消息，是最吓人的一类 bug。
func (h *NotifyConfigHandler) apply(s *model.NotifySettings) {
	if h.Hub == nil {
		// 装配没给 Hub：能落库但不会生效。记一条日志，别让人对着「保存成功」猜。
		log.Printf("notify config: Hub not configured, saved settings will not take effect")
		return
	}
	// 进程正在退出：Hub 已关停，装进去的实例没人关、也不会发。
	// 此时连 baseURL 一起别动——否则 notifyDeps 会指向一个已 Close 的渠道，
	// 之后每条通知审计都写成「配置已变更」，错因误导排查。
	if h.Hub.IsClosed() {
		log.Printf("notify config: hub already closed (shutting down), settings saved but not applied")
		return
	}
	h.Hub.Install(notify.New(context.Background(), notify.Settings{
		Enabled:  s.Enabled && s.Webhook != "",
		DingTalk: notify.DingTalkConfig{Webhook: s.Webhook, Secret: s.Secret},
		BaseURL:  s.BaseURL,
	}))
	// BaseURL 不是渠道的一部分，但链接要靠它。放进包级快照，
	// 因为 notifyEvent 在其它 handler 里被调用，拿不到这里的字段。
	// 放在 Install 之后：先把渠道换好，再让链接跟上（这中间发出的消息
	// 用旧地址，比「新地址 + 旧渠道」更无害）。
	SetBaseURL(s.BaseURL)
}

// checkHTTPURL 校验对外地址只能是 http / https 且必须有主机名。
//
// 与 config.checkHTTPURL 的规则必须一致（那边是启动期的 env 校验，这里是
// 保存期的页面校验）。早先这里只做 `HasPrefix("http://")`，于是
// `https://` 这种只有 scheme 没有 host 的值能存进库——之后每次发送都失败，
// 而报错是「发送失败」不是「地址不合法」，非常难查。
//
// 之所以没把 config 的那个导出复用：两边错误文案的对象不同（启动期是运维，
// 保存期是管理员），但**规则**必须一样。改这里请同步改 config 的那份。
func checkHTTPURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return &urlSchemeError{name: name, why: "不是合法的地址"}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return &urlSchemeError{name: name, why: "必须以 http:// 或 https:// 开头"}
	}
	if u.Host == "" {
		return &urlSchemeError{name: name, why: "缺少主机名"}
	}
	return nil
}

type urlSchemeError struct {
	name string
	why  string
}

func (e *urlSchemeError) Error() string { return e.name + e.why }

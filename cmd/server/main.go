package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/audit"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/authz"
	"github.com/opensourceprj/datawarden/internal/changesched"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/config"
	"github.com/opensourceprj/datawarden/internal/db"
	"github.com/opensourceprj/datawarden/internal/dingtalk"
	"github.com/opensourceprj/datawarden/internal/httpapi"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/notify"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
	"github.com/opensourceprj/datawarden/internal/secret"
	"github.com/opensourceprj/datawarden/internal/store"
)

func main() {
	cfg, err := config.LoadFromOS()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if cfg.JWTSecret == "" {
		log.Fatal("JWT_SECRET is required")
	}
	if cfg.JWTSecret == "dev-only-secret-do-not-use-in-production" {
		log.Println("WARNING: using development JWT_SECRET, replace it before production")
	}

	// TRUSTED_PROXIES 为空 = 不信任任何代理，这是安全的默认值，但**部署在 nginx / LB 后面时
	// 必须显式配置**，否则 ClientIP() 永远是反代那一跳的 IP，后果是静默的：
	//   * 公开接口的 per-IP 限流退化成「全组织共用一个桶」（10 次/分钟），
	//     一个人手抖就能让全公司刷不出登录二维码；
	//   * 审计里记的来源 IP 全部退化成反代 IP，「谁在操作」查不出来。
	// 这条告警是为了让这个错误配置不要完全无声无息。
	if len(cfg.TrustedProxies) == 0 {
		log.Println("WARNING: TRUSTED_PROXIES 未配置，不信任任何反向代理。" +
			"若本服务部署在 nginx / LB 之后，per-IP 限流会退化为全组织共用一个桶、" +
			"审计来源 IP 会退化为反代 IP；请按 SECURITY.md 的部署检查清单配置该网段。")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	log.Println("database migrated")

	// 数据源密码的加解密器。主密钥已由 config.Load 校验过（缺失 / 长度不对
	// 会在这里之前就启动失败），这里只做 AEAD 构造。
	passwordCipher, err := secret.NewCipher(cfg.MasterKey)
	if err != nil {
		log.Fatalf("init password cipher: %v", err)
	}
	// 打印主密钥的**指纹**（不是密钥本身）：运维靠它确认「跑的是不是预期那把
	// 密钥」。指纹来自 sha256(key) 前 4 字节，不可逆推出密钥；它只进服务端
	// 日志，绝不出现在任何 API 响应里（见 secret.Open 的错误信息）。
	//
	// 为什么需要它：config.LoadFromOS 会从工作目录 / 可执行文件目录逐级向上
	// 静默补 .env* 里的值。生产漏配 DATAWARDEN_MASTER_KEY 时，可能悄悄用上一把
	// 没人知道来源的密钥——而 BackfillPasswords 紧接着会用它加密并清空明文。
	// 没有这行日志，这种「用错密钥并不可逆加密」的事故无法被发现。
	log.Printf("datasource password master key loaded (kid=%s)", passwordCipher.KeyID())

	// 依赖装配
	userStore := store.NewUserStore(pool)
	dsStore := store.NewDatasourceStore(pool, passwordCipher)

	// 迁移 0041 之后库里可能还有明文密码（password 列有值、password_enc 为空）。
	// 必须在路由就绪之前收敛成单一事实：回填失败就启动失败——
	// 留着明文继续跑等于这次加密白做，而且没有人会记得回头补。
	if n, err := dsStore.BackfillPasswords(ctx); err != nil {
		log.Fatalf("backfill datasource passwords: %v", err)
	} else if n > 0 {
		log.Printf("encrypted %d legacy datasource password(s)", n)
	}
	// 启动期主动告警「有密码解不开」，而不是等某台数据源被用到时才发现。
	// **只告警不退出**：解不开的只是部分数据源，其余功能仍可用；
	// 恢复路径是 DBA 在「数据源管理」页面逐个重填。
	// 检查本身失败也不能启动失败（那会让一次平台库抖动挡住整个服务）。
	//
	// ⚠ 没有变异哨兵：这条只产生一行日志，没有可断言的返回值，
	// 写成 go 用例只能测「CountUndecryptable 被调用过」，那与行为无关。
	// 计数逻辑本身由 store 层的 TestDatasourceStore_CountUndecryptable 守着。
	if n, err := dsStore.CountUndecryptable(ctx); err != nil {
		log.Printf("WARNING: 无法检查数据源密码是否可解密：%v", err)
	} else if n > 0 {
		log.Printf("WARNING: %d 条数据源的密码用当前主密钥解不开"+
			"（换过 DATAWARDEN_MASTER_KEY 或密文损坏）；请在「数据源管理」页面逐个重填", n)
	}
	// 环境是数据源的分类维度：只用于展示与配色，不承载权限、
	// 也不参与流转判定（流转只校验数据源类型一致）。
	envStore := store.NewEnvStore(pool)
	grantStore := store.NewGrantStore(pool)
	grantReqStore := store.NewGrantRequestStore(pool)
	groupStore := store.NewGroupStore(pool)
	// 审计写入时要用数据源名 / 用户名做「主体名快照」，
	// 这样对象改名、删除之后历史记录仍然读得懂（见 internal/audit.Logger）。
	auditLogger := audit.NewLogger(pool).WithNames(store.NewAuditNamer(pool))
	issuer := auth.NewTokenIssuer(cfg.JWTSecret, 12*time.Hour)

	// 上次进程若在执行工单途中崩溃，工单会停在 executing。此刻不可能还有
	// 执行者在跑（单实例），把它们推回 approved，DBA 可以决定要不要重试。
	ticketStore := store.NewChangeTicketStore(pool)
	if n, err := ticketStore.RecoverStuck(ctx); err != nil {
		log.Printf("recover stuck change tickets: %v", err)
	} else if n > 0 {
		log.Printf("recovered %d change ticket(s) stuck in executing", n)
	}

	enforcer, err := authz.NewEnforcer()
	if err != nil {
		log.Fatalf("init enforcer: %v", err)
	}
	if err := syncAuthz(ctx, enforcer, userStore, grantStore, dsStore); err != nil {
		log.Fatalf("sync authz: %v", err)
	}
	log.Println("authz policies loaded")

	// 内置角色策略：dba 与 superadmin 可读全部数据源
	reAddBuiltinPolicies(enforcer)

	querySvc := &querysvc.Service{
		Enforcer: enforcer,
		Auditor:  auditLogger,
		// DefaultRules 当前为空：查询结果不脱敏、原文返回。恢复字段级脱敏时
		// 只需在 DefaultRules 补规则，这里的装配不用改。
		Rules:           querysvc.DefaultRules(),
		Timeout:         time.Duration(cfg.QueryTimeoutSec) * time.Second,
		DefaultRowLimit: cfg.QueryRowLimit,
	}

	// 审批通过后立即刷新 Casbin，无需重启
	refreshAuthz := func(ctx context.Context) {
		if err := refreshAuthzOnce(ctx, enforcer, userStore, grantStore, dsStore); err != nil {
			log.Printf("refresh authz failed: %v", err)
			return
		}
		log.Println("authz refreshed after approval")
	}

	// 定时重建策略：授权带 expires_at，而过期只体现在数据库里。
	// 不刷的话，一条过期授权会一直生效到下次重启——这是真实越权窗口。
	// 审批通过走的 refreshAuthz 是「即时」路径，这里负责兜住「自然过期」。
	go func() {
		interval := time.Duration(cfg.AuthzRefreshSec) * time.Second
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// 失败也要补内置策略（refreshAuthzOnce 内部保证），
				// 否则管理角色会一直 403 到下一次刷新成功。
				if err := refreshAuthzOnce(ctx, enforcer, userStore, grantStore, dsStore); err != nil {
					log.Printf("periodic authz refresh failed: %v", err)
					continue
				}
			}
		}
	}()

	// 消息通知：配置在库里的 notify_settings 表，由 superadmin 在页面上维护。
	//
	// 用 Hub 而不是直接构造一个 notifier：管理员保存配置后要立刻生效，
	// 不能为了改一次机器人地址重启服务。Hub 内部恒有实现（未配置时是 Noop），
	// 所以 httpapi 侧不需要判空。
	notifier := notify.NewHub()
	notifyStore := store.NewNotifySettingsStore(pool)
	// 升级路径：阶段三把凭据放在 env，这里在「库里的配置还为空」时导入一次，
	// 避免已经配好机器人的部署升级后通知静默消失。判断依据是库里的值，
	// 所以管理员之后在页面上清空配置，重启不会被 env 复活。
	if seeded, err := notifyStore.SeedIfEmpty(ctx, cfg.DingTalkWebhook, cfg.DingTalkSecret, cfg.NotifyBaseURL); err != nil {
		log.Printf("seed notify settings from env: %v", err)
	} else if seeded {
		log.Println("notify: imported existing DINGTALK_* env config into notify_settings")
	}
	// 装配：坏配置（比如手工改库写了个非法 URL）只告警不阻断启动——
	// 通知是旁路，不该让平台起不来。装配失败时 Hub 保持 Noop。
	notifyCfg, err := notifyStore.Get(ctx)
	if err != nil {
		log.Printf("load notify settings: %v (notifications disabled)", err)
	} else {
		notifier.Install(notify.New(ctx, notify.Settings{
			Enabled:  notifyCfg.Enabled && notifyCfg.Webhook != "",
			DingTalk: notify.DingTalkConfig{Webhook: notifyCfg.Webhook, Secret: notifyCfg.Secret},
			BaseURL:  notifyCfg.BaseURL,
		}))
		if notifyCfg.Enabled && notifyCfg.Webhook != "" {
			log.Printf("notify: enabled (dingtalk, base_url=%q)", notifyCfg.BaseURL)
		} else if notifyCfg.Enabled && notifyCfg.Webhook == "" {
			log.Println("notify: enabled in settings but webhook is empty, nothing will be sent")
		} else {
			log.Println("notify: disabled by settings")
		}
		cfg.NotifyBaseURL = notifyCfg.BaseURL
	}
	defer notifier.Close()

	// 钉钉扫码登录：配置、state 与账号绑定共用同一个 store。
	//
	// 登录链路每次都现读配置（handler 内 GetSettings），所以管理员在页面上改完
	// 凭据立即生效，不必重启；未配置时扫码整体不可用，密码登录不受影响。
	dingtalkStore := store.NewDingTalkLoginStore(pool)
	newDingTalkClient := func(appKey, appSecret string) httpapi.DingTalkExchanger {
		return &dingtalk.Client{AppKey: appKey, AppSecret: appSecret}
	}
	dingtalkAuthHandler := &httpapi.DingTalkAuthHandler{
		Settings:  dingtalkStore,
		States:    dingtalkStore,
		Accounts:  dingtalkStore,
		Issuer:    issuer,
		NewClient: newDingTalkClient,
	}
	// 离职同步：与工单调度器**刻意分开**——那是「到点执行语句」，
	// 语义与失败后果完全不同，混用会让「同步失败」和「工单漏跑」共用一套告警。
	dingtalkSyncer := &dingtalk.Syncer{
		Settings: dingtalkStore,
		Members:  dingtalkMemberLister{settings: dingtalkStore},
		Accounts: dingtalkSyncAccounts{s: dingtalkStore},
		Purges:   dingtalkStore,
		OnDisabled: func(ctx context.Context, acc dingtalk.BoundAccount) {
			// 同步停用是安全事件，必须留痕。走 logger 直写而不是 auditAccountEvent：
			// 后者需要 gin.Context，而同步不在任何请求里。
			//
			// **必须 recover**：这条回调在 run() 的停用循环里，panic 会直接掀掉
			// 整个进程（没有任何一层接得住），留下一批「停了一半」的账号和一个
			// 没有结论的 last_sync_*。审计失败只该丢一条记录。
			defer func() {
				if r := recover(); r != nil {
					log.Printf("audit user.dingtalk_sync_disabled: recovered panic (ignored): %v", r)
				}
			}()
			if err := auditLogger.Record(ctx, querysvc.AuditEvent{
				ActorID:    0,
				ActorName:  "system",
				ActorRole:  "system",
				Action:     "user.dingtalk_sync_disabled",
				Object:     "user:" + strconv.FormatInt(acc.UserID, 10),
				ObjectType: "user",
				ObjectID:   acc.UserID,
				Detail:     map[string]any{"username": acc.Username, "union_id": acc.UnionID},
			}); err != nil {
				log.Printf("audit user.dingtalk_sync_disabled: %v", err)
			}
		},
	}
	go dingtalkSyncer.RunDaily(ctx)

	// 以下三个 handler 既挂在路由上，又被 MCP 工具复用（见 httpapi.NewMCPServer）。
	// 必须先构造成变量：内联在 NewRouter 的 []Deps 里的话，MCP 那侧拿不到它们的指针，
	// 结果是「网页能查、AI 查不到」，或者更糟——有人为了省事在 mcp 包重写一份。
	queryHandler := &httpapi.QueryHandler{
		Service: querySvc,
		Factory: makeAdapterFactory(ctx, dsStore),
		// 建连前的库级预检（堵白名单探测）：不装就退化成「工厂先跑」，
		// 零授权用户能靠两种报错试出库名是否在白名单里。
		Datasrc:  dsStore,
		Enforcer: enforcer,
	}
	redisHandler := &httpapi.RedisHandler{
		Enforcer: enforcer,
		Factory:  makeRedisTargetFactory(ctx, dsStore, cfg),
	}
	metadataHandler := &httpapi.MetadataHandler{
		// 元数据接口同时需要「数据源配置」和「授权 scope」，
		// 用 grantStore 实现 scopeLister，交给类型断言即可。
		Store:    metadataStore{ds: dsStore, grants: grantStore},
		Factory:  makeAdapterFactory(ctx, dsStore),
		Enforcer: enforcer,
		// Redis 不走 Adapter：列 db 号要直接连实例跑 INFO / CONFIG
		RedisFactory: makeRedisTargetFactory(ctx, dsStore, cfg),
	}
	changeHandler := &httpapi.ChangeTicketHandler{
		Tickets: ticketStore,
		Datasrc: dsStore,
		Factory: makeAdapterFactory(ctx, dsStore),
		// 回滚专用：不校验库白名单（白名单被收窄后，已执行的工单仍要能撤回）。
		// 没装配时回滚回落 Factory（保持既有行为）。
		RollbackFactory: makeTicketRollbackFactory(ctx, dsStore),
		// Redis 不走 adapter.New：它的「连接」是缓存复用的客户端，
		// 变更链路拿同一个客户端建写执行器（见 httpapi/change_backend.go）。
		RedisFactory: makeRedisTargetFactory(ctx, dsStore, cfg),
		Service: &changesvc.Service{
			Timeout:         time.Duration(cfg.ChangeExecTimeoutSec) * time.Second,
			MaxSnapshotRows: cfg.ChangeSnapshotMaxRows,
		},
		Enforcer: enforcer,
		// 审批人在请求里等执行结果；上限略大于语句超时，给落库留余量
		ExecTimeout: time.Duration(cfg.ChangeExecTimeoutSec)*time.Second + 30*time.Second,
	}

	// 定时执行调度器：与审批落库之后的那条自动执行路径共用同一个 handler，
	// 所以「定时执行」与「审批者点执行」不会出现两套行为。
	//
	// RunScheduled 的真实签名还多返回一个 httpapi 包内的 ticketOutcome，
	// 这里用闭包丢掉它、只把 error 交给调度器——changesched 不该知道 HTTP 状态码。
	sched := &changesched.Scheduler{
		Store: ticketStore,
		Runner: changesched.RunnerFunc(func(ctx context.Context, id int64) error {
			_, err := changeHandler.RunScheduled(ctx, id)
			return err
		}),
		// 漏跑只标记不执行，但「平台把这张单放弃了」必须留痕：否则那张单
		// 一直停在 approved，事后没人知道平台为什么没跑。审计的形状在
		// handler 里（AuditScheduleMissed），这里只接线。
		OnMissed: changeHandler.AuditScheduleMissed,
	}
	go sched.Run(ctx, time.Duration(cfg.ChangeScheduleSec)*time.Second)
	log.Printf("change scheduler: every %ds", cfg.ChangeScheduleSec)

	// 个人访问令牌：鉴权（验令）与令牌管理（签发 / 撤销）共用同一个 store。
	tokenStore := store.NewAccessTokenStore(pool)
	tokenAuth := &auth.TokenAuthenticator{
		Lookup: tokenLookupAdapter{s: tokenStore},
		// 一分钟内只写一次 last_used_at：一次对话可能连发十几个工具调用，
		// 每次都写会把这张表写成热点，而它只用来回答「这令牌还在用吗」。
		TouchMinAge: time.Minute,
	}
	// MCP：装配缺失时 mountMCP 什么都不挂（端点静默不存在），
	// 所以 MCPDeps 的每个字段都必须真的给上。
	mcpServer := httpapi.NewMCPServer(&httpapi.MCPDeps{
		Grants:   grantStore,
		Metadata: metadataHandler,
		Query:    queryHandler,
		Redis:    redisHandler,
		Change:   changeHandler,
		// 审计：MCP 提的工单也必须有 change.submit 记录。
		// 不靠 NewRouter 里的包级变量——那个赋值得更晚，且测试里常绕开。
		Audit: auditLogger,
		// 授权申请四件套：与网页 GrantReq 用的是同一组 store 实例，
		// 校验口径（角色 / 免申请 / 是否开放 / 天数 / 重复申请）只有一份。
		GrantRequests: grantReqStore,
		Applyable:     dsStore,
	}, cfg.MCPMaxRows)

	router := httpapi.NewRouter(httpapi.Deps{
		Issuer:        issuer,
		// 不配 = 不信任任何代理（见 Deps.TrustedProxies 的注释）。
		TrustedProxies: cfg.TrustedProxies,
		Auditor:       auditLogger,
		Notifier:      notifier,
		NotifyBaseURL: cfg.NotifyBaseURL,
		// 通知正文里的申请人 / 审批人姓名。复用账号 store（只读 Get）。
		NotifyUsers: userStore,
		NotifyConfig:  &httpapi.NotifyConfigHandler{Store: notifyStore, Hub: notifier},
		// 审计日志的读取入口（仅超管）。与写入无关：写入一直走 Auditor，
		// 这个 handler 只负责把已经落库的记录翻出来。
		Audit:       &httpapi.AuditLogHandler{Store: store.NewAuditStore(pool)},
		AuthHandler: &httpapi.AuthHandler{Users: userStore, Issuer: issuer},
		DingTalkAuth: dingtalkAuthHandler,
		DingTalkSettings: &httpapi.DingTalkSettingsHandler{
			Settings: dingtalkStore,
			Updater:  dingtalkStore,
			Syncer:   dingtalkSyncer,
		},
		Datasource: newDatasourceHandler(dsStore, envStore, refreshAuthz),
		// 环境标签：仅 DBA 维护，只用于展示与配色。
		DatasourceEnv: &httpapi.DatasourceEnvHandler{Store: envStore},
		Query:         queryHandler,
		// 语句校验：连库校验要真的连一次目标库，所以复用查询那套工厂。
		// 它不执行语句、不写业务审计，只把结论返回给前端决定按钮能否点。
		SQLValidate: &httpapi.SQLValidateHandler{
			Datasrc: dsStore,
			Factory: makeAdapterFactory(ctx, dsStore),
			// 连库校验会让目标库解析语句，报错能区分「表不存在」与「语法错误」——
			// 不给鉴权就是一个表名/库名探测口子，所以沿用查询页那把闸门。
			Enforcer: enforcer,
		},
		Export: &httpapi.ExportHandler{
			Service: querySvc,
			Factory: makeAdapterFactory(ctx, dsStore),
			// 只在「没批导出」的拒绝分支里用来查数据源类型：拼「有没有查询
			// 权限」那个判定对象要知道 PG 是五段、其它是四段。
			Datasrc: dsStore,
			// 导出闸门读的是 grant_record.can_export（单个数据源一条授权），
			// 所以 A 源批了导出、B 源没批时，B 源的导出请求会在这里被拒。
			Grants: grantStore,
			// 只用于把「没查询权限」与「有查询权限但没批导出」区分开，
			// 给出不同的提示；不参与放行判断。
			Enforcer: enforcer,
			// Redis 导出复用查询的同一套连接与 db 号解析。
			RedisFactory: makeRedisTargetFactory(ctx, dsStore, cfg),
		},
		Redis: redisHandler,
		GrantReq: &httpapi.GrantRequestHandler{
			Requests: grantReqStore,
			Datasrc:  dsStore,
			OnApprove: func(ctx context.Context, g *model.Grant) {
				refreshAuthz(ctx)
			},
		},
		Change: changeHandler,
		Grant: &httpapi.GrantHandler{
			Store: grantStore,
			// 吊销后立即重建策略：收回权限是应急动作，不能等定时刷新。
			OnRevoke: func(ctx context.Context) {
				refreshAuthz(ctx)
			},
		},
		Metadata: metadataHandler,
		Group:    &httpapi.GroupHandler{Store: groupStore},
		// 「修改自己的密码」对所有角色开放。不传 OnPasswordChange：
		// 当前没有 token 吊销机制，改密后已签发的 token 仍会用满有效期
		// （与停用账号的口径一致）。将来做密码版本号时在这里接上即可。
		TokenAuth:    tokenAuth,
		Token:        &httpapi.TokenHandler{Store: tokenStore, Users: userStore, TTLDays: 90},
		MCP:          &httpapi.MCPHandler{Server: mcpServer},
		MCPDisabled:  !cfg.MCPEnabled,
		SelfPassword: &httpapi.SelfPasswordHandler{Users: userStore},
		Me:           &httpapi.MeHandler{Users: userStore},
		User: &httpapi.UserHandler{
			Store: userStore,
			// 改角色 / 停用 / 删除后立刻重建策略：
			// 这些动作都是应急或安全相关的，等 60 秒的定时刷新不可接受。
			// 注意 refreshAuthz 内部已包含 reAddBuiltinPolicies，
			// 不会因为重建而清掉 dba/superadmin 的内置策略。
			OnUserChange: func(ctx context.Context) {
				refreshAuthz(ctx)
			},
		},
	})

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("listening on %s", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	log.Println("datawarden stopped")
}

// reAddBuiltinPolicies 重新挂上内置角色策略。
//
// SyncGrants 会先清空 p 段再按数据库记录重建，内置的 dba / superadmin 策略
// 不在数据库里，会被一起清掉。所以凡是调用 syncAuthz 之后都必须补一次，
// 否则刷新一次策略，DBA 自己就查不了任何数据了。
//
// 策略对象是 ds:*:*:*（四段全通配），意味着管理角色可以查任何数据源、
// 任何库、任何表，且不需要 grant_record——这是产品上明确的约定：
// 审批人不进审批流程。对象格式与「为什么不能写成 ds:*」见
// authz.BuiltinPolicyObject 的注释。
func reAddBuiltinPolicies(e *authz.Enforcer) {
	for _, sub := range authz.PrivilegedPolicySubjects {
		e.AddPolicy(sub, authz.BuiltinPolicyObject, "read")
	}
}

// metadataStore 把「数据源读取」和「授权 scope 查询」组合成元数据接口需要的存储。
//
// 拆成两个 store 是因为职责不同（一个是配置，一个是权限），
// 但元数据接口两个都要：读配置才知道连哪，读授权才知道能看哪些表。
// 用一个适配器组合起来比让 DatasourceStore 反依赖 GrantStore 更干净。
type metadataStore struct {
	ds     *store.DatasourceStore
	grants *store.GrantStore
}

func (m metadataStore) List(ctx context.Context) ([]model.Datasource, error) {
	return m.ds.List(ctx)
}

func (m metadataStore) Get(ctx context.Context, id int64) (*model.Datasource, error) {
	return m.ds.Get(ctx, id)
}

func (m metadataStore) GetForEdit(ctx context.Context, id int64) (*model.Datasource, error) {
	return m.ds.GetForEdit(ctx, id)
}

func (m metadataStore) Create(ctx context.Context, ds *model.Datasource) (int64, error) {
	return m.ds.Create(ctx, ds)
}

func (m metadataStore) Update(ctx context.Context, ds *model.Datasource) error {
	return m.ds.Update(ctx, ds)
}

func (m metadataStore) Delete(ctx context.Context, id int64) error {
	return m.ds.Delete(ctx, id)
}

func (m metadataStore) GrantScopes(ctx context.Context, userID, datasourceID int64) ([]string, error) {
	return m.grants.GrantScopes(ctx, userID, datasourceID)
}

// syncAuthz 的三个读依赖都抽成最小接口，只为让「读失败不得动已有策略」
// 这条约束有一条**不依赖数据库**的用例：直接传具体 store 时，测试只能靠
// 关掉整个连接池，而那会让 AllRoles 先失败——OpenDatasourceIDs 与 ActiveGrants
// 的 err 分支就永远没人走（实测变异仍绿）。
type rolesLister interface {
	AllRoles(ctx context.Context) (map[int64]string, error)
}

type activeGrantsLister interface {
	ActiveGrants(ctx context.Context) ([]model.Grant, error)
}

type openDatasourceLister interface {
	OpenDatasourceIDs(ctx context.Context) ([]int64, error)
}

// refreshAuthzOnce 重建策略，并**无条件**补一次内置策略。
//
// 抽成包级函数是为了让「失败也要补」这条能被用例钉住：写成 main 里的闭包时，
// 把 reAddBuiltinPolicies 挪回 `if err != nil { return }` 之后不会有任何用例变红，
// 而后果是 dba / superadmin 在平台库瞬断期间全线 403。
func refreshAuthzOnce(ctx context.Context, e *authz.Enforcer, users rolesLister, grants activeGrantsLister, datasources openDatasourceLister) error {
	err := syncAuthz(ctx, e, users, grants, datasources)
	// 无论成败都必须补内置策略：syncAuthz 内部的 SyncGrants 会清空整个 p 段，
	// 失败时策略停在「只有普通授权」的状态，管理角色的 ds:*:*:* 缺失。
	reAddBuiltinPolicies(e)
	return err
}

// syncAuthz 用数据库现状重建 Casbin 策略。
// 顺序必须是先 SyncRoles 再 SyncGrants，否则 g 段为空导致角色权限失效。
//
// 两道顺序约束，都踩过就回不来：
//  1. 三份数据（roles / grants / openIDs）必须**全部先读出来**，再动策略。
//     任何一次读失败都发生在清空 p 段之前，不会留下「p 段已清空但策略不全」
//     的中间态。免申请开关的 OpenDatasourceIDs 就是因为放在 SyncGrants 之后
//     才引入了一个新的失败窗口（平台库瞬断 → 管理角色全线 403）。
//  2. AddOpenDatasourcePolicies 必须放在 SyncGrants **之后**：SyncGrants 会
//     清空整个 p 段，先加的免申请策略会被清掉（与 reAddBuiltinPolicies 同一个陷阱）。
//     它按数据库当前的开关注重新生成，因此关掉开关后策略不再出现、立即失效。
//
// 即便如此，调用方仍须在 syncAuthz 失败时补一次 reAddBuiltinPolicies：
// SyncGrants 自身失败同样会留下被清空的 p 段。
func syncAuthz(ctx context.Context, e *authz.Enforcer, users rolesLister, grants activeGrantsLister, datasources openDatasourceLister) error {
	roles, err := users.AllRoles(ctx)
	if err != nil {
		return err
	}
	active, err := grants.ActiveGrants(ctx)
	if err != nil {
		return err
	}
	// 免申请查询的数据源：为 developer 角色补整源策略。
	// 查询失败必须报错而不是当成「没有开放的数据源」——那会让 DBA
	// 以为开关没生效而去查配置，实际是平台库读失败。
	openIDs, err := datasources.OpenDatasourceIDs(ctx)
	if err != nil {
		return err
	}

	if err := e.SyncRoles(roles); err != nil {
		return err
	}
	policies := make([]authz.GrantPolicy, 0, len(active))
	for _, g := range active {
		policies = append(policies, authz.GrantPolicy{
			UserID:       g.UserID,
			DatasourceID: g.DatasourceID,
			Scope:        g.Scope,
			Action:       g.Action,
		})
	}
	if err := e.SyncGrants(policies); err != nil {
		return err
	}
	return e.AddOpenDatasourcePolicies(openIDs)
}

// makeRedisTargetFactory 按数据源 ID 与 db 号构造 Redis 查询目标。
//
// db 号来自请求而不是数据源配置（Redis 数据源覆盖整个实例，不绑定 db）：
// 查询 / 导出 / 工单各自指定，连接按「数据源 + db」复用。密码来自数据源自身。
func makeRedisTargetFactory(ctx context.Context, dsStore *store.DatasourceStore, cfg *config.Config) httpapi.RedisTargetFactory {
	return func(ctx context.Context, datasourceID int64, db int) (*httpapi.RedisTarget, error) {
		ds, err := dsStore.Get(ctx, datasourceID)
		if err != nil {
			return nil, err
		}
		if ds.Type != model.TypeRedis {
			return nil, fmt.Errorf("datasource %d is not a redis datasource", datasourceID)
		}
		// handler 层已经校验过，这里是最后一道：负数传给驱动会报难懂的错。
		if db < 0 {
			return nil, fmt.Errorf("redis db index must be non-negative, got %d", db)
		}

		password := ds.Password

		// 缓存连接：相同数据源 + 相同 db 复用同一 client，避免每次查询重新握手。
		// 必须把 db 放进 key：一个 client 在 SELECT 之后固定落在一个 db 上，
		// 按 id 缓存会让「查 db 3」拿到「连着 db 0」的连接，查到的是别的库的数据。
		client, err := redisClients.get(datasourceID, db, ds, password, cfg.RedisScanMaxKeys)
		if err != nil {
			return nil, err
		}

		return &httpapi.RedisTarget{
			Query:    redisq.NewQueryService(client, cfg.RedisScanMaxKeys),
			Database: db,
		}, nil
	}
}

// redisClientCache 复用 Redis 连接，避免每次查询都重新 AUTH。
//
// key 是「数据源 ID + db 号」而不是只有 ID，理由见 makeRedisTargetFactory。
type redisClientCache struct {
	mu      sync.Mutex
	clients map[redisClientKey]*redisq.Client
}

// redisClientKey 是连接缓存的键：同一个数据源的不同 db 是不同的连接。
type redisClientKey struct {
	datasourceID int64
	db           int
}

var redisClients = &redisClientCache{clients: map[redisClientKey]*redisq.Client{}}

func (c *redisClientCache) get(id int64, db int, ds *model.Datasource, password string, maxKeys int) (*redisq.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := redisClientKey{datasourceID: id, db: db}
	if cl, ok := c.clients[key]; ok {
		return cl, nil
	}
	addr := fmt.Sprintf("%s:%d", ds.Host, ds.Port)
	cl, err := redisq.NewClient(addr, ds.Username, password, db, maxKeys)
	if err != nil {
		return nil, err
	}
	c.clients[key] = cl
	return cl, nil
}

// makeAdapterFactory 按数据源 ID 与目标 database 构造 SQL Adapter，并回传数据源行。
//
// 回传数据源行不是顺手带的：querysvc 拼鉴权对象要知道数据源类型
// （PG 五段、其它四段，见 querysvc.SQLAuthzObject），而这里本来就读过这一行。
func makeAdapterFactory(ctx context.Context, dsStore *store.DatasourceStore) httpapi.AdapterFactory {
	return newAdapterFactory(ctx, dsStore, true)
}

// makeTicketRollbackFactory 是**回滚专用**的工厂：不校验库白名单。
//
// 为什么回滚必须能绕过白名单：工单执行时白名单放行了 db `shop`，事后 DBA
// 把白名单收窄成 `["orders"]`，此时点回滚会被闸门拦下——而回滚的目标库是
// 工单里**已经记死**的既成事实，语句当初就是在那里执行的。拦住它等于让
// 已经改进去的数据无法撤回，与 checkTicketPGDB「回滚刻意不拦」是同一条理由。
//
// **只有回滚能用**：执行路径必须继续过闸门，否则白名单形同虚设。
func makeTicketRollbackFactory(ctx context.Context, dsStore *store.DatasourceStore) httpapi.AdapterFactory {
	return newAdapterFactory(ctx, dsStore, false)
}

func newAdapterFactory(ctx context.Context, dsStore *store.DatasourceStore, enforceWhitelist bool) httpapi.AdapterFactory {
	return func(datasourceID int64, database string) (adapter.Adapter, *model.Datasource, error) {
		ds, err := dsStore.Get(ctx, datasourceID)
		if err != nil {
			return nil, nil, err
		}
		if ds == nil {
			// 读成功却没有行 = 数据源不存在。返回 error 而不是 nil 行：
			// 否则调用方要靠判空才能发现，漏判就会走到「类型未知」的分支。
			return nil, nil, fmt.Errorf("datasource %d not found", datasourceID)
		}

		// 账号密码都是数据源自己的配置，不再有全局回落。
		// 之前所有库共用 QUERY_DB_USER 一组账号，等于放弃最小权限。

		// PostgreSQL 多库（迁移 0042）：调用方指定的 database 优先，留空则用
		// 数据源配置的引导库（再空由 adapter 回落 postgres）。
		//
		// **只对 PG 生效**：MySQL / MongoDB 的「默认库」是数据源自己的配置，
		// 查询时由 QueryInDatabase 切库，不该被调用方覆盖——覆盖会让
		// 「数据源配了默认库」这件事在某些调用点上悄悄失效。
		dbName := ds.Database
		if ds.Type == model.TypePostgreSQL && database != "" {
			// 库白名单是 DBA 主动收窄的口子：配了之后，账号本身能连上的库
			// 也不许用。这里是**所有** PG 连接的必经之路，闸门放在这里而不是
			// 散进各个 handler——散落必漏，漏一处就是一个能连工资库的口子。
			//
			// enforceWhitelist=false 只出现在回滚路径（makeTicketRollbackFactory）：
			// 回滚的目标库是工单里已经记死的既成事实，不该受**当前**白名单约束。
			if enforceWhitelist && !ds.AllowsDatabase(database) {
				return nil, nil, fmt.Errorf("数据源未开放库 %q", database)
			}
			dbName = database
		}

		// 契约：**成功时 ad 与 ds 都非 nil**（失败一律 error）。
		// 调用方（metadata 的 6 处 / query / export / mcp）因此直接 defer ad.Close()
		// 而不再判空——若将来有调用方违反这条，表现为 nil 接口 panic 而不是
		// 一句 500，所以这里不能返回 (nil, ds, nil)。
		ad, err := adapter.New(adapter.ConnConfig{
			Type:       string(ds.Type),
			Host:       ds.Host,
			Port:       ds.Port,
			Database:   dbName,
			User:       ds.Username,
			Password:   ds.Password,
			AuthSource: ds.AuthSource,
			Options:    ds.Options,
		})
		if err != nil {
			return nil, nil, err
		}
		return ad, ds, nil
	}
}

// newDatasourceHandler 装配数据源 handler。
//
// 抽成函数是为了让「OnChange 必须非 nil」这条能被用例钉住：写成内联字面量时，
// 把 OnChange 删掉不会有任何用例变红，而后果是关掉「免申请查询」开关后
// 要等 AUTHZ_REFRESH_SEC（默认 60s）的定时刷新才失效——收回权限等一分钟
// 不可接受。
//
// Envs 用于写入前校验 env_id 是否存在：不装的话，指向已删环境的保存请求
// 会撞外键变 500，用户看到的是英文 SQL 错误。
//
// OnChange 必须脱离请求 ctx：策略重建中途被取消（DBA 浏览器断开 / 请求超时）
// 会留下「p 段已清空但策略不全」的中间态。WithoutCancel 保留 ctx 里的值
// （trace / 租户信息），只去掉取消信号，再加独立超时防挂死。
func newDatasourceHandler(dsStore *store.DatasourceStore, envStore *store.EnvStore, refresh func(context.Context)) *httpapi.DatasourceHandler {
	return &httpapi.DatasourceHandler{
		Store:  dsStore,
		Tester: adapterProbe{},
		Envs:   envStore,
		OnChange: func(ctx context.Context) {
			c2, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			refresh(c2)
		},
	}
}

// adapterProbe 把 adapter.Probe 适配成 httpapi.ConnTester。
// 单独包一层是为了让 httpapi 不直接依赖 adapter 的探测细节。
type adapterProbe struct{}

func (adapterProbe) Test(ctx context.Context, cfg httpapi.TestConnConfig) (*httpapi.TestConnResult, error) {
	res, err := adapter.Probe(ctx, adapter.ProbeConfig{
		Type:       cfg.Type,
		Host:       cfg.Host,
		Port:       cfg.Port,
		Database:   cfg.Database,
		User:       cfg.User,
		Password:   cfg.Password,
		AuthSource: cfg.AuthSource,
		Options:    cfg.Options,
	})
	if err != nil {
		return nil, err
	}
	return &httpapi.TestConnResult{
		OK:        res.OK,
		Message:   res.Message,
		ElapsedMs: res.ElapsedMs,
	}, nil
}

// tokenLookupAdapter 把 *store.AccessTokenStore 适配成 auth.TokenLookup。
//
// 走适配器而不是让 store 直接实现接口：那会把 store.FindActiveByHash 的
// 返回值退化成四个标量，而完整的令牌元数据（id / name / last_used_at）
// 对其它调用方（比如「按令牌查审计」）是有用的。
type tokenLookupAdapter struct{ s *store.AccessTokenStore }

// FindActiveByHash 返回可用的令牌与其归属人。不匹配时全部返回零值 + nil。
func (a tokenLookupAdapter) FindActiveByHash(ctx context.Context, hash string) (int64, int64, string, string, error) {
	t, username, role, err := a.s.FindActiveByHash(ctx, hash)
	if err != nil {
		return 0, 0, "", "", err
	}
	if t == nil {
		return 0, 0, "", "", nil
	}
	return t.ID, t.UserID, username, role, nil
}

// TouchLastUsed 更新最近使用时间（节流由 store 内部的 SQL 条件完成）。
func (a tokenLookupAdapter) TouchLastUsed(ctx context.Context, id int64, minAge time.Duration) error {
	return a.s.TouchLastUsed(ctx, id, minAge)
}

// dingtalkMemberLister 按**当前配置**构造钉钉客户端并拉取在职成员。
//
// 不把客户端固定在装配期：管理员在页面上换了凭据之后，同步任务必须用新的，
// 否则「改了配置却要重启才生效」会让人以为配置没保存。
type dingtalkMemberLister struct{ settings *store.DingTalkLoginStore }

func (l dingtalkMemberLister) ListActiveUnionIDs(ctx context.Context) (map[string]struct{}, error) {
	cfg, err := l.settings.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	if cfg.AppKey == "" || cfg.AppSecret == "" {
		return nil, errors.New("钉钉登录凭据未配置")
	}
	return (&dingtalk.Client{AppKey: cfg.AppKey, AppSecret: cfg.AppSecret}).ListActiveUnionIDs(ctx)
}

// dingtalkSyncAccounts 把 store 的行类型适配成同步任务要的账号类型。
type dingtalkSyncAccounts struct{ s *store.DingTalkLoginStore }

func (a dingtalkSyncAccounts) BoundActiveUsers(ctx context.Context) ([]dingtalk.BoundAccount, error) {
	rows, err := a.s.BoundActiveUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]dingtalk.BoundAccount, 0, len(rows))
	for _, r := range rows {
		out = append(out, dingtalk.BoundAccount{UserID: r.UserID, Username: r.Username, UnionID: r.UnionID})
	}
	return out, nil
}

func (a dingtalkSyncAccounts) DisableByUnionID(ctx context.Context, unionID string) (bool, error) {
	return a.s.DisableByUnionID(ctx, unionID)
}

package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// DatasourceStore 是数据源持久化的最小接口。
type DatasourceStore interface {
	List(ctx context.Context) ([]model.Datasource, error)
	// Get 是**严格**读取：解密失败会报错。执行路径（查询 / 工单 / 测试连接 /
	// MCP）必须用它，绝不能拿到空密码去连目标库。
	Get(ctx context.Context, id int64) (*model.Datasource, error)
	// GetForEdit 是**管理**读取：解密失败不报错，只标记 PasswordUndecryptable。
	// 详情弹窗与 Update 前置读必须用它——否则换错主密钥后 DBA 打不开编辑弹窗，
	// 文档承诺的「在界面上逐个重填密码」这条自救路径就不存在了。
	GetForEdit(ctx context.Context, id int64) (*model.Datasource, error)
	Create(ctx context.Context, ds *model.Datasource) (int64, error)
	Update(ctx context.Context, ds *model.Datasource) error
	Delete(ctx context.Context, id int64) error
}

type DatasourceHandler struct {
	Store DatasourceStore
	// Tester 用于「测试连接」。为 nil 时该接口返回 503。
	Tester ConnTester
	// Envs 用于校验 env_id 指向的环境是否真的存在，可为 nil。
	//
	// 为什么必须在写入前校验、而不是靠外键兜底：env_id 指向已删除/不存在的环境时，
	// INSERT/UPDATE 会抛 23503，handler 只能看到一条英文数据库错误，
	// 于是「这个环境不在了，请重新选」被报成 500 —— 用户不知道该怎么办，
	// 还会以为平台坏了。这与「填错库名」是同一类用户输入问题，必须给 409 + 中文。
	//
	// 可达路径：DBA A 打开数据源编辑弹窗，DBA B 把该数据源改到别的环境后删掉原环境，
	// A 点保存时提交的仍是旧 env_id。实测过，不是理论问题。
	//
	// 为 nil 时不校验（旧装配 / 只测其它接口的夹具）：这时外键仍会拦住脏数据，
	// 只是错误形态退化成 500。生产装配在 main 里必须给它赋值。
	Envs EnvStore
	// OnChange 在数据源写入（新建 / 修改 / 删除）成功后触发，用于立即重建
	// Casbin 策略。为 nil 时不刷新，等下一次定时刷新（默认 60s）生效。
	//
	// 为什么必须即时刷新：「免申请查询」开关是权限开关，关掉它属于收回权限，
	// 与吊销授权同一性质——等一分钟的窗口意味着这一分钟里开发者仍能免申请
	// 查询一个已经被关掉的数据源。
	OnChange func(ctx context.Context)
}

func (h *DatasourceHandler) List(c *gin.Context) {
	items, err := h.Store.List(c.Request.Context())
	if err != nil {
		// 错误细节只进日志：底层 SQL / 解密错误里可能带库名、约束名、密钥指纹。
		log.Printf("list datasources: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// Get 返回单个数据源详情。
//
// **不回显密码**（连 DBA 也不回显）：密码在库里是密文，回显明文意味着
// 每次打开编辑弹窗都把它经浏览器与网络再传一趟，把加密的收益还回去一半。
// 前端密码框留空即表示「不修改」，Update 的语义本来就支持这一点；
// 需要确认密码是否已配时看 has_password。
func (h *DatasourceHandler) Get(c *gin.Context) {
	id, ok := parseID(c, "id")
	if !ok {
		return
	}
	// 用 GetForEdit（容忍解不开）而不是 Get：换错主密钥后 DBA 必须还能打开
	// 编辑弹窗重填密码。若这里因解密失败而 500，整条恢复路径就被自己堵死了。
	ds, err := h.Store.GetForEdit(c.Request.Context(), id)
	if err != nil {
		// 读失败 ≠ 不存在：故障回 500，不能报成 404 引导人去核对数据源名称。
		// 错误信息也不回显（底层错误可能带密钥指纹）。
		if !isDatasourceMissing(err) {
			log.Printf("get datasource: read %d: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
		return
	}
	c.JSON(http.StatusOK, ds)
}

type applyScopeReq struct {
	Database string   `json:"database"`
	Tables   []string `json:"tables"`
}

type datasourceReq struct {
	Name         string            `json:"name" binding:"required"`
	Type         string            `json:"type" binding:"required"`
	Host         string            `json:"host" binding:"required"`
	Port         int               `json:"port" binding:"required"`
	Database     string            `json:"database"`
	Username     string            `json:"username"`
	Password     string            `json:"password"`
	AuthSource   string            `json:"auth_source"`
	Options      map[string]string `json:"options"`
	ApplyEnabled bool              `json:"apply_enabled"`
	MaxApplyDays int               `json:"max_apply_days"`
	// ApplyScopes 已废弃：不再配置「允许申请的库表范围」，
	// 数据源开放申请即可申请其下任意库/表。字段留在请求体里是为了
	// 兼容旧版前端（会带一个空数组），服务端一律忽略。
	ApplyScopes []applyScopeReq `json:"apply_scopes"`
	Description string          `json:"description"`
	// OpenQuery 是「免申请查询」开关（迁移 0040）。指针用来区分「没传」与「false」：
	//
	//   - Create：缺省按 false（需要申请），与加字段之前完全一致。
	//   - Update：**缺省即不改**。Update 是全量覆盖，若把没传当成 false，
	//     任何旧版前端 / 脚本 / curl 的一次 PUT（哪怕只改描述）都会静默关掉
	//     免申请开关——用户「本来能查，突然又要申请」，而 DBA 什么都没动过。
	//     与 env_id 的 COALESCE 同一口径。
	OpenQuery *bool `json:"open_query"`
	// EnvID 是环境标签。新建时前端强制选，但服务端允许缺省——
	// 缺省时由迁移里那条「env_id IS NULL 就回填未分类」保证不会出现没有环境的数据源。
	EnvID *int64 `json:"env_id"`
	// Databases 是 PostgreSQL 的库白名单（迁移 0042）。指针用来区分
	// 「没传」与「传了空数组」：
	//
	//   - Create：两者等价，都是「留空 = 自动发现该账号可 CONNECT 的全部库」。
	//   - Update：**缺省即不改**。Update 是全量覆盖，store 直接写 db_whitelist 列，
	//     把没传当成空数组会让旧版前端 / 脚本 / curl 的一次 PUT（哪怕只改描述）
	//     静默清空白名单——DBA 配好的收窄范围无痕消失，变成「自动发现全部库」。
	//     与 open_query / env_id 同一口径。
	//
	// 显式传空数组是「清空白名单」，语义不同，必须能表达。
	Databases *[]string `json:"databases"`
}

// validTypes 限制可登记的数据源类型，避免脏数据进入 Adapter 构造。
var validTypes = map[string]bool{
	string(model.TypeMySQL):      true,
	string(model.TypePostgreSQL): true,
	string(model.TypeRedis):      true,
	string(model.TypeMongoDB):    true,
}

// toModel 把请求转成模型。密码按明文写入。
//
// ApplyScopes 固定为空：可申请范围不再由数据源配置（不填即全部），
// 旧版前端带上来的值直接丢弃，避免「界面已无此配置、库里却还留着旧白名单」
// 造成两套口径。
//
// Redis 的 Database 强制清空：数据源不绑定 db，db 号在查询 / 导出 / 工单时指定。
// 老数据可能还存着 db 号，这里不清的话，列表与详情会显示一个已经不生效的值。
func (r datasourceReq) toModel() *model.Datasource {
	database := r.Database
	if model.DatasourceType(r.Type) == model.TypeRedis {
		database = ""
	}
	return &model.Datasource{
		Name:         r.Name,
		Type:         model.DatasourceType(r.Type),
		Host:         r.Host,
		Port:         r.Port,
		Database:     database,
		// 白名单只对 PostgreSQL 有意义：其它类型留空，
		// 免得库里留一份「看起来在生效、其实没人读」的配置。
		Databases:    normalizeDatabases(r.Databases, model.DatasourceType(r.Type)),
		Username:     r.Username,
		Password:     r.Password,
		AuthSource:   r.AuthSource,
		Options:      r.Options,
		ApplyEnabled: r.ApplyEnabled,
		MaxApplyDays: r.MaxApplyDays,
		Description:  r.Description,
		EnvID:        r.EnvID,
		// Create 语义：没传就是 false（需要申请）。
		OpenQuery: r.OpenQuery != nil && *r.OpenQuery,
	}
}

// normalizeDatabases 归一 PostgreSQL 的库白名单：trim、丢空串、去重。
//
// 只在 PG 上保留：其它类型一律 nil（库里存空数组）。
// 非 PG 传了白名单也不报错——那只是前端把上一个类型留下的表单值带了过来，
// 为它回 400 会让「先填 PG 再切 MySQL」的人在保存时被一句无关的提示拦住。
func normalizeDatabases(in *[]string, typ model.DatasourceType) []string {
	if in == nil || typ != model.TypePostgreSQL {
		return nil
	}
	out := make([]string, 0, len(*in))
	seen := make(map[string]struct{}, len(*in))
	for _, raw := range *in {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		// 空数组与 nil 对 store 是同一件事（orEmptyStrings），统一成 nil
		// 让「留空 = 自动发现」只有一种内部形态。
		return nil
	}
	return out
}

// validateDatasource 按数据源类型校验必填项，返回空串表示通过。
//
// 为什么不能只靠前端表单校验：表单是唯一的守卫时，任何绕过前端的调用
// （脚本、旧版前端、改包）都能存进一条必然连不上的数据源，
// 而错误要到「用户点查询」时才暴露，且报的是驱动层的含糊错误。
//
// 各类型的必填项不同（见 README「各类型对连接字段的要求」）：
//   - PostgreSQL：库名**可空**（迁移 0042 降级为引导库，留空时 adapter 用
//     postgres；它只用于测试连接与探库，查询用哪个库由请求携带）
//   - MongoDB：默认库必填，否则不知道要查哪个库
//   - MySQL：库名可空（连接但不选库，查询时写 db.table）
//   - Redis：不绑定 db（database 存空），db 号在查询 / 导出 / 工单时由用户选择
func validateDatasource(ds *model.Datasource) string {
	switch ds.Type {
	case model.TypePostgreSQL:
		// connect_db 在多库之后不再生效（newPostgres 只在调用方没指定库时才看它）。
		// 留着它比删掉更糟：配置看起来在生效、实际被静默忽略，
		// 而 DBA 以为「语句会落在 connect_db 指定的库上」——那正是改错库的事故。
		if _, ok := ds.Options["connect_db"]; ok {
			return "PostgreSQL 不再支持 connect_db 高级参数：查询落在哪个库由请求携带并经库白名单校验，请改用「库白名单」"
		}
		// 白名单里的库名必须是**字面量**：通配符没有意义（白名单是精确匹配），
		// 而留着它会让人以为「配了 * 就等于自动发现」——恰好相反，
		// 自动发现是**留空**，写了 * 之后任何真实库名都不匹配，等于全部拒绝。
		for _, name := range ds.Databases {
			if strings.ContainsAny(name, "*%") {
				return "库白名单必须是具体的库名，不能含通配符；留空表示自动发现可访问的库"
			}
		}
	case model.TypeMongoDB:
		if strings.TrimSpace(ds.Database) == "" {
			return "MongoDB 必须填写默认库，否则无法确定要查哪个库"
		}
	}

	// 有密码必须有账号（MongoDB 的 SCRAM 认证需要用户名；
	// Redis 例外——它可以是纯 requirepass 密码认证）
	if strings.TrimSpace(ds.Password) != "" && strings.TrimSpace(ds.Username) == "" &&
		ds.Type != model.TypeRedis {
		return "填写了连接密码，但未填连接账号"
	}
	return ""
}

// checkEnvExists 校验 env_id 指向的环境存在。返回 false 时已写入响应。
//
// 三类结果分开处理：
//   - env_id 为 nil：放行。新建时允许不选环境，迁移里那条「env_id IS NULL
//     就回填未分类」的 UPDATE 会兜底，不会留下没有环境的数据源。
//   - 环境查不到（store.ErrEnvNotFound）：**409**。这是用户输入问题（选了一个
//     已经不存在的环境），处置是「重新选一个」；用 400 也说得过去，但这里统一
//     走 409，与 env_handler 的「业务性拒绝一律 409」同一口径，也避开 403。
//     **绝不能**让它落到外键上变 500——那样用户看到的是英文 SQL 错误。
//   - 查环境时出错（平台库瞬断）：500。这时**不能**当成「不存在」放行：
//     放行等于把同一个 23503 推迟到 INSERT 那一句，错误形态反而更糟。
func (h *DatasourceHandler) checkEnvExists(c *gin.Context, envID *int64) bool {
	if envID == nil || h.Envs == nil {
		return true
	}
	if _, err := h.Envs.Get(c.Request.Context(), *envID); err != nil {
		if errors.Is(err, store.ErrEnvNotFound) {
			c.JSON(http.StatusConflict, gin.H{
				"error": "选择的环境不存在（可能已被删除），请重新选择一个环境",
			})
			return false
		}
		log.Printf("check datasource env %d: %v", *envID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return false
	}
	return true
}

// requireDBA 校验当前用户是否为 DBA 及以上。返回 false 时已写入响应。
func requireDBA(c *gin.Context) (int64, string, bool) {
	uid, username, role := currentUser(c)
	if !model.Role(role).IsPrivileged() {
		c.JSON(http.StatusForbidden, gin.H{"error": "only dba can manage datasources"})
		return 0, "", false
	}
	return uid, username, true
}

// Create 登记数据源，仅 dba / superadmin 可操作。
func (h *DatasourceHandler) Create(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}

	var req datasourceReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !validTypes[req.Type] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported datasource type: " + req.Type})
		return
	}

	ds := req.toModel()

	if msg := validateDatasource(ds); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	// 环境存在性校验放在 store 之前：让「环境不在了」以 409 + 中文返回，
	// 而不是落到外键上变成 500 + 原始 SQL 错误。
	if !h.checkEnvExists(c, ds.EnvID) {
		return
	}
	id, err := h.Store.Create(c.Request.Context(), ds)
	if err != nil {
		writeDatasourceStoreError(c, "create", err)
		return
	}
	auditEvent(c, uid, username, "datasource.create", id, map[string]any{
		"name":          ds.Name,
		"type":          req.Type,
		"host":          ds.Host,
		"username":      ds.Username,
		"apply_enabled": ds.ApplyEnabled,
		"open_query":    ds.OpenQuery,
		"env_id":        ds.EnvID,
		"databases":     ds.Databases,
	})
	h.notifyChanged(c)
	c.JSON(http.StatusCreated, gin.H{"id": id})
}

// Update 修改数据源，含可申请配置。密码留空表示不修改。
func (h *DatasourceHandler) Update(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}

	var req datasourceReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !validTypes[req.Type] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported datasource type: " + req.Type})
		return
	}

	// 先读旧值：open_query 缺省时保留原值（见字段注释），审计也要记变更前的状态
	// ——权限开关从 true 翻成 false 是收回权限，只记新值的话事后无法与
	// 「本来就是 false」区分。
	//
	// 必须用 GetForEdit：这里读旧值只是为了拿 open_query，与密码无关。
	// 若用严格的 Get，换错主密钥后这一步就会 500，DBA 再也存不进新密码——
	// 而「重填密码」正是唯一的恢复手段。
	old, err := h.Store.GetForEdit(c.Request.Context(), id)
	if err != nil {
		// 读失败 ≠ 不存在：故障回 500，不能报成 404 引导人去核对数据源名称。
		if isDatasourceMissing(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
			return
		}
		log.Printf("update datasource: read %d: %v", id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	ds := req.toModel()
	ds.ID = id
	if req.OpenQuery == nil {
		ds.OpenQuery = old.OpenQuery
	}
	// 白名单同理缺省即不改（store 是全量覆盖 db_whitelist）。
	// 显式传空数组仍然表示「清空白名单」，只有「根本没传」才保留原值。
	if req.Databases == nil {
		ds.Databases = old.Databases
	}

	// 与 Create 同一套校验。注意 Password 留空表示"不修改"，
	// 此时不能因为 ds.Password 为空就跳过账号检查——
	// 但也不能因密码为空而报错（那是合法的"不改密码"）。
	// validateDatasource 只在「有密码但无账号」时报错，留空密码不影响。
	if msg := validateDatasource(ds); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	// 与 Create 同一处校验：编辑弹窗里带回的 env_id 可能是**已删除**的环境
	// （打开弹窗后环境被别人删掉），不校验就会撞外键变 500。
	if !h.checkEnvExists(c, ds.EnvID) {
		return
	}
	// 解不开的密码**必须**重填：留空提交会被 store 当成「不修改」，
	// 坏密文原样保留，用户却看到「保存成功」——恢复动作可以无限次空转，
	// 审计里的 password_reset=false 也看不出任何异常。
	//
	// 判据刻意与 store 完全一致（`$7 = ''`，即 `req.Password == ""`，**不 trim**）。
	//
	// 注意各层口径并不相同，别被绕进去：
	//   - store 按原样判「有密码」（`$7 = ''` 才是「不修改」）；
	//   - `validateDatasource` 用 TrimSpace，纯空格在它眼里等于**没填密码**
	//     （因而不触发「有密码必须有账号」那条），不会拦；
	//   - 本拦截按原样判，纯空格算「填了」。
	// 若这里也 trim，用户「填了密码却被告知必须重填」，就成了无法经界面修复的死角。
	//
	// 位置放在既有校验**之后**：解不开的行若同时 payload 非法（缺库名、env 已被删），
	// 应该先看到真正的 400/409，而不是被「必须重填密码」误导一次。
	//
	// 业务性拒绝统一用 409（不用 403：前端对任何 403 都 clearSession 跳登录）。
	if old.PasswordUndecryptable && req.Password == "" {
		c.JSON(http.StatusConflict, gin.H{
			"error": "当前主密钥解不开这条数据源已存的密码，必须重新填写",
		})
		return
	}
	if err := h.Store.Update(c.Request.Context(), ds); err != nil {
		writeDatasourceStoreError(c, "update", err)
		return
	}
	auditEvent(c, uid, username, "datasource.update", id, map[string]any{
		"name":              ds.Name,
		"username":          ds.Username,
		"apply_enabled":     ds.ApplyEnabled,
		"max_apply_days":    ds.MaxApplyDays,
		"password_reset":    req.Password != "",
		"open_query":        ds.OpenQuery,
		"open_query_before": old.OpenQuery,
		"env_id":            ds.EnvID,
		// 白名单决定「开发者能看到哪些库」：从有值改成留空等于把收窄范围
		// 放开成「自动发现全部库」，这种变更必须留痕（与 open_query_before
		// 同一理由：只记新值的话事后分不清「本来就是留空」）。
		"databases":        ds.Databases,
		"databases_before": old.Databases,
	})
	h.notifyChanged(c)
	c.JSON(http.StatusOK, gin.H{"id": id})
}

// Delete 删除数据源。若已被申请或授权引用，返回 409。
func (h *DatasourceHandler) Delete(c *gin.Context) {
	uid, username, ok := requireDBA(c)
	if !ok {
		return
	}
	id, ok := parseID(c, "id")
	if !ok {
		return
	}

	if err := h.Store.Delete(c.Request.Context(), id); err != nil {
		// 这里原本是一律 409 + err.Error()：被引用时数据库会返回
		// 「violates foreign key constraint ...」，那是英文且暴露了表名——
		// 用户只需要知道「还有东西在引用它」以及该去处理什么。
		//
		// 文案**不能只提「授权或申请」**：引用 datasource 的表有三张
		// （grant_record、grant_request、change_ticket——已连库查 pg_constraint 核实；
		// change_ticket_item 不带 datasource_id，0015 已把它 DROP 掉），
		// 其中 change_ticket 是**工单历史**，而生产代码里没有任何删除工单的路径——
		// 也就是说「提交过一次工单的数据源，从此删不掉」。只提授权/申请会让
		// 用户在授权页反复找一个根本不存在的引用（第 18 轮复核实测）。
		// 这里不按约束名分流成两句话：用户能做的处置是一样的
		// （找管理员处理，或该数据源就不该删），而平台也没有提供
		// 「按数据源反查工单」的入口去引导他。
		if errors.Is(err, store.ErrDatasourceInUse) {
			c.JSON(http.StatusConflict, gin.H{
				"error": "这个数据源还有授权、申请或工单记录在引用，不能删除。请先撤销相关授权并处理未完成的申请；若只剩历史工单，需要由管理员处理",
			})
			return
		}
		log.Printf("delete datasource %d: %v", id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	auditEvent(c, uid, username, "datasource.delete", id, nil)
	h.notifyChanged(c)
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

// notifyChanged 在写入成功后触发策略重建。
//
// 刷新失败**不能**影响这次写入的响应：数据源已经落库，回 500 会让 DBA
// 以为没保存成功而再点一次。刷新本身在 main 里已记日志，失败时权限
// 会在下一次定时刷新（默认 60s）后跟上。
func (h *DatasourceHandler) notifyChanged(c *gin.Context) {
	if h.OnChange == nil {
		return
	}
	h.OnChange(c.Request.Context())
}

// writeDatasourceStoreError 把数据源写入失败的 store 错误映射成响应。
//
// 为什么不再直接回 err.Error()：store 返回的是**包装后的数据库错误**，
// 里面有表名、约束名、SQLSTATE，甚至可能带连接串片段。那既是信息泄漏，
// 也对用户毫无用处（「insert datasource: ERROR: ...」读不出该做什么）。
// 三种情形分开：
//   - 唯一冲突（重名）：409 + 中文；
//   - 环境不存在（env_id 指向已删除环境，或并发下环境刚被删）：409 + 中文，
//     虽然 checkEnvExists 已经先拦一遍，但两步之间仍有窗口；
//   - 其它：500，日志留原始错误，响应只给通用文案。
//
// 注意这里**不收** ErrDatasourceInUse：它只可能来自 Delete，
// 而 Delete 自己处理（文案是「还有授权在引用」，与「环境不存在」完全不同）。
// 收进来会让一个「删不掉」误报成「环境不存在」。
func writeDatasourceStoreError(c *gin.Context, op string, err error) {
	switch {
	case errors.Is(err, store.ErrDatasourceNotFound):
		// Update 先读后写，读与写之间被并发删除时命中这里。
		c.JSON(http.StatusNotFound, gin.H{"error": "datasource not found"})
	case errors.Is(err, store.ErrDatasourceNameTaken):
		c.JSON(http.StatusConflict, gin.H{"error": "数据源名称已存在，请换一个"})
	case errors.Is(err, store.ErrEnvNotFound):
		c.JSON(http.StatusConflict, gin.H{
			"error": "选择的环境不存在（可能已被删除），请重新选择一个环境",
		})
	default:
		log.Printf("%s datasource: %v", op, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	}
}

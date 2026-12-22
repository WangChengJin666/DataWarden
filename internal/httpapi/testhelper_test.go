package httpapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/secret"
	"github.com/opensourceprj/datawarden/internal/store"
)

// memUsers 是内存用户存储，供 HTTP 层测试使用。
type memUsers struct {
	passwords map[string]string
	role      string
}

func (m *memUsers) FindByUsername(ctx context.Context, username string) (int64, string, string, error) {
	pw, ok := m.passwords[username]
	if !ok {
		return 0, "", "", model.ErrLoginUserNotFound
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return 0, "", "", err
	}
	role := m.role
	if role == "" {
		role = "developer"
	}
	return 1, hash, role, nil
}

// memDatasources 是内存数据源存储。
type memDatasources struct {
	items []model.Datasource
	// 数据源替身只保存 Create/Update 的结果，不重写任何判定逻辑：
	// 组类型冲突那套校验已随实例组一起删除（见迁移 0026）。
	//
	// getErr 按 id 注入「查询故障」（平台库瞬断、连接被重置这类）。
	// 它守的是**「读不出来」与「不存在」不能混**：两者混淆时，一次平台库
	// 抖动会让用户看到「数据源不存在」，然后被引去重建数据源——而真相
	// 是数据库连不上（第 12 轮复核 High）。真实 store 用
	// store.ErrDatasourceNotFound 作哨兵区分，替身必须同语义：真不存在
	// 回哨兵，注入的故障回原始错误。
	getErr map[int64]error

	// nextID 用于 Create 分配 id。原来是写死返回 99——
	// 那样「新建两条数据源」在替身里会得到同一个 id，任何依赖 id 的断言都失真。
	nextID int64

	// knownEnv 是「替身认可存在的环境 id 集合」。
	// 为 nil 表示不校验（只测其它接口的夹具），非 nil 时 Create/Update
	// 遇到集合外的 env_id 会回 store.ErrEnvNotFound —— 与真实 store
	// 「外键 23503 → ErrEnvNotFound」同语义。
	//
	// **nil 与空 map 是两回事，别为了省事把 nil 统一成 map[int64]bool{}**：
	// 空 map 依然会走校验（任何 env_id 都不在集合里 → ErrEnvNotFound），
	// 那会让所有「只想测别的接口」的夹具突然开始拒绝带 env_id 的请求。
	// 「不校验」这个语义只能由 nil 表达（实测：改成空 map 后
	// TestDatasource_NameTakenIs409 立刻变红）。
	knownEnv map[int64]bool

	// inUse 标记哪些数据源被授权/申请引用，Delete 时回 ErrDatasourceInUse。
	inUse map[int64]bool

	// undecryptable 标记哪些数据源「库里密文在、当前主密钥解不开」。
	//
	// 替身必须同时表达两路，否则 handler 层「执行路径报错 / 管理路径降级」
	// 这条分界线在测试里永远看不见：
	//   - Get（执行路径）→ 返回解密错误
	//   - GetForEdit（管理路径）→ 返回对象，标记 PasswordUndecryptable、密码留空
	undecryptable map[int64]bool

	// listErr 注入「列表查询本身失败」（平台库瞬断、连接被重置）。
	// 守的是「错误细节不回显给前端」：List / ListApplyable 的 500 必须只给
	// 通用文案，底层 SQL / 解密错误里可能带库名、约束名、密钥指纹。
	listErr error
}

func (m *memDatasources) List(ctx context.Context) ([]model.Datasource, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := []model.Datasource{}
	for _, d := range m.items {
		// 与真实 store 的 lenient 扫描同语义：解不开的行标记 + 密码留空，
		// 而不是整表报错。替身若不表达这一点，将来在 handler 层加
		// 「列表必须标记」的断言会空转。
		if m.undecryptable[d.ID] {
			d.Password = ""
			d.PasswordUndecryptable = true
		}
		out = append(out, d)
	}
	return out, nil
}

func (m *memDatasources) Get(ctx context.Context, id int64) (*model.Datasource, error) {
	// 故障注入优先于「找得到」：要模拟的是「查不到结果」，
	// 这与「查到了但读失败」在调用方看来都是 err != nil，
	// 唯一的区别是有没有 store.ErrDatasourceNotFound 这个哨兵。
	if err, ok := m.getErr[id]; ok {
		return nil, fmt.Errorf("query datasource: %w", err)
	}
	for i := range m.items {
		if m.items[i].ID == id {
			// 与真实 store 同语义：执行路径遇到解不开的密文必须报错，
			// 且错误里带密钥指纹（真实实现如此，测试要断言响应不回显它）。
			if m.undecryptable[id] {
				return nil, fmt.Errorf("query datasource: datasource %d: decrypt password: %w",
					id, secret.ErrKeyMismatch)
			}
			d := m.items[i]
			return &d, nil
		}
	}
	return nil, fmt.Errorf("datasource %d: %w", id, store.ErrDatasourceNotFound)
}

// GetForEdit 与 Get 的差别只有一条：解不开时**不报错**，标记后照常返回。
func (m *memDatasources) GetForEdit(ctx context.Context, id int64) (*model.Datasource, error) {
	if err, ok := m.getErr[id]; ok {
		return nil, fmt.Errorf("query datasource: %w", err)
	}
	for i := range m.items {
		if m.items[i].ID == id {
			d := m.items[i]
			if m.undecryptable[id] {
				d.Password = ""
				d.PasswordUndecryptable = true
			}
			return &d, nil
		}
	}
	return nil, fmt.Errorf("datasource %d: %w", id, store.ErrDatasourceNotFound)
}

func (m *memDatasources) Create(ctx context.Context, ds *model.Datasource) (int64, error) {
	// 必须守真实 store 的两条判定，否则 handler 层的 409 映射会「测试绿、线上 500」：
	//   1) 重名 → ErrDatasourceNameTaken；
	//   2) 环境不存在 → ErrEnvNotFound（真实 store 由外键 23503 翻译而来）。
	// 原来这里直接 `return 99, nil`：于是「env_id 指向已删环境」这条路径
	// 在所有 handler 测试里都走不到——实测线上回 500 并把约束名吐给用户，
	// 而 httpapi 包全绿。替身宽松 = 测试空转。
	for _, it := range m.items {
		if it.Name == ds.Name {
			return 0, store.ErrDatasourceNameTaken
		}
	}
	if err := m.checkEnv(ds.EnvID); err != nil {
		return 0, err
	}
	m.nextID++
	id := m.nextID
	cp := *ds
	cp.ID = id
	m.items = append(m.items, cp)
	return id, nil
}

// checkEnv 按真实 store 的外键语义判定 env_id：指向不存在的环境时返回 ErrEnvNotFound。
//
// knownEnv 为 nil 表示「替身不校验环境」（只测其它接口的夹具用它）：
// 那时保持宽松，但任何要验证环境行为的用例都必须先装满 knownEnv。
func (m *memDatasources) checkEnv(envID *int64) error {
	if envID == nil || m.knownEnv == nil {
		return nil
	}
	if m.knownEnv[*envID] {
		return nil
	}
	return store.ErrEnvNotFound
}

// Update 与真实 store 保持一致：密码为空表示「不修改」，保留原值。
// 内存实现如果直接整体覆盖，就没法验证「编辑时不重填密码不会清空密码」这条规则。
func (m *memDatasources) Update(ctx context.Context, ds *model.Datasource) error {
	for _, it := range m.items {
		if it.Name == ds.Name && it.ID != ds.ID {
			return store.ErrDatasourceNameTaken
		}
	}
	if err := m.checkEnv(ds.EnvID); err != nil {
		return err
	}
	for i := range m.items {
		if m.items[i].ID == ds.ID {
			if ds.Password == "" {
				ds.Password = m.items[i].Password
			}
			// env_id 为 nil 表示「不改环境」，与真实 store 的
			// `env_id = COALESCE($14, env_id)` 同语义。
			// 替身若直接 `m.items[i] = *ds`，这条规则在 handler 层就永远测不到
			// ——真 store 那行改回 `$14` 时，httpapi 包会全绿（实测）。
			if ds.EnvID == nil {
				ds.EnvID = m.items[i].EnvID
			}
			m.items[i] = *ds
			return nil
		}
	}
	return errors.New("not found")
}

func (m *memDatasources) Delete(ctx context.Context, id int64) error {
	if m.inUse != nil && m.inUse[id] {
		return store.ErrDatasourceInUse
	}
	return nil
}

func (m *memDatasources) ListApplyable(ctx context.Context) ([]model.Datasource, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := []model.Datasource{}
	for _, d := range m.items {
		if !d.ApplyEnabled {
			continue
		}
		if m.undecryptable[d.ID] {
			d.Password = ""
			d.PasswordUndecryptable = true
		}
		out = append(out, d)
	}
	return out, nil
}

func newTestRouter(t *testing.T, passwords map[string]string) *gin.Engine {
	t.Helper()
	return buildRouter(t, passwords, "")
}

func newTestRouterWithRole(t *testing.T, role string) *gin.Engine {
	t.Helper()
	return buildRouter(t, map[string]string{"alice": "correct"}, role)
}

func buildRouter(t *testing.T, passwords map[string]string, role string) *gin.Engine {
	t.Helper()
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: passwords, role: role}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: &memDatasources{}},
		Query:       &QueryHandler{},
	})
}

// buildRouterWithStore 与 buildRouter 相同，但允许注入带数据的内存存储。
//
// Envs 必须装上一个**认可 ds.knownEnv 的环境存储**：不装的话
// DatasourceHandler.checkEnvExists 直接放行（它把 nil 当「不校验」），
// 于是「env_id 指向已删环境」在 handler 层永远走不到——
// 实测就是这样：不装 Envs 时 create with stale env 回了 201。
// 真实装配（main.go）里 Envs 一定非 nil，测试夹具必须同形，
// 否则测的是一条生产上不存在的路径。
func buildRouterWithStore(t *testing.T, ds *memDatasources, role string) *gin.Engine {
	t.Helper()
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct"}, role: role}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: ds, Envs: &knownEnvStore{m: ds}},
		Query:       &QueryHandler{},
	})
}

// knownEnvStore 把 memDatasources.knownEnv 当作「存在的环境集合」暴露给 handler 的预检。
//
// knownEnv 为 nil 时不校验（Get 一律成功）：那是「只测其它接口」的夹具，
// 与 DatasourceHandler.Envs 为 nil 的效果一致。
type knownEnvStore struct {
	m *memDatasources
}

func (s *knownEnvStore) List(context.Context) ([]model.DatasourceEnv, error) {
	return nil, nil
}

func (s *knownEnvStore) Get(_ context.Context, id int64) (*model.DatasourceEnv, error) {
	if s.m.knownEnv == nil || s.m.knownEnv[id] {
		return &model.DatasourceEnv{ID: id, Name: "env-" + itoa(int(id))}, nil
	}
	return nil, store.ErrEnvNotFound
}

func (s *knownEnvStore) Create(context.Context, *model.DatasourceEnv) (int64, error) { return 0, nil }
func (s *knownEnvStore) Update(context.Context, int64, string, int) error            { return nil }
func (s *knownEnvStore) Delete(context.Context, int64) error                         { return nil }

// buildRouterWithStoreAndEnvs 让「store 替身是否校验环境」与
// 「handler 预检认为哪些环境存在」分开设定。
//
// 为什么需要这种分离：环境校验有 L1（handler 预检）与 L2（store 错误映射）
// 两道防线，共用同一个 knownEnv 集合会让两层同时命中，
// 于是删掉任意一层另一层照样给 409——测试变成空转（实测证实过）。
//   - 测 L1：store 侧 knownEnv = nil（不校验），envs = 预检集合
//   - 测 L2：store 侧用 staleWriteDatasources（直接回 ErrEnvNotFound），
//     envs 让预检通过
func buildRouterWithStoreAndEnvs(t *testing.T, ds *memDatasources, role string, envs map[int64]bool) *gin.Engine {
	t.Helper()
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	return NewRouter(Deps{
		Issuer:        issuer,
		AuthHandler:   &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct"}, role: role}, Issuer: issuer},
		Datasource:    &DatasourceHandler{Store: ds, Envs: &envSetStore{known: envs}},
		DatasourceEnv: &DatasourceEnvHandler{Store: &envSetStore{known: envs}},
		Query:         &QueryHandler{},
	})
}

// envSetStore 是「只按显式集合判存在」的环境存储，用于单独测试 handler 的预检。
type envSetStore struct {
	known map[int64]bool
}

func (s *envSetStore) List(context.Context) ([]model.DatasourceEnv, error) { return nil, nil }

func (s *envSetStore) Get(_ context.Context, id int64) (*model.DatasourceEnv, error) {
	if s.known[id] {
		return &model.DatasourceEnv{ID: id, Name: "env-" + itoa(int(id))}, nil
	}
	return nil, store.ErrEnvNotFound
}

func (s *envSetStore) Create(context.Context, *model.DatasourceEnv) (int64, error) { return 0, nil }
func (s *envSetStore) Update(context.Context, int64, string, int) error            { return nil }
func (s *envSetStore) Delete(context.Context, int64) error                         { return nil }

// recordingEnforcer 记录最后一次鉴权 object，便于断言。
type recordingEnforcer struct {
	allowed bool
	lastObj string
}

func (r *recordingEnforcer) Enforce(subject, object, action string) bool {
	r.lastObj = object
	return r.allowed
}

// memTokens 是内存令牌存储，供 HTTP 层测试使用。
//
// 语义必须与 store.AccessTokenStore 对齐（否则测试绿了、线上红）：
//   - Create 在**可用**令牌数量达上限时返回 store.ErrTokenLimitReached；
//   - Delete 是物理删除，删不存在 / 别人的返回 store.ErrTokenNotFound；
//   - SetDisabled 重复设置幂等，行不存在返回 store.ErrTokenNotFound；
//   - ListByUser 含已禁用的项，不含已删除的（行已经没了）。
type memTokens struct {
	mu   sync.Mutex
	next int64
	rows map[int64]*model.AccessToken
	hash map[int64]string
	// owners 是归属人（登录名 + 姓名），对齐 store.ListAll 的联表结果。
	// 用例往里塞数据来验证「列表带不带归属人」——替身不守这个语义，
	// 上层用例就会空转。
	owners map[int64]model.TokenOwner
}

func newMemTokens() *memTokens {
	return &memTokens{
		rows:   map[int64]*model.AccessToken{},
		hash:   map[int64]string{},
		owners: map[int64]model.TokenOwner{},
	}
}

func (m *memTokens) Create(_ context.Context, t *model.AccessToken, hash string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.rows {
		if r.UserID == t.UserID && r.RevokedAt == nil {
			n++
		}
	}
	if n >= 10 {
		return 0, store.ErrTokenLimitReached
	}
	m.next++
	cp := *t
	cp.ID = m.next
	m.rows[cp.ID] = &cp
	m.hash[cp.ID] = hash
	return cp.ID, nil
}

func (m *memTokens) ListByUser(_ context.Context, userID int64) ([]model.AccessToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.AccessToken{}
	for _, r := range m.rows {
		if r.UserID == userID {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (m *memTokens) ListAll(_ context.Context, _ int) ([]model.AccessToken, map[int64]model.TokenOwner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.AccessToken{}
	for _, r := range m.rows {
		out = append(out, *r)
	}
	owners := map[int64]model.TokenOwner{}
	for uid, o := range m.owners {
		owners[uid] = o
	}
	return out, owners, nil
}

// Get 取一条未删除的令牌；userID=0 表示不校验归属。
func (m *memTokens) Get(_ context.Context, id, userID int64) (*model.AccessToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || (userID > 0 && r.UserID != userID) {
		return nil, store.ErrTokenNotFound
	}
	cp := *r
	return &cp, nil
}

// Delete 物理删除，与 store.AccessTokenStore.Delete 同语义：
// 删不存在的 / 不是他的，一律 ErrTokenNotFound。
func (m *memTokens) Delete(_ context.Context, id, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok || (userID > 0 && r.UserID != userID) {
		return store.ErrTokenNotFound
	}
	delete(m.rows, id)
	delete(m.hash, id)
	return nil
}

// SetDisabled 禁用 / 启用。重复设置成同一状态是幂等的（与真实 store 一致）。
func (m *memTokens) SetDisabled(_ context.Context, id int64, disabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok {
		return store.ErrTokenNotFound
	}
	if disabled {
		if r.DisabledAt == nil {
			now := time.Now()
			r.DisabledAt = &now
		}
	} else {
		r.DisabledAt = nil
	}
	return nil
}

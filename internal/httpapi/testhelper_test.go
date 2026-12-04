package httpapi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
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
	// groupTypeErr 非 nil 时 GroupTypeCheck 钩子恒返回它，用来测「组内类型冲突 → 409」。
	// 真实实现是 store.CheckGroupType，替身只模拟它的结果，不重写判定逻辑。
	groupTypeErr error
}

func (m *memDatasources) List(ctx context.Context) ([]model.Datasource, error) {
	if m.items == nil {
		return []model.Datasource{}, nil
	}
	return m.items, nil
}

func (m *memDatasources) Get(ctx context.Context, id int64) (*model.Datasource, error) {
	for i := range m.items {
		if m.items[i].ID == id {
			d := m.items[i]
			return &d, nil
		}
	}
	return nil, errors.New("datasource not found")
}

func (m *memDatasources) Create(ctx context.Context, ds *model.Datasource) (int64, error) {
	return 99, nil
}

// Update 与真实 store 保持一致：密码为空表示「不修改」，保留原值。
// 内存实现如果直接整体覆盖，就没法验证「编辑时不重填密码不会清空密码」这条规则。
func (m *memDatasources) Update(ctx context.Context, ds *model.Datasource) error {
	for i := range m.items {
		if m.items[i].ID == ds.ID {
			if ds.Password == "" {
				ds.Password = m.items[i].Password
			}
			m.items[i] = *ds
			return nil
		}
	}
	return errors.New("not found")
}

func (m *memDatasources) Delete(ctx context.Context, id int64) error {
	return nil
}

func (m *memDatasources) ListApplyable(ctx context.Context) ([]model.Datasource, error) {
	out := []model.Datasource{}
	for _, d := range m.items {
		if d.ApplyEnabled {
			out = append(out, d)
		}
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
func buildRouterWithStore(t *testing.T, ds *memDatasources, role string) *gin.Engine {
	t.Helper()
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	return NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct"}, role: role}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: ds},
		Query:       &QueryHandler{},
	})
}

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
}

func newMemTokens() *memTokens {
	return &memTokens{rows: map[int64]*model.AccessToken{}, hash: map[int64]string{}}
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

func (m *memTokens) ListAll(_ context.Context, _ int) ([]model.AccessToken, map[int64]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.AccessToken{}
	for _, r := range m.rows {
		out = append(out, *r)
	}
	return out, map[int64]string{}, nil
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

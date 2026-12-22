package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// Redis 数据源不绑定 db：database 一律存空，db 号在查询 / 导出 / 工单时指定。
//
// 老数据里可能还留着 db 号，编辑保存时也必须被清掉——否则列表与详情会继续
// 显示一个已经不生效的值。其它类型的 database 不受影响。
func TestDatasourceReq_ToModel_ClearsRedisDatabase(t *testing.T) {
	cases := []struct {
		typ  model.DatasourceType
		in   string
		want string
	}{
		{model.TypeRedis, "37", ""},
		{model.TypeRedis, "3", ""},
		{model.TypeRedis, "", ""},
		{model.TypeMySQL, "shop", "shop"},
		{model.TypeMySQL, "", ""},
		{model.TypePostgreSQL, "app", "app"},
		{model.TypeMongoDB, "test", "test"},
	}
	for _, c := range cases {
		r := datasourceReq{Type: string(c.typ), Database: c.in}
		if got := r.toModel().Database; got != c.want {
			t.Errorf("type=%s database=%q: toModel 得到 %q, want %q", c.typ, c.in, got, c.want)
		}
	}
}

// db 号归一：工单的 database 会原样拼进鉴权对象，必须是纯十进制非负整数。
//
// 带路径前缀的写法（"3:x/5"）是最需要挡的一种：宽松解析取尾段得到 5，
// 而鉴权按原始串的前缀 "3:" 去命中 ds:<id>:3:*，授权与实际连接会指向不同的 db。
func TestNormalizeTicketRedisDB(t *testing.T) {
	ok := []struct {
		in   string
		want string
	}{
		{"0", "0"},
		{"3", "3"},
		{"03", "3"},
		{"007", "7"},
	}
	for _, c := range ok {
		got, err := normalizeTicketRedisDB(c.in)
		if err != nil {
			t.Errorf("normalizeTicketRedisDB(%q) unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("normalizeTicketRedisDB(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	bad := []string{"", "abc", "-1", "3:x/5", "host:6379/3", " 3", "+3", "3.0", "99999999999999999999"}
	for _, in := range bad {
		got, err := normalizeTicketRedisDB(in)
		if err == nil {
			t.Errorf("normalizeTicketRedisDB(%q) = %q, 应返回错误", in, got)
			continue
		}
		if got != "" {
			t.Errorf("normalizeTicketRedisDB(%q) 出错时应返回空串，实际 %q", in, got)
		}
		if !strings.Contains(err.Error(), "db 号") {
			t.Errorf("normalizeTicketRedisDB(%q) 的错误应说明是 db 号的问题，实际 %q", in, err.Error())
		}
	}
}

// 执行前的第二道闸只在「Redis + 执行路径 + 数据源读得到」时生效，
// 其余三种情况一律放行（各有自己的处理路径）。
func TestCheckTicketRedisDB(t *testing.T) {
	dsErr := errors.New("datasource gone")
	cases := []struct {
		name     string
		typ      model.DatasourceType
		dsErr    error
		rollback bool
		db       string
		wantErr  bool
	}{
		{"规范 db 放行", model.TypeRedis, nil, false, "3", false},
		{"前导零不算规范", model.TypeRedis, nil, false, "03", true},
		{"旧写法拦住", model.TypeRedis, nil, false, "cache/3", true},
		{"空值拦住", model.TypeRedis, nil, false, "", true},
		{"回滚不拦", model.TypeRedis, nil, true, "cache/3", false},
		{"非 Redis 不管", model.TypeMySQL, nil, false, "shop", false},
		{"数据源读不到交给上层", model.TypeRedis, dsErr, false, "cache/3", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkTicketRedisDB(&model.Datasource{Type: c.typ}, c.dsErr, c.rollback, c.db)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, c.wantErr)
			}
			if err != nil && !strings.HasPrefix(err.Error(), "[没有执行]") {
				t.Errorf("错误必须标明「没有执行」，实际 %q", err.Error())
			}
		})
	}
}

// 数据源要能带上环境标签。
func TestDatasourceReq_ToModel_CarriesEnv(t *testing.T) {
	envID := int64(3)
	r := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306,
		EnvID: &envID}
	ds := r.toModel()
	if ds.EnvID == nil || *ds.EnvID != envID {
		t.Errorf("env_id = %v, want %d", ds.EnvID, envID)
	}
}

// 不带 env 时保持 nil，不能被悄悄塞一个 0
// （那会指向不存在的环境，落库直接外键失败）。
func TestDatasourceReq_ToModel_KeepsNilEnv(t *testing.T) {
	r := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306}
	ds := r.toModel()
	if ds.EnvID != nil {
		t.Errorf("env_id = %v, want nil", ds.EnvID)
	}
}

// env_id 指向不存在的环境时，Create/Update 必须回 **409 + 中文提示**，
// 不能是 500，更不能把原始 SQL 错误吐给用户。
//
// 修之前实测的行为：`status=500 {"error":"insert datasource: ERROR: insert or
// update on table \"datasource\" violates foreign key constraint
// \"datasource_env_id_fkey\" (SQLSTATE 23503)"}` —— 用户看到英文约束名，
// 而真相是「选的环境已经被删了，重新选一个」。
//
// 可达路径是真实的：DBA A 打开编辑弹窗，DBA B 把该数据源改到别的环境后
// 删掉原环境，A 点保存时提交的仍是旧 env_id。
//
// ⚠ 这条用例的区分力来自**替身收紧**：memDatasources.checkEnv 在 knownEnv
// 非 nil 时按真实 store 的外键语义回 ErrEnvNotFound。替身原来是
// `return 99, nil`，于是这条路径在所有 handler 测试里都走不到——
// 线上回 500，httpapi 包全绿（实测）。
// ⚠ 这一层有**两道**独立防线，必须分开钉：
//
//	L1 handler 的 checkEnvExists（写库前先查环境）
//	L2 writeDatasourceStoreError 把 store 的 ErrEnvNotFound 映射成 409
//
// 只删掉其中任意一层，另一层照样给出 409 —— 实测「两条调用短路掉，
// 本用例仍然全绿」。所以拆成下面两条：L1 用**不校验环境的 store**
// （knownEnv=nil，让 checkEnv 放行）单独测，L2 用**报错的 Envs**单独测。
// 把它们写成一条，任何一层被回滚都不会有人发现。
func TestDatasource_StaleEnvIs409Not500(t *testing.T) {
	// 替身**不校验环境**（knownEnv=nil → memDatasources.checkEnv 放行），
	// 但 handler 的预检要知道「2 号环境不存在」——于是给路由装一个
	// 只为预检服务的已知集合 envSetStore{1: true}。两层各管一层，才能分开钉。
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306,
		}},
	}
	r := buildRouterWithStoreAndEnvs(t, ds, string(model.RoleDBA), map[int64]bool{1: true})
	token := loginAndGetToken(t, r, "alice", "correct")

	do := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	// 新建：env_id = 2（不存在）
	code, body := do("POST", "/api/v1/datasources",
		`{"name":"new-ds","type":"mysql","host":"h","port":3306,"env_id":2}`)
	if code != 409 {
		t.Fatalf("create with stale env: code = %d body = %s，want 409", code, body)
	}
	if strings.Contains(body, "foreign key") || strings.Contains(body, "23503") {
		t.Errorf("响应里不能出现数据库约束细节: %s", body)
	}
	if !strings.Contains(body, "环境不存在") {
		t.Errorf("文案应说明环境不存在，实际 %s", body)
	}

	// 编辑：同一条故事（弹窗里的旧 env_id）
	code, body = do("PUT", "/api/v1/datasources/7",
		`{"name":"shop-prod","type":"mysql","host":"h","port":3306,"env_id":2}`)
	if code != 409 {
		t.Fatalf("update with stale env: code = %d body = %s，want 409", code, body)
	}
	if strings.Contains(body, "foreign key") || strings.Contains(body, "23503") {
		t.Errorf("响应里不能出现数据库约束细节: %s", body)
	}

	// 不填环境必须放行：否则上面两条可能只是「所有请求都被 409」的假绿。
	//
	// 这一条是**回归保护**，不是变异哨兵：把 checkEnvExists 的 `envID == nil`
	// 放行删掉，它不会单独变红（那时整条用例已因上面两条的 201/500 变红）。
	// 它守的是「别为了修 env 那个 bug 把所有无 env 的请求也一起拦住」。
	//
	// 不用 env_id=1：本用例的 envSetStore 只认 1 号环境存在，用 1 会成功建单、
	// 测不到「不填」这个语义。
	code, body = do("POST", "/api/v1/datasources",
		`{"name":"new-ds-2","type":"mysql","host":"h","port":3306}`)
	if code != 201 {
		t.Fatalf("create without env: code = %d body = %s，want 201", code, body)
	}
}

// 编辑数据源时**不带 env_id** 不能把已有环境清空。
//
// 守的是「nil 表示不改环境」这条接口语义在 handler 层的可达性。
// 真实 store 用 `env_id = COALESCE($14, env_id)` 实现；前端目前总会带回
// env_id，但只要有人写脚本或旧客户端漏了这一个字段就会命中。
//
// 为什么要有 handler 层这一条（store 层已有 UpdateKeepsEnvWhenNil）：
// 两层各管一段。store 那条证明 SQL 写对了；这条证明**从 HTTP 进来也能保住**
// ——中间隔着 toModel、checkEnvExists 的 nil 放行、替身的 Update 语义。
// 实测：把替身 Update 的「nil 保留旧值」删掉（退回 `m.items[i] = *ds`），
// 本条红，而 store 那条仍绿。反过来把 SQL 的 COALESCE 删掉，只有 store 那条红。
func TestDatasource_UpdateWithoutEnvKeepsExisting(t *testing.T) {
	envID := int64(5)
	ds := &memDatasources{
		items: []model.Datasource{{
			ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306,
			EnvID: &envID,
		}},
	}
	r := buildRouterWithStoreAndEnvs(t, ds, string(model.RoleDBA), map[int64]bool{5: true})
	token := loginAndGetToken(t, r, "alice", "correct")

	// 不带 env_id 的 PUT：只有其余字段。
	req := httptest.NewRequest(http.MethodPut, "/api/v1/datasources/7",
		strings.NewReader(`{"name":"shop-prod","type":"mysql","host":"h2","port":3306}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("code = %d body = %s，want 200", w.Code, w.Body.String())
	}

	got, err := ds.Get(context.Background(), 7)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.EnvID == nil {
		t.Fatalf("env_id 被清成 nil 了——不带 env_id 必须表示「不改环境」")
	}
	if *got.EnvID != envID {
		t.Fatalf("env_id = %d，want %d（不该被改动）", *got.EnvID, envID)
	}
	// 其余字段仍应被更新，别把整条记录都当成「不改」。
	if got.Host != "h2" {
		t.Errorf("host = %q，want h2（其余字段仍要更新）", got.Host)
	}
}

// L2：handler 的环境预检**放过**之后，store 侧的外键错误仍必须变成 409。
//
// 守的是 writeDatasourceStoreError 里的 ErrEnvNotFound 分支。
// 场景是并发窗口：checkEnvExists 查到环境还在，紧接着环境被另一个人删掉，
// 于是写库时才撞外键。此时只有 L2 能救——删掉那个分支就回 500 internal error（实测）。
//
// 用 stubEnvs 让 Get 返回「环境存在」，再让 Store 报 ErrEnvNotFound，
// 精确复现这个窗口，不依赖时序。
func TestDatasource_EnvDeletedBetweenCheckAndWrite(t *testing.T) {
	// 环境预检必须**真的跑**（Envs 非 nil 且 Get 成功），否则测的就不是 L2。
	// staleWriteDatasources.Create 恒定回 ErrEnvNotFound，模拟「预检时还在、
	// 写库时已经被删」这个窗口。memEnvs 里 3 号环境存在。
	storeStub := &staleWriteDatasources{createErr: store.ErrEnvNotFound}
	envs := newMemEnvs()
	envs.items = append(envs.items, model.DatasourceEnv{ID: 3, Name: "测试", Sort: 10})

	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:        issuer,
		AuthHandler:   &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct"}, role: string(model.RoleDBA)}, Issuer: issuer},
		Datasource:    &DatasourceHandler{Store: storeStub, Envs: envs},
		DatasourceEnv: &DatasourceEnvHandler{Store: envs},
	})
	token := loginAndGetToken(t, r, "alice", "correct")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/datasources",
		strings.NewReader(`{"name":"race-ds","type":"mysql","host":"h","port":3306,"env_id":3}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != 409 {
		t.Fatalf("code = %d body = %s，want 409（预检通过后写库撞外键仍要翻译成业务拒绝）",
			w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "foreign key") || strings.Contains(w.Body.String(), "23503") {
		t.Errorf("响应里不能出现数据库约束细节: %s", w.Body.String())
	}
}

// 重名的数据源必须回 409 中文，不能是 500 + 原始 23505。
func TestDatasource_NameTakenIs409(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{{
		ID: 7, Name: "shop-prod", Type: model.TypeMySQL, Host: "h", Port: 3306,
	}}}
	r := buildRouterWithStore(t, ds, string(model.RoleDBA))
	token := loginAndGetToken(t, r, "alice", "correct")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/datasources",
		strings.NewReader(`{"name":"shop-prod","type":"mysql","host":"h","port":3306}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 409 {
		t.Fatalf("code = %d body = %s，want 409", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "已存在") {
		t.Errorf("文案应说明名称已存在，实际 %s", w.Body.String())
	}
}

// 删除被授权引用的数据源必须回 409 中文，不能把外键名吐给用户。
func TestDatasource_DeleteInUseIs409(t *testing.T) {
	ds := &memDatasources{
		items: []model.Datasource{{ID: 7, Name: "shop-prod", Type: model.TypeMySQL}},
		inUse: map[int64]bool{7: true},
	}
	r := buildRouterWithStore(t, ds, string(model.RoleDBA))
	token := loginAndGetToken(t, r, "alice", "correct")

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/datasources/7", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 409 {
		t.Fatalf("code = %d body = %s，want 409", w.Code, w.Body.String())
	}
	// 断言必须落到**文案**上，不能只断言「不含 foreign key」：
	// 后者对「409 + 随便一句不相干的话」同样是绿的，证明不了用户看得懂。
	if body := w.Body.String(); !strings.Contains(body, "授权") {
		t.Errorf("文案应说明还有授权/申请在引用，实际 %s", body)
	}
	if strings.Contains(w.Body.String(), "23503") {
		t.Errorf("响应里不能出现 SQLSTATE: %s", w.Body.String())
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf []byte
	for v > 0 {
		buf = append([]byte{byte('0' + v%10)}, buf...)
		v /= 10
	}
	return string(buf)
}

// staleWriteDatasources 是「环境预检通过、写库时才撞外键」的 store 桩。
//
// 存在的意义是精确复现那条并发窗口，而不是靠 sleep 去赌时序：
// checkEnvExists 查得到环境（用 memEnvs），Create/Update 却回 store.ErrEnvNotFound。
// 这样 L2（writeDatasourceStoreError 的映射）是唯一能把它变成 409 的地方。
type staleWriteDatasources struct {
	createErr error
	updateErr error
	deleteErr error
}

func (s *staleWriteDatasources) List(context.Context) ([]model.Datasource, error) {
	return nil, nil
}

func (s *staleWriteDatasources) Get(context.Context, int64) (*model.Datasource, error) {
	return &model.Datasource{ID: 1, Name: "race-ds", Type: model.TypeMySQL}, nil
}

// GetForEdit：这里只测「读得到旧值、但写失败」的竞态，不涉及密码。
func (s *staleWriteDatasources) GetForEdit(context.Context, int64) (*model.Datasource, error) {
	return &model.Datasource{ID: 1, Name: "race-ds", Type: model.TypeMySQL}, nil
}

func (s *staleWriteDatasources) Create(context.Context, *model.Datasource) (int64, error) {
	if s.createErr != nil {
		return 0, s.createErr
	}
	return 1, nil
}

func (s *staleWriteDatasources) Update(context.Context, *model.Datasource) error {
	return s.updateErr
}

func (s *staleWriteDatasources) Delete(context.Context, int64) error { return s.deleteErr }

// Delete 的「其它故障」必须是 500，不能因为「原来是 409」就一律吞成 409。
//
// 原来 Delete 对任何 store 错误都回 409 + err.Error()：平台库瞬断时
// 用户看到的是一个**业务拒绝**（「删不掉」），于是会去撤销授权、反复重试；
// 而真相是数据库连不上，该等一会儿或找运维。同时 err.Error() 还把
// 原始错误吐了出去。
//
// 这条与 TestDatasource_DeleteInUseIs409 是一对：一个钉「引用 → 409」，
// 一个钉「其它 → 500」。
func TestDatasource_DeleteOtherFailureIs500(t *testing.T) {
	ds := &staleWriteDatasources{deleteErr: errors.New("connection refused")}
	envs := newMemEnvs()
	gin.SetMode(gin.TestMode)
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	r := NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &memUsers{passwords: map[string]string{"alice": "correct"}, role: string(model.RoleDBA)}, Issuer: issuer},
		Datasource:  &DatasourceHandler{Store: ds, Envs: envs},
	})
	token := loginAndGetToken(t, r, "alice", "correct")

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/datasources/7", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 500 {
		t.Fatalf("code = %d body = %s，want 500（数据库故障不是业务拒绝）", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "connection refused") {
		t.Errorf("响应里不能带原始错误: %s", w.Body.String())
	}
}

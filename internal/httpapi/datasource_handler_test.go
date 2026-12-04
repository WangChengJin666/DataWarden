package httpapi

import (
	"context"
	"errors"
	"strings"
	"testing"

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

// 数据源要能带上环境与实例组。
func TestDatasourceReq_ToModel_CarriesEnvAndGroup(t *testing.T) {
	envID, gid := int64(3), int64(7)
	r := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306,
		EnvID: &envID, GroupID: &gid}
	ds := r.toModel()
	if ds.EnvID == nil || *ds.EnvID != envID {
		t.Errorf("env_id = %v, want %d", ds.EnvID, envID)
	}
	if ds.GroupID == nil || *ds.GroupID != gid {
		t.Errorf("group_id = %v, want %d", ds.GroupID, gid)
	}
}

// 不带 env/group 时保持 nil：Redis 之类不参与配对的库不必进组，
// 也不能被悄悄塞一个 0（那会指向不存在的环境，落库直接外键失败）。
func TestDatasourceReq_ToModel_KeepsNilEnvAndGroup(t *testing.T) {
	r := datasourceReq{Type: string(model.TypeMySQL), Name: "n", Host: "h", Port: 3306}
	ds := r.toModel()
	if ds.EnvID != nil {
		t.Errorf("env_id = %v, want nil", ds.EnvID)
	}
	if ds.GroupID != nil {
		t.Errorf("group_id = %v, want nil", ds.GroupID)
	}
}

// 组内类型冲突：handler 必须把它翻译成 409 + 中文提示，
// 而不是 500（暴露 SQL 错误）或 400（说成「参数不合法」）。
func TestDatasourceCreate_GroupTypeConflictIs409(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{}, groupTypeErr: store.ErrDSGroupType}
	_, do := newAdminFixture(t, string(model.RoleDBA), Deps{
		Datasource: &DatasourceHandler{
			Store: ds,
			// 真实实现是 store.CheckGroupType；替身只模拟它的结果，
			// 不在这里重写「组内类型必须一致」的判定逻辑。
			GroupTypeCheck: func(context.Context, *int64, model.DatasourceType, int64) error {
				return ds.groupTypeErr
			},
		},
	})

	envID, gid := 1, 7
	body := `{"name":"shop-qa","type":"postgresql","host":"h","port":5432,` +
		`"database":"shop","env_id":` + itoa(envID) + `,"group_id":` + itoa(gid) + `}`
	code, resp := do("POST", "/api/v1/datasources", body)
	if code != 409 {
		t.Fatalf("code = %d body = %v, want 409", code, resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "类型") {
		t.Errorf("error = %q, want it to mention 类型", msg)
	}
}

// 未装配钩子时放行：这是测试替身的便利，不是生产能力。
// 写出来是为了把「这里的放行是有意的」钉在测试里——某天有人把它删掉，
// 这条用例会红，而不是让人在线上发现「mysql 和 pg 混进同一个组」。
func TestDatasourceCreate_NoGroupTypeHookPasses(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{}}
	_, do := newAdminFixture(t, string(model.RoleDBA), Deps{
		Datasource: &DatasourceHandler{Store: ds},
	})
	body := `{"name":"n1","type":"mysql","host":"h","port":3306,"database":"shop"}`
	code, resp := do("POST", "/api/v1/datasources", body)
	if code != 201 {
		t.Fatalf("code = %d body = %v, want 201 (hook not installed = pass)", code, resp)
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

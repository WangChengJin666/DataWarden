package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestUserJSON_DoesNotLeakPasswordHash 保证密码哈希永远不会出现在 API 响应里。
func TestUserJSON_DoesNotLeakPasswordHash(t *testing.T) {
	u := User{
		ID:           1,
		Username:     "alice",
		Email:        "a@b.c",
		PasswordHash: "$2a$10$supersecrethash",
		Role:         RoleDBA,
		Status:       "active",
		CreatedAt:    time.Now(),
	}
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)

	if strings.Contains(out, "supersecrethash") {
		t.Fatal("password hash must never be serialized")
	}
	if strings.Contains(out, "PasswordHash") {
		t.Fatal("PasswordHash field must not appear in JSON")
	}
	if !strings.Contains(out, `"username":"alice"`) {
		t.Errorf("expected snake_case username field, got %s", out)
	}
}

func TestDatasourceJSON_UsesSnakeCase(t *testing.T) {
	ds := Datasource{
		ID: 1, Name: "shop", Type: TypePostgreSQL,
		Host: "h", Port: 5432, Database: "db",
		Username: "readonly", CreatedAt: time.Now(),
	}
	b, _ := json.Marshal(ds)
	out := string(b)

	for _, want := range []string{
		`"id":`, `"name":`, `"type":`, `"host":`, `"port":`,
		`"database":`, `"username":`, `"created_at":`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing json key %s in %s", want, out)
		}
	}
	// Go 默认大写字段名不应出现
	for _, bad := range []string{`"ID":`, `"Name":`, `"Username":`} {
		if strings.Contains(out, bad) {
			t.Errorf("unexpected Go-style key %s in %s", bad, out)
		}
	}
}

// 数据源的密码绝不能出现在 API 响应里。
// 密码在库里是密文，对外暴露的边界仍然是：任何接口都不返回密码。
func TestDatasourceJSON_NeverLeaksPassword(t *testing.T) {
	ds := Datasource{
		ID: 1, Name: "shop", Type: TypePostgreSQL,
		Host: "h", Port: 5432, Database: "db",
		Username:    "readonly",
		Password:    "plain-secret-value",
		HasPassword: true,
	}
	b, err := json.Marshal(ds)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(b)

	if strings.Contains(out, "plain-secret-value") {
		t.Fatal("plaintext password must never be serialized")
	}
	// 字段名也不能出现，否则前端可能误以为能读到密码
	if strings.Contains(out, `"password":`) {
		t.Fatal("password key must not appear in JSON")
	}
	// 精确匹配字段名。"password" 作为子串会误命中合法的 has_password，不能这么查。
	for _, bad := range []string{`"Password":`, `"password":`, `"password_enc":`, `"PasswordEnc":`} {
		if strings.Contains(out, bad) {
			t.Errorf("password field %s must not appear in JSON: %s", bad, out)
		}
	}
	// 但要能告诉前端「已设置密码」
	if !strings.Contains(out, `"has_password":true`) {
		t.Errorf("has_password flag should be exposed, got %s", out)
	}
}

func TestGrantJSON_OmitsNilRevokedAt(t *testing.T) {
	g := Grant{
		ID: 1, UserID: 2, DatasourceID: 3,
		Scope: "db:*", Action: "read",
		ExpiresAt: time.Now(), CreatedAt: time.Now(),
	}
	b, _ := json.Marshal(g)
	if strings.Contains(string(b), "revoked_at") {
		t.Errorf("nil revoked_at should be omitted, got %s", string(b))
	}
}

// 密码加密存储之后，**没有任何**回显明文的入口：序列化后既不能出现明文，
// 也不能出现 password 这个 key（否则前端会以为能读到密码）。
//
// 变异哨兵：给 Datasource 加回一个 `Password string \`json:"password,omitempty"\``
// 或 PlainPassword 字段 → 本条红。
func TestDatasourceJSON_NeverEchoesPassword(t *testing.T) {
	for _, ds := range []Datasource{
		{ID: 1, Password: "s3cr3t-prod-pw", HasPassword: true},
		{ID: 2, Password: "", HasPassword: false},
	} {
		b, err := json.Marshal(ds)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		out := string(b)
		if strings.Contains(out, "s3cr3t-prod-pw") {
			t.Fatalf("明文密码出现在响应里：%s", out)
		}
		// 精确匹配字段名：裸 "password" 会误命中合法的 has_password。
		for _, bad := range []string{`"password":`, `"Password":`, `"password_enc":`} {
			if strings.Contains(out, bad) {
				t.Fatalf("响应里出现了密码字段 %s：%s", bad, out)
			}
		}
	}
}

func TestRole_Valid(t *testing.T) {
	cases := map[Role]bool{
		RoleDeveloper:  true,
		RoleDBA:        true,
		RoleSuperAdmin: true,
		"":             false,
		"*":            false,
		"admin":        false,
	}
	for role, want := range cases {
		if got := role.Valid(); got != want {
			t.Errorf("Role(%q).Valid() = %v, want %v", role, got, want)
		}
	}
}

func TestUserStatus_Valid(t *testing.T) {
	cases := map[string]bool{
		string(StatusActive):   true,
		string(StatusDisabled): true,
		string(StatusDeleted):  true,
		"active ":              false,
		"DELETED":              false,
		"":                     false,
	}
	for s, want := range cases {
		if got := UserStatus(s).Valid(); got != want {
			t.Errorf("UserStatus(%q).Valid() = %v, want %v", s, got, want)
		}
	}
}

// Assignable 只接受「可主动指派」的状态：deleted 由删除接口写入，
// 不能让改状态接口把它当成一个普通状态。
func TestUserStatus_Assignable(t *testing.T) {
	if !StatusActive.Assignable() || !StatusDisabled.Assignable() {
		t.Error("active / disabled 应当可指派")
	}
	if StatusDeleted.Assignable() {
		t.Error("deleted 不应可指派")
	}
}

// TestAllowsDatabase 钉住 PostgreSQL 库白名单的判定。
//
// 这是白名单的**唯一**判定点（工厂 / 元数据 / 建单共用），语义错一条就会
// 变成「配了白名单却还能查全部库」或「留空却什么都查不了」。
func TestAllowsDatabase(t *testing.T) {
	cases := []struct {
		name string
		typ  DatasourceType
		list []string
		db   string
		want bool
	}{
		{"PG 留空 = 自动发现", TypePostgreSQL, nil, "shop", true},
		{"PG 留空（空切片）= 自动发现", TypePostgreSQL, []string{}, "shop", true},
		{"PG 白名单命中", TypePostgreSQL, []string{"shop", "crm"}, "crm", true},
		{"PG 白名单未命中", TypePostgreSQL, []string{"shop"}, "crm", false},
		// 空库名不能被当成「命中」：它不是任何真实库的名字，
		// 放行等于让「没选库」的请求绕过白名单。
		{"PG 空库名不匹配", TypePostgreSQL, []string{"shop"}, "", false},
		// 精确匹配：PG 的库名区分大小写，通配符也在 handler 层被拒，
		// 这里若改成前缀 / 忽略大小写匹配，等于悄悄放宽了白名单。
		{"PG 大小写敏感", TypePostgreSQL, []string{"Shop"}, "shop", false},
		{"PG 通配符不生效", TypePostgreSQL, []string{"*"}, "shop", false},
		{"非 PG 忽略白名单", TypeMySQL, []string{"shop"}, "crm", true},
		{"Redis 忽略白名单", TypeRedis, []string{"0"}, "3", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &Datasource{Type: c.typ, Databases: c.list}
			if got := d.AllowsDatabase(c.db); got != c.want {
				t.Errorf("AllowsDatabase(%q) = %v, want %v（list=%v type=%s）",
					c.db, got, c.want, c.list, c.typ)
			}
		})
	}
}

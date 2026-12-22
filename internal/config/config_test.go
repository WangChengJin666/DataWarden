package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/changesvc"
)

// testMasterKey 是测试用的合法主密钥（32 字节的 base64）。
// 主密钥现在是必填项，任何走 Load 的用例都必须带上它，
// 否则会因为「没配密钥」而失败——那正是本轮想要的行为。
var testMasterKey = base64.StdEncoding.EncodeToString(make([]byte, 32))

// envWithKey 在夹具里补上合法主密钥。
func envWithKey(env map[string]string) map[string]string {
	if env == nil {
		env = map[string]string{}
	}
	env["DATAWARDEN_MASTER_KEY"] = testMasterKey
	return env
}

func TestLoad_RequiresDatabaseURL(t *testing.T) {
	_, err := Load(func(key string) string { return "" })
	if err == nil {
		t.Fatal("expected error when DATABASE_URL is empty")
	}
	if err.Error() != "DATABASE_URL is required" {
		t.Fatalf("unexpected error: %v", err)
	}
}

// 主密钥是必填项：缺失、不是 base64、长度不是 32 字节都必须启动失败。
//
// 为什么不能「缺省就用固定密钥」：那等于所有部署共用一把密钥，
// 拿到任意一份部署的二进制就能解另一份的凭据，加密退化成安慰剂。
//
// 变异哨兵：把 Load 里的 ParseKey 校验去掉 → 本条全红。
func TestLoad_RequiresValidMasterKey(t *testing.T) {
	cases := map[string]string{
		"缺失":     "",
		"非base64": "left-over-from-old-version",
		"太短":     base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"太长":     base64.StdEncoding.EncodeToString(make([]byte, 48)),
	}
	for name, v := range cases {
		env := map[string]string{
			"DATABASE_URL":          "postgres://localhost/datawarden",
			"DATAWARDEN_MASTER_KEY": v,
		}
		_, err := Load(func(key string) string { return env[key] })
		if err == nil {
			t.Errorf("%s：应当启动失败", name)
			continue
		}
		if !strings.Contains(err.Error(), "DATAWARDEN_MASTER_KEY") {
			t.Errorf("%s：错误信息要指名变量，否则运维不知道改哪里：%v", name, err)
		}
		// 错误信息里绝不能回显密钥本身。
		if v != "" && strings.Contains(err.Error(), v) {
			t.Errorf("%s：错误信息回显了密钥值", name)
		}
	}

	env := map[string]string{
		"DATABASE_URL":          "postgres://localhost/datawarden",
		"DATAWARDEN_MASTER_KEY": testMasterKey,
	}
	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatalf("合法主密钥应当通过：%v", err)
	}
	if len(cfg.MasterKey) != 32 {
		t.Fatalf("MasterKey 长度 = %d, want 32", len(cfg.MasterKey))
	}
}

func TestLoad_AppliesDefaults(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL": "postgres://localhost/datawarden",
	}
	cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.JWTSecret != "" {
		t.Errorf("JWTSecret should be empty when unset, got %q", cfg.JWTSecret)
	}
	if cfg.QueryTimeoutSec != 30 {
		t.Errorf("QueryTimeoutSec = %d, want 30", cfg.QueryTimeoutSec)
	}
	if cfg.RedisScanMaxKeys != 200 {
		t.Errorf("RedisScanMaxKeys = %d, want 200", cfg.RedisScanMaxKeys)
	}
	if cfg.QueryRowLimit != 500 {
		t.Errorf("QueryRowLimit = %d, want 500", cfg.QueryRowLimit)
	}
}

func TestLoad_OverridesFromEnv(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL":        "postgres://localhost/datawarden",
		"HTTP_ADDR":           ":9000",
		"JWT_SECRET":          "s3cret",
		"QUERY_TIMEOUT_SEC":   "15",
		"REDIS_SCAN_MAX_KEYS": "50",
	}
	cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HTTPAddr != ":9000" {
		t.Errorf("HTTPAddr = %q, want :9000", cfg.HTTPAddr)
	}
	if cfg.JWTSecret != "s3cret" {
		t.Errorf("JWTSecret = %q, want s3cret", cfg.JWTSecret)
	}
	if cfg.QueryTimeoutSec != 15 {
		t.Errorf("QueryTimeoutSec = %d, want 15", cfg.QueryTimeoutSec)
	}
	if cfg.RedisScanMaxKeys != 50 {
		t.Errorf("RedisScanMaxKeys = %d, want 50", cfg.RedisScanMaxKeys)
	}
}

func TestLoad_InvalidIntFallsBackToDefault(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL":      "postgres://localhost/datawarden",
		"QUERY_TIMEOUT_SEC": "not-a-number",
	}
	cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.QueryTimeoutSec != 30 {
		t.Errorf("invalid int should fall back to 30, got %d", cfg.QueryTimeoutSec)
	}
}

// 可回滚行数上限：缺省 50000，可由 CHANGE_SNAPSHOT_MAX_ROWS 覆盖；
// 非法、0、负数一律回落默认（0 会让所有工单都提交不了）。
func TestLoad_ChangeSnapshotMaxRows(t *testing.T) {
	cases := []struct {
		env  string
		want int
	}{
		{"", DefaultChangeSnapshotMaxRows},
		{"120000", 120000},
		{"abc", DefaultChangeSnapshotMaxRows},
		{"0", DefaultChangeSnapshotMaxRows},
		{"-5", DefaultChangeSnapshotMaxRows},
	}
	for _, c := range cases {
		env := map[string]string{
			"DATABASE_URL":            "postgres://localhost/datawarden",
			"CHANGE_SNAPSHOT_MAX_ROWS": c.env,
		}
		cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
		if err != nil {
			t.Fatalf("env %q: %v", c.env, err)
		}
		if cfg.ChangeSnapshotMaxRows != c.want {
			t.Errorf("env %q → ChangeSnapshotMaxRows = %d, want %d", c.env, cfg.ChangeSnapshotMaxRows, c.want)
		}
	}
	if DefaultChangeSnapshotMaxRows != changesvc.DefaultMaxSnapshotRows {
		t.Errorf("config.DefaultChangeSnapshotMaxRows (%d) must equal changesvc.DefaultMaxSnapshotRows (%d)",
			DefaultChangeSnapshotMaxRows, changesvc.DefaultMaxSnapshotRows)
	}
}

// 定时工单的轮询间隔：缺省 30 秒，可由 CHANGE_SCHEDULE_SEC 覆盖；
// 非法、0、负数一律回落 30（0 会让 ticker panic，负值等于关掉调度）。
//
// 低于下限（5 秒）的值被**抬到下限**而不是回落默认：1 秒等于一轮接一轮地
// 连库查「有没有到点的单」，而这些查询绝大多数时候答案是「没有」。
//
// 变异哨兵：把 atLeastOrDefault 换成 positiveOrDefault → {"1",5} 与 {"3",5}
// 两条会变成 1 和 3，本用例红。
func TestLoad_ChangeScheduleSec(t *testing.T) {
	cases := []struct {
		env  string
		want int
	}{
		{"", 30},
		{"5", 5},
		{"10", 10},
		{"abc", 30},
		{"0", 30},
		{"-5", 30},
		// 低于下限：抬到 5，不是原样生效。
		{"1", 5},
		{"3", 5},
		{"4", 5},
	}
	for _, c := range cases {
		env := map[string]string{
			"DATABASE_URL":        "postgres://localhost/datawarden",
			"CHANGE_SCHEDULE_SEC": c.env,
		}
		cfg, err := Load(func(key string) string { return envWithKey(env)[key] })
		if err != nil {
			t.Fatalf("env %q: %v", c.env, err)
		}
		if cfg.ChangeScheduleSec != c.want {
			t.Errorf("env %q → ChangeScheduleSec = %d, want %d", c.env, cfg.ChangeScheduleSec, c.want)
		}
	}
}

package adapter

import (
	"errors"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// TestHeadWordOf 钉住头词解析：跳过注释、忽略大小写、遇到非标识字符就停。
//
// 头词只用在「isDDLNotExplainable」这一处（判断 EXPLAIN 的 1064 是不是 DDL 引起的），
// 但判错的方向很不友好：把 SELECT 判成 DDL 会让语法错被静默放过。
func TestHeadWordOf(t *testing.T) {
	cases := []struct {
		sql  string
		want string
	}{
		{"CREATE TABLE t (a int)", "CREATE"},
		{"create table t (a int)", "CREATE"},
		{"  \n\tALTER TABLE t ADD COLUMN b int", "ALTER"},
		{"-- 建表\nCREATE TABLE t (a int)", "CREATE"},
		{"/* 建表 */ CREATE TABLE t (a int)", "CREATE"},
		{"/* 未闭合\nCREATE TABLE t", ""},
		{"-- 只有注释", ""},
		{"", ""},
		{"(SELECT 1) UNION (SELECT 2)", ""},
		{"SELECT 1", "SELECT"},
	}
	for _, c := range cases {
		if got := headWordOf(c.sql); got != c.want {
			t.Errorf("headWordOf(%q) = %q，期望 %q", c.sql, got, c.want)
		}
	}
}

// TestIsDDLNotExplainable 钉住「EXPLAIN 报 1064 时要不要当作 DDL 放过」。
//
// 这是整条连库校验里最需要精确的一条：
//   - 放过一个真语法错（`CREATE TABEL x`）→ 用户提交了错语句，工单执行时才失败；
//   - 不放过一个 DDL（`CREATE TABLE x`）→ 用户在任何情况下都提交不了表结构工单。
//
// 后者更严重（拦死功能），所以判据是「1064 + DDL 头词」，两者都必须成立。
func TestIsDDLNotExplainable(t *testing.T) {
	syntaxErr := &mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}
	otherErr := &mysql.MySQLError{Number: 1146, Message: "Table 'shop.orders' doesn't exist"}

	cases := []struct {
		name string
		sql  string
		err  error
		want bool
	}{
		{"DDL 且是语法错 → 放过", "CREATE TABLE t (a int)", syntaxErr, true},
		{"DDL 且是语法错（ALTER）", "ALTER TABLE t ADD b int", syntaxErr, true},
		{"DDL 但是别的错 → 不放过", "CREATE TABLE t (a int)", otherErr, false},
		{"非 DDL 的语法错 → 不放过", "SELEC * FORM t", syntaxErr, false},
		{"非 DDL 的表不存在 → 不放过", "SELECT * FROM nope", otherErr, false},
		{"非 MySQL 错误 → 不放过", "CREATE TABLE t (a int)", errors.New("boom"), false},
		{"注释开头的 DDL", "-- x\nCREATE TABLE t (a int)", syntaxErr, true},
	}
	for _, c := range cases {
		if got := isDDLNotExplainable(c.sql, c.err); got != c.want {
			t.Errorf("%s: isDDLNotExplainable(%q) = %v，期望 %v", c.name, c.sql, got, c.want)
		}
	}
}

// TestIsMySQLSyntaxError 钉住错误码判定走的是类型断言，不是字符串匹配。
func TestIsMySQLSyntaxError(t *testing.T) {
	if !isMySQLSyntaxError(&mysql.MySQLError{Number: 1064}) {
		t.Error("1064 应判为语法错误")
	}
	if isMySQLSyntaxError(&mysql.MySQLError{Number: 1146}) {
		t.Error("1146（表不存在）不是语法错误")
	}
	// 消息里带 1064 但不是 MySQLError 的，不能算
	if isMySQLSyntaxError(errors.New("Error 1064 in some other layer")) {
		t.Error("非 MySQLError 不应判为语法错误")
	}
	// 包了一层的也要认
	wrapped := &wrappedErr{inner: &mysql.MySQLError{Number: 1064}}
	if !isMySQLSyntaxError(wrapped) {
		t.Error("包了一层的 MySQLError 也应认出来")
	}
}

// wrappedErr 用来验证 errors.As 能穿透包装层。
type wrappedErr struct{ inner error }

func (e *wrappedErr) Error() string { return "wrap: " + e.inner.Error() }
func (e *wrappedErr) Unwrap() error { return e.inner }

// TestUnwrapDriverError 钉住「给用户看的错误原文要摘掉 database/sql 的操作前缀」。
//
// 前缀是纯噪音（用户看不懂 "query: "），但**不能**把 MySQL 的 Message
// 一起摘掉——那句才是用户唯一能行动的信息。
func TestUnwrapDriverError(t *testing.T) {
	me := &mysql.MySQLError{Number: 1146, Message: "Table 'shop.orders' doesn't exist"}
	got := unwrapDriverError(me).Error()
	want := "Table 'shop.orders' doesn't exist (Error 1146)"
	if got != want {
		t.Errorf("MySQL 错误 = %q，期望 %q", got, want)
	}

	prefixed := errors.New(`query: ERROR: syntax error at or near "SELEC" (SQLSTATE 42601)`)
	got = unwrapDriverError(prefixed).Error()
	want = `ERROR: syntax error at or near "SELEC" (SQLSTATE 42601)`
	if got != want {
		t.Errorf("带前缀的错误 = %q，期望 %q", got, want)
	}

	if unwrapDriverError(nil) != nil {
		t.Error("nil 应返回 nil")
	}
}

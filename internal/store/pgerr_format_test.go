package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// 钉住一条**第三方库行为**：pgx 的 *pgconn.PgError 格式化后不含 DETAIL / Where。
//
// 背景：dingtalk_login_store.go 的几处日志直接 `%v` 打印 pgx 错误，
// 早先的注释声称「23505 的 DETAIL 里带着用户名与 unionId，会被打进日志 / 吐给前端」。
// 核实 pgx v5.13.0 的 `pgconn/errors.go`：`Error()` 返回
// `Severity + ": " + Message + " (SQLSTATE " + Code + ")"`，**不含** DETAIL、
// Hint、Where；`*PgError` 也没有实现 `Format` / `GoString`。
// 所以 `Error()` / `%v` / `%s` / `%+v` 都不会带出行数据，
// 那些注释里的「防泄漏」理由不成立，已在原处改成如实的口径说明。
//
// **范围限定**：`%#v` 会按结构体字段逐个打印，DETAIL 会出来（PgError 没有 GoString）。
// 生产代码里没有用 `%#v` 的地方，所以当前没有现实风险；本用例覆盖上面五种形态。
//
// **这是回归保护，不是变异哨兵**：被测代码不在本仓库，改坏它不会让本用例红。
// 它守的是「升级 pgx 后这个假设是否还成立」——一旦某天 Error() 开始带上
// DETAIL，这里会红，提示那些 `%v` 日志需要重新评估（手机号是 username，
// unionId 也在 DETAIL 里）。
func TestPgErrorFormat_OmitsDetailAndWhere(t *testing.T) {
	pgErr := &pgconn.PgError{
		Severity:       "ERROR",
		Code:           "23505",
		TableName:      "app_user",
		ConstraintName: "app_user_username_key",
		Message:        `duplicate key value violates unique constraint "app_user_username_key"`,
		Detail:         "Key (username)=(13800000001) already exists.",
		Where:          `SQL statement "INSERT INTO app_user ..."`,
	}

	// 这些 key 目前都落到同一个 `Error()` 方法上（PgError 没实现 Formatter），
	// 所以这不是多层独立防线；保留多个动词是为了在 pgx 将来给 PgError 加
	// `Format` 方法时，`%v` / `%+v` 这两条路径能被单独覆盖到。
	for name, got := range map[string]string{
		"Error()": pgErr.Error(),
		"%v":      fmt.Sprintf("%v", pgErr),
		"%s":      fmt.Sprintf("%s", pgErr),
		"%+v":     fmt.Sprintf("%+v", pgErr),
		"wrap":    fmt.Errorf("insert dingtalk user: %w", pgErr).Error(),
	} {
		if strings.Contains(got, "13800000001") {
			t.Errorf("%s 的输出里出现了 DETAIL 里的手机号：%q", name, got)
		}
		if strings.Contains(got, "already exists") {
			t.Errorf("%s 的输出里出现了 DETAIL 原文：%q", name, got)
		}
		if strings.Contains(got, "SQL statement") {
			t.Errorf("%s 的输出里出现了 Where：%q", name, got)
		}
	}

	// 反向确认这条用例不是恒真：DETAIL 字段本身确实装着行数据，
	// 用例红不红完全取决于格式化输出有没有把它拼进去。
	if !strings.Contains(pgErr.Detail, "13800000001") {
		t.Fatal("夹具的 Detail 字段里没有手机号——本用例的判据失去意义")
	}
}

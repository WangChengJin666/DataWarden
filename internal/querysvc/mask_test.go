package querysvc

import "testing"

// TestDefaultRules_NoMasking 锁住「查询结果不再自动脱敏」这条产品需求。
//
// 变异哨兵：把 DefaultRules 改回带 phone/email 规则的版本，本用例会红
// （phone 会被打码成 138****5678、email 会被打码成 al***@example.com）。
// 之所以直接测 DefaultRules 而不是只测 Service：Service 与 MongoDB 两条
// 路径都只依赖 Rules，钉住 Rules 为空就同时钉住了两条路径的默认行为。
// 注意：MongoDB 执行路径（ExecuteMongo）目前没有能在 service 层构造「成功返回」
// 的适配器替身（adapter.QueryMongo 把 ad 硬断言成 *mongoAdapter），本用例只钉住
// 「Rules 为空」这一事实，不能证明 mongo.go 里 MaskResult 调用点仍被走到；
// 若将来删掉该调用，本用例不会变红。
func TestDefaultRules_NoMasking(t *testing.T) {
	r := DefaultRules()
	if len(r) != 0 {
		t.Fatalf("DefaultRules 应当为空（不脱敏），实际有 %d 条规则", len(r))
	}
	if got := r.Mask("phone", "13812345678"); got != "13812345678" {
		t.Errorf("phone 不应被脱敏，got %q", got)
	}
	if got := r.Mask("email", "alice@example.com"); got != "alice@example.com" {
		t.Errorf("email 不应被脱敏，got %q", got)
	}
	if got := r.Mask("id_card", "310101199001011234"); got != "310101199001011234" {
		t.Errorf("id_card 不应被脱敏，got %q", got)
	}
}

// TestMaskResult_DefaultRulesKeepOriginals 验证整条结果集原文返回。
// 变异哨兵：DefaultRules 恢复规则后，phone/email 两列会被改写，本用例会红。
func TestMaskResult_DefaultRulesKeepOriginals(t *testing.T) {
	r := DefaultRules()
	res := &QueryResult{
		Columns: []string{"id", "phone", "email", "id_card", "bank_card_no", "name"},
		Rows: [][]interface{}{
			{int64(1), "13812345678", "bob@test.com", "310101199001011234", "6222021234567890123", "张三"},
		},
	}
	r.MaskResult(res)
	want := []interface{}{int64(1), "13812345678", "bob@test.com", "310101199001011234", "6222021234567890123", "张三"}
	for i, w := range want {
		if got := res.Rows[0][i]; got != w {
			t.Errorf("col %d (%s) = %v, want 原文 %v", i, res.Columns[i], got, w)
		}
	}
}

// TestMaskResult_HandlesShortRow 回归保护：行比列短时不能 panic。
// 空规则时 MaskResult 直接返回，本用例仍应通过（它守的是"不崩"，不是"打码"）。
func TestMaskResult_HandlesShortRow(t *testing.T) {
	r := DefaultRules()
	res := &QueryResult{
		Columns: []string{"a", "phone", "c"},
		Rows:    [][]interface{}{{"x"}}, // 行比列短，不能 panic
	}
	r.MaskResult(res)
	if len(res.Rows[0]) != 1 {
		t.Errorf("row length should not change")
	}
}

// TestMaskResult_NilResult 回归保护：nil 结果集不能 panic。
func TestMaskResult_NilResult(t *testing.T) {
	r := DefaultRules()
	r.MaskResult(nil) // 不应 panic
}

// TestMaskRules_MechanismStillWorks 确认脱敏机制本身没被删：
// 手工构造的规则仍能对值打码（将来恢复 DefaultRules 时不用重写机制）。
// 这不是默认行为，只是机制自检。
func TestMaskRules_MechanismStillWorks(t *testing.T) {
	r := Rules{{ColumnKeywords: []string{"phone"}, Apply: maskKeep(3, 4)}}
	if got := r.Mask("phone", "13812345678"); got != "138****5678" {
		t.Errorf("机制自检失败: got %q", got)
	}
	if got := r.Mask("name", "张三"); got != "张三" {
		t.Errorf("未命中列应原样返回: got %q", got)
	}
}

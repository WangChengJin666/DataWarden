package audit

import (
	"os"
	"slices"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// findRepoRoot 从当前包目录向上找 go.mod，定位仓库根。
//
// 用走查而不是写死相对路径：go test 的工作目录是包目录，层数会随包移动而变，
// 写死 "../../.." 会在挪包时静默失效（找不到文件时若直接 Skip，用例就成了摆设）。
func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("向上找不到 go.mod，无法定位仓库根")
		}
		dir = parent
	}
}

func readFrontendAuditPage(t *testing.T) string {
	t.Helper()
	path := filepath.Join(findRepoRoot(t), "web", "src", "pages", "AuditLogPage.tsx")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取前端模板文件失败（路径变了？请同步本用例）: %v", err)
	}
	return string(raw)
}

// frontendSummary 用正则从 actionMeta 里取出**该 action 自己**的 summary。
//
// 必须锚定 action key：全文子串匹配（`strings.Contains(fe, "summary: '"+tpl+"'")`）
// 挡不住「把两个 action 的模板对调」——两个串都还在文件里，两条断言都会命中，
// 用例全绿而摘要实际互换了。
func frontendSummary(t *testing.T, fe, action string) (string, bool) {
	t.Helper()
	re := regexp.MustCompile(`'` + regexp.QuoteMeta(action) + `':\s*\{[^{}]*summary:\s*'([^']*)'`)
	m := re.FindStringSubmatch(fe)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// contractActions 是**本次对齐过、必须两端逐字一致**的 action。
//
// 没有把 summaryTemplates 全量列进来：两端还有一批历史漂移（grant.* / change.* 的
// 「#」前缀、group.* / token.* 的「」引号、mcp.call 的「耗时」等），全量比对会
// 让这条用例长期红着而失去信号。把它们逐条对齐后再往这个列表里加。
var contractActions = []string{
	"auth.dingtalk_login",
	"datasource.schemas", "datasource.tables", "datasource.columns",
	"change.approve",
	"change.approve_deferred",
	"change.cancel",
	"change.partial_failed",
	"change.promote",
	"change.promote_denied",
	"change.reject",
	"change.schedule_fired",
	"change.schedule_missed",
	"change.submit",
	"datasource.create",
	"datasource.databases",
	"datasource.test",
	"datasource.update",
	"dingtalk.baseline_reset",
	"dingtalk.config",
	"dingtalk.sync",
	"dingtalk.sync_failed",
	"export.redis",
	"grant.approve",
	"grant.cancel",
	"grant.reject",
	"grant.set_export",
	"group.create",
	"group.delete",
	"group.update",
	"mcp.call",
	"mongo.denied",
	"mongo.failed",
	"notify.config",
	"notify.send",
	"query.denied",
	"query.failed",
	"redis.change_preview",
	"redis.change_preview_denied",
	"redis.change_preview_failed",
	"redis.denied",
	"redis.execute",
	"redis.failed",
	"token.create",
	"token.delete",
	"token.disable",
	"token.enable",
	"user.create",
	"user.delete",
	"user.dingtalk_auto_create",
	"user.dingtalk_bind",
	"user.dingtalk_set_password",
	"user.dingtalk_sync_disabled",
	"user.reset_password",
	"user.status",
	"user.update",
}

// renderingEquivalent 是**故意不逐字对齐**的 action：两端的模板字面量不同，
// 但最终渲染结果相同，因为差异由单位表 / 前缀表补齐。
//
//   - query.execute / mongo.execute / export.sql / export.mongo：后端模板不写
//     「行 / 条」，靠 summaryUnits 补；前端把单位写进了模板字面量。
//   - change.execute / executed / failed / recover / rollback / rollback_failed /
//     rolled_back / skip_rollback：后端写 `工单 #{ticket_id}` 与 `第 {seq} 条`，
//     前端靠 summaryPrefix（ticket_id → 「工单 #」、seq → 空串 + friendlyValue
//     自带「第 N 条」）补出同样的文案。
//   - grant.revoke：前端 `{grant_id}` 是独占段，靠 summaryPrefix 补「授权 #」。
//
// 它们不进 contractActions：逐字比对会把这些刻意的分工判成漂移。要改其中一边，
// 必须同时确认另一边的单位 / 前缀表还补得回来。
var renderingEquivalent = map[string]bool{
	"query.execute": true, "mongo.execute": true, "export.sql": true, "export.mongo": true,
	"change.execute": true, "change.executed": true, "change.failed": true,
	"change.recover": true, "change.rollback": true, "change.rollback_failed": true,
	"change.rolled_back": true, "change.skip_rollback": true,
	"grant.revoke": true,
}

// TestTemplates_MatchFrontend 守住这些 action 的摘要模板**前后端逐字一致**。
//
// 为什么必须有：后端算出的 summary 会落库，前端 actionMeta 那份负责
// 「后端没落 summary 的历史记录」的重算。两端模板只要有一处漂移，同一条记录
// 在「新记录」与「历史记录」两条路径上就会读成两句话——而审计从不报错。
//
// 上一轮修掉的正是这类漂移：{key} 写成独占段时，后端查 partLabels（没有 key →
// 裸值）、前端查 summaryPrefix 再回落 detailLabels（有 key:'键名' → 带前缀）。
//
// 变异哨兵：
//   - 把前端任一条改回独占段 / 删掉 `pattern {pattern}` → 红；
//   - 把任意两条 action 的模板对调 → 红（按 action key 锚定）。
func TestTemplates_MatchFrontend(t *testing.T) {
	fe := readFrontendAuditPage(t)

	for _, action := range contractActions {
		tpl, ok := summaryTemplates[action]
		if !ok {
			t.Errorf("%s 缺少后端模板：BuildSummary 查不到会返回空串，列表这一行会显示成「—」", action)
			continue
		}
		got, found := frontendSummary(t, fe, action)
		if !found {
			t.Errorf("前端 actionMeta 里找不到 %s 的 summary（键名变了？请同步本用例）", action)
			continue
		}
		if got != tpl {
			t.Errorf("%s 前后端模板不一致：\n  后端 = %q\n  前端 = %q", action, tpl, got)
		}
	}
}

// TestUnits_MatchFrontend 守住 redis.execute 的 row_count 单位两端一致。
//
// 后端 summaryUnits 与前端 REVERSED_UNITS 各写一份；任一端改回去，go test 全绿，
// 而同一条记录在新旧两条渲染路径上会读成「返回 1 个」与「返回 1 个 key」两句话。
//
// 变异哨兵：把任一端改回 " 个" → 红。
func TestUnits_MatchFrontend(t *testing.T) {
	fe := readFrontendAuditPage(t)

	want, ok := summaryUnits["redis.execute"]["row_count"]
	if !ok {
		t.Fatal("后端 summaryUnits 缺少 redis.execute 的 row_count 单位")
	}
	re := regexp.MustCompile(`'redis\.execute':\s*\{\s*row_count:\s*'([^']*)'\s*\}`)
	m := re.FindStringSubmatch(fe)
	if m == nil {
		t.Fatal("前端 REVERSED_UNITS 里找不到 redis.execute 的 row_count 单位")
	}
	if m[1] != want {
		t.Errorf("redis.execute 的 row_count 单位两端不一致：后端 %q vs 前端 %q", want, m[1])
	}
	// 顺带钉住它不是「个」：Redis 的 row_count 是 key 个数，写「行」会直接误导人。
	if !strings.Contains(want, "key") {
		t.Errorf("redis.execute 的 row_count 单位 %q 应说明是「个 key」", want)
	}
}

// TestContractActions_CoverAllShared 守住「契约清单不能漏掉新模板」。
//
// 后端每加一条 summaryTemplates，契约清单里就该有它（或被显式列进
// renderingEquivalent）。否则新模板会像 grant.approve 那样：前端引用了 detail 里
// 不存在的键、整段被丢弃，而没有任何测试会红。
//
// 变异哨兵：往 summaryTemplates 加一条新 action 而不更新契约清单 → 红。
func TestContractActions_CoverAllShared(t *testing.T) {
	fe := readFrontendAuditPage(t)
	for action, tpl := range summaryTemplates {
		if tpl == "" {
			continue
		}
		if _, ok := frontendSummary(t, fe, action); !ok {
			// 前端没有这条模板（后端独有）——例如历史遗留，不强制。
			continue
		}
		if renderingEquivalent[action] {
			continue
		}
		if !slices.Contains(contractActions, action) {
			t.Errorf("%s 两端都有模板，但既不在 contractActions 也不在 renderingEquivalent：新模板必须显式归类，否则漂移无人发现", action)
		}
	}
}

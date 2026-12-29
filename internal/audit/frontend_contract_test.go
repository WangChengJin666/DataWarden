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

// backendOnly 是**故意只有后端模板**的 action（前端不需要重算）。
//
// 当前为空：后端每条非空模板在前端 actionMeta 里都有对应键。
// 保留这个显式名单是为了让「后端加了模板忘了加前端」必须有人 consciously 登记，
// 而不是像早先那样被一句 `continue` 静默放过（历史记录那一行会显示成「—」）。
var backendOnly = []string{}

// contractActions 是**本次对齐过、必须两端逐字一致**的 action。
//
// 没有把 summaryTemplates 全量列进来：两端还有一批历史漂移（grant.* / change.* 的
// 「#」前缀、group.* / token.* 的「」引号、mcp.call 的「耗时」等），全量比对会
// 让这条用例长期红着而失去信号。把它们逐条对齐后再往这个列表里加。
var contractActions = []string{
	"auth.dingtalk_login",
	"datasource.schemas", "datasource.tables", "datasource.columns", "datasource.schema",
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
// renderingEquivalent / backendOnly）。否则新模板会像 grant.approve 那样：
// 前端引用了 detail 里不存在的键、整段被丢弃，而没有任何测试会红。
//
// 早先这里对「前端没有这条模板」直接 `continue`，等于把「后端加了模板忘了加前端」
// 静默放过（实测后端 71 条模板在前端 100% 有对应键，那个豁免是空的）。
// 现在必须显式登记进 backendOnly 才放行。
//
// 变异哨兵：
//   - 往 summaryTemplates 加一条新 action 而不更新任何清单 → 红；
//   - 删掉前端某条 actionMeta.summary（后端仍有模板）且不登记 backendOnly → 红。
func TestContractActions_CoverAllShared(t *testing.T) {
	fe := readFrontendAuditPage(t)
	for action, tpl := range summaryTemplates {
		if tpl == "" {
			continue
		}
		if _, ok := frontendSummary(t, fe, action); !ok {
			if !slices.Contains(backendOnly, action) {
				t.Errorf("%s 后端有模板但前端 actionMeta 里没有，且未登记在 backendOnly：新模板必须两端一起加，或显式声明后端独有（否则历史记录那一行会显示成「—」）", action)
			}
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

// frontendVariantExpr 从 summaryVariantOf 里取**该 action 自己**的 return 表达式。
//
// 前端的形状是 switch + 多个 case 共用一个 return，且因为拒绝与故障要分档，
// return 是一条三元表达式：
//
//	case 'datasource.schemas':
//	case 'datasource.tables':
//	  return denied ? '库 {database} · 无权限' : '库 {database} · 拉取失败'
//
// 所以这里取**整条表达式**（而不是某一条模板），再要求后端生成的两条模板
// 都出现在里面。锚定 action key 的理由与 frontendSummary 相同：全文子串匹配
// 挡不住「把两个 action 的变体对调」——两个串都还在文件里，两条断言都会命中。
//
// ⚠ 这是**形状锁**不是语义守卫：正则要求单行、`return denied ? '…' : '…'`、
// 精确单空格、单引号内不含 `'`。等价改写（prettier 折行的多行三元、
// `return (denied) ? …`、把两档先赋给变量再 return、模板里出现撇号、
// 行尾加注释或分号）都会
// **响亮变红**（found=false → t.Errorf），不会静默绿。改形状时同步本用例。
//
// 返回的是**位置绑定**的两档（denied 档 / failed 档），不是「表达式里包含哪些串」：
// 只查 Contains 的话，把三元的两个分支对调（`return denied ? '拉取失败' : '无权限'`）
// 两条断言照样命中——而那恰恰是最可能的变异，因为这个三元是唯一把「越权信号」
// 与「故障信号」分开的地方。
func frontendVariantPair(t *testing.T, fe, action string) (denied, failed string, ok bool) {
	t.Helper()
	re := regexp.MustCompile(`case '` + regexp.QuoteMeta(action) +
		`':(?:\s*case '[^']*':)*\s*return denied \? '([^']*)' : '([^']*)'`)
	m := re.FindStringSubmatch(fe)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// tsFunctionBody 取一个顶层 `function <name>(...) {...}` 的函数体。
//
// 括号配对而不是「找到下一个 \n}」：函数体里有嵌套的 if / switch / 对象字面量，
// 按行找第一个闭合括号会在半路截断，断言就打在了半个函数上。
//
// ⚠ 前提：函数体里不能有**不配对**的花括号（字符串 / 模板字面量 / 正则 / 注释里的
// `'}'`）。当前 summaryVariantOf / errorRenderable 里的花括号都成对（占位符
// `{database}`），所以能工作；一旦出现不配对的花括号，本函数会截断或吃过头，
// 而且**返回 true 不报错**——断言会静默打在半个函数上。
func tsFunctionBody(t *testing.T, fe, name string) (string, bool) {
	t.Helper()
	i := strings.Index(fe, "function "+name+"(")
	if i < 0 {
		return "", false
	}
	j := strings.Index(fe[i:], "{")
	if j < 0 {
		return "", false
	}
	depth := 0
	for k := i + j; k < len(fe); k++ {
		switch fe[k] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return fe[i : k+1], true
			}
		}
	}
	return "", false
}

// metadataVariantActions 是失败形态必须两端逐字一致的 action（本轮新增的 5 条）。
var metadataVariantActions = []string{
	"datasource.databases", "datasource.schemas", "datasource.tables",
	"datasource.columns", "datasource.schema",
}

// TestVariants_MatchFrontend 守住**失败变体**的前后端逐字一致，以及判定口径一致。
//
// 为什么必须单独一条：TestTemplates_MatchFrontend 只读 actionMeta（主模板），
// 变体写在后端 summaryVariant / 前端 summaryVariantOf 里，**两边都没有守卫**。
// 任一端改一个字或调 prefix，同一条记录在「新记录（后端落库 summary）」与
// 「历史记录（前端重算）」两条路径上就会读成两句话——而审计从不报错。
//
// 变异哨兵：
//   - 把前端任一条变体文案改一个字 / 调换两条 action 的变体 → 红；
//   - 把后端 metadataFailedVariant 的 prefix 改掉 → 红；
//   - 把前端判定从 errorRenderable 换回 renderable → 红（口径断言）；
//   - 把 errorRenderable 的实现改成 trim / 认数字 → 红。
func TestVariants_MatchFrontend(t *testing.T) {
	fe := readFrontendAuditPage(t)

	for _, action := range metadataVariantActions {
		f, ok := summaryVariant[action]
		if !ok {
			t.Errorf("%s 缺少后端失败变体", action)
			continue
		}
		wantFailed, hit := f(map[string]any{"error": "boom"})
		if !hit {
			t.Fatalf("%s 的后端变体对带 error 的 detail 没有命中", action)
		}
		wantDenied, hit := f(map[string]any{"error": "boom", "result": "denied"})
		if !hit {
			t.Fatalf("%s 的后端变体对 result=denied 的 detail 没有命中", action)
		}
		gotDenied, gotFailed, found := frontendVariantPair(t, fe, action)
		if !found {
			t.Errorf("前端 summaryVariantOf 里找不到 %s 的 `return denied ? '…' : '…'`（case 键名或形状变了？请同步本用例）", action)
			continue
		}
		// 位置绑定：denied 档必须挂在三元的**真分支**上。两档互换会红。
		if gotDenied != wantDenied {
			t.Errorf("%s 拒绝档两端不一致：\n  后端 = %q\n  前端 = %q", action, wantDenied, gotDenied)
		}
		if gotFailed != wantFailed {
			t.Errorf("%s 失败档两端不一致：\n  后端 = %q\n  前端 = %q", action, wantFailed, gotFailed)
		}
		if wantFailed == wantDenied {
			t.Errorf("%s 的两档模板相同（%q），分档守卫失去区分力", action, wantFailed)
		}
	}

	// 判定口径：前端失败分支必须用 errorRenderable（只认非空字符串），
	// 不能用 renderable（数字要求 > 0、对象一律 true——与后端结论相反）。
	//
	// 断言打在**函数体**上而不是全文子串：全文 Contains 挡不住
	// `return typeof v === 'string' && v !== '' || typeof v === 'number'`
	// （子串照样命中），也挡不住把判定挪到另一个函数里。
	if body, ok := tsFunctionBody(t, fe, "errorRenderable"); !ok {
		t.Error("前端找不到 errorRenderable 函数（改名了？请同步本用例）")
	} else if got := strings.ReplaceAll(strings.TrimSpace(body), "\r\n", "\n");
		!strings.HasSuffix(got, "return typeof v === 'string' && v !== ''\n}") {
		t.Errorf("errorRenderable 必须与后端 failureErrorText 逐字同口径（只认非空字符串，不 trim、不认数字），\n  实际函数体 = %q", got)
	}
	if body, ok := tsFunctionBody(t, fe, "summaryVariantOf"); !ok {
		t.Error("前端找不到 summaryVariantOf 函数（改名了？请同步本用例）")
	} else if !strings.Contains(body, "if (errorRenderable(detail.error))") {
		t.Error("summaryVariantOf 的元数据失败分支必须用 errorRenderable(detail.error) 判定（与后端 failureErrorText 同口径）")
	} else if ms := regexp.MustCompile(`const denied = ([^\n]*)`).FindAllStringSubmatch(body, -1); len(ms) != 1 ||
		strings.TrimSpace(ms[0][1]) != "detail.result === 'denied'" {
		// 只钉 errorRenderable 不够：把 denied 的推导改成 `=== 'failed'` 或
		// `!== 'failed'`，前端重算的两档会整体互换，而两档位置比对照样通过。
		//
		// 精确比对而不是 Contains：后者挡不住 `=== 'denied' || detail.force`
		// 这种「追加放行条件」的改写。
		// 要求**恰好 1 处**：FindStringSubmatch 取的是第一处，在真实语句之前加一行
		// 含该字面量的注释（或引入第二个声明）就会假绿。
		got := ""
		if len(ms) > 0 {
			got = strings.TrimSpace(ms[0][1])
		}
		t.Errorf("summaryVariantOf 必须用 `const denied = detail.result === 'denied'` 推导分档"+
			"（与后端 metadataFailedVariant 的 `r == \"denied\"` 同一口径），实际 = %q", got)
	}

	// change.promote 的三条变体：前端是 if 链而不是 switch，形状对不上正则，
	// 退一步只要求**每条后端模板在前端源码里逐字存在**（挡不住两条对调，
	// 但能挡住任何一端的文案漂移——那才是这条用例要防的主要漂移）。
	// 三条都要守：早先只列了两条，漏了 promotion_recorded=false（后端与前端
	// 都有第三条「流转记录未写入」），任一端改它的文案 go test 全绿。
	promoteBody, ok := tsFunctionBody(t, fe, "summaryVariantOf")
	if !ok {
		t.Fatal("前端找不到 summaryVariantOf 函数（改名了？请同步本用例）")
	}
	for _, d := range []map[string]any{
		{"duplicate_of_promotion": true, "ticket_id": 1, "target_ticket_id": 2},
		{"promotion_recorded": false, "ticket_id": 1, "target_ticket_id": 2},
		{"source_ticket_id": 1, "ticket_id": 2},
	} {
		tpl, hit := summaryVariant["change.promote"](d)
		if !hit {
			t.Fatalf("change.promote 的后端变体对 %v 没有命中", d)
		}
		// 查**函数体**而不是整个文件：查全文的话，模板被挪进注释或别的函数也算命中。
		if !strings.Contains(promoteBody, tpl) {
			t.Errorf("summaryVariantOf 函数体里找不到 change.promote 的变体模板：%q", tpl)
		}
	}
}

// backendOnlyVariant 是**故意只有后端变体**的 action。
//
// 当前为空：后端 summaryVariant 的每个键在前端 summaryVariantOf 里都有对应分支。
var backendOnlyVariant = []string{}

// TestVariantKeys_CoverFrontend 守住「后端加了变体、前端漏加」。
//
// TestVariants_MatchFrontend 只遍历硬编码的 metadataVariantActions（5 条），
// 而 TestContractActions_CoverAllShared 只遍历 summaryTemplates——两者都看不见
// summaryVariant 的**键集合**。给任一 action（如 datasource.test）新增失败变体
// 而前端漏加，没有任何测试会红，而那正是本轮新建守卫要防的漂移类型。
//
// 变异：往 summaryVariant 加一个新键而不改前端 → 红。
func TestVariantKeys_CoverFrontend(t *testing.T) {
	fe := readFrontendAuditPage(t)
	body, ok := tsFunctionBody(t, fe, "summaryVariantOf")
	if !ok {
		t.Fatal("前端找不到 summaryVariantOf 函数（改名了？请同步本用例）")
	}
	for action := range summaryVariant {
		if slices.Contains(backendOnlyVariant, action) {
			continue
		}
		if !strings.Contains(body, "'"+action+"'") {
			t.Errorf("后端 summaryVariant 有 %s 的变体，但前端 summaryVariantOf 里没有它："+
				"历史记录（后端没落 summary）那一行会用主模板重算，读起来像成功。"+
				"要么两端一起加，要么显式登记进 backendOnlyVariant", action)
		}
	}
}

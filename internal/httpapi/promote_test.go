package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// promoteFixture 在 changeFixture 之上准备「同组两个环境」的数据源。
//
// 1 = shop-qa（测试），3 = shop-prod（生产），同组 gid=7，都是 mysql。
// 2 是 Redis（不进组），4 是另一组的 mysql，5 是同组但类型不同的 pg。
//
// 用这五个而不是新建一堆：流转的拒绝路径全是「配对不上」的各种形态，
// 摆在同一个夹具里才能一眼看出它们互不相同。
func promoteFixture(t *testing.T, role string) *changeFixture {
	t.Helper()
	f := newChangeFixture(t, role, false)
	envQA, envProd := int64(1), int64(2)
	// 夹具刻意包含「不同应用、没有环境标签」的数据源：流转只按类型判，
	// 它们都必须可选——这正是取消实例组之后的行为，用例要把它钉住。
	f.datasrc.items = []model.Datasource{
		{ID: 1, Name: "shop-qa", Type: model.TypeMySQL, EnvID: &envQA, EnvName: "测试"},
		{ID: 2, Name: "redis", Type: model.TypeRedis},
		{ID: 3, Name: "shop-prod", Type: model.TypeMySQL, EnvID: &envProd, EnvName: "生产"},
		{ID: 4, Name: "crm-test", Type: model.TypeMySQL},
		{ID: 5, Name: "shop-pg", Type: model.TypePostgreSQL},
	}
	return f
}

// loginChange 用 alice 登录，返回 token 与她的 uid（夹具里 alice = 1）。
func loginChange(t *testing.T, f *changeFixture) (string, int64) {
	t.Helper()
	return loginAndGetToken(t, f.engine, "alice", "correct"), 1
}

// execTicket 让一张工单走到 executed：审批通过即执行（stub 恒成功）。
func execTicket(t *testing.T, f *changeFixture, token string, id int64) {
	t.Helper()
	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"ok"}`)
	if code != 200 {
		t.Fatalf("approve: code = %d body = %v", code, body)
	}
	if got, _ := body["status"].(string); got != string(model.TicketExecuted) {
		t.Fatalf("after approve status = %v, want executed (body %v)", body["status"], body)
	}
}

// seedExecuted 建一张单并让它执行成功，返回工单 id。
func seedExecuted(t *testing.T, f *changeFixture, token string) int64 {
	t.Helper()
	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1")
	execTicket(t, f, token, id)
	return id
}

func TestPromote_HappyPath(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if code != 201 {
		t.Fatalf("promote: code = %d body = %v", code, body)
	}
	newIDf, ok := body["id"].(float64)
	if !ok || int64(newIDf) == 0 {
		t.Fatalf("promote response has no id: %v", body)
	}
	newID := int64(newIDf)
	if newID == id {
		t.Fatal("new ticket should have a different id")
	}

	nt, err := f.tickets.Get(context.Background(), newID)
	if err != nil {
		t.Fatalf("get new ticket: %v", err)
	}
	if nt.DatasourceID != 3 || nt.Database != "shop" {
		t.Errorf("new ticket target = ds %d / %q, want 3 / shop", nt.DatasourceID, nt.Database)
	}
	if nt.Status != model.TicketPending {
		t.Errorf("new ticket status = %s, want pending", nt.Status)
	}
	if nt.PromotedFromTicketID == nil || *nt.PromotedFromTicketID != id {
		t.Errorf("promoted_from = %v, want %d", nt.PromotedFromTicketID, id)
	}
	// 说明里必须带来源行，且保留原说明
	if !strings.Contains(nt.Description, "#"+itoaInt64(id)) || !strings.Contains(nt.Description, "测试") {
		t.Errorf("description should mention source ticket and env: %q", nt.Description)
	}
	// 新单的语句要与原单一致（否则「流转」就成了「复制一张空单」）
	if len(nt.Items) == 0 {
		t.Fatal("new ticket should carry the statements")
	}

	src, _ := f.tickets.Get(context.Background(), id)
	if src.PromotedToTicketID == nil || *src.PromotedToTicketID != newID {
		t.Errorf("source promoted_to = %v, want %d", src.PromotedToTicketID, newID)
	}

	// 流转记录要落上：否则原单会一直是「可流转」状态
	p, err := f.tickets.GetPromotionBySource(context.Background(), id)
	if err != nil {
		t.Fatalf("get promotion: %v", err)
	}
	if p == nil || p.TargetTicketID != newID {
		t.Fatalf("promotion record missing or wrong: %+v", p)
	}
	if p.FromEnvName != "测试" || p.ToEnvName != "生产" {
		t.Errorf("promotion env snapshot = %q → %q, want 测试 → 生产", p.FromEnvName, p.ToEnvName)
	}
}

// partial_failed 一律不许流转：它的定义是「至少一条生效、且有语句未成功」，
// 而流转会把**全部**子单语句照搬到目标环境——包括在源环境已经失败的那一条，
// 甚至包括结果未定（exec_unknown）的那条。审批人拿到的新单看不出哪条失败过。
//
// 这条用例守的是 promote.go 里那个 `src.Status != model.TicketExecuted` 判断：
// 早先它同时放行了 partial_failed（「把成功的那部分带过去」），是错的。
func TestPromote_RejectsPartialFailed(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1", "UPDATE users SET age = 1 WHERE id = 2")

	// 直接改替身：一条成功、一条失败 → 父单派生为 partial_failed。
	// 不走 HTTP 是因为 stub 恒成功，构造不出「部分失败」。
	f.tickets.mu.Lock()
	f.tickets.items[id].Items[0].Status = model.TicketExecuted
	f.tickets.items[id].Items[1].Status = model.TicketFailed
	f.tickets.items[id].Status = model.TicketPartialFailed
	f.tickets.mu.Unlock()

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 409 {
		t.Fatalf("code = %d body = %v, want 409", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "未成功") {
		t.Errorf("error = %q, want it to explain that some statements did not succeed", msg)
	}
	// 拒绝就不能留下任何东西：没有新单、没有流转记录
	f.tickets.mu.Lock()
	promotedTo := f.tickets.items[id].PromotedToTicketID
	_, hasRecord := f.tickets.promotions[id]
	f.tickets.mu.Unlock()
	if promotedTo != nil {
		t.Errorf("source marked as promoted to %v, want nil", *promotedTo)
	}
	if hasRecord {
		t.Error("promotion record must not exist when the source ticket is rejected")
	}
}

// 说明恰好写满上限时也要能流转：promoteDescription 会给来源行预留长度，
// 否则「平台自己生成了一条超过自己上限的说明」。
//
// 网页建单入口按 maxDescriptionRunes 校验，createTicket 内部不校验，
// 所以这里用 seedDirect 直接造一条满长度的单子，绕开入口校验——
// 复现的正是「历史数据/别的入口留下的长说明」。
func TestPromote_LongDescriptionStaysWithinLimit(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)

	long := strings.Repeat("改", maxDescriptionRunes)
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE users SET name = 'x' WHERE id = 1", "UPDATE users SET name = 'y' WHERE id = 1"})
	f.tickets.mu.Lock()
	f.tickets.items[id].Description = long
	f.tickets.items[id].Status = model.TicketExecuted
	for i := range f.tickets.items[id].Items {
		f.tickets.items[id].Items[i].Status = model.TicketExecuted
	}
	f.tickets.mu.Unlock()

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if code != 201 {
		t.Fatalf("promote: code = %d body = %v", code, body)
	}
	newID := int64(body["id"].(float64))
	nt, err := f.tickets.Get(context.Background(), newID)
	if err != nil {
		t.Fatalf("get new ticket: %v", err)
	}
	// 必须**恰好**是上限，不能更少。
	//
	// 只判「不超限」抓不到那个曾经的真 bug：预算用 `tail.Len()`（字节）去减
	// `maxDescriptionRunes`（rune），来源行里全是中文（一汉字三字节），
	// 于是 budget 被压小、白切掉几十个汉字——结果仍然「不超限」，
	// 断言照样过，但审批人在生产单上看到的说明少了半段「为什么改」。
	if n := len([]rune(nt.Description)); n != maxDescriptionRunes {
		t.Fatalf("new description is %d runes, want exactly %d", n, maxDescriptionRunes)
	}
	// 来源行必须完整还在：截断只该吃掉原说明的尾巴
	if !strings.Contains(nt.Description, "#"+itoaInt64(id)) ||
		!strings.Contains(nt.Description, "由工单") {
		t.Errorf("description must still carry the full source line: %q", nt.Description)
	}
	// 原说明的开头要保留（截的是尾不是头）
	if !strings.HasPrefix(nt.Description, "改改改") {
		t.Errorf("description should keep the head of the original: %q", nt.Description[:20])
	}
}

// 并发流转：另一路已经写进了流转记录。
//
// 本次建出来的那张单必须被撤销并按 409 返回——「409 + 留一张没人知道的生产待审批单」
// 比两者都糟：操作人以为什么都没发生，列表里却躺着两张来源相同的单。
// 并发流转的两种结局，各一条用例。
//
// 构造方式必须精确：若像早先那样直接往 `promotions[原单id]` 塞一条，
// memTickets 的 withPromotedTo 会让原单的 promoted_to_ticket_id 立刻有值，
// promoteTicket 在**建单之前**的便宜检查里就 return 409 ——
// 请求根本走不到 CreatePromotion 与补偿逻辑，用例就成了空跑
// （实测：把补偿分支整个禁用，它照样 PASS）。
//
// 真实竞态窗口是：两路都通过了前置检查（此时都没有记录），
// 各自建出一张新单，先写记录的那路成功，后写的那路撞 UNIQUE。
// 所以用 lockOnCreate 标记「下一张建成的新单占住 source 位」，
// 让冲突发生在 CreatePromotion 而不是前置检查。
//
// 两种结局的区别全在新单此刻走到哪一步（见 memTickets 的 lockOnCreate 注释）：
//
//   - 父单 executing、子单还没开始跑 → Discard 能干净撤掉 → 409「已撤销」；
//   - 父子单都在 executing → **谁都撤不掉** → 201 + warning。
//
// 第一条的档位选得刻意：**不能用 pending**。pending 档 Cancel 也能撤，
// 于是「把 Discard 换成 Cancel」的变异照样绿，用例就成了自述。
// 「父单 executing + 子单 pending」是真实执行链里可达的窄窗口
// （父单先置 executing，再逐条推子单），也是 Cancel 与 Discard 判定**相反**
// 的唯一档位：Cancel 只看父单状态（executing 必拒），Discard 只看子单有没有跑过。
// 第二条则把 Discard 的能力边界钉死：它不是万能的，已跑起来的单只能靠人核实。
func TestPromote_ConcurrentConflictDiscardsDuplicate(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	// 父单已被审批链路推到 executing，但还没有子单真正开跑。
	f.tickets.lockOnCreate = id
	f.tickets.lockStatus = model.TicketExecuting
	f.tickets.lockItemStatus = model.TicketPending

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 409 {
		t.Fatalf("code = %d body = %v, want 409", code, body)
	}
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "流转") {
		t.Errorf("error = %q, want it to describe the conflict", msg)
	}
	// 文案必须说清「已撤销」——这是本档唯一可接受的结局
	if !strings.Contains(msg, "已撤销") {
		t.Errorf("error = %q, want it to state the duplicate was discarded", msg)
	}

	f.tickets.mu.Lock()
	defer f.tickets.mu.Unlock()
	var leftovers []*model.ChangeTicket
	for _, tk := range f.tickets.items {
		if tk.ID != id && tk.PromotedFromTicketID != nil {
			leftovers = append(leftovers, tk)
		}
	}
	if len(leftovers) != 1 {
		t.Fatalf("want exactly one duplicate ticket, got %d", len(leftovers))
	}
	if st := leftovers[0].Status; st != model.TicketCanceled {
		t.Fatalf("duplicate ticket %d status = %s, want canceled", leftovers[0].ID, st)
	}
}

// 新单的语句已经在目标库上跑起来了：Cancel **和** Discard 都撤不掉，
// 必须如实回 201，且 warning 里不许出现「已撤销」。
//
// 这条与上一条互补：上一条证明 Discard 比 Cancel 能多做一点
// （父单 executing 也能撤），这一条证明它的边界在哪（子单跑过就不能撤）。
// 两条都必须有——只留一条，另一种结局就没有证据。
func TestPromote_ConcurrentConflictRunningTicketKeepsWarning(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	f.tickets.lockOnCreate = id
	f.tickets.lockStatus = model.TicketExecuting
	f.tickets.lockItemStatus = model.TicketExecuting

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 201 {
		t.Fatalf("code = %d body = %v, want 201 (the duplicate exists and may be running)", code, body)
	}
	if rec, _ := body["promotion_recorded"].(bool); rec {
		t.Errorf("promotion_recorded = %v, want false", body["promotion_recorded"])
	}
	warn, _ := body["warning"].(string)
	if warn == "" {
		t.Fatal("warning must be present when the duplicate could not be discarded")
	}
	if strings.Contains(warn, "已撤销") {
		t.Errorf("warning = %q, must NOT claim the ticket was discarded", warn)
	}
	if !strings.Contains(warn, "#") {
		t.Errorf("warning = %q, must name the duplicate ticket so it can be found", warn)
	}

	// 那张单必须还在（不能假装撤掉了），状态保持 executing
	f.tickets.mu.Lock()
	defer f.tickets.mu.Unlock()
	for _, tk := range f.tickets.items {
		if tk.ID != id && tk.PromotedFromTicketID != nil {
			if tk.Status != model.TicketExecuting {
				t.Fatalf("duplicate %d status = %s, want executing (still running)", tk.ID, tk.Status)
			}
			return
		}
	}
	t.Fatal("duplicate ticket disappeared; it cannot be discarded while executing")
}

// 业务性拒绝一律 409（前端对 403 会清会话跳登录）；工单不存在是 404。
func TestPromote_Rejects(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		prepare func(t *testing.T, f *changeFixture, token string, id int64)
		wantSub string
	}{
		{
			name: "not executed",
			body: `{"target_datasource_id":3}`,
			// 不执行，停在 pending
			wantSub: "执行成功",
		},
		{
			name: "rolled back",
			body: `{"target_datasource_id":3}`,
			prepare: func(t *testing.T, f *changeFixture, token string, id int64) {
				execTicket(t, f, token, id)
				code, b := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
				if code != 200 {
					t.Fatalf("rollback: %d %v", code, b)
				}
			},
			wantSub: "回滚",
		},
		{
			// 目标数据源被删掉（或 id 打错）时必须给出明确拒绝。
			// 这条路径的 err 若被 `_` 忽略，dstDS 会是 nil，下一行取 dstDS.Type
			// 就 panic —— 而线上真有人删了数据源、工单还指向它时就会发生。
			name: "target missing",
			body: `{"target_datasource_id":9999}`,
			prepare: func(t *testing.T, f *changeFixture, token string, id int64) {
				execTicket(t, f, token, id)
			},
			wantSub: "目标数据源不存在",
		},
		{
			name: "type mismatch",
			body: `{"target_datasource_id":5}`,
			prepare: func(t *testing.T, f *changeFixture, token string, id int64) {
				execTicket(t, f, token, id)
			},
			wantSub: "类型",
		},
		{
			name: "target is self",
			body: `{"target_datasource_id":1}`,
			prepare: func(t *testing.T, f *changeFixture, token string, id int64) {
				execTicket(t, f, token, id)
			},
			wantSub: "同一个",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := promoteFixture(t, string(model.RoleDBA))
			token, _ := loginChange(t, f)
			id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1")
			if c.prepare != nil {
				c.prepare(t, f, token, id)
			}
			code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id), c.body)
			if code != 409 {
				t.Fatalf("code = %d body = %v, want 409", code, body)
			}
			if msg, _ := body["error"].(string); !strings.Contains(msg, c.wantSub) {
				t.Errorf("error = %q, want it to contain %q", msg, c.wantSub)
			}
		})
	}
}

// 已经流转过的工单不能再流转：否则同一份变更会被重复上生产。
func TestPromote_RejectsSecondTime(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	path := fmt.Sprintf("/api/v1/change-tickets/%d/promote", id)
	if code, body := f.do(t, token, "POST", path, `{"target_datasource_id":3}`); code != 201 {
		t.Fatalf("first promote: %d %v", code, body)
	}
	code, body := f.do(t, token, "POST", path, `{"target_datasource_id":3}`)
	if code != 409 {
		t.Fatalf("second promote: code = %d body = %v, want 409", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "已经流转") {
		t.Errorf("error = %q, want it to mention 已经流转", msg)
	}
}

// 别人的工单：非 DBA 且不是自己的，一律 404「工单不存在」，
// 与 Get 同口径——不泄露「这张单存在但不是你的」。
// 别人的工单：非 DBA 且不是自己的，一律 404「工单不存在」，
// 与 Get 同口径——不泄露「这张单存在但不是你的」。
//
// 注意审批是 DBA 专属，所以这里不能指望开发者自己把单子执行成功：
// 先用 DBA 身份造出 executed 单并改掉 user_id，再用开发者身份去流转。
func TestPromote_NotOwnerIs404(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDeveloper))
	devToken, uid := loginChange(t, f)

	// 直接改替身：状态推到 executed，user_id 指向「别人」。
	// 不走 HTTP 审批（开发者无权审批），这里要测的只是流转的归属判定。
	// seed 走 HTTP 建单，内部会自己加锁——必须先建完再进临界区，
	// 否则 memTickets 的互斥量不可重入，测试会直接死锁挂住。
	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1")
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketExecuted
	f.tickets.items[id].UserID = uid + 1
	f.tickets.mu.Unlock()

	code, body := f.do(t, devToken, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 404 {
		t.Fatalf("code = %d body = %v, want 404", code, body)
	}
}

// DBA 可以流转别人的单：审批人要能把别人在测试环境验证过的变更推到生产。
func TestPromote_DBA_CanPromoteOthersTicket(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, uid := loginChange(t, f)
	id := seedExecuted(t, f, token)

	f.tickets.mu.Lock()
	f.tickets.items[id].UserID = uid + 1
	f.tickets.mu.Unlock()

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 201 {
		t.Fatalf("dba promote others: code = %d body = %v, want 201", code, body)
	}
}

// 流转只按**数据源类型**判，不要求「同一个应用」或「打了环境标签」。
//
// 这条用例钉的是取消实例组之后的语义：crm-test 与源库 shop-qa 属于不同应用、
// 且没有任何环境标签，只要类型都是 MySQL 就必须能流转。
// 谁若把「同组」「同应用」「必须有环境」重新加回校验，这条会立刻红。
func TestPromote_AnySameTypeDatasource(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	// 4 = crm-test：MySQL，无环境标签，与源数据源不属于同一个应用。
	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":4}`)
	if code != 201 {
		t.Fatalf("promote cross-app same-type: code = %d body = %v, want 201", code, body)
	}
}

// 目标库名缺省时继承原单：测试与生产的库名通常一致，预填能省一次输入。
func TestPromote_InheritsDatabase(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 201 {
		t.Fatalf("promote: %d %v", code, body)
	}
	nt, err := f.tickets.Get(context.Background(), int64(body["id"].(float64)))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if nt.Database != "shop" {
		t.Fatalf("database = %q, want inherited shop", nt.Database)
	}
}

// 显式给的目标库名要生效（允许改成另一个库）。
func TestPromote_UsesTargetDatabase(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop_prod"}`)
	if code != 201 {
		t.Fatalf("promote: %d %v", code, body)
	}
	nt, err := f.tickets.Get(context.Background(), int64(body["id"].(float64)))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if nt.Database != "shop_prod" {
		t.Fatalf("database = %q, want shop_prod", nt.Database)
	}
}

// 不存在的工单：404，不是 409。
func TestPromote_MissingTicketIs404(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	code, body := f.do(t, token, "POST", "/api/v1/change-tickets/9999/promote",
		`{"target_datasource_id":3}`)
	if code != 404 {
		t.Fatalf("code = %d body = %v, want 404", code, body)
	}
}

// memTickets 的 UNIQUE 语义校验：替身放松这条，重复流转的测试会假绿。
func TestMemTickets_PromotionUnique(t *testing.T) {
	m := newMemTickets()
	if err := m.CreatePromotion(context.Background(), &model.ChangeTicketPromotion{
		SourceTicketID: 1, TargetTicketID: 2,
	}); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := m.CreatePromotion(context.Background(), &model.ChangeTicketPromotion{
		SourceTicketID: 1, TargetTicketID: 3,
	}); !errors.Is(err, store.ErrTicketPromoted) {
		t.Fatalf("second: err = %v, want ErrTicketPromoted", err)
	}
}

// promoteDescription 要保留原说明并追加来源行。
func TestPromoteDescription(t *testing.T) {
	src := &model.ChangeTicket{ID: 7, Database: "shop", Description: "修一下订单状态"}
	srcDS := &model.Datasource{Name: "shop-qa", EnvName: "测试"}
	got := promoteDescription(src, srcDS, Actor{Username: "alice"})

	if !strings.HasPrefix(got, "修一下订单状态") {
		t.Errorf("should keep original description at the front: %q", got)
	}
	for _, want := range []string{"#7", "测试", "shop-qa", "shop", "alice"} {
		if !strings.Contains(got, want) {
			t.Errorf("description missing %q: %q", want, got)
		}
	}
}

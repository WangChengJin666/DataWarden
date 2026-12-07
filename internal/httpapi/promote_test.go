package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/store"
)

// promoteFixture 在 changeFixture 之上准备五个数据源，覆盖流转的各条判定。
//
// 1 = shop-qa（MySQL，环境「测试」）、3 = shop-prod（MySQL，环境「生产」）：
// 同类型、不同环境，正常流转用这两个。
// 2 = Redis：类型不同，用来钉类型校验。
// 4 = crm-test（MySQL，**没有环境标签**、也不同应用）：跨应用/无环境流转必须放行，
// 这是取消实例组之后的核心行为，见 TestPromote_AnySameTypeDatasource。
// 5 = shop-pg（PostgreSQL）：同名不同源的干扰项，防止「按名字配对」复活。
//
// 实例组（ds_group / datasource.group_id）已经删除（迁移 0026），
// 夹具里不再有任何组字段——需要「配对」语义时才应该想起这件事。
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

// 查流转记录失败时必须中止，不能继续建单。
//
// 这条守的是 promote.go 里的第二道「是否已流转」判据。早先写成
// `if p, perr := ...; perr == nil && p != nil`：perr 非空时整个条件为假，
// 于是**跳过检查继续建单**——一张已经流转过的源单被再建一张新单。
// 最终防线（source_ticket_id 的 UNIQUE）会撞车，但撞车后的补偿
// （Discard）本身也可能失败，那时就真的留下两张生产单了。
//
// 判据是「没有建出任何东西」：不只看返回码，还要看替身里的单数与流转记录。
func TestPromote_AbortsWhenPromotionLookupFails(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	f.tickets.mu.Lock()
	before := len(f.tickets.items)
	f.tickets.promotionLookupErr = errors.New("connection reset by peer")
	f.tickets.mu.Unlock()

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if code != 500 {
		t.Fatalf("code = %d body = %v, want 500（查询失败不是业务拒绝）", code, body)
	}

	f.tickets.mu.Lock()
	after := len(f.tickets.items)
	_, hasRecord := f.tickets.promotions[id]
	srcPromoted := f.tickets.items[id].PromotedToTicketID
	f.tickets.mu.Unlock()

	if after != before {
		t.Errorf("建出了 %d 张新单，want 0（查询流转记录失败时不能建单）", after-before)
	}
	if hasRecord {
		t.Error("不该留下流转记录")
	}
	if srcPromoted != nil {
		t.Errorf("源单被标记为已流转到 %v，want nil", *srcPromoted)
	}
}

// 被拒的流转尝试必须留痕。
//
// 不记的话审计里只有成功流转——有人反复把一张 partial_failed 的单
// 往生产推（最该被看见的行为），事后查不到任何痕迹。
//
// 动作名是 change.promote_denied，**不是** change.promote：后者意味着
// 「确实建了一张新单」，混进来会让「按动作统计流转次数」失真。
func TestPromote_DeniedIsAudited(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	// 造一张 partial_failed 的单，它是最典型的「不该往生产推」形态。
	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1", "UPDATE users SET age = 1 WHERE id = 2")
	f.tickets.mu.Lock()
	f.tickets.items[id].Items[0].Status = model.TicketExecuted
	f.tickets.items[id].Items[1].Status = model.TicketFailed
	f.tickets.items[id].Status = model.TicketPartialFailed
	f.tickets.mu.Unlock()

	code, _ := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 409 {
		t.Fatalf("code = %d, want 409", code)
	}

	denied := audit.byAction("change.promote_denied")
	if len(denied) != 1 {
		t.Fatalf("被拒应有 1 条 change.promote_denied，得到 %d", len(denied))
	}
	d := denied[0]
	if d.ObjectID != id {
		t.Errorf("object 应挂源单 %d，得到 %d", id, d.ObjectID)
	}
	// 理由要能看懂：不是空串、也不是「internal error」
	reason, _ := d.Detail["reason"].(string)
	if reason == "" || reason == "internal error" {
		t.Errorf("reason = %q，want 一句人话", reason)
	}
	if !strings.Contains(reason, "未成功") {
		t.Errorf("reason = %q，应说明有语句未成功", reason)
	}
	// 关键：不能记成 change.promote（那会让「流转次数」把被拒的也算进去）
	if got := len(audit.byAction("change.promote")); got != 0 {
		t.Errorf("被拒不该产生 change.promote 记录，得到 %d 条", got)
	}
}

// 写流转记录失败（非撞车）时，**审计**里也要有 warning。
//
// 注意判的是审计而不是 HTTP 响应：响应侧 `if !res.Recorded` 本来就会兜一句
// warning，所以看 body 是测不出这个缺口的。缺口在审计侧——没有 warning 时
// detail 只剩 promotion_recorded=false，摘要走主模板渲染成
// 「源单 #12 → 新单 #24」，读起来是流转成功了。
func TestPromote_RecordFailureWarnsInAudit(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	audit := &memAuditRecorder{}
	installAudit(t, audit)
	id := seedExecuted(t, f, token)

	f.tickets.mu.Lock()
	f.tickets.createPromotionErr = errors.New("platform db: connection reset by peer")
	f.tickets.mu.Unlock()

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	// 建单成功就不能报错：回 500 会让人再点一次 → 第二张生产单。
	if code != 201 {
		t.Fatalf("code = %d body = %v, want 201（降级不是失败）", code, body)
	}
	if dup, _ := body["duplicate"].(bool); dup {
		t.Error("非撞车的写失败不该标成 duplicate")
	}

	promoted := audit.byAction("change.promote")
	if len(promoted) != 1 {
		t.Fatalf("应 1 条 change.promote 审计，得到 %d", len(promoted))
	}
	d := promoted[0].Detail
	if rec, _ := d["promotion_recorded"].(bool); rec {
		t.Error("写记录失败了，promotion_recorded 不该是 true")
	}
	w, _ := d["warning"].(string)
	if w == "" {
		t.Fatal("审计里必须有 warning：否则摘要渲染成「源单 X → 新单 Y」，读起来是流转成功了")
	}
	if !strings.Contains(w, "没有写入") {
		t.Errorf("warning = %q，应说明流转记录没写进去", w)
	}
}

// 被拒审计里的目标库名：请求没带库名时不写这个键，而不是写空串。
//
// 空串会被 detailRows 整行跳过，「目标库名」这一行直接消失，事后不知道
// 想推到哪个库；不写这个键，读的人看到的是「没指定」。
func TestPromote_DeniedAuditOmitsEmptyDatabase(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1", "UPDATE users SET age = 1 WHERE id = 2")
	f.tickets.mu.Lock()
	f.tickets.items[id].Items[0].Status = model.TicketExecuted
	f.tickets.items[id].Items[1].Status = model.TicketFailed
	f.tickets.items[id].Status = model.TicketPartialFailed
	f.tickets.mu.Unlock()

	// 故意不带 target_database
	code, _ := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 409 {
		t.Fatalf("code = %d, want 409", code)
	}
	denied := audit.byAction("change.promote_denied")
	if len(denied) != 1 {
		t.Fatalf("应 1 条 change.promote_denied，得到 %d", len(denied))
	}
	if v, ok := denied[0].Detail["target_database"]; ok {
		t.Errorf("没带库名时不该写 target_database（会渲染成空行），得到 %v", v)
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
	// 两个 set 标志都必须显式置真：零值就是 pending，不置真等于"没指定"。
	f.tickets.lockStatus, f.tickets.lockStatusSet = model.TicketExecuting, true
	f.tickets.lockItemStatus, f.tickets.lockItemStatusSet = model.TicketPending, true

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
	f.tickets.lockStatus, f.tickets.lockStatusSet = model.TicketExecuting, true
	f.tickets.lockItemStatus, f.tickets.lockItemStatusSet = model.TicketExecuting, true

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
			if dup, _ := body["id"].(float64); int64(dup) != tk.ID {
				t.Fatalf("warning names ticket %v but the leftover duplicate is %d", body["id"], tk.ID)
			}
			// 这里**不能**断言「promotions[id] 不存在」或「它不指向 tk.ID」：
			// 夹具的 lockOnCreate 就是靠「写一条指向新建单的占位记录」来模拟
			// 『另一路已经流转过、UNIQUE 从此拒第二次写』的，记录必然存在且
			// 必然指向这张单。那种断言在任何实现下都失败，不具区分力。
			//
			// 本用例真正守住的是：撤不掉时如实回 201 + warning（上面断言），
			// 且那张单仍留在 executing 没被假装撤掉（这里是最后一道）。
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

// 404 与 409 的分流必须由 inputError.notFound 决定，**不能靠比较错误文案**。
//
// 早先 writePromoteError 写的是 `if ie.Error() == msgTicketNotFound`：文案是
// 给人看的，改一次标点或补一句上下文，所有 404 就会静默变成 409，
// 而前端只按状态码分流——没有任何测试会红。这条用例直接构造一个
// 「文案恰好等于 msgTicketNotFound 但没有 notFound 标记」的错误，
// 确认它仍按业务拒绝（409）处理。
func TestWritePromoteError_SameTextButNotNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"有 notFound 标记 → 404",
			&inputError{msg: msgTicketNotFound, notFound: true}, 404},
		{"文案相同但没标记 → 409（不能被文案带偏）",
			&inputError{msg: msgTicketNotFound}, 409},
		{"普通业务拒绝 → 409",
			&inputError{msg: "目标数据源与原单类型不同"}, 409},
		{"工单不存在（store 侧）→ 404",
			store.ErrTicketNotFound, 404},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			writePromoteError(ctx, c.err)
			if w.Code != c.want {
				t.Fatalf("code = %d, want %d (body=%s)", w.Code, c.want, w.Body.String())
			}
		})
	}
}

// 部署故障（ErrAuthzNotConfigured）恰逢请求 ctx 已取消时，仍是 503。
//
// 场景是真实的：开发者点流转，授权判定器没装配（部署缺陷），用户等不及先关了页面。
//
// 守的是「AuthzNotConfigured 必须排在 promoteAbortKind 之前」：
//   - 把 503 分支挪到中断判定之后（或让中断判定覆盖它）→ 503 变 200 空响应，
//     部署故障在事后检索里变成「用户点了取消」（用例红，实测）；
//   - 反过来把**业务拒绝**（inputError）也提到中断判定之前 → 「ctx 已结束 ⇒ 中断」
//     这个口径就从两处使用点一起被改掉，见 promoteAbortKind 注释里的「已知代价」。
//
// ⚠ 它复现不了 HTTP/2 关页面：httptest 的请求 ctx 包装成 cancelCtx 之后
// ctx.Err() 仍是 nil（实测）。所以「ctx 已结束」这一层在审计侧由
// TestPromoteAbortKind_SeparatesTimeoutFromCancel 钉住，本用例只钉**顺序**。
func TestPromoteAuthzNotConfigured_WinsOverCancelledCtx(t *testing.T) {
	// developer 会走 createTicket 的 Enforcer 分支；工单用户与 actor 同为 alice，
	// 才过得了「不是自己的单一律说不存在」那道判定。
	f := promoteFixture(t, string(model.RoleDeveloper))
	token, _ := loginChange(t, f)
	// 夹具账号恒为 developer，审批接口要求 DBA：直接在替身里把单子置成已执行。
	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1")
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketExecuted
	for k := range f.tickets.items[id].Items {
		f.tickets.items[id].Items[k].Status = model.TicketExecuted
	}
	f.tickets.mu.Unlock()
	f.handler.Enforcer = nil

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := f.doWithCtx(t, ctx, token, "POST",
		fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)

	// 断言**精确状态码与文案**，不是「不是 200」：把 503 改成 500 也会被后者放过。
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d body = %q，want 503（部署故障不能被 ctx 吞成取消）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "authz not configured") {
		t.Errorf("body = %q，want 含 authz not configured", w.Body.String())
	}
}

// 审计侧：部署故障恰逢「请求 ctx 已结束」时，必须仍落一条 denied 审计。
//
// 与 TestPromoteAuthzNotConfigured_WinsOverCancelledCtx 是一对：那条打响应状态码，
// 这条打审计。两处使用点**各自**有一份中断判定入口，只在那条上加顺序保护
// 会出现「503 写回去了、审计里却只剩一行 promote cancelled」——审计是事后
// 唯一能按 reason 检索的入口，丢掉的正是「有人在这个窗口试过、且授权判定器没装」。
//
// 这条用例钉的就是 auditPromoteDenied 里那个 errors.Is(cause, ErrAuthzNotConfigured)
// 分支：删掉它，本条红（实测）。
func TestPromoteAuthzNotConfigured_AuditedWhenCtxCancelled(t *testing.T) {
	// developer 角色才会走 createTicket 的 Enforcer 分支（管理员免授权）。
	f := promoteFixture(t, string(model.RoleDeveloper))
	token, _ := loginChange(t, f)
	id := seed(f, t, "UPDATE users SET name = 'x' WHERE id = 1")
	// 夹具账号恒为 developer，审批接口要求 DBA：直接在替身里把单子置成已执行。
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketExecuted
	for k := range f.tickets.items[id].Items {
		f.tickets.items[id].Items[k].Status = model.TicketExecuted
	}
	f.tickets.mu.Unlock()
	f.handler.Enforcer = nil
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	// 制造「请求 ctx 已结束」：httptest 的请求被包装成 cancelCtx 之后
	// ctx.Err() 仍是 nil，只能显式换一个已取消的 ctx（HTTP/2 关页面在
	// 服务端也是同一个已结束的 ctx，区别只在那时 Done() 也关了）。
	reqCtx, cancel := context.WithCancel(context.Background())
	cancel()
	w := f.doWithCtx(t, reqCtx, token, "POST",
		fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d body = %q，want 503", w.Code, w.Body.String())
	}
	evs := audit.byAction("change.promote_denied")
	if len(evs) != 1 {
		t.Fatalf("denied 审计 %d 条，want 1（部署故障必须留痕，不能被 ctx 吞掉）", len(evs))
	}
	if got := fmt.Sprint(evs[0].Detail["reason"]); got != "authorization service not configured" {
		t.Errorf("audit reason = %q，want authorization service not configured", got)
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

// 空环境名是**可达**状态（新建数据源允许不选环境，EnvName 是
// COALESCE(e.name, 空串) 的结果）。原样拼进说明会得到「从「」流转而来」，
// 审批人在生产单上看到这句话会以为平台坏了，甚至以为「来源不明不用当回事」。
func TestPromoteDescription_EmptyEnv(t *testing.T) {
	src := &model.ChangeTicket{ID: 7, Database: "shop", Description: "修一下订单状态"}
	srcDS := &model.Datasource{Name: "crm-test"} // 没有环境标签
	got := promoteDescription(src, srcDS, Actor{Username: "alice"})

	if strings.Contains(got, "「」") {
		t.Errorf("empty env name must not render as 「」: %q", got)
	}
	if !strings.Contains(got, "未设置环境") {
		t.Errorf("description should say 未设置环境 instead of blank: %q", got)
	}
	if !strings.HasPrefix(got, "修一下订单状态") {
		t.Errorf("should still keep the original description: %q", got)
	}
}

// 流转单的来源行在两个地方出现：审批人看的新单说明、群里的通知正文。
// 两处都必须把空环境名换成「未设置环境」——前端 useTickets 的
// message.success 已经回落成「未知」，后端不能保留空串或拼出「」。
func TestChangeTicketSubmitLines_EmptyEnv(t *testing.T) {
	lines := changeTicketSubmitLines(&BuildTicketResult{
		TicketID: 13, DatasourceName: "shop-prod", Database: "shop", StatementCount: 1,
		PromotedFrom: &PromotedFrom{TicketID: 12, ToEnvName: "生产"},
	})
	var src string
	for _, l := range lines {
		if strings.Contains(l, "来源") {
			src = l
		}
	}
	if src == "" {
		t.Fatalf("missing source line: %v", lines)
	}
	if strings.Contains(src, "「」") {
		t.Errorf("empty env must not render as 「」: %q", src)
	}
	if !strings.Contains(src, "未设置环境") {
		t.Errorf("source line should say 未设置环境: %q", src)
	}
}

// Suspect 必须额外多出一条独立的重复单告警行。
//
// 这是并发流转撞车的**最坏**结局：另一路已经成功流转过，本次建出来的单
// 又撤不掉（子单已 executing）。若不告警，群里这条消息与正常流转单逐字相同，
// DBA 顺手一通过就是在生产库上把同一段变更又放行一次。
//
// 告警是**独立一条**而不是拼在来源行里：拼进去的话，频道按换行折卡片时
// 它会被折进「来源：」那段的视觉从属位置，看着像来源的补充说明。
func TestChangeTicketSubmitLines_SuspectWarns(t *testing.T) {
	ok := changeTicketSubmitLines(&BuildTicketResult{
		TicketID: 13, DatasourceName: "shop-prod", Database: "shop", StatementCount: 1,
		PromotedFrom: &PromotedFrom{TicketID: 12, EnvName: "测试", ToEnvName: "生产"},
	})
	for _, l := range ok {
		if strings.Contains(l, "重复单") {
			t.Fatalf("normal promotion must not be flagged as duplicate: %v", ok)
		}
	}

	suspect := changeTicketSubmitLines(&BuildTicketResult{
		TicketID: 13, DatasourceName: "shop-prod", Database: "shop", StatementCount: 1,
		PromotedFrom: &PromotedFrom{TicketID: 12, EnvName: "测试", ToEnvName: "生产", Suspect: true},
	})
	var src, warn string
	for _, l := range suspect {
		switch {
		// 来源行以「来源：」开头，否则前端改过的措辞会把两条都归到同一支
		case strings.HasPrefix(l, "来源："):
			src = l
		case strings.Contains(l, "重复单"):
			warn = l
		}
	}
	if src == "" {
		t.Fatalf("suspect ticket must still carry the source line: %v", suspect)
	}
	if strings.Contains(src, "重复单") {
		t.Errorf("warning must be a separate line, not appended to the source line: %q", src)
	}
	if warn == "" {
		t.Fatalf("suspect ticket must carry a separate duplicate warning line: %v", suspect)
	}
	if !strings.Contains(warn, "#12") {
		t.Errorf("warning must name the source ticket: %q", warn)
	}
}

// 并发补偿没撤掉时，走 HTTP 这一层必须让**通知正文**带上重复单告警，
// 而不只是把 warning 塞进 201 响应。
//
// 只测 promoteTicket 的返回值抓不到这个：warning 回给了发起人（可能已关页面），
// 而群里的 change.submit 才是真正被人看到、被人据以点「通过」的东西。
// 早先这条路径整个通知面没有任何测试，改坏了不会红。
func TestPromote_ConcurrentConflictWarnsInNotification(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")

	f.tickets.lockOnCreate = id
	f.tickets.lockStatus, f.tickets.lockStatusSet = model.TicketExecuting, true
	f.tickets.lockItemStatus, f.tickets.lockItemStatusSet = model.TicketExecuting, true

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3}`)
	if code != 201 {
		t.Fatalf("code = %d body = %v, want 201", code, body)
	}

	ev := cap.findEvent("change.submit")
	if ev == nil {
		t.Fatalf("must still notify about the leftover ticket: %v", cap.events())
	}
	joined := strings.Join(ev.Lines, "\n")
	if !strings.Contains(joined, "重复单") {
		t.Errorf("notification must warn that this is a duplicate: %q", joined)
	}
	if !strings.Contains(joined, fmt.Sprintf("#%d", id)) {
		t.Errorf("notification must name the source ticket #%d: %q", id, joined)
	}
}

// 正常流转的通知里绝不能出现重复单告警：否则 DBA 会对每一张流转单都起疑。
func TestPromote_HappyPathNotificationHasNoWarning(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if code != 201 {
		t.Fatalf("promote: code = %d body = %v", code, body)
	}
	ev := cap.findEvent("change.submit")
	if ev == nil {
		t.Fatalf("no change.submit: %v", cap.events())
	}
	joined := strings.Join(ev.Lines, "\n")
	if strings.Contains(joined, "重复单") {
		t.Errorf("normal promotion must not warn: %q", joined)
	}
}

// 数据源**读不出来**不能报成「不存在」。
//
// 两者的处置方向完全相反：不存在 → 去重建/换一个；读不出来 → 等平台库恢复
// 再重试。混淆之后，一次连接抖动会让用户以为数据源被删了，而 409 文案还
// 附带「请选择另一个环境的数据源」这种不可能成立的指引（第 12 轮复核 High）。
//
// 判据是 store.ErrDatasourceNotFound 哨兵：只有它回 409「不存在」，
// 其余一律 5xx。这条用例同时钉住两个数据源的读取（源与目标）。
func TestPromote_DatasourceReadFailureIsNotNotFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  int64 // 注入故障的数据源 id
	}{
		{"目标数据源读失败", 3},
		{"源数据源读失败", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := promoteFixture(t, string(model.RoleDBA))
			token, _ := loginChange(t, f)
			audit := &memAuditRecorder{}
			installAudit(t, audit)

			id := seedExecuted(t, f, token)
			f.datasrc.getErr = map[int64]error{
				tc.bad: errors.New("connection reset by peer (host=10.1.2.3)"),
			}

			code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
				`{"target_datasource_id":3,"target_database":"shop"}`)
			if code != 500 {
				t.Fatalf("code = %d body = %v, want 500（读失败不是不存在）", code, body)
			}
			// 对外文案是固定的 `internal error`：底层错误里可能带连接串、
			// 主机名，不能回给浏览器（writePromoteError 的既有约定）。
			// 这一条只要求「别说成不存在」——说成不存在就会把人引去重建数据源。
			msg, _ := body["error"].(string)
			if strings.Contains(msg, "不存在") {
				t.Fatalf("error = %q，不能把读失败说成不存在——用户会去重建数据源", msg)
			}
			if msg != "internal error" {
				t.Errorf("error = %q，want internal error（不泄露底层错误）", msg)
			}
			// 不能建出单子
			if n := len(f.tickets.items); n != 1 {
				t.Errorf("工单数 = %d，读失败时不该建单", n)
			}
			// 被拒审计的 reason 必须是「internal error」，不能把底层错误
			// （含主机名）原样写进审计。
			denied := audit.byAction("change.promote_denied")
			if len(denied) != 1 {
				t.Fatalf("应 1 条 change.promote_denied，得到 %d", len(denied))
			}
			if r, _ := denied[0].Detail["reason"].(string); r != "internal error" {
				t.Errorf("reason = %q，内部故障应记 internal error（不泄露主机名）", r)
			}
		})
	}
}

// 「真的不存在」仍然要回 409 那句人话，不能被上面的改动带成 5xx。
// 没有这条，把 errors.Is 判反（或干脆全删）会让所有不存在都变成 500。
func TestPromote_MissingDatasourceStillSaysNotFound(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":999,"target_database":"shop"}`)
	// **状态码要精确**，不能只判「不是 500」：那条路会把 `%w` 写成 `%v` 的
	// 断链漏过去——一旦不通，哨兵失效、真不存在被当成内部故障回 500，
	// 用户就收不到「请换一个数据源」的指引了（第 14 轮复核 M2 实测：
	// 改成 `%v` 后本条仍绿）。
	if code != 409 {
		t.Fatalf("code = %d body = %v, want 409", code, body)
	}
	if msg, _ := body["error"].(string); msg != "目标数据源不存在" {
		t.Errorf("error = %q，want 目标数据源不存在", msg)
	}
}

// 源数据源不存在也要回「源数据源不存在」这句——只测目标一侧的话，
// 有人把源分支的文案或判定写反不会有任何测试报警（第 13 轮复核指出的盲区）。
func TestPromote_SourceMissingSaysSourceNotFound(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	id := seedExecuted(t, f, token)
	// 把源数据源从替身里摘掉（只留目标）
	f.datasrc.items = []model.Datasource{
		{ID: 3, Name: "shop-prod", Type: model.TypeMySQL},
	}

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if code != 409 {
		t.Fatalf("code = %d body = %v, want 409", code, body)
	}
	if msg, _ := body["error"].(string); msg != "源数据源不存在" {
		t.Errorf("error = %q，want 源数据源不存在", msg)
	}
}

// 请求超时不是「被拒」，也不该留一条 denied 审计。
//
// 语义差别决定了用户下一步做什么：被拒 → 改参数或换目标；超时 → 刷新看看
// 单子是不是已经建出来了。记成「被拒」还会让事后按 reason 检索捞出一堆
// 假故障。第 12 轮复核实测：早先 DeadlineExceeded 照样落一条
// reason=internal error，与代码注释所说相反。
// 超时与取消必须是**两种**分类，不能合并成「中断」一种（第 15 轮复核 M2）。
//
// 这条用例存在的理由很具体：整条流转链路上的用例只能观测到「状态码」与
// 「有没有 denied 审计」，而这两件事对「超时走独立分支」和「超时并进取消
// 分支」**完全一样**。实测（第 15 轮）把 auditPromoteDenied 改成
// `if errors.Is(cause, Canceled) || errors.Is(cause, DeadlineExceeded)`，
// TestPromote_TimeoutIsNotDenied 与整个 httpapi 包全绿。
//
// 影响是运维面的：合并之后日志里只有 "promote cancelled"，
// `grep "promote timed out"` 再也捞不到超时尝试，「是平台慢还是有人点了
// 取消」就无从区分——正是第 12 轮 High 2 要补救的场景。
//
// 断言分类本身，才不依赖日志字符串去猜。
func TestPromoteAbortKind_SeparatesTimeoutFromCancel(t *testing.T) {
	// h2Cause 模拟 net/http 在 HTTP/2 下给出的取消原因。
	//
	// 关键是它**不是** context.Canceled：stdlib 里那个是独立的
	// errors.New("net/http: request canceled")，没有实现 Is(context.Canceled)。
	// 实测 errors.Is 对它返回 false —— 所以光靠哨兵判定，HTTP/2 下用户
	// 关页面会落到 promoteAbortNone、记一条 reason=internal error 的假「被拒」
	// 审计（第 16 轮复核 M3）。现在靠第二层「ctx 已结束」认出来。
	h2Cause := errors.New("net/http: request canceled")

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deadlineCtx, cancel2 := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel2()
	time.Sleep(time.Millisecond) // 让 deadline 真的过掉

	cases := []struct {
		name  string
		ctx   context.Context
		cause error
		want  promoteAbortKindValue
	}{
		{"客户端取消", nil, context.Canceled, promoteAbortCancelled},
		{"请求超时", nil, context.DeadlineExceeded, promoteAbortTimedOut},
		// 包装过的也要认：查询会把父 ctx 的取消原因再包一层。
		{"包装后的取消", nil, fmt.Errorf("lookup: %w", context.Canceled), promoteAbortCancelled},
		{"包装后的超时", nil, fmt.Errorf("lookup: %w", context.DeadlineExceeded), promoteAbortTimedOut},
		// 普通业务错误不能被误分类，否则「业务拒绝」会被静默吞掉、审计也不落。
		{"普通错误", nil, errors.New("目标数据源不存在"), promoteAbortNone},
		{"nil", nil, nil, promoteAbortNone},
		// HTTP/2 关页面：错误本身不是 Canceled 哨兵，靠 ctx 认。
		{"HTTP/2 关页面（错误不是 Canceled 哨兵）", cancelCtx, h2Cause, promoteAbortCancelled},
		// ctx 已超时同理。
		{"ctx 已超时但错误是普通错误", deadlineCtx, errors.New("dial tcp: i/o timeout"), promoteAbortTimedOut},
		// 反向：ctx 活着时必须靠哨兵判定，别把所有错误都吞成取消。
		{"ctx 正常时普通错误仍是拒绝", context.Background(), errors.New("boom"), promoteAbortNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := promoteAbortKind(c.ctx, c.cause); got != c.want {
				t.Fatalf("promoteAbortKind(ctx, %v) = %d, want %d", c.cause, got, c.want)
			}
		})
	}
}

func TestPromote_TimeoutIsNotDenied(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	id := seedExecuted(t, f, token)
	f.tickets.mu.Lock()
	f.tickets.promotionLookupErr = context.DeadlineExceeded
	f.tickets.mu.Unlock()

	code, body := f.do(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	if code != 504 {
		t.Fatalf("code = %d body = %v, want 504（超时=结果未知）", code, body)
	}
	if n := len(audit.byAction("change.promote_denied")); n != 0 {
		t.Errorf("超时不该留 denied 审计，得到 %d 条", n)
	}
	// 也不能留下「建了单但没记关系」的半成品
	if n := len(f.tickets.items); n != 1 {
		t.Errorf("工单数 = %d，超时时不该建单", n)
	}
}

// 客户端取消（Canceled）同样不记 denied 审计——用户自己都没看见这次请求。
//
// 与上一条分开：Canceled 是「调用方主动放弃」，DeadlineExceeded 是
// 「等太久」，实现里刻意只跳过前者。两条用例各自钉住一个方向，
// 合成一条会让「把两者写成一回事」的回归无感通过。
func TestPromote_CancelledLeavesNoDeniedAudit(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	id := seedExecuted(t, f, token)
	f.tickets.mu.Lock()
	f.tickets.promotionLookupErr = context.Canceled
	f.tickets.mu.Unlock()

	w := f.doRaw(t, token, "POST", fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)
	// 要守的是「取消时不写响应体」，所以断言**必须是 body 为空**，
	// 不能只断言「不是 5xx」。
	//
	// 弱断言有多弱：c.Abort() 什么都不写，httptest 记下的 code 停在默认 200，
	// 「code >= 500 就报错」对它恒不成立——等于没测。而换个写法（比如取消时
	// 回 409「请求已取消」并带上 JSON body），旧断言照样绿，可客户端那头连接
	// 早就断了，这条 body 只会进服务端日志。
	if w.Code != http.StatusOK {
		t.Errorf("code = %d，want 200（c.Abort() 不写状态码，httptest 记录默认值）", w.Code)
	}
	if got := w.Body.String(); got != "" {
		t.Errorf("响应体 = %q，want 空——客户端已经断开，写 body 只会产生噪声日志", got)
	}
	// **必须断言工单数**：这条用例原来只查审计，于是「取消时误建一张单」
	// 完全不会被发现——而建一张没人知道的生产待审批单，比回什么状态码
	// 严重得多（第 13 轮复核 Medium：假绿）。
	if n := len(f.tickets.items); n != 1 {
		t.Errorf("工单数 = %d，取消时不该建单", n)
	}
	if n := len(audit.byAction("change.promote_denied")); n != 0 {
		t.Errorf("取消不该留 denied 审计，得到 %d 条", n)
	}
}

// 响应侧与审计侧必须对「这次失败算不算中断」给同一个答案。
//
// 这条钉的是「中断判定只有一处定义（promoteAbortKind）」这个**主张本身**。
// 上面的 TestPromote_CancelledLeavesNoDeniedAudit 拦不住它：那条的 ctx 是活的，
// 命中的是 `errors.Is(cause, context.Canceled)` 这条哨兵分支，此时响应侧
// 无论用共享函数还是自己写的 `errors.Is` 判断，动作都是「不写体」——两种实现
// 不可区分（第 18 轮复核对 writePromoteError 做变异实测：换回只认哨兵的第二份
// 实现后，TestPromote* 全部仍绿）。
//
// 真正能区分两者的是 **ctx 已结束 + 错误本身不是取消哨兵** 这个组合，也就是
// 第 17 轮 H1 的原场景（HTTP/2 关页面：错误是 "connection reset by peer"）：
//   - 共享一个函数：ctx.Err() 认出取消 → 响应 c.Abort()（200 空体）、审计不落；
//   - 响应侧自己写一份只认哨兵的判断：哨兵不命中 → 判「业务拒绝」→ 500
//     internal error，而审计侧仍按中断处理、一条不落。
//     「审计判中断、响应报 500」，正是这一轮要消掉的不一致。
//
// 因此断言必须同时看三件事：状态码是 200（不是 500）、body 为空、没有 denied 审计。
// 只断言其中一项都拦不住：只断言 denied=0 时两处实现在此场景下都是 0。
func TestPromote_ResponseAgreesWithAuditOnCancelledCtx(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDBA))
	token, _ := loginChange(t, f)
	audit := &memAuditRecorder{}
	installAudit(t, audit)

	id := seedExecuted(t, f, token)
	f.tickets.mu.Lock()
	before := len(f.tickets.items)
	// 关键：错误**不是** context.Canceled 哨兵，只能靠 ctx 认出来。
	// 用真实世界的那句话（HTTP/2 关页面时下游看到的形态）。
	f.tickets.promotionLookupErr = errors.New("connection reset by peer")
	f.tickets.mu.Unlock()

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel()
	w := f.doWithCtx(t, reqCtx, token, "POST",
		fmt.Sprintf("/api/v1/change-tickets/%d/promote", id),
		`{"target_datasource_id":3,"target_database":"shop"}`)

	// 1) 响应：必须与「取消」一致（c.Abort() → 200 空体）。
	//    若响应侧退化成自己写的一份判定，这里会是 500。
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body = %q，want 200（请求 ctx 已结束＝中断，不是业务拒绝）",
			w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "" {
		t.Errorf("响应体 = %q，want 空——客户端已经断开，写 body 只会产生噪声日志", got)
	}

	// 2) 审计：中断不落 denied。与响应侧同一口径。
	if n := len(audit.byAction("change.promote_denied")); n != 0 {
		t.Errorf("中断不该留 denied 审计，得到 %d 条——响应与审计口径不一致", n)
	}

	// 3) 副作用：中断时不能建单，也不能留下流转记录。
	f.tickets.mu.Lock()
	after := len(f.tickets.items)
	_, hasRecord := f.tickets.promotions[id]
	f.tickets.mu.Unlock()
	if after != before {
		t.Errorf("建出了 %d 张新单，want 0", after-before)
	}
	if hasRecord {
		t.Error("不该留下流转记录")
	}
}

// 建单入口的同一个缺陷：数据源**读不出来**不能报成「数据源不存在」。
//
// promote 有测试守着，建单入口（createTicket）没有——第 13 轮复核实测：
// 把 change_create.go 里那三行换成 `_ = store.ErrDatasourceNotFound`，
// 整个 httpapi 包照样全绿。也就是说上轮修的「同一句话同一后果」只修了
// 一半、且修的那一半也没被测试看见。
//
// 用户可见的差别是一样的：平台库瞬断 → 提交工单时被告知「数据源不存在」，
// 于是去核对/重建数据源，而真相是数据库连不上。
func TestCreate_DatasourceReadFailureIsNotMissing(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDeveloper))
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.datasrc.getErr = map[int64]error{
		1: errors.New("connection reset by peer (host=10.1.2.3)"),
	}

	body := `{"datasource_id":1,"database":"shop","description":"上线","statements":[` +
		strings.Join(mapStatements([]string{"UPDATE users SET name = 'x' WHERE id = 1"}), ",") + `]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusInternalServerError {
		t.Fatalf("code = %d body = %v, want 500（读失败不是不存在）", code, resp)
	}
	if msg, _ := resp["error"].(string); strings.Contains(msg, "不存在") {
		t.Fatalf("error = %q，不能把读失败说成不存在", msg)
	}
	if n := len(f.tickets.items); n != 0 {
		t.Errorf("工单数 = %d，读失败时不该建单", n)
	}
}

// 非 notFound 的 inputError 必须**仍然是 400**（第 16 轮复核 M4）。
//
// 上一轮给 Create 加了 `if ie.notFound { 404 }` 的分叉，但新用例只锁了
// 「不存在 → 404」这一个方向。实测：把兜底从 400 改成 404（即所有
// inputError 都回 404），TestCreate_MissingDatasourceStillSaysMissing
// **照样绿**——挡住它的反而是更早那批 `want 400` 的旧表驱动。
// 也就是说「分叉」这件事只有一半有用例，另一半靠运气。
//
// 这条把另一半钉住：语句为空是再典型不过的用户输入问题，它与「对象不存在」
// 是两件事，混成 404 会让用户以为数据源没了。
func TestCreate_OtherInputErrorStays400(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDeveloper))
	alice := loginAndGetToken(t, f.engine, "alice", "correct")

	// statements 为空 → inputError「变更语句不能为空」，notFound 为假。
	body := `{"datasource_id":1,"database":"shop","description":"上线","statements":[]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusBadRequest {
		t.Fatalf("code = %d body = %v，want 400（输入问题不是「对象不存在」）", code, resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "不能为空") {
		t.Errorf("error = %q，want 含「不能为空」", msg)
	}
}

// 真的不存在仍要回「数据源不存在」那句人话——不能被上面的改动带成 500。
func TestCreate_MissingDatasourceStillSaysMissing(t *testing.T) {
	f := promoteFixture(t, string(model.RoleDeveloper))
	alice := loginAndGetToken(t, f.engine, "alice", "correct")

	body := `{"datasource_id":999,"database":"shop","description":"上线","statements":[` +
		strings.Join(mapStatements([]string{"UPDATE users SET name = 'x' WHERE id = 1"}), ",") + `]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	// **必须是 404，且文案整串相等**。
	//
	// 这条断言的历史值得留着，因为它两次都写成了弱形式：
	//   1) 最初是 `code != 500` + `Contains("不存在")`——把 `%w` 改成 `%v`
	//      之后哨兵断链、真不存在被当成内部故障回 500，而
	//      `"读取数据源失败: ... not found"` 里**碰巧含「不存在」**，照样绿
	//      （第 14 轮复核实测）。
	//   2) 第 14 轮收紧成「不等于 500」，看着进步了，其实还是空的：建单入口
	//      当时对一切 inputError 只回 400，createTicket 的「不存在」分支对外
	//      没有可观测痕迹，把判定整个删掉也会得到 400——第 15 轮复核实测
	//      该变异让 httpapi 包全绿（High 1）。
	//
	// 所以先让状态码真的分叉（change_ticket_handler.go 按 ie.notFound 回 404），
	// 断言才有东西可打。写成精确的 404 + 整串相等。
	if code != http.StatusNotFound {
		t.Fatalf("code = %d body = %v，want 404（真不存在；500/400 都说明错误链断了）", code, resp)
	}
	if msg, _ := resp["error"].(string); msg != "数据源不存在" {
		t.Errorf("error = %q，want 数据源不存在", msg)
	}
	if n := len(f.tickets.items); n != 0 {
		t.Errorf("工单数 = %d，数据源不存在时不该建单", n)
	}
}

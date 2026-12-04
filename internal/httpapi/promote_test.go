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
// 用这五个而不是新建一堆：流转的六条拒绝路径全是「配对不上」的各种形态，
// 摆在同一个夹具里才能一眼看出它们互不相同。
func promoteFixture(t *testing.T, role string) *changeFixture {
	t.Helper()
	f := newChangeFixture(t, role, false)
	envQA, envProd := int64(1), int64(2)
	gid, other := int64(7), int64(8)
	f.datasrc.items = []model.Datasource{
		{ID: 1, Name: "shop-qa", Type: model.TypeMySQL, EnvID: &envQA, EnvName: "测试", GroupID: &gid, GroupName: "shop"},
		{ID: 2, Name: "redis", Type: model.TypeRedis},
		{ID: 3, Name: "shop-prod", Type: model.TypeMySQL, EnvID: &envProd, EnvName: "生产", GroupID: &gid, GroupName: "shop"},
		{ID: 4, Name: "crm-test", Type: model.TypeMySQL, GroupID: &other, GroupName: "crm"},
		{ID: 5, Name: "shop-pg", Type: model.TypePostgreSQL, GroupID: &gid, GroupName: "shop"},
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

// 六条拒绝路径。全部必须是 409（业务拒绝），只有「不存在」是 404。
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
			name: "different group",
			body: `{"target_datasource_id":4}`,
			prepare: func(t *testing.T, f *changeFixture, token string, id int64) {
				execTicket(t, f, token, id)
			},
			wantSub: "实例组",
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
		{
			name: "target not in any group",
			body: `{"target_datasource_id":2}`,
			prepare: func(t *testing.T, f *changeFixture, token string, id int64) {
				execTicket(t, f, token, id)
			},
			wantSub: "实例组",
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

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
)

// 本文件守 display_name 的**线上形态**：前端读的是 JSON 键，不是 Go 结构体。
//
// 为什么断言一律打在 map[string]any 上：把响应反序列化回 model.UserView /
// model.AuditLog，就与被测的 json tag 共享同一份定义——tag 改坏了
// （display_name → displayName）两边一起变，用例照样绿，而前端按原键取到的
// 是 undefined。所以这里解到 map 再按键取值，并显式断言「键在不在」。

// dnAuditRecorder 捕获账号管理动作写出的审计事件。
type dnAuditRecorder struct {
	events []querysvc.AuditEvent
}

func (r *dnAuditRecorder) Record(_ context.Context, e querysvc.AuditEvent) error {
	r.events = append(r.events, e)
	return nil
}

func (r *dnAuditRecorder) find(action string) *querysvc.AuditEvent {
	for i := range r.events {
		if r.events[i].Action == action {
			return &r.events[i]
		}
	}
	return nil
}

// 用户列表的响应必须带 display_name 键。
//
// 变异哨兵：把 model.UserView.DisplayName 的 json tag 改掉 → 本用例红。
func TestListUsers_ResponseCarriesDisplayNameKey(t *testing.T) {
	us := &fakeUserStore{items: []model.UserView{{
		ID: 1, Username: "13800000001", DisplayName: "张三",
		Role: model.RoleDeveloper, Status: model.StatusActive,
	}}}
	r := buildAccountRouter(t, "superadmin", us, nil)
	w := callAsSuperAdmin(t, r, http.MethodGet, "/api/v1/users", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	got, ok := resp.Items[0]["display_name"]
	if !ok {
		t.Fatalf("响应里没有 display_name 键（用户管理页按它渲染姓名列）：%s", w.Body.String())
	}
	if got != "张三" {
		t.Fatalf("display_name = %v, want 张三", got)
	}
}

// 审计列表的响应必须带 actor_display_name 键，且 actor_name 不能被顶掉。
//
// 变异哨兵：把 model.AuditLog.ActorDisplayName 的 json tag 改掉 → 本用例红。
func TestAuditLogList_ResponseCarriesActorDisplayNameKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fs := &fakeAuditStore{
		items: []model.AuditLog{{ID: 1, ActorName: "13800000001", ActorDisplayName: "张三"}},
		total: 1,
	}
	h := &AuditLogHandler{Store: fs}
	c, rec := auditAdminCtx(model.RoleSuperAdmin)
	h.List(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(resp.Items))
	}
	got, ok := resp.Items[0]["actor_display_name"]
	if !ok {
		t.Fatalf("响应里没有 actor_display_name 键（审计页按它显示姓名）：%s", rec.Body.String())
	}
	if got != "张三" {
		t.Fatalf("actor_display_name = %v, want 张三", got)
	}
	// 追责只认 actor_name（写入那一刻的快照）。姓名只是辅助辨认，
	// 绝不能因为多了这个字段就把快照挤掉。
	if resp.Items[0]["actor_name"] != "13800000001" {
		t.Fatalf("actor_name = %v, want 13800000001", resp.Items[0]["actor_name"])
	}
}

// 改姓名必须进审计：不留痕就没人能回答「这个账号的名字是谁改的」。
//
// 变异哨兵：把 user.update 的审计 detail 里的 display_name 去掉 → 本用例红。
func TestUserUpdate_AuditRecordsDisplayName(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)
	rec := &dnAuditRecorder{}
	prev := auditDeps
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(prev) })

	w := callAsSuperAdmin(t, r, http.MethodPut, "/api/v1/users/2", map[string]any{
		"display_name": "李四", "role": "developer",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	ev := rec.find("user.update")
	if ev == nil {
		t.Fatalf("没有 user.update 审计：%+v", rec.events)
	}
	if ev.Detail["display_name"] != "李四" {
		t.Fatalf("审计 detail.display_name = %v, want 李四", ev.Detail["display_name"])
	}
	if _, ok := ev.Detail["display_name_cleared"]; ok {
		t.Fatal("没清空姓名时不应写 display_name_cleared")
	}
}

// 清空姓名也必须留痕。
//
// 为什么不能只靠 detail.display_name = ""：详情面板会跳过空值，
// 只记空串的话「把姓名删掉」在页面上仍然看不出发生过。
//
// 变异哨兵：把 user.update 里写 display_name_cleared 的那段删掉 → 本用例红。
func TestUserUpdate_AuditRecordsClearedDisplayName(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)
	rec := &dnAuditRecorder{}
	prev := auditDeps
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(prev) })

	// 整体替换语义：不传 display_name 就是清空。
	w := callAsSuperAdmin(t, r, http.MethodPut, "/api/v1/users/2", map[string]any{"role": "developer"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	ev := rec.find("user.update")
	if ev == nil {
		t.Fatalf("没有 user.update 审计：%+v", rec.events)
	}
	if ev.Detail["display_name"] != "" {
		t.Fatalf("审计 detail.display_name = %v, want 空串", ev.Detail["display_name"])
	}
	cleared, ok := ev.Detail["display_name_cleared"].(bool)
	if !ok || !cleared {
		t.Fatalf("审计 detail.display_name_cleared = %v（%T）, want true", ev.Detail["display_name_cleared"], ev.Detail["display_name_cleared"])
	}
}

// 建号时填的姓名同样要进审计。
//
// 变异哨兵：把 user.create 的审计 detail 里的 display_name 去掉 → 本用例红。
func TestUserCreate_AuditRecordsDisplayName(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)
	rec := &dnAuditRecorder{}
	prev := auditDeps
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(prev) })

	w := callAsSuperAdmin(t, r, http.MethodPost, "/api/v1/users", map[string]any{
		"username": "named", "display_name": "张三", "role": "developer",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	ev := rec.find("user.create")
	if ev == nil {
		t.Fatalf("没有 user.create 审计：%+v", rec.events)
	}
	if ev.Detail["display_name"] != "张三" {
		t.Fatalf("审计 detail.display_name = %v, want 张三", ev.Detail["display_name"])
	}
}

// 姓名长度边界按 **rune** 计，且恰好等于上限时必须放行。
//
// 三条一起钉：
//  1. 恰好 model.MaxDisplayNameLen 个 rune → 通过（不是「到上限就拒」）；
//  2. 上限 + 1 → 拒绝；
//  3. 64 个 emoji（每个 4 字节 UTF-8、2 个 UTF-16 码元）→ 通过。
//
// 第 3 条是给前端那条 `max: 64` 立的对照：antd 按 UTF-16 码元计数，
// 64 个 emoji 在它眼里是 128 个字符，会被误拦；后端按 rune 计数是 64，合法。
// 口径只留在后端一处，前端不再重复卡长度（见 UsersPage.tsx 的注释）。
//
// 变异哨兵：
//   - 把 `len([]rune(name))` 改成 `len(name)`（按字节）→ 64 个 emoji 那条红；
//   - 把 `>` 改成 `>=`（恰好上限被拒）→ 第 1 条红。
//
// **本用例抓不到「把 model.MaxDisplayNameLen 改小」**：四条断言的输入全由该常量
// 符号推导（`strings.Repeat("名", model.MaxDisplayNameLen)`），常量改成 32
// 边界跟着一起挪，用例照样全绿。要钉住取值本身得另写一条断言常量值的用例，
// 本用例不声称能抓住它。
func TestValidDisplayName_BoundaryIsRuneCounted(t *testing.T) {
	if got := validDisplayName(strings.Repeat("名", model.MaxDisplayNameLen)); got != "" {
		t.Errorf("恰好 %d 个 rune 应通过，实际 %q", model.MaxDisplayNameLen, got)
	}
	if got := validDisplayName(strings.Repeat("名", model.MaxDisplayNameLen+1)); got == "" {
		t.Errorf("%d 个 rune 应被拒绝", model.MaxDisplayNameLen+1)
	}
	// emoji：rune 数 = MaxDisplayNameLen，但字节数是 4 倍、UTF-16 码元是 2 倍。
	if got := validDisplayName(strings.Repeat("😀", model.MaxDisplayNameLen)); got != "" {
		t.Errorf("%d 个 emoji 应通过（按 rune 计数），实际 %q", model.MaxDisplayNameLen, got)
	}
	if got := validDisplayName(strings.Repeat("😀", model.MaxDisplayNameLen+1)); got == "" {
		t.Errorf("%d 个 emoji 应被拒绝", model.MaxDisplayNameLen+1)
	}
}

// 超长提示里的数字必须跟常量走，不能硬编码。
//
// 变异哨兵：把 validDisplayName / validUsername 里的 strconv.Itoa(...) 换回
// 字面量 "64"，再把对应常量改成别的值 → 本用例红（文案会说谎）。
//
// 注意：这条**只在常量被改动时**才有区分力。maxUsernameLen 与
// model.MaxDisplayNameLen 目前同为 64，「两个调用点传错了常量」这种变异
// 在当前取值下不可观测——本用例不声称能抓住它。
func TestLengthLimitMessagesUseConstants(t *testing.T) {
	// 匹配整段「超过 N 个字符」而不是只找数字：只找数字的话，文案写成
	// 「不能超过 164 个字符」这种明显说错的值也会绿。
	nameMsg := validDisplayName(strings.Repeat("名", model.MaxDisplayNameLen+1))
	if want := "超过 " + strconv.Itoa(model.MaxDisplayNameLen) + " 个字符"; !strings.Contains(nameMsg, want) {
		t.Errorf("姓名超长文案 = %q，未包含 %q", nameMsg, want)
	}
	userMsg := validUsername(strings.Repeat("a", maxUsernameLen+1))
	if want := "超过 " + strconv.Itoa(maxUsernameLen) + " 个字符"; !strings.Contains(userMsg, want) {
		t.Errorf("用户名超长文案 = %q，未包含 %q", userMsg, want)
	}
}

// 恰好等于上限的姓名必须真的写进 store（而不是被 400 挡掉）。
//
// 与上面的纯函数用例互补：那条只证明 validDisplayName 的返回值，
// 这条证明 handler 真的把「放行」贯彻到了 store 调用。
//
// 夹具**必须带首尾空白**：不带的话，「把长度判断挪到 trim 之前」这个变异
// 不可观测——trim 前后 rune 数都是 64，挪了顺序照样绿。带上之后请求是
// 64 + 2 + 2 = 68 个 rune，只有「先 trim 再判长度」才会放行。
//
// 变异哨兵：在 handler 里把长度判断挪到 trim 之前 → 请求被判超长 → 400，本用例红。
// （「把通过的值再截一次」这条变异**本用例抓不到**：截到上限仍等于 want。）
func TestCreateUser_AcceptsExactlyMaxDisplayName(t *testing.T) {
	us := &fakeUserStore{}
	r := buildAccountRouter(t, "superadmin", us, nil)
	want := strings.Repeat("名", model.MaxDisplayNameLen)
	w := callAsSuperAdmin(t, r, http.MethodPost, "/api/v1/users", map[string]any{
		"username": "edge", "display_name": "  " + want + "  ", "role": "developer",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（trim 后恰好 %d 个 rune 应放行）, body=%s",
			w.Code, model.MaxDisplayNameLen, w.Body.String())
	}
	if us.lastDisplayName != want {
		t.Fatalf("store 收到的姓名 = %q（%d 个 rune）, want %d 个「名」",
			us.lastDisplayName, len([]rune(us.lastDisplayName)), model.MaxDisplayNameLen)
	}
}

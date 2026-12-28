package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/opensourceprj/datawarden/internal/adapter"
	"github.com/opensourceprj/datawarden/internal/auth"
	"github.com/opensourceprj/datawarden/internal/changesvc"
	"github.com/opensourceprj/datawarden/internal/model"
	"github.com/opensourceprj/datawarden/internal/querysvc"
	"github.com/opensourceprj/datawarden/internal/redisq"
	"github.com/opensourceprj/datawarden/internal/store"
)

// memTickets 是内存工单存储，严格按条件更新语义实现（状态不符即失败）。
// 父单存在 items（含子单）；父单 id 与子单 id 共用一个自增序号（与真实库一样
// 是两个序列，这里图省事）——按 id 找子单时只在子单里找，不会混淆。
type memTickets struct {
	mu    sync.Mutex
	next  int64
	items map[int64]*model.ChangeTicket // 父单，子单在 Items 里
	// promotions 是流转记录，source → record。语义必须与表的 UNIQUE 一致：
	// 同一 source 第二次写入要 reject，否则「重复流转」的测试会假绿。
	promotions map[int64]*model.ChangeTicketPromotion
	// execErr 非 nil 时模拟 FinishItemExecute 两次落库都失败
	execErr error
	// rollbackErr 非 nil 时模拟「回滚语句跑完、两次落库都没记上」
	rollbackErr error
	// beginErr / getErr 非 nil 时模拟平台库在「占位」/「读取」这一步故障
	beginErr, getErr error
	// promotionLookupErr 非 nil 时 GetPromotionBySource 报错。
	//
	// 单独一个开关，是因为它守的是**另一件事**：查询流转记录失败时
	// promoteTicket 必须中止。吞掉这个错误会让一张已经流转过的源单
	// 被再建一张新单（撞 UNIQUE 之后的补偿也有失败可能）。
	promotionLookupErr error
	// createPromotionErr 非 nil 时 CreatePromotion 报错（不含 UNIQUE 撞车）。
	//
	// 守的是「写流转记录失败时仍要给 warning」这条降级：不给的话审计摘要
	// 渲染成「源单 #12 → 新单 #24」，读起来是流转成功了，而原单那边什么
	// 都没记上、它还显示「可流转」，有人会再点一次。
	createPromotionErr error
	runBusy            map[int64]struct{} // LockTicket
	// failOnce 非 nil 时，落结果的第一次调用失败、第二次成功（模拟 store 的 persistRetry）。
	failOnce    error
	finishCalls int
	// 计数器：断言「某个方法被调 / 没被调」（settleTicket 是否落了父单、
	// recoverStuckTicket 是否重算了父单等）。
	finishTicketExecCalls int
	refreshCalls          int
	recoverItemCalls      int
	// getErrAfter 记的是**允许成功的 Get 次数**，之后全部失败
	// （判定条件是 `getCount > getErrAfter`，所以实际从第 getErrAfter+1 次开始报错）。
	// 用来模拟「取锁后重读」这一步故障，第 1 次读取必须成功，
	// 否则 handler 在 itemOf 就退出了。
	// 第 15 轮复核 L3：原注释写「第 N 次起开始失败」，把这个 off-by-one
	// 藏了起来——按它去构造「第 3 次失败」的夹具会实际从第 4 次才失败。
	getErrAfter int
	getCount    int
	// armGetErrOnFinishTicket 为真时，**下一次** FinishTicketExecute 落定之后
	// 的所有 Get 都失败。用来复现 runTicket 结尾那次 freshGet 失败
	// （于是 body 里没有 status）。
	//
	// 按「第 N 次 Get 失败」定位做不到：每条语句内部都会重读一次，次数随
	// 子单数与回滚分支而变，写死数字的用例在别处一改就静默失准。
	armGetErrOnFinishTicket bool
	// getErrOnFinishTicket 是上者的「已生效」状态，由 FinishTicketExecute 置位。
	getErrOnFinishTicket bool
	// lockOnCreate 非 0 时，下一张新建的工单建好的瞬间就在 promotions 里
	// 占住这个 source 位——用来精确复现「建单成功、写流转记录时撞 UNIQUE」
	// 那个并发窗口（见 TestPromote_ConcurrentConflictDiscardsDuplicate）。
	// 不能直接往 promotions 里塞原单：那会让原单的 promoted_to 立刻有值，
	// 请求在建单前的便宜检查里就被劝退，走不到补偿逻辑。
	lockOnCreate int64
	// lockStatus 是占位时把新单父单推到的状态。
	// **只有 lockStatusSet 为真时才生效**，零值没有含义。
	lockStatus    model.ChangeTicketStatus
	lockStatusSet bool
	// lockItemStatus 单独指定占位时子单的状态。
	//
	// 为什么要 locks 成一对「Set + 值」而不是靠零值回落：model.TicketPending
	// 就是空串，"写 pending" 与 "没写" 在字面上完全相同。早先靠 "空则回落
	// 成 lockStatus"，结果是只要有人漏写 lockItemStatus 就会悄悄得到
	// 「父子都 executing」——而那是 Cancel 与 Discard **判定相同**的档位，
	// 唯一能钉出 "把 Discard 实现成 Cancel 别名" 的用例会照绿而什么都没测到。
	// 那正是本项目已经发生过一次的事故（见 22c8b0e）。
	// 现在两个字段都必须显式设 set 标志，漏写就是 pending 而非"跟父单一起跑"。
	lockItemStatus    model.ChangeTicketStatus
	lockItemStatusSet bool
}

func newMemTickets() *memTickets {
	return &memTickets{
		items:      map[int64]*model.ChangeTicket{},
		promotions: map[int64]*model.ChangeTicketPromotion{},
		next:       1,
		runBusy:    map[int64]struct{}{},
	}
}

// cloneTicket 深拷贝父单（含子单切片），避免调用方拿到内部指针。
func cloneTicket(t *model.ChangeTicket) model.ChangeTicket {
	cp := *t
	cp.Items = append([]model.ChangeTicketItem(nil), t.Items...)
	// ScheduledAt / ScheduledFiredAt 是指针，这里**不深拷贝**。
	//
	// 因此拿到 clone 的调用方**不得改写这两个字段**：写进去会直接改到
	// 夹具内部的工单（map 里存的是同一张单的指针），后续断言看到的
	// 就是被改过的值，用例会在别处莫名变绿。要换时间就重新建一张单。
	return cp
}

// withPromotedTo 给工单补上「已流转到 #Y」。**调用方必须已持锁。**
//
// List 与 Get 都要补：只补列表的话，详情弹窗里已流转的工单仍显示流转按钮，
// 点下去才吃 409——而那时人已经在弹窗里填完表单了。
func (m *memTickets) withPromotedTo(t *model.ChangeTicket) {
	if p, ok := m.promotions[t.ID]; ok {
		dst := p.TargetTicketID
		t.PromotedToTicketID = &dst
	}
}

// CreatePromotion 与 store 同语义：同一 source 第二次写入返回 ErrTicketPromoted。
func (m *memTickets) CreatePromotion(_ context.Context, p *model.ChangeTicketPromotion) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.promotions[p.SourceTicketID]; ok {
		return store.ErrTicketPromoted
	}
	if m.createPromotionErr != nil {
		return m.createPromotionErr
	}
	p.ID = int64(len(m.promotions) + 1)
	m.promotions[p.SourceTicketID] = p
	if t, ok := m.items[p.TargetTicketID]; ok {
		src := p.SourceTicketID
		t.PromotedFromTicketID = &src
	}
	return nil
}

// GetPromotionBySource：没有记录返回 (nil, nil)，与 store 一致。
func (m *memTickets) GetPromotionBySource(_ context.Context, sourceTicketID int64) (*model.ChangeTicketPromotion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.promotionLookupErr != nil {
		return nil, m.promotionLookupErr
	}
	return m.promotions[sourceTicketID], nil
}

// LockTicket / UnlockTicket 与 store 同语义：同一张工单同时只能有一个在执行 / 回滚。
func (m *memTickets) LockTicket(id int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.runBusy[id]; busy {
		return false
	}
	m.runBusy[id] = struct{}{}
	return true
}

func (m *memTickets) UnlockTicket(id int64) {
	m.mu.Lock()
	delete(m.runBusy, id)
	m.mu.Unlock()
}

// deriveStatus 与 store.ticketDerivedStatus 同口径（含「已回滚且没有仍生效的 → rolled_back」）。
func deriveStatus(t *model.ChangeTicket) model.ChangeTicketStatus {
	executed, pending, rolledBack := false, false, false
	for i := range t.Items {
		switch {
		case t.Items[i].Status == model.TicketExecuting:
			return model.TicketExecuting
		case t.Items[i].Status == model.TicketExecuted:
			executed = true
		case t.Items[i].Status == model.TicketRolledBack:
			rolledBack, pending = true, true
		default:
			pending = true
		}
	}
	switch {
	case !pending:
		return model.TicketExecuted
	case rolledBack && !executed:
		return model.TicketRolledBack
	case executed:
		return model.TicketPartialFailed
	default:
		return model.TicketFailed
	}
}

func (m *memTickets) CreateTicket(_ context.Context, t *model.ChangeTicket) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.ID = m.next
	m.next++
	t.Status = model.TicketPending
	for i := range t.Items {
		it := &t.Items[i]
		it.ID = m.next
		m.next++
		it.TicketID, it.Seq, it.Status = t.ID, i+1, model.TicketPending
	}
	cp := cloneTicket(t)
	m.items[t.ID] = &cp
	if m.lockOnCreate != 0 {
		// 假装另一路已经把这单作为流转目标写进了记录（UNIQUE 从此拒第二次写），
		// 并且审批通过即执行已经把它推到了 executing。
		//
		// **状态必须取 executing 或更后，不能停在 approved**：Cancel 也认 approved，
		// 那样这个夹具就区分不了 Discard 与 Cancel —— 实测把 promote.go 的 Discard
		// 换回 Cancel 用例照样 PASS，等于没测到「为什么非 Discard 不可」。
		// executing 是 Cancel 明确撤不掉的那一档，也正是撞 UNIQUE 时最危险的一档
		// （语句已经在目标库上跑起来了）。
		m.promotions[m.lockOnCreate] = &model.ChangeTicketPromotion{
			SourceTicketID: m.lockOnCreate, TargetTicketID: t.ID}
		// 两个状态都必须**显式设过**才生效：零值（空串）本身就是
		// model.TicketPending，所以「没设」与「设成 pending」在值上无法区分。
		// 靠零值回落会让「漏写 lockItemStatus」悄悄变成「子单跟着父单跑」，
		// 而那恰好是 Cancel 与 Discard 判定相同的档位——唯一的区分力就没了。
		st := model.TicketPending
		if m.lockStatusSet {
			st = m.lockStatus
		}
		ist := model.TicketPending
		if m.lockItemStatusSet {
			ist = m.lockItemStatus
		}
		cp.Status = st
		for i := range cp.Items {
			cp.Items[i].Status = ist
		}
		m.items[t.ID] = &cp
		m.lockOnCreate = 0
	}
	return t.ID, nil
}

func (m *memTickets) Get(_ context.Context, id int64) (*model.ChangeTicket, error) {
	m.mu.Lock()
	m.getCount++
	failing := m.getErr != nil || m.getErrOnFinishTicket ||
		(m.getErrAfter > 0 && m.getCount > m.getErrAfter)
	m.mu.Unlock()
	if failing {
		return nil, errors.New("mem store get failed")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return nil, store.ErrTicketNotFound
	}
	cp := cloneTicket(t)
	m.withPromotedTo(&cp)
	return &cp, nil
}

// failGetAfterNext 让「下一次 Get 之后的 Get」开始失败：
// itemOf 的第一次读取成功、取锁后的重读失败，模拟 handler 里 freshGet 那一步故障。
func (m *memTickets) failGetAfterNext() {
	m.mu.Lock()
	m.getErrAfter = m.getCount + 1
	m.mu.Unlock()
}

func (m *memTickets) ListItems(_ context.Context, ticketID int64) ([]model.ChangeTicketItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[ticketID]
	if !ok {
		return nil, store.ErrTicketNotFound
	}
	return cloneTicket(t).Items, nil
}

func (m *memTickets) ListByStatus(_ context.Context, status string) ([]model.ChangeTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.ChangeTicket{}
	for _, t := range m.items {
		if status == "" || string(t.Status) == status {
			cp := cloneTicket(t)
			m.withPromotedTo(&cp)
			out = append(out, cp)
		}
	}
	return out, nil
}

func (m *memTickets) ListByUser(_ context.Context, userID int64) ([]model.ChangeTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []model.ChangeTicket{}
	for _, t := range m.items {
		if t.UserID == userID {
			cp := cloneTicket(t)
			m.withPromotedTo(&cp)
			out = append(out, cp)
		}
	}
	return out, nil
}

// transition 对父单做条件状态流转。
func (m *memTickets) transition(id int64, from, to model.ChangeTicketStatus, mut func(*model.ChangeTicket)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if t.Status != from {
		return store.ErrTicketState
	}
	t.Status = to
	if mut != nil {
		mut(t)
	}
	return nil
}

func (m *memTickets) Approve(ctx context.Context, id, reviewerID int64, comment string) error {
	// 与真实 store 一样检查 ctx：过期的 ctx 下审批必须失败。
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.transition(id, model.TicketPending, model.TicketApproved, func(t *model.ChangeTicket) {
		t.ReviewerID, t.ReviewComment = &reviewerID, comment
		for i := range t.Items {
			if t.Items[i].Status == model.TicketPending {
				t.Items[i].Status = model.TicketApproved
			}
		}
	})
}

func (m *memTickets) Reject(_ context.Context, id, reviewerID int64, comment string) error {
	return m.transition(id, model.TicketPending, model.TicketRejected, func(t *model.ChangeTicket) {
		t.ReviewerID, t.ReviewComment = &reviewerID, comment
	})
}

func (m *memTickets) Cancel(_ context.Context, id, userID int64) error {
	m.mu.Lock()
	t, ok := m.items[id]
	// pending / approved 可撤（后者是审批已落库但没执行 / 中途停下的），executing 起不可撤，与 store 一致。
	allowed := ok && t.UserID == userID && (t.Status == model.TicketPending || t.Status == model.TicketApproved)
	status := model.TicketPending
	if ok {
		status = t.Status
	}
	m.mu.Unlock()
	if !ok {
		return store.ErrTicketNotFound
	}
	if !allowed {
		return store.ErrTicketState
	}
	return m.transition(id, status, model.TicketCanceled, func(t *model.ChangeTicket) {
		for i := range t.Items {
			if t.Items[i].Status == model.TicketPending || t.Items[i].Status == model.TicketApproved {
				t.Items[i].Status = model.TicketCanceled
			}
		}
	})
}

// Discard 与 store **近似**同语义：不按父单状态判，只认「建单人 + 一条语句都没执行过」。
//
// **不能实现成 Cancel 的别名**：Discard 存在的意义正是 Cancel 撤不掉的那些状态
// （新单可能已被自动执行链路推过 approved 甚至 executed）。替身若照抄 Cancel，
// 那条「并发冲突时重复单被撤销」的用例就会假绿。
//
// 与真实 store 的两处有意保留的差异（**别把它当规格**）：
//   - 替身不持锁：真实实现走 ticketOrdered 先 SELECT ... FOR UPDATE 再更新，
//     替身是「加 Go 互斥锁 + 读改写」，并发窗口的时序行为测不出来；
//   - 替身按 RollbackAt / Status 判，真实还多一条 executed_at IS NOT NULL。
//     两者在「子单 executing / executed / rolled_back / rollback_at 非空」上结论一致，
//     只有「executed_at 非空但 status 仍 pending」这种脏数据（真实拒、替身放行）不同，
//     那类数据不会由任何代码路径产生，所以不补。
func (m *memTickets) Discard(_ context.Context, id, ownerID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if t.UserID != ownerID {
		return store.ErrTicketState
	}
	if t.Status == model.TicketRolledBack || t.Status == model.TicketRollbackFailed {
		return store.ErrTicketState
	}
	for i := range t.Items {
		// 按 status 判，不只看 executed：executing 的子单 executed_at 还空着，
		// 但它正在往目标库写数据，作废它等于让写入结果悬空。
		switch t.Items[i].Status {
		case model.TicketExecuting, model.TicketExecuted, model.TicketRolledBack:
			return store.ErrTicketState
		}
		if t.Items[i].RollbackAt != nil {
			return store.ErrTicketState
		}
	}
	t.Status = model.TicketCanceled
	for i := range t.Items {
		t.Items[i].Status = model.TicketCanceled
	}
	return nil
}

// ticketRollbackClaimable 与 store 同口径。
func ticketRollbackClaimable(t *model.ChangeTicket) bool {
	switch t.Status {
	case model.TicketExecuted, model.TicketPartialFailed, model.TicketRollbackFailed:
		return true
	case model.TicketFailed:
		for i := range t.Items {
			if t.Items[i].ExecUnknown {
				return true
			}
		}
	}
	return false
}

// resumeNoteStub 与 store.resumeNote 同口径。
const resumeNoteStub = "[续跑] 这条语句上次没有成功，DBA 已选择继续执行：它会再跑一遍。"

func (m *memTickets) BeginTicketExecute(_ context.Context, id int64) (bool, error) {
	if m.beginErr != nil {
		return false, m.beginErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return false, nil
	}
	if t.Status != model.TicketApproved {
		if t.Status != model.TicketFailed && t.Status != model.TicketPartialFailed {
			return false, nil
		}
		// 回滚占位已生效（rollback_by 已写）时不能续跑：与真实 store 的
		// 「rollback_by IS NULL」同口径，占位在而结果没落定时先走回滚出口。
		if t.RollbackBy != nil {
			return false, nil
		}
		for i := range t.Items {
			// 已回滚过的工单不能续跑；有子单正在执行也不能
			if t.Items[i].Status == model.TicketExecuting || t.Items[i].RollbackAt != nil {
				return false, nil
			}
		}
		for i := range t.Items {
			if t.Items[i].Status == model.TicketFailed {
				t.Items[i].Status = model.TicketApproved
				t.Items[i].ExecError = strings.TrimSpace(resumeNoteStub + "\n" + t.Items[i].ExecError)
			}
		}
	}
	t.Status = model.TicketExecuting
	return true, nil
}

func (m *memTickets) FinishTicketExecute(ctx context.Context, id int64) error {
	return retryPersist(func() error { return m.finishTicketOnce(ctx, id) })
}

func (m *memTickets) finishTicketOnce(_ context.Context, id int64) error {
	m.mu.Lock()
	m.finishTicketExecCalls++
	m.mu.Unlock()
	if err := m.takeTransient(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if t.Status != model.TicketExecuting {
		return store.ErrTicketState
	}
	t.Status = deriveStatus(t)
	if m.armGetErrOnFinishTicket {
		m.getErrOnFinishTicket = true
	}
	return nil
}

func (m *memTickets) RefreshStatus(_ context.Context, id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCalls++
	t, ok := m.items[id]
	if !ok || t.Status != model.TicketExecuting {
		return false, nil
	}
	t.Status = deriveStatus(t)
	return true, nil
}

func (m *memTickets) BeginTicketRollback(_ context.Context, id, by int64) (bool, error) {
	if m.beginErr != nil {
		return false, m.beginErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return false, nil
	}
	claimable := ticketRollbackClaimable(t) && (t.RollbackAt == nil || t.Status == model.TicketRollbackFailed)
	if !claimable {
		return false, nil
	}
	t.RollbackBy = &by
	return true, nil
}

func (m *memTickets) FinishTicketRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error {
	return retryPersist(func() error { return m.finishTicketRollbackOnce(ctx, id, by, affected, rollbackErr) })
}

func (m *memTickets) finishTicketRollbackOnce(_ context.Context, id, by int64, affected int64, rollbackErr string) error {
	if err := m.takeTransient(); err != nil {
		return err
	}
	if m.rollbackErr != nil {
		return m.rollbackErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.items[id]
	if !ok {
		return store.ErrTicketNotFound
	}
	if t.RollbackBy == nil || *t.RollbackBy != by || !(t.RollbackAt == nil || t.Status == model.TicketRollbackFailed) {
		return store.ErrTicketState
	}
	now := time.Now()
	t.RollbackAt, t.RollbackAffectedRows, t.RollbackError = &now, affected, rollbackErr
	if rollbackErr == "" {
		t.Status = model.TicketRolledBack
	} else {
		t.Status = model.TicketRollbackFailed
	}
	return nil
}

// item 在持锁状态下按子单 id 找到父子单。
func (m *memTickets) item(id int64) (*model.ChangeTicket, *model.ChangeTicketItem, bool) {
	for _, t := range m.items {
		for i := range t.Items {
			if t.Items[i].ID == id {
				return t, &t.Items[i], true
			}
		}
	}
	return nil, nil, false
}

func (m *memTickets) BeginItemExecute(_ context.Context, id int64) (bool, error) {
	if m.beginErr != nil {
		return false, m.beginErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, it, ok := m.item(id)
	if !ok || it.Status != model.TicketApproved {
		return false, nil
	}
	// 与 store 的 NOT EXISTS 子查询同语义：前序有未执行成功的就不能执行。
	for i := range t.Items {
		if t.Items[i].Seq < it.Seq && t.Items[i].Status != model.TicketExecuted {
			return false, nil
		}
	}
	it.Status = model.TicketExecuting
	return true, nil
}

func (m *memTickets) FinishItemExecute(ctx context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error {
	return retryPersist(func() error { return m.finishExecuteOnce(ctx, id, affected, elapsedMs, execErr, unknown) })
}

func (m *memTickets) finishExecuteOnce(_ context.Context, id int64, affected int64, elapsedMs int64, execErr string, unknown bool) error {
	// 与 store 一致：存储层故障（failOnce）再试一次，两次都失败才算没记上。
	if err := m.takeTransient(); err != nil {
		return err
	}
	if m.execErr != nil {
		return m.execErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, it, ok := m.item(id)
	if !ok {
		return store.ErrTicketNotFound
	}
	if it.Status != model.TicketExecuting {
		return store.ErrTicketState
	}
	to := model.TicketExecuted
	if execErr != "" {
		to = model.TicketFailed
	} else if unknown {
		// 与 store 一致：没有报错就不打「结果未定」标记
		unknown = false
	}
	it.Status = to
	now := time.Now()
	it.ExecutedAt, it.ExecElapsedMs, it.AffectedRows, it.ExecError, it.ExecUnknown = &now, elapsedMs, affected, execErr, unknown
	return nil
}

func (m *memTickets) BeginItemRollback(_ context.Context, id, by int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, it, ok := m.item(id)
	if !ok {
		// 与 store 一致：占位 UPDATE 0 行，不是「不存在」错误。
		return false, nil
	}
	claimable := (it.Status == model.TicketExecuted && it.RollbackAt == nil) ||
		it.Status == model.TicketRollbackFailed || (it.Status == model.TicketFailed && it.ExecUnknown)
	if !claimable {
		return false, nil
	}
	// 后序可能仍生效的不能先回滚（必须逆序）。
	for i := range t.Items {
		n := &t.Items[i]
		if n.Seq > it.Seq &&
			(n.Status == model.TicketExecuted || n.Status == model.TicketExecuting ||
				n.Status == model.TicketRollbackFailed || (n.Status == model.TicketFailed && n.ExecUnknown)) {
			return false, nil
		}
	}
	it.RollbackBy = &by
	return true, nil
}

// recoveredNoteStub 与 store.recoveredNote 同口径。
const recoveredNoteStub = "[结果未定] 上次执行途中服务重启或结果没记上，这条语句可能已经在目标库生效，只是结果没有记上。" +
	"执行之前请先到目标库核实；重新执行会让语句再跑一遍。"

func (m *memTickets) RecoverItem(_ context.Context, id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recoverItemCalls++
	t, it, ok := m.item(id)
	if !ok || it.Status != model.TicketExecuting {
		return false, nil
	}
	it.Status = model.TicketApproved
	// 与 store 一致：**追加**而不是仅在为空时写，历史报错要留着
	it.ExecError = strings.TrimSpace(recoveredNoteStub + "\n" + it.ExecError)
	// 与 store 一致：父单停在 executing 时顺手重算
	if t.Status == model.TicketExecuting {
		t.Status = deriveStatus(t)
	}
	return true, nil
}

// skipRollbackNoteStub 与 store.skipRollbackNote 同口径：前端按前缀 "[无需回滚]" 判断。
const skipRollbackNoteStub = "[无需回滚] DBA 已到目标库核实：前向语句没有生效，没有需要撤回的改动。"

func (m *memTickets) SkipItemRollback(_ context.Context, id, by int64, note string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, it, ok := m.item(id)
	if !ok {
		return store.ErrTicketNotFound
	}
	if !it.ExecUnknown || (it.Status != model.TicketFailed && it.Status != model.TicketRollbackFailed) {
		return store.ErrTicketState
	}
	now := time.Now()
	it.Status, it.RollbackAt, it.RollbackBy, it.RollbackAffectedRows, it.RollbackError =
		model.TicketRolledBack, &now, &by, 0, skipRollbackNoteStub+" "+note
	return nil
}

func (m *memTickets) UpdateItemRollback(_ context.Context, id int64, rollbackSQL, source, warning string, snap []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, it, ok := m.item(id)
	if !ok {
		return store.ErrTicketNotFound
	}
	if it.Status != model.TicketExecuted {
		return store.ErrTicketState
	}
	if rollbackSQL != "" {
		it.RollbackSQL = rollbackSQL
	}
	if warning != "" {
		it.RollbackWarning = warning
	}
	it.RollbackSource = source
	if len(snap) > 0 {
		it.Snapshot = snap
	}
	return nil
}

func (m *memTickets) FinishItemRollback(ctx context.Context, id, by int64, affected int64, rollbackErr string) error {
	return retryPersist(func() error { return m.finishRollbackOnce(ctx, id, by, affected, rollbackErr) })
}

func (m *memTickets) finishRollbackOnce(_ context.Context, id, by int64, affected int64, rollbackErr string) error {
	if err := m.takeTransient(); err != nil {
		return err
	}
	if m.rollbackErr != nil {
		return m.rollbackErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, it, ok := m.item(id)
	if !ok {
		return store.ErrTicketNotFound
	}
	if it.RollbackBy == nil || *it.RollbackBy != by {
		return store.ErrTicketState
	}
	// 首次回滚从 executed（或结果未定的 failed）起，重试从 rollback_failed 起
	if !(it.Status == model.TicketExecuted || it.Status == model.TicketRollbackFailed || (it.Status == model.TicketFailed && it.ExecUnknown)) {
		return store.ErrTicketState
	}
	now := time.Now()
	it.RollbackAt, it.RollbackAffectedRows, it.RollbackError = &now, affected, rollbackErr
	if rollbackErr == "" {
		it.Status = model.TicketRolledBack
	} else {
		it.Status = model.TicketRollbackFailed
	}
	return nil
}

// takeTransient 模拟 store.persistRetry：failOnce 只让第一次落库失败，随后清掉。
// 它被刻意放在两次尝试之间——调用方会为存储层故障再调一次，与 store 的实现对齐；
// 只有两次都失败才算真的没记上。
func (m *memTickets) takeTransient() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finishCalls++
	if m.failOnce != nil {
		err := m.failOnce
		m.failOnce = nil
		return err
	}
	return nil
}

// retryPersist 与 store.persistRetry 同口径：存储层故障再试一次。
func retryPersist(fn func() error) error {
	err := fn()
	if err == nil {
		return nil
	}
	return fn()
}

// changeUsers 给 alice / bob 分配不同的 uid：工单测试需要区分「自己提交的」与
// 「别人提交的」两张单子（自审已放开，但审批人与申请人仍是两个不同身份）。
// 共享的 memUsers 把所有用户都当成 uid=1，分不出这两者。
type changeUsers struct {
	passwords map[string]string
	role      string
}

func (m *changeUsers) FindByUsername(_ context.Context, username string) (int64, string, string, error) {
	pw, ok := m.passwords[username]
	if !ok {
		return 0, "", "", model.ErrLoginUserNotFound
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return 0, "", "", err
	}
	uid := int64(1) // alice
	if username == "bob" {
		uid = 2
	}
	role := m.role
	if role == "" {
		role = "developer"
	}
	return uid, hash, role, nil
}

// changeStub 是可写的 adapter 替身：记录执行过的语句，返回预设结果。
type changeStub struct {
	// snapshotRows 是「执行前取原值」那条 SELECT 返回的行；nil 表示命中了零行。
	snapshotRows [][]any
	// tableMissing 为 true 时模拟「读不到表结构」（表名写错 / 账号看不到这张表）。
	tableMissing bool
	// keyCount 是读回的主键个数（模拟 MySQL 的 LAST_INSERT_ID 推算）。
	keyCount int
	readOnly bool
	execErr  error
	affected int64
	// failOn 非 nil 时，语句包含该子串即返回 execErr，用于模拟「第 N 条失败」。
	failOn string
	// failAlso 非 nil 时，语句包含该子串同样返回 execErr，但不阻塞（见 ExecInDatabase）。
	failAlso string
	// delay 让每次执行阻塞一会儿，用来验证「预算不该在语句之前就开始算」。
	delay time.Duration
	// panicOnExec 为 true 时在语句执行途中 panic：模拟连接池空指针、驱动内部越界。
	// 用来验证定时路径的 recover 兜底——它没有 gin，没人替它兜。
	panicOnExec bool
	got   []string
}

func (s *changeStub) Ping(context.Context) error                           { return nil }
func (s *changeStub) ListDatabases(context.Context) ([]string, error)      { return nil, nil }
func (s *changeStub) ListTables(context.Context, string) ([]string, error) { return nil, nil }
func (s *changeStub) Query(context.Context, string, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (s *changeStub) QueryWithArgs(context.Context, string, []any, int) (*adapter.QueryResult, error) {
	return nil, nil
}
func (s *changeStub) Close() error { return nil }

// TableMeta 提供表结构：只有 snapshotRows 非空时才认为「读到了表」。
func (s *changeStub) TableMeta(_ context.Context, schema, table string) (*adapter.TableMeta, error) {
	if s.tableMissing {
		return nil, fmt.Errorf("table not found in stub")
	}
	return &adapter.TableMeta{
		Schema:    schema,
		Table:     table,
		Qualified: "`" + schema + "`.`" + table + "`",
		Quote:     func(v string) string { return "`" + v + "`" },
		Columns:   []adapter.ColumnMeta{{Name: "id", DataType: "int"}, {Name: "v", DataType: "varchar"}},
		Key:       []string{"id"},
	}, nil
}

// QueryInDatabaseWithArgs 只服务快照那条 SELECT：返回预置的行。
func (s *changeStub) QueryInDatabaseWithArgs(context.Context, string, string, []any, int) (*adapter.QueryResult, error) {
	res := &adapter.QueryResult{Columns: []string{"id", "v"}}
	for _, r := range s.snapshotRows {
		res.Rows = append(res.Rows, r)
	}
	res.RowCount = len(res.Rows)
	return res, nil
}

// LastInsertKeys 模拟 MySQL 的自增主键：返回从 1 起的 keyCount 个。
func (s *changeStub) LastInsertKeys(context.Context, string, string, int) ([]string, error) {
	out := make([]string, 0, s.keyCount)
	for i := 1; i <= s.keyCount; i++ {
		out = append(out, strconv.Itoa(i))
	}
	return out, nil
}

// AutoIncrementSeq 模拟「执行前的自增起点」：替身里固定从 1 开始。
func (s *changeStub) AutoIncrementSeq(context.Context, string, string, string) (int64, bool, error) {
	if s.keyCount <= 0 {
		return 0, false, nil
	}
	return 1, true, nil
}

// ExecInsertAndSeq 模拟「同一条连接上读起点 → 执行」：起点固定 0（新会话的 LAST_INSERT_ID），
// 与真实 MySQL 一致；区间由调用方按受影响行数推。
func (s *changeStub) ExecInsertAndSeq(ctx context.Context, db, sqlText, schema, table, keyColumn string) (int64, int64, bool, error) {
	s.got = append(s.got, sqlText)
	if s.readOnly {
		return 0, 0, false, adapter.ErrReadOnlyAccount
	}
	if s.failOn != "" && strings.Contains(sqlText, s.failOn) {
		return 0, 0, false, s.execErr
	}
	if s.keyCount <= 0 {
		// 主键不是自增列：照样执行，但不给序列
		return s.affected, 0, false, nil
	}
	return s.affected, 0, true, nil
}

func (s *changeStub) InsertStep(context.Context, string) (int64, error) { return 1, nil }

// LastInsertRange 模拟「执行后的区间」：起点 1，终点 keyCount。
func (s *changeStub) LastInsertRange(_ context.Context, _, _ string, from int64) (int64, int64, bool, error) {
	if s.keyCount <= 0 || from <= 0 {
		return 0, 0, false, nil
	}
	return from, int64(s.keyCount), true, nil
}

func (s *changeStub) ProbeWrite(context.Context) error {
	if s.readOnly {
		return adapter.ErrReadOnlyAccount
	}
	return nil
}

func (s *changeStub) ExecInDatabase(ctx context.Context, _, sql string) (int64, error) {
	s.got = append(s.got, sql)
	if s.panicOnExec {
		panic("stub: simulated driver crash")
	}
	if s.delay > 0 && (s.failOn == "" || strings.Contains(sql, s.failOn)) {
		// 与真实驱动一致：超时 / 取消时带着 ctx 的错误返回，没有结果可报。
		// 设了 failOn 时只有命中的语句阻塞：同批里其余语句要在超时之内正常跑完。
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	// failAlso：也返回 execErr，但**不阻塞**。用来让回滚语句「明确报错」而不是「超时」——
	// 前向与回滚用同一个 Service.Timeout，都阻塞的话回滚也会变成结果未定。
	failing := s.failOn == "" || strings.Contains(sql, s.failOn) ||
		(s.failAlso != "" && strings.Contains(sql, s.failAlso))
	if !failing {
		return s.affected, nil
	}
	return s.affected, s.execErr
}

type changeFixture struct {
	tickets *memTickets
	stub    *changeStub
	enf     *recordingEnforcer
	datasrc *memDatasources
	handler *ChangeTicketHandler
	engine  *gin.Engine
	// factoryErr 非 nil 时 AdapterFactory 直接失败（连不上目标库）
	factoryErr error
}

func newChangeFixture(t *testing.T, role string, readOnly bool) *changeFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &changeFixture{
		tickets: newMemTickets(),
		stub:    &changeStub{readOnly: readOnly, affected: 5},
		enf:     &recordingEnforcer{allowed: true},
		datasrc: &memDatasources{items: []model.Datasource{
			{ID: 1, Name: "mysql主库", Type: model.TypeMySQL},
			{ID: 2, Name: "redis", Type: model.TypeRedis},
		}},
	}
	issuer := auth.NewTokenIssuer("test-secret", time.Hour)
	f.handler = &ChangeTicketHandler{
		Tickets: f.tickets,
		Datasrc: f.datasrc,
		Factory: legacyFactory(func(int64) (adapter.Adapter, error) {
			if f.factoryErr != nil {
				return nil, f.factoryErr
			}
			return f.stub, nil
		}),
		Service:  &changesvc.Service{Timeout: time.Second},
		Enforcer: f.enf,
	}
	f.engine = NewRouter(Deps{
		Issuer:      issuer,
		AuthHandler: &AuthHandler{Users: &changeUsers{passwords: map[string]string{"alice": "correct", "bob": "correct"}, role: role}, Issuer: issuer},
		Change:      f.handler,
	})
	return f
}

// doRaw 与 do 同一条请求链路，但把响应原样交回。
//
// do 会把 body 解析成 map 后丢弃原文，于是「不该有任何响应体」这类断言
// 在调用方拿不到证据：空 body 与非法 JSON 都解析成 nil map，
// 和被吞掉的错误分辨不开。要守「取消时不写响应体」就必须看原始字节。
func (f *changeFixture) doRaw(t *testing.T, token, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	return w
}

// doWithCtx 与 doRaw 同一条请求链路，但让调用方指定请求 ctx。
//
// 用来构造「请求上下文已经结束」的场景：关页面 / 客户端断开时 server 的
// cancelCtx 就是这样（HTTP/2 下 Errors() 里还会有取消原因）。走真实 gin 引擎
// 而不是直接调 writePromoteError，是因为要守的不变量跨了
// auditPromoteDenied 与 writePromoteError 两处使用点。
func (f *changeFixture) doWithCtx(t *testing.T, ctx context.Context, token, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	return w
}

func (f *changeFixture) do(t *testing.T, token, method, path, body string) (int, map[string]any) {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// seed 用 alice（uid=1）提交一张工单（可多条语句，平台生成回滚），返回父单 id。
func seed(f *changeFixture, t *testing.T, sqls ...string) int64 {
	t.Helper()
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	body := `{"datasource_id":1,"database":"shop","description":"上线","statements":[` +
		strings.Join(mapStatements(sqls), ",") + `]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("seed status = %d, body = %v", code, resp)
	}
	return int64(resp["id"].(float64))
}

// seedDirect 在替身里直接建一张工单（不经 HTTP 提交链路）：DDL、手写回滚语句等
// 过不了提交校验的语句，执行 / 回滚链路仍要能处理（历史工单里就有）。
// 每条语句给一对 {sql, rollback}；uid 指定提交人（uid=1 是 alice）。
func seedDirect(t *testing.T, m *memTickets, uid int64, stmts ...[2]string) int64 {
	t.Helper()
	tk := &model.ChangeTicket{
		UserID: uid, DatasourceID: 1, Database: "shop", Description: "改配置",
	}
	sqls := make([]string, 0, len(stmts))
	for _, p := range stmts {
		sqls = append(sqls, p[0])
		tk.Items = append(tk.Items, model.ChangeTicketItem{SQLText: p[0], RollbackSQL: p[1]})
	}
	tk.SQLText = strings.Join(sqls, ";\n")
	id, err := m.CreateTicket(context.Background(), tk)
	if err != nil {
		t.Fatalf("seed direct: %v", err)
	}
	return id
}

func mapStatements(sqls []string) []string {
	out := make([]string, 0, len(sqls))
	for _, s := range sqls {
		out = append(out, fmt.Sprintf(`{"sql_text":%q}`, s))
	}
	return out
}

// bobToken 以 bob（uid=2，同角色）登录：审批 / 执行 alice 提交的工单要用别人。
func bobToken(f *changeFixture, t *testing.T) string {
	t.Helper()
	return loginAndGetToken(t, f.engine, "bob", "correct")
}

// itemOf 从替身里取父单的第 seq 条子单（seq 从 1 起）。
func itemOf(t *testing.T, m *memTickets, ticketID int64, seq int) model.ChangeTicketItem {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	tk := m.items[ticketID]
	if tk == nil || seq < 1 || seq > len(tk.Items) {
		t.Fatalf("ticket %d has no item %d", ticketID, seq)
	}
	return tk.Items[seq-1]
}

// results 解析响应里的逐条结果。
func results(t *testing.T, resp map[string]any) []map[string]any {
	t.Helper()
	raw, _ := resp["results"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

const validTicket = `{"datasource_id":1,"database":"shop","description":"改配置：运营要求",` +
	`"sql_text":"UPDATE cfg SET v = 2 WHERE id = 1","rollback_sql":"UPDATE cfg SET v = 1 WHERE id = 1"}`

// 提交校验：单条里塞多条语句要报条数；DROP TABLE 要拒；Redis 要拒。
func TestChangeTicket_Create_Validation(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		want     int
		contains string
	}{
		{"单条里塞多条语句", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1; UPDATE b SET y = 2;","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "当前包含 2 条；请改用逐条填写"},
		{"DROP TABLE", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"DROP TABLE a","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "DROP TABLE"},
		// 回滚语句不再由任何人填写：只校验变更语句本身
		{"只给变更语句即可", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1"}`, http.StatusCreated, ""},
		// 旧调用方带来的 rollback_sql 被忽略，不会覆盖平台自动生成的语句
		{"旧的 rollback_sql 被忽略", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusCreated, ""},
		{"旧的 rollback_sql 不合法也忽略", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1","rollback_sql":"TRUNCATE TABLE a"}`, http.StatusCreated, ""},
		// 「不支持的类型」现在不再存在：四种数据源都能提工单。这条改测「语句形态与类型不匹配」，
		// Redis 上写 SQL 会被命令白名单拒掉。
		{"Redis 上写 SQL", `{"datasource_id":2,"database":"0","description":"t","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "Redis 变更命令不合法"},
		{"缺说明", `{"datasource_id":1,"database":"shop","sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "变更说明"},
		// statements 形式
		{"第 2 条语句为空", `{"datasource_id":1,"database":"shop","description":"t","statements":[{"sql_text":"UPDATE a SET x = 1"},{"sql_text":"  "}]}`, http.StatusBadRequest, "第 2 条"},
		{"第 2 条是 DROP TABLE", `{"datasource_id":1,"database":"shop","description":"t","statements":[{"sql_text":"UPDATE a SET x = 1","rollback_sql":"UPDATE a SET x = 0"},{"sql_text":"DROP TABLE b","rollback_sql":"SELECT 1"}]}`, http.StatusBadRequest, "第 2 条"},
		{"超过上限", `{"datasource_id":1,"database":"shop","description":"t","statements":[` + strings.Repeat(`{"sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"},`, maxChangeBatch+1) + `{"sql_text":"UPDATE a SET x = 1","rollback_sql":"SELECT 1"}]}`, http.StatusBadRequest, "一次最多提交"},
		{"未传 statements 时按单条处理", validTicket, http.StatusCreated, ""},
		{"statements 为空数组时回退到单条", `{"datasource_id":1,"database":"shop","description":"t","statements":[],"sql_text":"UPDATE a SET x = 1"}`, http.StatusCreated, ""},
		{"两种写法同时给", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1","statements":[{"sql_text":"UPDATE b SET y = 2"}]}`, http.StatusBadRequest, "只能用一种写法"},
		// 结构变更只放开「新增字段」与「建表」：其余 DDL 生成不了回滚，提交时就拒
		{"ALTER 删列不支持", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"ALTER TABLE a DROP COLUMN b"}`, http.StatusBadRequest, "不支持「DROP」"},
		{"CREATE TABLE IF NOT EXISTS 不支持", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"CREATE TABLE IF NOT EXISTS b (id INT)"}`, http.StatusBadRequest, "IF NOT EXISTS"},
		{"CREATE INDEX 无名不支持", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"CREATE INDEX ON a (x)"}`, http.StatusBadRequest, "显式写索引名"},
		{"ADD INDEX 无名不支持", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"ALTER TABLE a ADD INDEX (x)"}`, http.StatusBadRequest, "显式写索引名"},
		{"MySQL 不支持 CONCURRENTLY 建索引", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"CREATE INDEX CONCURRENTLY i ON a (x)"}`, http.StatusBadRequest, "MySQL 不支持"},
		{"CREATE INDEX IF NOT EXISTS 不支持", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"CREATE INDEX IF NOT EXISTS i ON a (x)"}`, http.StatusBadRequest, "IF NOT EXISTS"},
		{"加索引与删列混写", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"ALTER TABLE a ADD INDEX i (x), DROP COLUMN y"}`, http.StatusBadRequest, "不支持「DROP」"},
		{"可执行注释", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"ALTER TABLE a ADD COLUMN x INT /*!40101 , DROP COLUMN y */"}`, http.StatusBadRequest, "可执行注释"},
		{"重复索引名", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"ALTER TABLE a ADD INDEX i (x), ADD INDEX i (y)"}`, http.StatusBadRequest, "重复新增"},
		{"MySQL 索引名大小写不同也算重复", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"ALTER TABLE a ADD INDEX I (x), ADD INDEX i (y)"}`, http.StatusBadRequest, "重复新增"},
		{"ON DUPLICATE KEY UPDATE 提交时拒", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"INSERT INTO a (id, v) VALUES (1, 'x') ON DUPLICATE KEY UPDATE v = 'y'"}`, http.StatusBadRequest, "ON DUPLICATE KEY UPDATE"},
		{"REPLACE INTO 提交时拒", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"REPLACE INTO a (id, v) VALUES (1, 'x')"}`, http.StatusBadRequest, "REPLACE INTO"},
		{"多条里第 2 条是不支持的 DDL", `{"datasource_id":1,"database":"shop","description":"t","statements":[{"sql_text":"CREATE TABLE b (id INT)"},{"sql_text":"ALTER TABLE a ADD FOREIGN KEY (x) REFERENCES t (id)"}]}`, http.StatusBadRequest, "第 2 条"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newChangeFixture(t, "developer", false)
			code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", c.body)
			if code != c.want {
				t.Fatalf("status = %d, body = %v", code, body)
			}
			if c.contains != "" && !strings.Contains(body["error"].(string), c.contains) {
				t.Fatalf("error = %q, want contains %q", body["error"], c.contains)
			}
			if c.want != http.StatusCreated && len(f.tickets.items) != 0 {
				t.Fatal("invalid ticket must not be stored")
			}
		})
	}
}

// 变更说明只有一栏：description 是唯一来源；老的 title / reason 只为兼容保留，
// 两者都不带时才用它兜底拼成一段，且解释器不把它当成两栏。
func TestChangeTicket_Create_DescriptionOnly(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "只给 description",
			body: `{"datasource_id":1,"database":"shop","description":"清一次缓存","sql_text":"UPDATE a SET x = 1"}`,
			want: "清一次缓存",
		},
		{
			name: "老调用方只带 title",
			body: `{"datasource_id":1,"database":"shop","title":"清缓存","sql_text":"UPDATE a SET x = 1"}`,
			want: "清缓存",
		},
		{
			name: "老调用方带 title 与 reason",
			body: `{"datasource_id":1,"database":"shop","title":"清缓存","reason":"运营要求","sql_text":"UPDATE a SET x = 1"}`,
			want: "清缓存：运营要求",
		},
		{
			name: "description 优先于老字段",
			body: `{"datasource_id":1,"database":"shop","description":"以这个为准","title":"旧标题","reason":"旧原因","sql_text":"UPDATE a SET x = 1"}`,
			want: "以这个为准",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newChangeFixture(t, "developer", false)
			code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", c.body)
			if code != http.StatusCreated {
				t.Fatalf("status = %d, body = %v", code, body)
			}
			tk := f.tickets.items[int64(body["id"].(float64))]
			if tk.Description != c.want {
				t.Fatalf("description = %q, want %q", tk.Description, c.want)
			}
		})
	}
}

// 说明超长要拒：审批人看到的第一屏就是它，2000 字是上限。
func TestChangeTicket_Create_DescriptionTooLong(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	body := `{"datasource_id":1,"database":"shop","description":"` + strings.Repeat("很", maxDescriptionRunes+1) +
		`","sql_text":"UPDATE a SET x = 1"}`
	code, resp := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusBadRequest || !strings.Contains(resp["error"].(string), "变更说明") {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
}

// 开发者提交必须先过库级查询授权（Create 的安全门禁，handler.go 约 196-210）：
// 未授权回 400（不是 403，前端把 403 当掉线会强制重登）；鉴权器未配置回 503；
// 管理角色不走这条门禁。
func TestChangeTicket_Create_Permission(t *testing.T) {
	valid := `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1"}`
	t.Run("未授权的库", func(t *testing.T) {
		f := newChangeFixture(t, "developer", false)
		f.enf.allowed = false
		code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", valid)
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), "没有查询授权") {
			t.Fatalf("code = %d, body = %v", code, body)
		}
		if len(f.tickets.items) != 0 {
			t.Fatal("unauthorized ticket must not be stored")
		}
	})
	t.Run("鉴权器未配置", func(t *testing.T) {
		f := newChangeFixture(t, "developer", false)
		f.handler.Enforcer = nil
		code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", valid)
		// 503 而不是 500：装配缺失是部署问题，与用户输入无关；
		// 前端据 503 提示「服务暂不可用」，而不是「你填错了」。
		if code != http.StatusServiceUnavailable {
			t.Fatalf("code = %d, body = %v", code, body)
		}
	})
	t.Run("DBA 免授权", func(t *testing.T) {
		f := newChangeFixture(t, "dba", false)
		f.enf.allowed = false
		code, body := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", valid)
		if code != http.StatusCreated {
			t.Fatalf("privileged role must skip the authorization gate, code = %d, body = %v", code, body)
		}
	})
}

// 四种数据源都能提交工单：类型不再被拒，语句形态按类型分别校验（需要手写回滚）。
func TestChangeTicket_Create_AllDatasourceTypes(t *testing.T) {
	ds := &memDatasources{items: []model.Datasource{
		{ID: 1, Name: "pg", Type: model.TypePostgreSQL},
		{ID: 2, Name: "redis", Type: model.TypeRedis},
		{ID: 3, Name: "mongo", Type: model.TypeMongoDB},
		{ID: 4, Name: "mysql", Type: model.TypeMySQL},
	}}
	f := newChangeFixture(t, "developer", false)
	f.datasrc = ds
	f.handler.Datasrc = ds
	// Redis 的变更链路需要 RedisFactory（真实装配里是复用的客户端）；
	// 这里给一个不会真的连库的执行器：提交阶段只用到写权限探测（替身返回可写），
	// 真正执行 Redis 命令的行为在 changesvc / redisq 的测试里覆盖。
	// 替身记下收到的 db 号：数据源不绑定 db，工单填的 database 必须变成连接的 db。
	var gotRedisDB int
	redisFactoryCalled := false
	f.handler.RedisFactory = func(_ context.Context, _ int64, db int) (*RedisTarget, error) {
		gotRedisDB = db
		redisFactoryCalled = true
		// 生产环境这里是 redisq.QueryService（包着复用的客户端）。测试不连库，
		// 但**必须让快照采集返回可用结果**：提交阶段对 Redis 走的是「任何 key 没采到
		// 就整单拒绝」的 fail-closed 逻辑，用 nil 客户端会让每张 Redis 工单都被判成
		// 「没读到原值」，测试就只剩「怎么都提交不了」一种结果，提交路径等于没测。
		// 替身把每个 key 报成「原本不存在」——回滚就是一条 DEL，与新建 key 的真实语义一致。
		// 客户端本体必须是非 nil 的 *redisq.Client：它不会真的连库（没有 rdb），
		// 写权限探测与快照都返回 nil 走「不拦 / 无快照」分支，提交路径只校验语句与 db 号。
		return &RedisTarget{Query: fakeRedisSnapshotService{redisq.NewQueryService(nil, 0)}},
			nil
	}

	// wantErr：400 时响应里必须出现的文案（证明是 Create 里的校验拦的，
	// 不是后面 Open 解析失败兜住的——两道校验叠在一起，只断 400 是假绿）。
	// wantStoredDB：201 时工单落库的 database（验证归一化）。
	cases := []struct {
		name          string
		body          string
		status        int
		wantErr       string
		wantStoredDB  string
		wantFactoryDB int
	}{
		{"postgresql", `{"datasource_id":1,"database":"public","db_name":"shop","description":"t","sql_text":"UPDATE cfg SET v = 1 WHERE id = 1","rollback_sql":"UPDATE cfg SET v = 0 WHERE id = 1"}`, http.StatusCreated, "", "public", -1},
		{"redis", `{"datasource_id":2,"database":"3","description":"t","sql_text":"SET a 1\nHSET h f v","rollback_sql":"DEL a"}`, http.StatusCreated, "", "3", 3},
		// db 号归一：前导零对库级授权 ds:<id>:3:* 才对得上，落库与展示也只留 "3"
		{"redis db 号前导零归一", `{"datasource_id":2,"database":"03","description":"t","sql_text":"SET a 1","rollback_sql":"DEL a"}`, http.StatusCreated, "", "3", 3},
		// db 号由申请人选，必须是纯十进制非负整数。下面几条在 Create 里就拒，
		// 连接一次都不该建（wantFactoryDB = -1 表示工厂未被调用）。
		{"redis db 号不是整数", `{"datasource_id":2,"database":"abc","description":"t","sql_text":"SET a 1","rollback_sql":"DEL a"}`, http.StatusBadRequest, "Redis 的目标库是 db 号", "", -1},
		{"redis db 号是负数", `{"datasource_id":2,"database":"-1","description":"t","sql_text":"SET a 1","rollback_sql":"DEL a"}`, http.StatusBadRequest, "Redis 的目标库是 db 号", "", -1},
		// 带路径前缀的写法：宽松解析会取尾段 5，而授权对象拼的是原始串
		// （"3:x/5" 能命中 ds:<id>:3:*），两者指向不同的 db。必须整体拒绝。
		{"redis db 号带路径前缀", `{"datasource_id":2,"database":"3:x/5","description":"t","sql_text":"SET a 1","rollback_sql":"DEL a"}`, http.StatusBadRequest, "Redis 的目标库是 db 号", "", -1},
		{"redis db 号超出范围", `{"datasource_id":2,"database":"99999999999999999999","description":"t","sql_text":"SET a 1","rollback_sql":"DEL a"}`, http.StatusBadRequest, "Redis 的 db 号超出范围", "", -1},
		{"mongodb", `{"datasource_id":3,"database":"shop","description":"t","sql_text":"db.users.updateOne({\"_id\": 1}, {\"$set\": {\"a\": 2}})","rollback_sql":"db.users.updateOne({\"_id\": 1}, {\"$set\": {\"a\": 1}})"}`, http.StatusCreated, "", "shop", -1},
		{"mysql", `{"datasource_id":4,"database":"shop","description":"t","sql_text":"UPDATE cfg SET v = 1 WHERE id = 1","rollback_sql":"UPDATE cfg SET v = 0 WHERE id = 1"}`, http.StatusCreated, "", "shop", -1},
		// 命令不在白名单 / 操作不受支持
		{"redis 只读命令", `{"datasource_id":2,"database":"3","description":"t","sql_text":"GET a","rollback_sql":"DEL a"}`, http.StatusBadRequest, "", "", -1},
		{"redis 清库", `{"datasource_id":2,"database":"3","description":"t","sql_text":"FLUSHALL","rollback_sql":"DEL a"}`, http.StatusBadRequest, "", "", -1},
		{"mongo aggregate", `{"datasource_id":3,"database":"shop","description":"t","sql_text":"db.users.aggregate([])","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "", "", -1},
		{"mongo 无条件删除", `{"datasource_id":3,"database":"shop","description":"t","sql_text":"db.users.deleteMany({})","rollback_sql":"SELECT 1"}`, http.StatusBadRequest, "", "", -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotRedisDB, redisFactoryCalled = -1, false
			token := loginAndGetToken(t, f.engine, "alice", "correct")
			code, body := f.do(t, token, http.MethodPost, "/api/v1/change-tickets", c.body)
			if code != c.status {
				t.Fatalf("status = %d, body = %v", code, body)
			}
			if c.wantErr != "" {
				if msg, _ := body["error"].(string); !strings.Contains(msg, c.wantErr) {
					t.Errorf("error = %q, 应包含 %q（要由 Create 里的校验拦住，而不是等到建连接）", msg, c.wantErr)
				}
			}
			if c.wantFactoryDB != -1 && gotRedisDB != c.wantFactoryDB {
				t.Errorf("Redis 连接拿到的 db = %d, want %d（工单填的 db 号）", gotRedisDB, c.wantFactoryDB)
			}
			if c.wantFactoryDB == -1 && redisFactoryCalled {
				t.Errorf("这条用例不应构造 Redis 连接，实际拿到 db = %d", gotRedisDB)
			}
			if c.wantStoredDB != "" {
				id := int64(body["id"].(float64))
				if got := f.tickets.items[id].Database; got != c.wantStoredDB {
					t.Errorf("工单落库的 database = %q, want %q", got, c.wantStoredDB)
				}
			}
		})
	}
}

// 执行与回滚必须落在工单自己的 db 上。
//
// 提交阶段的 db 传递有 Create 用例兜着，这里是另一半：执行 / 回滚阶段没有请求参数，
// db 只能来自父单的 database。漏传的话会「在 db 3 采集快照、往 db 0 写入」，
// 而且别的测试一条都不会红。
func TestChangeTicket_Redis_ExecuteAndRollbackUseTicketDb(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	var gotDBs []int
	f.handler.RedisFactory = func(_ context.Context, _ int64, db int) (*RedisTarget, error) {
		gotDBs = append(gotDBs, db)
		// 记下 db 后立刻失败：测试不连库，Open 返回错误即「一条都没发出去」，
		// 工单落 failed，不碰 nil 客户端。
		return nil, errors.New("test: stop before connecting")
	}
	id, err := f.tickets.CreateTicket(context.Background(), &model.ChangeTicket{
		UserID: 1, DatasourceID: 2, Database: "3", Description: "改缓存",
		Items: []model.ChangeTicketItem{{SQLText: "SET a 1", RollbackSQL: "DEL a"}},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	bob := bobToken(f, t)

	// 审批即自动执行：执行阶段打开的连接必须是 db 3
	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	if len(gotDBs) != 1 || gotDBs[0] != 3 {
		t.Fatalf("执行阶段打开的 db = %v, want [3]", gotDBs)
	}

	// 把子单标成已生效、父单标成已执行，再整单回滚：回滚同样必须打开 db 3
	f.tickets.mu.Lock()
	tk := f.tickets.items[id]
	tk.Status = model.TicketExecuted
	tk.Items[0].Status = model.TicketExecuted
	f.tickets.mu.Unlock()
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusOK {
		t.Fatalf("rollback = %d %v", code, body)
	}
	if len(gotDBs) != 2 || gotDBs[1] != 3 {
		t.Fatalf("回滚阶段打开的 db = %v, want [3 3]", gotDBs)
	}
}

// 存量工单：db 号是提交入口归一之前的写法（"x/3"），或手工改库写进来的。
//
// 执行必须按「没有执行」停下、不建连接：授权判定与快照记录都是按原串做的，
// 拿 ParseDBIndex 取尾段去连等于换了个目标。回滚不拦——数据已经改进去了，
// 无论当初怎么记的，必须还能撤回（按尾段 3 连）。
func TestChangeTicket_Redis_LegacyDbStopsExecuteButAllowsRollback(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	var gotDBs []int
	f.handler.RedisFactory = func(_ context.Context, _ int64, db int) (*RedisTarget, error) {
		gotDBs = append(gotDBs, db)
		return nil, errors.New("test: stop before connecting")
	}
	id, err := f.tickets.CreateTicket(context.Background(), &model.ChangeTicket{
		UserID: 1, DatasourceID: 2, Database: "cache/3", Description: "旧工单",
		Items: []model.ChangeTicketItem{{SQLText: "SET a 1", RollbackSQL: "DEL a"}},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	bob := bobToken(f, t)

	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	if len(gotDBs) != 0 {
		t.Fatalf("db 号不规范时不应建连接，实际打开了 %v", gotDBs)
	}
	it := itemOf(t, f.tickets, id, 1)
	if it.Status != model.TicketFailed || !strings.Contains(it.ExecError, "[没有执行]") || !strings.Contains(it.ExecError, "db 号") {
		t.Fatalf("子单 = %s, err = %q（应 failed 且说明 db 号不规范、没有执行）", it.Status, it.ExecError)
	}

	// 标成已生效后回滚：必须照样打开连接（取尾段 3）
	f.tickets.mu.Lock()
	tk := f.tickets.items[id]
	tk.Status = model.TicketExecuted
	tk.Items[0].Status = model.TicketExecuted
	f.tickets.mu.Unlock()
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusOK {
		t.Fatalf("rollback = %d %v", code, body)
	}
	if len(gotDBs) != 1 || gotDBs[0] != 3 {
		t.Fatalf("回滚阶段应按尾段连 db 3，实际 %v", gotDBs)
	}
}

// 平台能自动生成回滚时，回滚语句可以不填：子单上会带上来源标记与采集到的快照，
// 这条 INSERT 的主键要等执行后才读得到，所以先留空（rollback_source=none）。
func TestChangeTicket_Create_AutoRollback(t *testing.T) {
	// 用 dba 角色：后面的审批（= 执行）要过角色门禁
	f := newChangeFixture(t, "dba", false)
	f.datasrc.items = []model.Datasource{
		{ID: 1, Name: "mysql主库", Type: model.TypeMySQL},
		{ID: 5, Name: "pg", Type: model.TypePostgreSQL},
	}
	alice := loginAndGetToken(t, f.engine, "alice", "correct")

	// 表结构与「命中的行」都由替身提供：update 能自动生成回滚，insert 要等执行后补。
	f.stub.snapshotRows = [][]any{{int64(1), "old"}}
	body := `{"datasource_id":1,"database":"shop","description":"改配置",` +
		`"sql_text":"UPDATE cfg SET v = 'new' WHERE id = 1"}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	id := int64(resp["id"].(float64))
	it := itemOf(t, f.tickets, id, 1)
	if it.RollbackSource != model.RollbackAuto || it.RollbackSQL == "" {
		t.Fatalf("item = %+v", it)
	}
	if !strings.Contains(it.RollbackSQL, "WHERE `id` = 1") {
		t.Fatalf("rollback = %q", it.RollbackSQL)
	}
	// 快照落库：回滚要按它生成（含执行前取到的原值）
	if len(it.Snapshot) == 0 || !strings.Contains(string(it.Snapshot), "'old'") {
		t.Fatalf("snapshot = %s (warn %q)", it.Snapshot, it.RollbackWarning)
	}

	// INSERT：表结构读得到、主键由数据库生成 → 提交时先留空，执行后补
	f.stub.keyCount = 2
	// 之前那条 UPDATE 用的是 affected=5，这里改回 2 行让「读回几个主键」与它对上
	f.stub.affected = 2
	body = `{"datasource_id":1,"database":"shop","description":"插一行",` +
		`"sql_text":"INSERT INTO cfg (v) VALUES ('a'), ('b')"}`
	code, resp = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("insert status = %d, body = %v", code, resp)
	}
	id2 := int64(resp["id"].(float64))
	if it := itemOf(t, f.tickets, id2, 1); it.RollbackSource != model.RollbackNone || it.RollbackSQL != "" {
		t.Fatalf("insert item = %+v (回滚要等执行后读主键)", it)
	}

	// 审批（= 执行）成功后补上回滚语句：DELETE ... WHERE id IN (读回的主键)。
	// bob 与 alice 是两个 uid（uid=2 / uid=1），bob 审批的不是自己的工单。
	bob := bobToken(f, t)
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id2), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("approve = %d %v", code, resp)
	}
	it = itemOf(t, f.tickets, id2, 1)
	if it.RollbackSource != model.RollbackAuto || !strings.HasPrefix(it.RollbackSQL, "DELETE FROM `shop`.`cfg` WHERE `id` IN (") {
		t.Logf("exec log: %v", f.stub.got)
		t.Fatalf("after execute: source=%s rollback=%q status=%s err=%v snap=%s warn=%q",
			it.RollbackSource, it.RollbackSQL, f.tickets.items[id2].Status, resp["error"], it.Snapshot, it.RollbackWarning)
	}
}

// 结构变更：ALTER TABLE ADD COLUMN 与 CREATE TABLE 能提交，回滚由平台按语句本身生成
// （DROP COLUMN / DROP TABLE），不读表结构、不取行快照；审批即执行，整单回滚逆序撤回。
func TestChangeTicket_DDL_AddColumnAndCreateTable(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	f.datasrc.items = []model.Datasource{{ID: 1, Name: "mysql主库", Type: model.TypeMySQL}}
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 表结构与行快照都不该被读：受支持的 DDL 回滚只看语句本身
	f.stub.tableMissing = true
	f.stub.snapshotRows = nil

	body := `{"datasource_id":1,"database":"shop","description":"加列并建表","statements":[` +
		`{"sql_text":"ALTER TABLE cfg ADD COLUMN a INT NOT NULL DEFAULT 0 COMMENT 'x,y', ADD COLUMN b VARCHAR(20)"},` +
		`{"sql_text":"CREATE TABLE cfg_log (id BIGINT PRIMARY KEY, v TEXT)"}]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	id := int64(resp["id"].(float64))
	want := []string{"ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a", "DROP TABLE cfg_log"}
	for seq, w := range want {
		it := itemOf(t, f.tickets, id, seq+1)
		if it.RollbackSource != model.RollbackAuto || it.RollbackSQL != w || it.RollbackWarning != "" {
			t.Fatalf("item %d = %+v", seq+1, it)
		}
		if !strings.Contains(string(it.Snapshot), `"kind":"ddl"`) {
			t.Fatalf("item %d snapshot = %s", seq+1, it.Snapshot)
		}
	}

	// 审批 = 执行：前向语句原样下发；整单回滚按逆序下发平台生成的 DDL
	bob := bobToken(f, t)
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("approve = %d %v", code, resp)
	}
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketRolledBack) {
		t.Fatalf("rollback = %d %v", code, resp)
	}
	executed := []string{
		"ALTER TABLE cfg ADD COLUMN a INT NOT NULL DEFAULT 0 COMMENT 'x,y', ADD COLUMN b VARCHAR(20)",
		"CREATE TABLE cfg_log (id BIGINT PRIMARY KEY, v TEXT)",
		"DROP TABLE cfg_log",
		"ALTER TABLE cfg DROP COLUMN b, DROP COLUMN a",
	}
	if len(f.stub.got) != len(executed) {
		t.Fatalf("executed = %v", f.stub.got)
	}
	for i := range executed {
		if f.stub.got[i] != executed[i] {
			t.Fatalf("executed[%d] = %q, want %q (all: %v)", i, f.stub.got[i], executed[i], f.stub.got)
		}
	}
}

// PostgreSQL 数据源上的索引类结构变更：ADD CONSTRAINT … UNIQUE / CREATE INDEX 走「提交 → 审批执行 → 整单回滚」，
// 回滚按方言生成 DROP CONSTRAINT / DROP INDEX，并核对下发到目标库的语句顺序。
func TestChangeTicket_DDL_Index_Postgres(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	f.datasrc.items = []model.Datasource{{ID: 1, Name: "pg", Type: model.TypePostgreSQL}}
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.stub.tableMissing = true
	body := `{"datasource_id":1,"database":"shop","db_name":"shop","description":"加索引","statements":[` +
		`{"sql_text":"CREATE INDEX idx_a ON cfg (a DESC) WHERE a IS NOT NULL"},` +
		`{"sql_text":"ALTER TABLE cfg ADD COLUMN b int, ADD CONSTRAINT uq_b UNIQUE (b)"}]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	id := int64(resp["id"].(float64))
	want := []string{"DROP INDEX idx_a", "ALTER TABLE cfg DROP CONSTRAINT uq_b, DROP COLUMN b"}
	for seq, w := range want {
		if it := itemOf(t, f.tickets, id, seq+1); it.RollbackSQL != w || it.RollbackWarning != "" || it.RollbackSource != model.RollbackAuto || !strings.Contains(string(it.Snapshot), `"kind":"ddl"`) {
			t.Fatalf("item %d = %+v", seq+1, it)
		}
	}
	bob := bobToken(f, t)
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("approve = %d %v", code, resp)
	}
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketRolledBack) {
		t.Fatalf("rollback = %d %v", code, resp)
	}
	executed := []string{
		"CREATE INDEX idx_a ON cfg (a DESC) WHERE a IS NOT NULL",
		"ALTER TABLE cfg ADD COLUMN b int, ADD CONSTRAINT uq_b UNIQUE (b)",
		"ALTER TABLE cfg DROP CONSTRAINT uq_b, DROP COLUMN b",
		"DROP INDEX idx_a",
	}
	if len(f.stub.got) != len(executed) {
		t.Fatalf("executed = %v", f.stub.got)
	}
	for i := range executed {
		if f.stub.got[i] != executed[i] {
			t.Fatalf("executed[%d] = %q, want %q (all: %v)", i, f.stub.got[i], executed[i], f.stub.got)
		}
	}
}

// 多条语句 = 一张工单：一个父单、N 条子单，seq 从 1 起；详情与列表都带子单；不再有批次字段。
func TestChangeTicket_Create_MultiStatementOneTicket(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	body := `{"datasource_id":1,"database":"shop","description":"上线","statements":[` +
		`{"sql_text":"UPDATE a SET v = 1 WHERE id = 1"},` +
		`{"sql_text":"UPDATE b SET v = 2 WHERE id = 1"}]}`
	code, resp := f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	id := int64(resp["id"].(float64))
	if _, has := resp["batch_id"]; has || resp["ids"] != nil {
		t.Fatalf("response must not carry batch fields: %v", resp)
	}
	tk := f.tickets.items[id]
	if tk.Description != "上线" || len(tk.Items) != 2 || tk.Items[0].Seq != 1 || tk.Items[1].Seq != 2 || len(f.tickets.items) != 1 {
		t.Fatalf("ticket = %+v", tk)
	}
	if tk.SQLText != "UPDATE a SET v = 1 WHERE id = 1;\nUPDATE b SET v = 2 WHERE id = 1" {
		t.Fatalf("parent sql_text = %q", tk.SQLText)
	}

	code, resp = f.do(t, alice, http.MethodGet, fmt.Sprintf("/api/v1/change-tickets/%d", id), "")
	if code != http.StatusOK || len(resp["items"].([]any)) != 2 {
		t.Fatalf("get status = %d, body = %v", code, resp)
	}
	code, resp = f.do(t, alice, http.MethodGet, "/api/v1/change-tickets/mine", "")
	rows, _ := resp["items"].([]any)
	if code != http.StatusOK || len(rows) != 1 || len(rows[0].(map[string]any)["items"].([]any)) != 2 {
		t.Fatalf("mine status = %d, body = %v", code, resp)
	}
}

// 详情只给申请人本人与管理角色：他人一律 404（不是 403，403 会让前端强制重登）。
func TestChangeTicket_GetHidesOthers(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	id := seed(f, t, "UPDATE a SET x = 1")
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	code, resp := f.do(t, bobToken(f, t), http.MethodGet, fmt.Sprintf("/api/v1/change-tickets/%d", id), "")
	if code != http.StatusNotFound {
		t.Fatalf("other developer get = %d, body = %v", code, resp)
	}
	code, _ = f.do(t, alice, http.MethodGet, "/api/v1/change-tickets/999999", "")
	if code != http.StatusNotFound {
		t.Fatalf("missing ticket get = %d", code)
	}
	// 开发者也不能看全部工单（角色门禁，刻意 403）
	code, _ = f.do(t, bobToken(f, t), http.MethodGet, "/api/v1/change-tickets", "")
	if code != http.StatusForbidden {
		t.Fatalf("developer list all = %d", code)
	}
}

// 审批通过即自动执行；非 DBA 不能审；驳回要填原因；允许审批自己提交的工单。
func TestChangeTicket_ReviewAndAutoExecute(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct") // uid=1
	// 自己的单子可以自己驳回（自审不再拦，审计里 reviewer 与申请人相同）
	mine := seedDirect(t, f.tickets, 1, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	code, _ := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/reject", mine), `{"comment":"自己撤回重写"}`)
	if code != http.StatusOK {
		t.Fatalf("self reject status = %d", code)
	}
	if tk := f.tickets.items[mine]; tk.Status != model.TicketRejected || tk.ReviewerID == nil || *tk.ReviewerID != 1 {
		t.Fatalf("self rejected ticket = %s reviewer = %v", tk.Status, tk.ReviewerID)
	}

	// 别人提交的单子
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	p := fmt.Sprintf("/api/v1/change-tickets/%d", id)
	// 驳回必须填原因
	code, _ = f.do(t, alice, http.MethodPost, p+"/reject", `{"comment":""}`)
	if code != http.StatusBadRequest {
		t.Fatalf("reject without comment status = %d", code)
	}

	code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{"comment":"可以"}`)
	if code != http.StatusOK {
		t.Fatalf("approve status = %d, body = %v", code, body)
	}
	if body["status"] != string(model.TicketExecuted) || body["affected_rows"].(float64) != 5 {
		t.Fatalf("approve body = %v", body)
	}
	if len(f.stub.got) != 1 || !strings.HasPrefix(f.stub.got[0], "UPDATE cfg SET v = 2") {
		t.Fatalf("executed sql = %v", f.stub.got)
	}
	// 再执行一次：已被执行，409，且不会第二次连库
	code, _ = f.do(t, alice, http.MethodPost, p+"/execute", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 1 {
		t.Fatalf("re-execute status = %d, exec count = %d", code, len(f.stub.got))
	}

	// 回滚：执行回滚语句，状态 rolled_back；再回滚 409
	code, body = f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketRolledBack) {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if f.stub.got[len(f.stub.got)-1] != "UPDATE cfg SET v = 1 WHERE id = 1" {
		t.Fatalf("rollback sql = %q", f.stub.got[len(f.stub.got)-1])
	}
	code, _ = f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	if code != http.StatusConflict {
		t.Fatalf("re-rollback status = %d", code)
	}
}

// 非 DBA 不能审批（通过 / 驳回都是角色门禁 403）。
// 单独一个用例：自审放开后，「能不能审」只剩角色这一道判据，不能只靠 dba 夹具间接验证。
func TestChangeTicket_ReviewRequiresPrivileged(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct") // uid=1，developer
	// 别人（bob，uid=2）提交的待批工单：排除「自审」这个无关变量，单独验角色门禁
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	p := fmt.Sprintf("/api/v1/change-tickets/%d", id)

	if code, _ := f.do(t, alice, http.MethodPost, p+"/approve", `{}`); code != http.StatusForbidden {
		t.Fatalf("developer approve = %d", code)
	}
	if code, _ := f.do(t, alice, http.MethodPost, p+"/reject", `{"comment":"x"}`); code != http.StatusForbidden {
		t.Fatalf("developer reject = %d", code)
	}
	// 两个请求都被挡下：工单仍是 pending，reviewer 没被写脏
	if tk := f.tickets.items[id]; tk.Status != model.TicketPending || tk.ReviewerID != nil {
		t.Fatalf("ticket touched by non-privileged reviewer: %s %v", tk.Status, tk.ReviewerID)
	}
}

// 审批通过 = 按顺序执行全部语句；中途失败即停，并**自动回滚**此前已生效的语句：
// 父单 rolled_back，后面的保持 approved，结果里带 auto_rollback 标记的行是自动回滚。
func TestChangeTicket_ApproveRunsInOrderAndAutoRollsBack(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	// 回滚语句用 RESTORE <表名>：经 HTTP 提交的零命中工单回滚只是注释说明，不会发到目标库
	id := seedDirect(t, f.tickets, 1,
		[2]string{"UPDATE a SET x = 1 WHERE id = 1", "RESTORE a"},
		[2]string{"UPDATE b SET y = 2 WHERE id = 1", "RESTORE b"},
		[2]string{"UPDATE c SET z = 3 WHERE id = 1", "RESTORE c"})
	bob := bobToken(f, t)
	f.stub.failOn, f.stub.execErr = "UPDATE b", errors.New("Error 1054: Unknown column 'y'")

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"ok"}`)
	if code != http.StatusOK || resp["stopped"] != true || resp["auto_rollback"] != true {
		t.Fatalf("approve = %d %v", code, resp)
	}
	tk := f.tickets.items[id]
	if tk.Status != model.TicketRolledBack || tk.ReviewComment != "ok" {
		t.Fatalf("ticket = %s %q", tk.Status, tk.ReviewComment)
	}
	if tk.Items[0].Status != model.TicketRolledBack || tk.Items[1].Status != model.TicketFailed || tk.Items[2].Status != model.TicketApproved {
		t.Fatalf("items = %s / %s / %s", tk.Items[0].Status, tk.Items[1].Status, tk.Items[2].Status)
	}
	rs := results(t, resp)
	// 执行两行 + 自动回滚三行（逆序：第 3 条没执行跳过、第 2 条没生效跳过、第 1 条撤回）
	if len(rs) != 5 {
		t.Fatalf("results = %v", rs)
	}
	if rs[0]["status"] != "executed" || rs[1]["status"] != "failed" || rs[1]["seq"] != float64(2) ||
		rs[0]["auto_rollback"] == true || rs[1]["auto_rollback"] == true {
		t.Fatalf("exec rows = %v", rs[:2])
	}
	if !strings.Contains(rs[1]["error"].(string), "Unknown column") {
		t.Fatalf("error = %v", rs[1]["error"])
	}
	if rs[2]["seq"] != float64(3) || rs[2]["skipped"] != true || rs[2]["auto_rollback"] != true ||
		rs[3]["seq"] != float64(2) || rs[3]["skipped"] != true || rs[3]["auto_rollback"] != true {
		t.Fatalf("auto rollback skipped rows = %v", rs[2:4])
	}
	if rs[4]["seq"] != float64(1) || rs[4]["status"] != string(model.TicketRolledBack) || rs[4]["auto_rollback"] != true {
		t.Fatalf("auto rollback row = %v", rs[4])
	}
	if msg := resp["message"].(string); !strings.Contains(msg, "第 2 条执行失败") || !strings.Contains(msg, "自动回滚") ||
		!strings.Contains(msg, "重新提交") {
		t.Fatalf("message = %q", msg)
	}
	// 第 1 条 + 第 2 条的执行，加第 1 条的回滚语句；第 3 条没有执行
	if len(f.stub.got) != 3 {
		t.Fatalf("executed %d statements: %v", len(f.stub.got), f.stub.got)
	}
	// 已回滚的工单不能续跑、不能再整单回滚，也不能撤销：只能重新提交
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusConflict {
		t.Fatalf("resume after auto rollback = %d", code)
	}
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusConflict {
		t.Fatalf("rollback after auto rollback = %d", code)
	}
	if len(f.stub.got) != 3 {
		t.Fatalf("no statement may run after the ticket is rolled back: %v", f.stub.got)
	}
}

// 自动回滚中途停下（前向结果未定的子单回滚跑不通）：文案要说清停在哪、下一步怎么走，
// 不能报成「已全部撤回」。
func TestChangeTicket_AutoRollbackStopsOnUnknownItem(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	// seedDirect 直接给回滚语句：第 2 条的回滚要能被 failOn 命中并报错
	id := seedDirect(t, f.tickets, 1,
		[2]string{"UPDATE a SET x = 1 WHERE id = 1", "UPDATE a SET x = 0 WHERE id = 1"},
		[2]string{"UPDATE b SET y = 2 WHERE id = 1", "RESTORE b"})
	bob := bobToken(f, t)
	// 第 2 条超时（结果未定）；它的回滚语句（RESTORE b）命中 failAlso，明确报错而不是超时
	f.handler.Service = &changesvc.Service{Timeout: 50 * time.Millisecond}
	f.stub.delay = 300 * time.Millisecond
	f.stub.failOn, f.stub.failAlso = "UPDATE b SET y = 2", "RESTORE b"
	f.stub.execErr = errors.New("Error 1054: Unknown column 'y'")
	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["stopped"] != true || resp["auto_rollback"] != true {
		t.Fatalf("approve = %d %v", code, resp)
	}
	tk := f.tickets.items[id]
	// 第 2 条的回滚没成功：第 1 条被顺序约束挡住，仍是 executed → partial_failed，手动整单回滚的入口还在
	if tk.Status != model.TicketPartialFailed || tk.Items[0].Status != model.TicketExecuted ||
		tk.Items[1].Status != model.TicketRollbackFailed {
		t.Fatalf("ticket = %s, items = %s / %s", tk.Status, tk.Items[0].Status, tk.Items[1].Status)
	}
	msg := resp["message"].(string)
	if !strings.Contains(msg, "第 2 条执行失败") || !strings.Contains(msg, "回滚中途停止") ||
		!strings.Contains(msg, "再次整单回滚") {
		t.Fatalf("message = %q", msg)
	}
	rs := results(t, resp)
	if len(rs) != 3 || rs[2]["status"] != string(model.TicketRollbackFailed) || rs[2]["auto_rollback"] != true {
		t.Fatalf("results = %v", rs)
	}
}

// 继续执行：从失败的那一条重跑，已执行的跳过；父单回到 executed。
// 自动回滚之后已没有「failed 且未回滚」的工单，这个入口服务的是自动回滚没发生过的工单
// （占位失败停下、历史数据）：这里直接在替身里摆出那个状态。
func TestChangeTicket_ResumeFromFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1 WHERE id = 1", "UPDATE b SET y = 2 WHERE id = 1", "UPDATE c SET z = 3 WHERE id = 1")
	bob := bobToken(f, t)
	// 摆状态：第 1 条已执行、第 2 条失败、第 3 条待执行，父单 partial_failed
	f.tickets.mu.Lock()
	tk := f.tickets.items[id]
	tk.Status = model.TicketPartialFailed
	tk.Items[0].Status = model.TicketExecuted
	tk.Items[1].Status = model.TicketFailed
	tk.Items[1].ExecError = "boom"
	tk.Items[2].Status = model.TicketApproved
	f.tickets.mu.Unlock()
	f.stub.got = nil

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusOK || resp["stopped"] == true || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("resume = %d %v", code, resp)
	}
	tk = f.tickets.items[id]
	for i, it := range tk.Items {
		if it.Status != model.TicketExecuted {
			t.Fatalf("item %d = %s", i+1, it.Status)
		}
	}
	rs := results(t, resp)
	if len(rs) != 3 || rs[0]["skipped"] != true || rs[1]["skipped"] == true {
		t.Fatalf("results = %v", rs)
	}
	if len(f.stub.got) != 2 || !strings.Contains(f.stub.got[0], "UPDATE b") {
		t.Fatalf("resume must rerun from item 2: %v", f.stub.got)
	}
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusConflict {
		t.Fatalf("execute on executed = %d", code)
	}
}

// 整单回滚按逆序执行；已回滚的不能再次占位。
func TestChangeTicket_RollbackWholeTicketInReverseOrder(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	// 回滚语句要是真语句（RESTORE <表名>）：零命中的回滚只是注释说明，不发到目标库、不计影响行数
	id := seedDirect(t, f.tickets, 1,
		[2]string{"UPDATE a SET x = 1 WHERE id = 1", "RESTORE a"},
		[2]string{"UPDATE b SET y = 2 WHERE id = 1", "RESTORE b"})
	bob := bobToken(f, t)
	f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	f.stub.got = nil

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusOK || resp["stopped"] == true {
		t.Fatalf("rollback = %d %v", code, resp)
	}
	tk := f.tickets.items[id]
	if tk.Status != model.TicketRolledBack || tk.RollbackAffectedRows != 10 {
		t.Fatalf("ticket = %s affected %d", tk.Status, tk.RollbackAffectedRows)
	}
	rs := results(t, resp)
	if len(rs) != 2 || rs[0]["seq"] != float64(2) || rs[1]["seq"] != float64(1) {
		t.Fatalf("rollback results must be in reverse order: %v", rs)
	}
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusConflict {
		t.Fatalf("second rollback = %d (rolled_back 的父单不可再占位)", code)
	}
}

// 超管同样可以自提自批（requirePrivileged 对两种管理角色一视同仁）。
func TestChangeTicket_SuperAdminSelfApprove(t *testing.T) {
	f := newChangeFixture(t, "superadmin", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct") // uid=1
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	code, resp := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"自审"}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("superadmin self approve = %d %v", code, resp)
	}
	tk := f.tickets.items[id]
	if tk.UserID != 1 || tk.ReviewerID == nil || *tk.ReviewerID != 1 {
		t.Fatalf("superadmin self approve user/reviewer = %d/%v", tk.UserID, tk.ReviewerID)
	}
	if tk.ReviewComment != "自审" {
		t.Fatalf("review comment = %q", tk.ReviewComment)
	}
}

// 门禁：executing 时回滚 / 撤销 409；未审批不能执行；未执行不能回滚；recover 让父单重算。
//
// 自审已放开，本用例不再拿「自审 409」当门禁样本：开头先验「自己提、自己批」放行，
// 另建一张 pending 工单继续跑后面的门禁（已执行的那张不适合验「未审批」类拒绝）。
func TestChangeTicket_TicketGuards(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1 WHERE id = 1")
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	bob := bobToken(f, t)

	// 自己提交、自己审批通过：允许，审批人与申请人同一个 uid，工单继续走「通过即执行」
	code, resp := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("self approve = %d %v", code, resp)
	}
	if tk := f.tickets.items[id]; tk.ReviewerID == nil || *tk.ReviewerID != 1 || tk.UserID != 1 {
		t.Fatalf("self approved ticket user/reviewer = %d/%v", tk.UserID, tk.ReviewerID)
	}
	// 另一张待批工单继续走后面的门禁
	id = seed(f, t, "UPDATE a SET x = 1 WHERE id = 1")
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusConflict {
		t.Fatalf("execute pending = %d", code)
	}
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusConflict {
		t.Fatalf("rollback pending = %d", code)
	}

	// 工单被占住时审批：审批落库、执行延后（deferred），不能回 409
	f.tickets.LockTicket(id)
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["deferred"] != true || resp["ticket_id"] != float64(id) {
		t.Fatalf("approve while busy = %d %v", code, resp)
	}
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusConflict {
		t.Fatalf("execute while busy = %d", code)
	}
	f.tickets.UnlockTicket(id)

	// 直接用替身模拟「执行中」
	if ok, err := f.tickets.BeginTicketExecute(context.Background(), id); err != nil || !ok {
		t.Fatalf("begin ticket = %v %v", ok, err)
	}
	if ok, _ := f.tickets.BeginItemExecute(context.Background(), itemOf(t, f.tickets, id, 1).ID); !ok {
		t.Fatal("begin item")
	}
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusConflict {
		t.Fatalf("rollback while executing = %d", code)
	}
	code, _ = f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/cancel", id), "")
	if code != http.StatusConflict {
		t.Fatalf("cancel while executing = %d", code)
	}
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/items/1/recover", id), "")
	if code != http.StatusOK || f.tickets.items[id].Status != model.TicketFailed {
		t.Fatalf("recover item = %d %v, parent = %s", code, resp, f.tickets.items[id].Status)
	}
	// 子单不存在
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/items/9/recover", id), "")
	if code != http.StatusNotFound {
		t.Fatalf("recover missing item = %d", code)
	}
	// failed 的工单可续跑
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusOK || f.tickets.items[id].Status != model.TicketExecuted {
		t.Fatalf("resume = %d %v, parent = %s", code, resp, f.tickets.items[id].Status)
	}
}

// 审批后自动执行：工单被别的请求占着 → 审批已落库，回 200 + deferred，
// 说明「等它结束后手动执行」，而不是 409「工单已被处理」。
func TestChangeTicket_ApproveDeferredWhenTicketBusy(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	bob := bobToken(f, t)
	if !f.tickets.LockTicket(id) {
		t.Fatal("lock ticket")
	}
	defer f.tickets.UnlockTicket(id)

	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || body["deferred"] != true || body["stopped"] != true {
		t.Fatalf("approve while busy = %d %v", code, body)
	}
	if err := body["error"].(string); !strings.Contains(err, "正在被执行或回滚") {
		t.Fatalf("error = %q", err)
	}
	// 审批落库了，但没有语句发到目标库
	if tk := f.tickets.items[id]; tk.Status != model.TicketApproved || len(f.stub.got) != 0 {
		t.Fatalf("ticket = %s, executed = %v", tk.Status, f.stub.got)
	}
}

// 单张审批路径上「审批已落库、工单锁被占」：回 200 + deferred，前端才能正确说「审批生效了」。
func TestChangeTicket_ApproveDeferredKeepTicketID(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	bob := bobToken(f, t)
	if !f.tickets.LockTicket(id) {
		t.Fatal("lock ticket")
	}
	defer f.tickets.UnlockTicket(id)

	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || body["deferred"] != true || body["status"] != string(model.TicketApproved) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if body["ticket_id"] == nil || body["error"] == nil {
		t.Fatalf("body = %v", body)
	}
	if got, _ := f.tickets.Get(context.Background(), id); got.Status != model.TicketApproved {
		t.Fatalf("ticket = %s", got.Status)
	}
}

// 审批后自动执行：Begin 占位这一步平台库出错 → 审批已生效，回 200 + deferred，
// 而不是 503（否则审批人以为没批上，再点一次通过只会一直 409）。settleTicket 会
// 尝试落父单结果（占位没生效时因状态不符失败，工单不会被改坏）。
func TestChangeTicket_ApproveDeferredWhenBeginFails(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	bob := bobToken(f, t)
	f.tickets.beginErr = errors.New("pq: the database system is shutting down")

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["deferred"] != true || resp["stopped"] != true ||
		resp["status"] != string(model.TicketApproved) {
		t.Fatalf("approve = %d %v", code, resp)
	}
	if err := resp["error"].(string); !strings.Contains(err, "审批已生效") ||
		!strings.Contains(err, "没有执行任何语句") || strings.Contains(err, "shutting down") {
		t.Fatalf("error = %q", err)
	}
	tk := f.tickets.items[id]
	if tk.Status != model.TicketApproved || len(f.stub.got) != 0 {
		t.Fatalf("ticket = %s, executed = %v", tk.Status, f.stub.got)
	}
	if f.tickets.finishTicketExecCalls == 0 {
		t.Fatal("settleTicket must attempt FinishTicketExecute after a failed begin")
	}
	// 平台库恢复后手动执行可以继续，不需要重新审批
	f.tickets.beginErr = nil
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) || len(f.stub.got) != 2 {
		t.Fatalf("execute after begin failure = %d %v, executed = %v", code, resp, f.stub.got)
	}
}

// 审批通过但没有启用自动执行：停在 approved，由 DBA 手动执行；回 200 + deferred。
func TestChangeTicket_ApproveDeferredWithoutService(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1")
	bob := bobToken(f, t)
	f.handler.Service = nil

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["status"] != string(model.TicketApproved) || resp["deferred"] != true ||
		resp["stopped"] != true {
		t.Fatalf("approve = %d %v", code, resp)
	}
	if !strings.Contains(resp["error"].(string), "没有启用自动执行") {
		t.Fatalf("error = %q", resp["error"])
	}
	if tk := f.tickets.items[id]; tk.Status != model.TicketApproved || len(f.stub.got) != 0 {
		t.Fatalf("ticket = %s, executed = %v", tk.Status, f.stub.got)
	}
}

// 中途停下后的工单：父单 partial_failed；已生效的第 1 条不动。
// partial_failed 有语句已生效，不能按「未执行」整单撤销（409）；
// 审批已落库但没执行（deferred）的 approved 工单，申请人可整单撤销。
func TestChangeTicket_CancelStoppedTicket(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	bob := bobToken(f, t)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2", "UPDATE c SET z = 3")
	f.stub.failOn, f.stub.execErr = "UPDATE b", errors.New("boom")

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["stopped"] != true {
		t.Fatalf("approve = %d %v", code, resp)
	}
	tk := f.tickets.items[id]
	// 第 2 条失败后已自动回滚第 1 条：父单 rolled_back
	if tk.Status != model.TicketRolledBack {
		t.Fatalf("parent = %s, want rolled_back", tk.Status)
	}
	if tk.Items[0].Status != model.TicketRolledBack || tk.Items[1].Status != model.TicketFailed ||
		tk.Items[2].Status != model.TicketApproved {
		t.Fatalf("items = %s / %s / %s", tk.Items[0].Status, tk.Items[1].Status, tk.Items[2].Status)
	}
	// 已回滚的工单不能撤销（撤销只针对还没执行的）
	code, resp = f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/cancel", id), `{}`)
	if code != http.StatusConflict {
		t.Fatalf("cancel rolled_back = %d %v", code, resp)
	}
	if f.tickets.items[id].Status != model.TicketRolledBack {
		t.Fatalf("parent must stay rolled_back, got %s", f.tickets.items[id].Status)
	}

	// 审批已落库但没执行（deferred）：整单撤销，子单一并 canceled
	f2 := newChangeFixture(t, "dba", false)
	alice2 := loginAndGetToken(t, f2.engine, "alice", "correct")
	bob2 := bobToken(f2, t)
	id2 := seed(f2, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	f2.handler.Service = nil
	if code, resp := f2.do(t, bob2, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id2), `{}`); code != http.StatusOK ||
		resp["deferred"] != true {
		t.Fatalf("deferred approve = %d %v", code, resp)
	}
	if code, _ := f2.do(t, alice2, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/cancel", id2), `{}`); code != http.StatusOK {
		t.Fatalf("cancel deferred = %d", code)
	}
	tk2 := f2.tickets.items[id2]
	if tk2.Status != model.TicketCanceled || tk2.Items[0].Status != model.TicketCanceled || tk2.Items[1].Status != model.TicketCanceled {
		t.Fatalf("after cancel = %s %+v", tk2.Status, tk2.Items)
	}
	// 撤销后不能执行
	f2.handler.Service = &changesvc.Service{Timeout: time.Second}
	if code, _ := f2.do(t, bob2, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id2), ""); code != http.StatusConflict {
		t.Fatalf("execute canceled = %d", code)
	}
}

// 列表：开发者只能看自己的；DBA 可按状态看全部；撤销只能撤自己的 pending。
func TestChangeTicket_ListAndCancel(t *testing.T) {
	f := newChangeFixture(t, "developer", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.do(t, alice, http.MethodPost, "/api/v1/change-tickets", validTicket)

	if code, _ := f.do(t, alice, http.MethodGet, "/api/v1/change-tickets", ""); code != http.StatusForbidden {
		t.Fatalf("developer list all status = %d", code)
	}
	code, body := f.do(t, alice, http.MethodGet, "/api/v1/change-tickets/mine", "")
	if code != http.StatusOK || len(body["items"].([]any)) != 1 {
		t.Fatalf("mine status = %d, body = %v", code, body)
	}
	items := body["items"].([]any)
	if len(items[0].(map[string]any)["items"].([]any)) != 1 {
		t.Fatalf("list row must carry items, got %v", items[0])
	}
	ticketID := strconv.Itoa(int(items[0].(map[string]any)["id"].(float64)))
	code, _ = f.do(t, alice, http.MethodPost, "/api/v1/change-tickets/"+ticketID+"/cancel", `{}`)
	if code != http.StatusOK {
		t.Fatalf("cancel status = %d", code)
	}

	// DBA 看全部
	f2 := newChangeFixture(t, "dba", false)
	alice2 := loginAndGetToken(t, f2.engine, "alice", "correct")
	f2.do(t, alice2, http.MethodPost, "/api/v1/change-tickets", validTicket)
	if code, _ := f2.do(t, alice2, http.MethodGet, "/api/v1/change-tickets?status=pending", ""); code != http.StatusOK {
		t.Fatalf("dba list status = %d", code)
	}
	if code, _ := f2.do(t, alice2, http.MethodGet, "/api/v1/change-tickets?status=oops", ""); code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d", code)
	}
}

// 整单通过时某条「语句成功、状态没记上」：工单在这条就停并说明真实原因，
// 不再往下走（后面的语句一定被顺序约束拦下）。
func TestChangeTicket_ApproveStopsOnPersistFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	bob := bobToken(f, t)
	f.tickets.execErr = errors.New("pq: the database system is shutting down")
	defer func() { f.tickets.execErr = nil }()

	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	rs := results(t, body)
	if code != http.StatusOK || body["stopped"] != true || len(rs) != 1 {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	row := rs[0]
	if row["persist_failed"] != true || row["error"].(string) == "" {
		t.Fatalf("row = %v", row)
	}
	if !strings.Contains(body["message"].(string), "结果没有记上") {
		t.Fatalf("message = %q", body["message"])
	}
	// persist 失败后没有继续执行后续子单：第 1 条停在 executing，第 2 条没被碰
	if len(f.stub.got) != 1 {
		t.Fatalf("executed = %v", f.stub.got)
	}
	if it := itemOf(t, f.tickets, id, 1); it.Status != model.TicketExecuting {
		t.Fatalf("item 1 = %s, want executing（结果没记上）", it.Status)
	}
	if it := itemOf(t, f.tickets, id, 2); it.Status != model.TicketApproved {
		t.Fatalf("item 2 = %s, want approved（没被碰）", it.Status)
	}
	if f.tickets.items[id].Status != model.TicketExecuting {
		t.Fatalf("parent = %s", f.tickets.items[id].Status)
	}

	// 重置后从第 1 条继续
	f.tickets.execErr = nil
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/items/1/recover", id), "")
	if code != http.StatusOK {
		t.Fatalf("recover = %d %v", code, body)
	}
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 3 {
		t.Fatalf("execute after recover = %d %v, executed = %v", code, body, f.stub.got)
	}
}

// 「执行失败 / 超时」**并且**状态没记上：文案必须说真实原因（表里是 executing），
// 不能按执行失败去提示「可整单回滚」——照做只会得到「正在执行中」。
func TestChangeTicket_ApproveFailedAndPersistFailed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	bob := bobToken(f, t)
	f.tickets.execErr = errors.New("pq: the database system is shutting down")
	f.stub.execErr = errors.New("Error 1064: syntax error")

	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	rs := results(t, body)
	row := rs[0]
	if code != http.StatusOK || body["stopped"] != true || len(rs) != 1 {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if row["status"] != string(model.TicketFailed) || row["persist_failed"] != true ||
		row["exec_unknown"] != false {
		t.Fatalf("row = %v", row)
	}
	if err := row["error"].(string); !strings.Contains(err, "Error 1064") || !strings.Contains(err, "结果未记上") ||
		strings.Contains(err, "shutting down") {
		t.Fatalf("error = %q", err)
	}
	msg := body["message"].(string)
	if !strings.Contains(msg, "结果没有记上") || !strings.Contains(msg, "执行中") || strings.Contains(msg, "可整批回滚") {
		t.Fatalf("message = %q", msg)
	}
	if itemOf(t, f.tickets, id, 1).Status != model.TicketExecuting || itemOf(t, f.tickets, id, 2).Status != model.TicketApproved {
		t.Fatal("item 1 must stay executing, item 2 untouched")
	}

	// 重置后从它继续：落库失败时 exec_error 没写进去（语句结果在响应里），
	// 重置会写上「结果未定」的提示
	f.tickets.execErr, f.stub.execErr = nil, nil
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/items/1/recover", id), "")
	if code != http.StatusOK {
		t.Fatalf("recover = %d %v", code, body)
	}
	it := itemOf(t, f.tickets, id, 1)
	if !strings.Contains(it.ExecError, "结果未定") {
		t.Fatalf("reset must leave the note: %q", it.ExecError)
	}
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusOK || body["stopped"] != false || len(f.stub.got) != 3 {
		t.Fatalf("execute after recover = %d %v, executed = %v", code, body, f.stub.got)
	}
}

// 回滚失败 + 落库失败：用回滚路径的文案，仍停在这条（表里是 executed）。
func TestChangeTicket_RollbackFailedAndPersistFailed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	// 回滚语句要是真语句：零命中的回滚只是注释说明，不会发到目标库，也就失败不了
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE a SET x = 1", "RESTORE a"}, [2]string{"UPDATE b SET y = 2", "RESTORE b"})
	bob := bobToken(f, t)
	if code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	f.tickets.rollbackErr = errors.New("connection reset")
	f.stub.execErr = errors.New("Error 1054: Unknown column 'c'")

	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	rs := results(t, body)
	if code != http.StatusOK || body["stopped"] != true || len(rs) != 1 {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	row := rs[0]
	if row["status"] != string(model.TicketRollbackFailed) || row["persist_failed"] != true ||
		row["rollback_unknown"] != false || row["exec_unknown"] != false {
		t.Fatalf("row = %v", row)
	}
	// 落库失败同样波及父单落结果：顶层用回滚专属文案，指明真实出口是再次整单回滚
	msg := body["message"].(string)
	if !strings.Contains(msg, "回滚状态没有记上") || !strings.Contains(msg, "再次对整张工单发起回滚") ||
		strings.Contains(msg, "「重置」") {
		t.Fatalf("message = %q", msg)
	}
	if itemOf(t, f.tickets, id, 1).Status != model.TicketExecuted || itemOf(t, f.tickets, id, 2).Status != model.TicketExecuted {
		t.Fatal("both must stay executed")
	}
}

// 回滚语句跑完、结果落库失败：接口照常返回子单的最终状态；再点整单回滚时
// 这条（rollback_at 仍为空）能重新占位，不会被「已占过位」卡死。
func TestChangeTicket_RollbackAfterItemPersistFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	// 直接摆出回滚语句：经 HTTP 提交的零命中工单回滚只是一条注释说明，
	// 不会被发到目标库（见 TestChangeTicket_RollbackZeroHitIsNoop），数不到「跑过几条」。
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE a SET x = 1", "RESTORE a"}, [2]string{"UPDATE b SET y = 2", "RESTORE b"})
	bob := bobToken(f, t)
	code, body := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || body["stopped"] != false {
		t.Fatalf("approve status = %d, body = %v", code, body)
	}

	f.tickets.rollbackErr = errors.New("pq: the database system is shutting down")
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	f.tickets.rollbackErr = nil
	rs := results(t, body)
	if code != http.StatusOK || len(rs) != 1 {
		t.Fatalf("rollback status = %d, body = %v", code, body)
	}
	if row := rs[0]; row["status"] != string(model.TicketRolledBack) {
		t.Fatalf("results = %v", rs)
	}
	// 响应必须明说「结果没记上」，不能只报 rolled_back 让人以为已经撤干净
	if row := rs[0]; row["persist_failed"] != true || !strings.Contains(row["error"].(string), "结果未记上") {
		t.Fatalf("persist failure must be surfaced: %v", row)
	}
	// 语句确实在目标库上跑过（第 2 条的回滚），只是状态没记上：工单停在这里，
	// 第 1 条（序号更小）此刻还撤不了
	if body["stopped"] != true || len(f.stub.got) != 3 {
		t.Fatalf("executed = %v, stopped = %v", f.stub.got, body["stopped"])
	}
	if msg := body["message"].(string); !strings.Contains(msg, "没有记上") || strings.Contains(msg, "序号更小") {
		t.Fatalf("stop message must state the real cause, got %q", msg)
	}
	if itemOf(t, f.tickets, id, 1).Status != model.TicketExecuted {
		t.Fatalf("item 1 = %s, want executed", itemOf(t, f.tickets, id, 1).Status)
	}

	// 再点：第 2 条重新占位并回滚，第 1 条接着回滚
	code, body = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	rs = results(t, body)
	if code != http.StatusOK || body["stopped"] != false || len(rs) != 2 || len(f.stub.got) != 5 {
		t.Fatalf("retry status = %d, body = %v, executed = %v", code, body, f.stub.got)
	}
	if f.tickets.items[id].Status != model.TicketRolledBack {
		t.Fatalf("parent = %s", f.tickets.items[id].Status)
	}
	for seq := 1; seq <= 2; seq++ {
		if it := itemOf(t, f.tickets, id, seq); it.Status != model.TicketRolledBack {
			t.Fatalf("item %d = %s", seq, it.Status)
		}
	}
}

// 整单回滚中途失败：停在失败的那一条；修正后再点，失败的那一条重试，已回滚的跳过。
func TestChangeTicket_RollbackRetry(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE a SET x = 1", "RESTORE a"}, [2]string{"UPDATE b SET y = 2", "RESTORE b"})
	bob := bobToken(f, t)

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["stopped"] != false {
		t.Fatalf("approve status = %d, body = %v", code, resp)
	}
	// 第 2 条的回滚失败：回滚语句是 RESTORE <表名>，用 `RESTORE b` 精确命中第 2 条
	f.stub.failOn, f.stub.execErr = "RESTORE b", errors.New("Error 1451: foreign key")
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	rs := results(t, resp)
	if code != http.StatusOK || resp["stopped"] != true || len(rs) != 1 {
		t.Fatalf("rollback status = %d, body = %v", code, resp)
	}
	if rs[0]["status"] != string(model.TicketRollbackFailed) {
		t.Fatalf("results = %v", rs)
	}
	if it := itemOf(t, f.tickets, id, 1); it.Status != model.TicketExecuted {
		t.Fatalf("seq 1 must be untouched, got %s", it.Status)
	}

	// 修正后重试整单回滚：第 2 条重试成功，第 1 条接着回滚
	f.stub.failOn, f.stub.execErr = "", nil
	f.stub.got = nil
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	rs = results(t, resp)
	if code != http.StatusOK || resp["stopped"] != false || len(rs) != 2 || len(f.stub.got) != 2 {
		t.Fatalf("retry status = %d, body = %v, executed = %v", code, resp, f.stub.got)
	}
	if !strings.Contains(f.stub.got[0], "RESTORE b") || !strings.Contains(f.stub.got[1], "RESTORE a") {
		t.Fatalf("retry order = %v", f.stub.got)
	}
	if f.tickets.items[id].Status != model.TicketRolledBack {
		t.Fatalf("parent = %s", f.tickets.items[id].Status)
	}
	// 再点一次：rolled_back 的父单不可再占位（409），不会再执行回滚语句
	code, _ = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	if code != http.StatusConflict || len(f.stub.got) != 2 {
		t.Fatalf("third rollback = %d, executed = %v", code, f.stub.got)
	}
}

// 零命中的语句（回滚只是一条「无需执行」的说明）：整单回滚时子单照样落 rolled_back，
// 但说明不发给目标库——注释不是语句，MySQL 对它报 1065 Query was empty。
func TestChangeTicket_RollbackZeroHitIsNoop(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	bob := bobToken(f, t)
	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || resp["stopped"] != false {
		t.Fatalf("approve status = %d, body = %v", code, resp)
	}
	for seq := 1; seq <= 2; seq++ {
		if rb := itemOf(t, f.tickets, id, seq).RollbackSQL; !strings.HasPrefix(rb, "--") {
			t.Fatalf("seeded rollback must be the zero-hit note, got %q", rb)
		}
	}
	code, resp = f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	rs := results(t, resp)
	if code != http.StatusOK || resp["stopped"] != false || len(rs) != 2 {
		t.Fatalf("rollback status = %d, body = %v", code, resp)
	}
	for _, row := range rs {
		if err, _ := row["error"].(string); row["status"] != string(model.TicketRolledBack) || err != "" {
			t.Fatalf("results = %v", rs)
		}
	}
	// 只有两条前向语句到过目标库
	if len(f.stub.got) != 2 || f.tickets.items[id].Status != model.TicketRolledBack {
		t.Fatalf("executed = %v, parent = %s", f.stub.got, f.tickets.items[id].Status)
	}
}

// 整单回滚不跳过「结果未定」的 failed：跳过并回「全部完成」会让 DBA 以为整单撤干净了。
// 执行失败后平台已自动回滚过一轮，手动走到这里的「结果未定」多是自动回滚没能开始的
// 工单（执行后重读失败）：这里直接在替身里摆出那个状态。
func TestChangeTicket_RollbackRetriesUnknownOutcome(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE a SET x = 1", "RESTORE a"}, [2]string{"UPDATE b SET y = 2", "RESTORE b"})
	bob := bobToken(f, t)
	// 第 1 条超时失败（结果未定）、第 2 条轮不到执行：一条都没生效，父单 failed
	f.tickets.mu.Lock()
	tk := f.tickets.items[id]
	tk.Status = model.TicketFailed
	tk.Items[0].Status = model.TicketFailed
	tk.Items[0].ExecUnknown = true
	tk.Items[0].ExecError = "[结果未定] context deadline exceeded"
	tk.Items[1].Status = model.TicketApproved
	f.tickets.mu.Unlock()

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), "")
	rs := results(t, resp)
	if code != http.StatusOK || len(rs) != 2 {
		t.Fatalf("rollback: status = %d, body = %v", code, resp)
	}
	// 逆序：第 2 条没执行过 → 跳过；第 1 条结果未定 → 真的回滚
	if rs[0]["skipped"] != true || rs[1]["skipped"] == true || rs[1]["auto_rollback"] == true {
		t.Fatalf("results = %v", rs)
	}
	if len(f.stub.got) != 1 || itemOf(t, f.tickets, id, 1).Status != model.TicketRolledBack {
		t.Fatalf("executed = %v, first = %s", f.stub.got, itemOf(t, f.tickets, id, 1).Status)
	}
	if f.tickets.items[id].Status != model.TicketRolledBack {
		t.Fatalf("parent = %s", f.tickets.items[id].Status)
	}
}

// 回滚语句超时：文案不能沿用前向的那段（「可对这张工单点回滚」），
// 结果字段也用 rollback_unknown 而不是 exec_unknown。
func TestChangeTicket_RollbackTimeoutHasOwnWording(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	p := fmt.Sprintf("/api/v1/change-tickets/%d", id)
	if code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	f.handler.Service = &changesvc.Service{Timeout: 50 * time.Millisecond}
	f.stub.delay = 300 * time.Millisecond

	code, body := f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	rs := results(t, body)
	errText, _ := rs[0]["error"].(string)
	if code != http.StatusOK || rs[0]["status"] != string(model.TicketRollbackFailed) ||
		rs[0]["rollback_unknown"] != true || rs[0]["exec_unknown"] != false {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(errText, "[结果未定]") || !strings.Contains(errText, "再次回滚会让回滚语句再执行一遍") ||
		strings.Contains(errText, "点「回滚」") {
		t.Fatalf("error = %q", errText)
	}
}

// 回滚超时（rollback_unknown）不是「回滚语句不适用」：不能用 ticketRollbackNotApplicable
// 引导去点「无需回滚」，否则会把真实结果盖掉。
func TestChangeTicket_RollbackUnknownOutcomeIsNotNotApplicable(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 第 1 条已执行，第 2 条前向结果未定：后者就是「回滚语句本来可能不适用」的那一类，
	// 但这次是**回滚语句自己超时**。DDL 过不了提交校验，直接落库。
	id := seedDirect(t, f.tickets, 2,
		[2]string{"UPDATE a SET x = 1", "ROLLBACK a"},
		[2]string{"ALTER TABLE cfg ADD COLUMN c INT", "ALTER TABLE cfg DROP COLUMN c"})
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketExecuted
	f.tickets.items[id].Items[0].Status = model.TicketExecuted
	f.tickets.items[id].Items[1].Status = model.TicketFailed
	f.tickets.items[id].Items[1].ExecUnknown = true
	f.tickets.mu.Unlock()
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	f.stub.delay = 150 * time.Millisecond

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), `{}`)
	msg, _ := body["message"].(string)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("rollback = %d %v", code, body)
	}
	// 文案里出现「不要把它标成无需回滚」正是要断言的行为
	if !strings.Contains(msg, "不要把它标成「无需回滚」") || !strings.Contains(msg, "撤回可能已经生效") {
		t.Fatalf("message = %q", msg)
	}
	rs := results(t, body)
	if rs[0]["rollback_unknown"] != true || rs[0]["status"] != string(model.TicketRollbackFailed) {
		t.Fatalf("row = %v", rs[0])
	}
}

// 前向结果未定的工单回滚失败（回滚语句本来就不适用）：整单回滚的提示要指向「无需回滚」，
// 标记之后前序才能撤、剩余的才能继续。
func TestChangeTicket_SkipItemRollbackUnblocksRollback(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 第 2 条是 DDL（提交链路现在会拒，但执行 / 回滚链路要能处理）：前向超时（结果未定）
	// + 回滚语句跑不通，正是「无需回滚」针对的死状态。
	id := seedDirect(t, f.tickets, 2,
		[2]string{"UPDATE a SET x = 1", "ROLLBACK a"},
		[2]string{"ALTER TABLE cfg ADD COLUMN c INT", "ALTER TABLE cfg DROP COLUMN c"},
		[2]string{"UPDATE c SET z = 3", "ROLLBACK c"})
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	// 第 2 条前向超时（结果未定）；它的回滚语句明确报错（列不存在）而不是超时
	f.stub.delay, f.stub.failOn, f.stub.failAlso = 150*time.Millisecond, "ADD COLUMN", "DROP COLUMN"
	f.stub.execErr = errors.New("Error 1091: Can't DROP 'c'; check that column/key exists")
	if code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	// 执行失败后平台已自动回滚过一轮：第 2 条的回滚跑不通（rollback_failed），第 1 条被它挡住
	mid := itemOf(t, f.tickets, id, 2)
	if mid.Status != model.TicketRollbackFailed || !mid.ExecUnknown || itemOf(t, f.tickets, id, 1).Status != model.TicketExecuted {
		t.Fatalf("states: %+v / %s", mid, itemOf(t, f.tickets, id, 1).Status)
	}

	// 再点整单回滚：同样停在第 2 条，提示指向「无需回滚」
	f.stub.delay, f.stub.failOn, f.stub.failAlso = 0, "", ""
	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), `{}`)
	msg, _ := body["message"].(string)
	if code != http.StatusOK || body["stopped"] != true || len(results(t, body)) != 2 ||
		!strings.Contains(msg, "无需回滚") {
		t.Fatalf("rollback = %d %v", code, body)
	}

	p := fmt.Sprintf("/api/v1/change-tickets/%d/items/2", id)
	// 必须填核实说明；已执行成功的子单不能标记；开发者不能标记
	if code, body := f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"  "}`); code != http.StatusBadRequest ||
		!strings.Contains(body["error"].(string), "核实说明") {
		t.Fatalf("blank comment = %d %v", code, body)
	}
	if code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/items/1/skip-rollback", id), `{"comment":"x"}`); code != http.StatusConflict {
		t.Fatalf("executed item = %d %v", code, body)
	}
	f2 := newChangeFixture(t, "developer", false)
	if code, _ := f2.do(t, loginAndGetToken(t, f2.engine, "alice", "correct"), http.MethodPost, p+"/skip-rollback", `{"comment":"x"}`); code != http.StatusForbidden {
		t.Fatalf("developer = %d", code)
	}
	// 工单正在执行 / 回滚时不能标记：它改的是别人顺序判断的输入
	if !f.tickets.LockTicket(id) {
		t.Fatal("lock ticket")
	}
	if code, body := f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"x"}`); code != http.StatusConflict ||
		!strings.Contains(body["error"].(string), "正在执行或回滚") {
		t.Fatalf("ticket busy = %d %v", code, body)
	}
	f.tickets.UnlockTicket(id)

	code, body = f.do(t, alice, http.MethodPost, p+"/skip-rollback", `{"comment":"查了 information_schema，cfg 没有 c 列"}`)
	if code != http.StatusOK || body["status"] != string(model.TicketRolledBack) {
		t.Fatalf("skip = %d %v", code, body)
	}
	it := itemOf(t, f.tickets, id, 2)
	if it.Status != model.TicketRolledBack || !strings.Contains(it.RollbackError, "无需回滚") ||
		!strings.Contains(it.RollbackError, "information_schema") || it.ExecUnknown != true {
		t.Fatalf("item = %+v", it)
	}
	if len(f.stub.got) != 4 {
		t.Fatalf("skip must not touch the target db（2 次执行 + 自动回滚 1 次 + 手动回滚 1 次）: %v", f.stub.got)
	}

	// 再点整单回滚：第 3 条没执行过 → 跳过；第 2 条已是 rolled_back → 跳过；第 1 条能撤了
	f.stub.execErr = nil
	code, body = f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), `{}`)
	if code != http.StatusOK || body["stopped"] != false || itemOf(t, f.tickets, id, 1).Status != model.TicketRolledBack {
		t.Fatalf("rollback after skip = %d %v", code, body)
	}
}

// 无需回滚：核实说明限长；取锁后状态已变（上一轮整单回滚已经处理掉这条）就拒。
func TestChangeTicket_SkipRollbackGuards(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 2,
		[2]string{"UPDATE a SET x = 1", "ROLLBACK a"},
		[2]string{"ALTER TABLE cfg ADD COLUMN c INT", "ALTER TABLE cfg DROP COLUMN c"})
	f.handler.Service = &changesvc.Service{Timeout: 30 * time.Millisecond}
	f.stub.delay, f.stub.failOn = 150*time.Millisecond, "ADD COLUMN"
	_, _ = f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	p := fmt.Sprintf("/api/v1/change-tickets/%d/items/2/skip-rollback", id)

	long := strings.Repeat("核", 2001)
	if code, body := f.do(t, alice, http.MethodPost, p, `{"comment":"`+long+`"}`); code != http.StatusBadRequest ||
		!strings.Contains(body["error"].(string), "2000") {
		t.Fatalf("long comment = %d %v", code, body)
	}

	// 锁之后状态已被改成 rolled_back（模拟上一轮整单回滚刚好处理完它）
	f.tickets.mu.Lock()
	f.tickets.items[id].Items[1].Status = model.TicketRolledBack
	f.tickets.mu.Unlock()
	if code, body := f.do(t, alice, http.MethodPost, p, `{"comment":"查过"}`); code != http.StatusConflict {
		t.Fatalf("stale = %d %v", code, body)
	}
	if f.tickets.items[id].Items[1].RollbackError != "" {
		t.Fatal("rejected request must not write anything")
	}
}

// 执行失败不是 500：子单落 failed，错误原文返回给审批人。
func TestChangeTicket_ExecuteFailureIsRecorded(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	f.stub.execErr = errors.New("Error 1054: Unknown column 'v'")
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	rs := results(t, body)
	if code != http.StatusOK || body["status"] != string(model.TicketFailed) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(rs[0]["error"].(string), "Unknown column") {
		t.Fatalf("error = %q", rs[0]["error"])
	}
	it := itemOf(t, f.tickets, id, 1)
	if it.Status != model.TicketFailed || it.ExecError == "" {
		t.Fatalf("stored item = %+v", it)
	}
}

// 语句执行超时：没拿到目标库的结果，改动可能已生效。子单记 failed + exec_unknown，
// 错误带「[结果未定]」；随后平台自动回滚这条（结果未定的必须撤），父单 rolled_back。
func TestChangeTicket_ExecuteTimeoutOutcomeUnknown(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	f.handler.Service = &changesvc.Service{Timeout: 50 * time.Millisecond}
	f.stub.delay, f.stub.failOn = 300*time.Millisecond, "ADD COLUMN" // 只有第 1 条的前向会超时
	id := seedDirect(t, f.tickets, 2, [2]string{"ALTER TABLE cfg ADD COLUMN c INT", "ALTER TABLE cfg DROP COLUMN c"})
	p := fmt.Sprintf("/api/v1/change-tickets/%d", id)

	code, body := f.do(t, alice, http.MethodPost, p+"/approve", `{}`)
	rs := results(t, body)
	if code != http.StatusOK || rs[0]["exec_unknown"] != true || body["auto_rollback"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(rs[0]["error"].(string), "[结果未定]") {
		t.Fatalf("error = %q", rs[0]["error"])
	}
	// 自动回滚：这一条结果未定、回滚语句已执行（工单只有这一条语句）
	if body["status"] != string(model.TicketRolledBack) || len(rs) != 2 ||
		rs[1]["status"] != string(model.TicketRolledBack) || rs[1]["auto_rollback"] != true {
		t.Fatalf("body = %v", body)
	}
	if it := itemOf(t, f.tickets, id, 1); it.Status != model.TicketRolledBack || !it.ExecUnknown {
		t.Fatalf("stored item = %+v", it)
	}
	if len(f.stub.got) != 2 || !strings.Contains(f.stub.got[1], "DROP COLUMN") {
		t.Fatalf("executed = %v", f.stub.got)
	}

	// 再点通过：pending 已不在，409 且不重复执行；整单回滚也不需要了
	f.stub.delay = 0
	code, _ = f.do(t, alice, http.MethodPost, p+"/approve", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 2 {
		t.Fatalf("re-approve status = %d, executed = %v", code, f.stub.got)
	}
	code, _ = f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	if code != http.StatusConflict || len(f.stub.got) != 2 {
		t.Fatalf("rollback after auto rollback status = %d, executed = %v", code, f.stub.got)
	}
}

// 连不上目标库 / 目标库不存在：语句一条都没发出去，错误文本要明说「没有执行」，
// 不能提示「已生效的改动可整单回滚」。
func TestChangeTicket_NotStartedIsNotFailure(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 2,
		[2]string{"UPDATE a SET x = 1", "ROLLBACK a"},
		[2]string{"UPDATE b SET y = 2", "ROLLBACK b"})

	// 建 adapter 就失败
	f.factoryErr = errors.New("dial tcp 10.0.0.9:3306: connect: connection refused")
	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	rs := results(t, body)
	if code != http.StatusOK || body["status"] != string(model.TicketFailed) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if !strings.Contains(rs[0]["error"].(string), "[没有执行]") || rs[0]["exec_unknown"] != false {
		t.Fatalf("error = %q, unknown = %v", rs[0]["error"], rs[0]["exec_unknown"])
	}
	if it := itemOf(t, f.tickets, id, 1); it.Status != model.TicketFailed {
		t.Fatalf("item = %s", it.Status)
	}

	// 选不到目标库（MySQL USE 失败）同样归成「没有执行」。
	// 上一段把第 1 条落成了 failed，这里重置成待审批再重来。
	f.factoryErr = nil
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketPending
	for i := range f.tickets.items[id].Items {
		f.tickets.items[id].Items[i].Status = model.TicketPending
	}
	f.tickets.mu.Unlock()
	f.stub.execErr = fmt.Errorf("%w: Error 1049: Unknown database 'shoppp'", adapter.ErrTargetDatabase)
	code, body = f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	rs = results(t, body)
	if code != http.StatusOK || body["stopped"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	errText, _ := rs[0]["error"].(string)
	if !strings.Contains(errText, "[没有执行]") {
		t.Fatalf("row error = %q", errText)
	}
	if !strings.Contains(errText, "没能连上目标库") {
		t.Fatalf("row error must say nothing ran: %q", errText)
	}
}

// 落结果第一次失败、重试成功：不能报成 persist_failed。
func TestChangeTicket_PersistRetrySucceeds(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	f.tickets.failOnce = errors.New("connection reset by peer")

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	rs := results(t, body)
	if code != http.StatusOK || body["status"] != string(model.TicketExecuted) || rs[0]["persist_failed"] != false {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if body["persist_failed"] != false {
		t.Fatalf("body = %v", body)
	}
	if got := f.tickets.items[id]; got.Status != model.TicketExecuted {
		t.Fatalf("ticket = %s", got.Status)
	}
	if f.tickets.finishCalls != 3 {
		t.Fatalf("finish calls = %d, want 3（子单一次失败 + 一次重试 + 父单落定一次）", f.tickets.finishCalls)
	}
}

// 占位这一步平台库故障（手动执行 / 回滚）：503 并明说「本次没有执行」，
// 之后可以再执行。不能回 500 让人以为操作坏了。
func TestChangeTicket_BeginClaimFailureIsNotExecuted(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	p := fmt.Sprintf("/api/v1/change-tickets/%d", id)
	if err := f.tickets.Approve(context.Background(), id, 9, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	f.tickets.beginErr = errors.New("pq: the database system is shutting down")

	code, body := f.do(t, alice, http.MethodPost, p+"/execute", `{}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body["error"].(string), "本次没有执行") {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if msg := body["error"].(string); !strings.HasPrefix(msg, "无法确认执行占位，本次没有执行") {
		t.Fatalf("error = %q", msg)
	}
	if strings.Contains(body["error"].(string), "shutting down") {
		t.Fatal("store error text must not leak")
	}
	if got, err := f.tickets.Get(context.Background(), id); err != nil || got.Status != model.TicketApproved || len(f.stub.got) != 0 {
		t.Fatalf("ticket = %v %v, executed = %v", got, err, f.stub.got)
	}
	if f.tickets.finishTicketExecCalls == 0 {
		t.Fatal("settleTicket must attempt to settle the parent after a failed begin")
	}

	// 平台库恢复后可以再执行
	f.tickets.beginErr = nil
	code, body = f.do(t, alice, http.MethodPost, p+"/execute", `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketExecuted) || len(f.stub.got) != 1 {
		t.Fatalf("retry status = %d, body = %v", code, body)
	}

	// 回滚路径的占位失败同样是 503，不连库；文案是回滚专属版本
	// （回滚占位不改 status，「点重置」的指引对回滚不适用，不能复用执行向文案）。
	f.tickets.beginErr = errors.New("still down")
	code, body = f.do(t, alice, http.MethodPost, p+"/rollback", `{}`)
	if code != http.StatusServiceUnavailable || !strings.HasPrefix(body["error"].(string), "无法确认回滚占位") {
		t.Fatalf("rollback begin failure = %d %v", code, body)
	}
	if len(f.stub.got) != 1 {
		t.Fatalf("rollback must not run: %v", f.stub.got)
	}
}

// 占位成功后读工单失败：先落定父单（否则父单停在执行中、没有任何子单可重置，
// 只能重启），再回 503「工单状态已恢复为可继续执行」；settleTicket 调了
// FinishTicketExecute，之后可以继续执行。
func TestChangeTicket_ReloadAfterClaimFailureSettlesTicket(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	bob := bobToken(f, t)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if err := f.tickets.Approve(context.Background(), id, 9, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	tk, err := f.tickets.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	f.tickets.getErr = errors.New("failed to connect")

	// 直接调 runTicket：HTTP 入口（Execute）会先 Get 一次，走不到「占位后重读失败」这个分支
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/x", nil)
	o := f.handler.runTicket(c, 1, "bob", tk, runExecute)
	if o.code != http.StatusServiceUnavailable {
		t.Fatalf("outcome = %+v", o)
	}
	if !strings.Contains(o.msg, "本次没有执行任何语句") || !strings.Contains(o.msg, "工单状态已恢复为可继续执行") {
		t.Fatalf("msg = %q", o.msg)
	}
	if len(f.stub.got) != 0 {
		t.Fatalf("no statement may run, got %v", f.stub.got)
	}
	if f.tickets.finishTicketExecCalls == 0 {
		t.Fatal("settleTicket must call FinishTicketExecute")
	}
	// 父单已落定，不再是 executing 的死状态；工单可以继续执行
	f.tickets.getErr = nil
	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/execute", id), "")
	if code != http.StatusOK || resp["status"] != string(model.TicketExecuted) || len(f.stub.got) != 2 {
		t.Fatalf("execute after settle = %d %v, executed = %v", code, resp, f.stub.got)
	}
}

// RecoverItem 的门禁：工单锁被占（正在执行 / 回滚）回 409；取锁后重读失败回 503
// 「本次没有修改」，两者都不改工单。
func TestChangeTicket_RecoverItemGuards(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	bob := bobToken(f, t)
	id := seed(f, t, "UPDATE a SET x = 1")
	// 父子都停在 executing（进程执行途中崩溃、还没重启）
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketExecuting
	f.tickets.items[id].Items[0].Status = model.TicketExecuting
	f.tickets.mu.Unlock()
	p := fmt.Sprintf("/api/v1/change-tickets/%d/items/1/recover", id)

	// 工单被别的请求占着（它正在执行 / 回滚）：409
	if !f.tickets.LockTicket(id) {
		t.Fatal("lock ticket")
	}
	code, resp := f.do(t, bob, http.MethodPost, p, "")
	if code != http.StatusConflict || !strings.Contains(resp["error"].(string), "正在执行或回滚") {
		t.Fatalf("recover while busy = %d %v", code, resp)
	}
	f.tickets.UnlockTicket(id)
	if it := itemOf(t, f.tickets, id, 1); it.Status != model.TicketExecuting {
		t.Fatalf("recover must not modify anything, item = %s", it.Status)
	}

	// 锁之后重读失败：503「本次没有修改」
	f.tickets.failGetAfterNext()
	code, resp = f.do(t, bob, http.MethodPost, p, "")
	if code != http.StatusServiceUnavailable || !strings.Contains(resp["error"].(string), "本次没有修改") {
		t.Fatalf("recover after reload failure = %d %v", code, resp)
	}
	f.tickets.getErrAfter = 0
	tk := f.tickets.items[id]
	if tk.Status != model.TicketExecuting || tk.Items[0].Status != model.TicketExecuting {
		t.Fatalf("recover must not modify anything, got %s %+v", tk.Status, tk.Items[0])
	}
}

// 父单停在 executing、却没有任何子单在 executing（只有父单落结果没记上）：
// 对任意一条点重置会重算父单状态，200 + scope=ticket + 审计 change.recover{scope:ticket}。
func TestChangeTicket_RecoverItemRecalculatesStuckParent(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	bob := bobToken(f, t)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")

	// 两条都已 executed，父单却停在 executing（模拟父单落结果失败）
	ctx := context.Background()
	if err := f.tickets.Approve(ctx, id, 9, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if ok, err := f.tickets.BeginTicketExecute(ctx, id); err != nil || !ok {
		t.Fatalf("begin ticket = %v %v", ok, err)
	}
	for seq := 1; seq <= 2; seq++ {
		it := itemOf(t, f.tickets, id, seq)
		if ok, err := f.tickets.BeginItemExecute(ctx, it.ID); err != nil || !ok {
			t.Fatalf("begin item %d = %v %v", seq, ok, err)
		}
		if err := f.tickets.FinishItemExecute(ctx, it.ID, 1, 1, "", false); err != nil {
			t.Fatalf("finish item %d: %v", seq, err)
		}
	}
	if s := f.tickets.items[id].Status; s != model.TicketExecuting {
		t.Fatalf("parent must be stuck executing, got %s", s)
	}

	code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/items/1/recover", id), "")
	if code != http.StatusOK || resp["scope"] != "ticket" || resp["status"] != string(model.TicketExecuted) {
		t.Fatalf("recover = %d %v", code, resp)
	}
	if msg := resp["message"].(string); !strings.Contains(msg, "重算") || !strings.Contains(msg, "没有改动") {
		t.Fatalf("message = %q", msg)
	}
	if f.tickets.items[id].Status != model.TicketExecuted {
		t.Fatalf("parent = %s", f.tickets.items[id].Status)
	}
	if f.tickets.refreshCalls != 1 {
		t.Fatalf("RefreshStatus calls = %d, want 1", f.tickets.refreshCalls)
	}
	// 审计：seed 的 change.submit 一条 + 父单重算的 change.recover{scope:ticket} 一条
	var recoverEv *querysvc.AuditEvent
	for i := range rec.events {
		if rec.events[i].Action == "change.recover" {
			recoverEv = &rec.events[i]
		}
	}
	if recoverEv == nil || rec.events[0].Action != "change.submit" || len(rec.events) != 2 {
		t.Fatalf("audit events = %+v", rec.events)
	}
	if recoverEv.Detail["scope"] != "ticket" || recoverEv.Detail["ticket_id"] != id {
		t.Fatalf("recover audit detail = %v", recoverEv.Detail)
	}
}

// 停在 executing 的工单：409 的提示要区分「正在执行中」，并指向运行期出口「重置为待执行」。
// 重置后父单按子单重算（单条 approved ≠ executed → failed），可继续执行跑完。
func TestChangeTicket_ExecutingTicketHasRuntimeExit(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	bob := bobToken(f, t)
	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE a SET x = 1", "ROLLBACK a"})
	// 父子都停在 executing（进程执行途中崩溃、还没重启）
	f.tickets.mu.Lock()
	f.tickets.items[id].Status = model.TicketExecuting
	f.tickets.items[id].Items[0].Status = model.TicketExecuting
	f.tickets.mu.Unlock()
	p := fmt.Sprintf("/api/v1/change-tickets/%d", id)

	for _, action := range []string{"execute", "rollback"} {
		code, body := f.do(t, bob, http.MethodPost, p+"/"+action, `{}`)
		if code != http.StatusConflict || !strings.Contains(body["error"].(string), "正在执行中") ||
			!strings.Contains(body["error"].(string), "重置为待执行") {
			t.Fatalf("%s: status = %d, body = %v", action, code, body)
		}
	}
	// 撤销同样被拦
	if code, _ := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, p+"/cancel", `{}`); code != http.StatusConflict {
		t.Fatalf("cancel while executing = %d", code)
	}
	// 非 DBA 不能重置
	f2 := newChangeFixture(t, "developer", false)
	if code, _ := f2.do(t, bobToken(f2, t), http.MethodPost, p+"/items/1/recover", `{}`); code != http.StatusForbidden {
		t.Fatalf("developer recover status = %d", code)
	}

	// 重置：子单回到 approved，父单按子单重算成 failed（approved ≠ executed）
	code, body := f.do(t, bob, http.MethodPost, p+"/items/1/recover", "")
	if code != http.StatusOK || body["status"] != string(model.TicketApproved) {
		t.Fatalf("recover status = %d, body = %v", code, body)
	}
	got := f.tickets.items[id]
	if got.Status != model.TicketFailed {
		t.Fatalf("parent after recover = %s, want failed", got.Status)
	}
	if !strings.Contains(got.Items[0].ExecError, "结果未定") {
		t.Fatalf("recovered item = %+v", got.Items[0])
	}
	// 不是 executing 的再点：409，不重复处理
	code, _ = f.do(t, bob, http.MethodPost, p+"/items/1/recover", "")
	if code != http.StatusConflict || len(f.stub.got) != 0 {
		t.Fatalf("second recover status = %d, executed = %v", code, f.stub.got)
	}
	// failed 的工单可续跑：被推回 approved 的那条重新执行
	code, body = f.do(t, bob, http.MethodPost, p+"/execute", "")
	if code != http.StatusOK || len(f.stub.got) != 1 || f.tickets.items[id].Status != model.TicketExecuted {
		t.Fatalf("execute after recover = %d %v, executed = %v", code, body, f.stub.got)
	}
}

// 平台库读写失败：500 + 通用提示，错误原文（含 SQLSTATE / 连接信息）不回给前端。
func TestChangeTicket_StoreErrorIsOpaque(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	bob := bobToken(f, t)
	f.tickets.getErr = errors.New("failed to connect to `host=10.0.0.9 user=datawarden`: 53300 too_many_connections")
	for _, action := range []string{"approve", "reject", "execute", "rollback"} {
		code, body := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/1/"+action, `{"comment":"x"}`)
		if code != http.StatusInternalServerError || body["error"] != "工单数据暂时无法读写，请稍后重试；操作没有生效" {
			t.Fatalf("%s: status = %d, body = %v", action, code, body)
		}
		if strings.Contains(body["error"].(string), "10.0.0.9") {
			t.Fatalf("%s leaked store error", action)
		}
	}
	for _, suffix := range []string{"/items/1/skip-rollback", "/items/1/recover"} {
		code, body := f.do(t, bob, http.MethodPost, "/api/v1/change-tickets/1"+suffix, `{"comment":"x"}`)
		if code != http.StatusInternalServerError || body["error"] != "工单数据暂时无法读写，请稍后重试；操作没有生效" {
			t.Fatalf("%s = %d %v", suffix, code, body)
		}
	}
}

// 客户端断连 / 超时后，语句执行与审计都要继续：审计不能挂在请求 ctx 上，
// 也不能用「在 run 开头就启动」的预算——语句一跑长，审计就写不进去。
// 直接调 runTicket，给它一个 ctx 已取消的请求，并让语句耗时超过审计预算。
type ctxCheckAuditor struct {
	events []querysvc.AuditEvent
	bad    int // 收到时 ctx 已经取消 / 过期的次数
}

func (a *ctxCheckAuditor) Record(ctx context.Context, e querysvc.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		a.bad++
		return err
	}
	a.events = append(a.events, e)
	return nil
}

func TestChangeTicket_AuditSurvivesRequestCancel(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	// 审计预算远小于语句耗时：如果 ctx 在 run 开头就建，到这里必然已过期
	oldAudit, oldPersist := changeAuditTimeout, changePersistTimeout
	changeAuditTimeout, changePersistTimeout = 50*time.Millisecond, 2*time.Second
	t.Cleanup(func() { changeAuditTimeout, changePersistTimeout = oldAudit, oldPersist })
	f.stub.delay = 200 * time.Millisecond

	id := seedDirect(t, f.tickets, 2, [2]string{"UPDATE cfg SET v = 2 WHERE id = 1", "UPDATE cfg SET v = 1 WHERE id = 1"})
	if err := f.tickets.Approve(context.Background(), id, 7, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	tk, _ := f.tickets.Get(context.Background(), id)

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/x", nil).WithContext(cctx)

	o := f.handler.runTicket(c, 1, "alice", tk, runExecute)
	if o.code != 0 || o.body["status"] != model.TicketExecuted {
		t.Fatalf("outcome = %+v", o)
	}
	if len(f.stub.got) != 1 {
		t.Fatalf("statement must still run, got %v", f.stub.got)
	}
	if rec.bad != 0 || len(rec.events) != 1 || rec.events[0].Action != "change.execute" ||
		rec.events[0].Detail["sql"] != tk.Items[0].SQLText || rec.events[0].Detail["persist_failed"] != false {
		t.Fatalf("audit: bad ctx = %d, events = %+v", rec.bad, rec.events)
	}
}

// 审计：submit 带父单 id 与逐条语句；执行 / 回滚每条子单各记一条（带 seq / item_id / sql）。
func TestChangeTicket_AuditPerItem(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	bob := bobToken(f, t)
	id := seed(f, t, "UPDATE a SET x = 1", "UPDATE b SET y = 2")
	if code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`); code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, resp)
	}
	if code, resp := f.do(t, bob, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/rollback", id), ""); code != http.StatusOK {
		t.Fatalf("rollback = %d %v", code, resp)
	}

	submit, approveEv := 0, 0
	execs, rolls := map[int]bool{}, map[int]bool{}
	for _, e := range rec.events {
		switch e.Action {
		case "change.submit":
			submit++
			if e.Detail["ticket_id"] != id || e.Detail["statements"] != 2 {
				t.Fatalf("submit detail = %v", e.Detail)
			}
			if list, ok := e.Detail["sql_list"].([]string); !ok || len(list) != 2 || list[1] != "UPDATE b SET y = 2" {
				t.Fatalf("submit sql_list = %v", e.Detail["sql_list"])
			}
		case "change.approve":
			approveEv++
		case "change.execute":
			execs[e.Detail["seq"].(int)] = true
			if e.Detail["ticket_id"] != id || e.Detail["sql"] == "" || e.Detail["persist_failed"] != false {
				t.Fatalf("execute detail = %v", e.Detail)
			}
		case "change.rollback":
			rolls[e.Detail["seq"].(int)] = true
			if e.Detail["ticket_id"] != id || e.Detail["sql"] == "" {
				t.Fatalf("rollback detail = %v", e.Detail)
			}
		}
	}
	if submit != 1 || approveEv != 1 || len(execs) != 2 || len(rolls) != 2 {
		t.Fatalf("submit = %d, approve = %d, executes = %v, rollbacks = %v", submit, approveEv, execs, rolls)
	}
}

// fakeRedisSnapshotService 是提交阶段用的 Redis 替身：包住一个没有连接的
// QueryService（生产环境的样子），只让快照采集返回「所有 key 原本不存在」。
// 这样提交路径能真正走到「生成回滚语句」那一步，又不碰真库。
type fakeRedisSnapshotService struct{ *redisq.QueryService }

func (s fakeRedisSnapshotService) SnapshotKeys(_ context.Context, keys []string) ([]redisq.RedisSnapshot, error) {
	out := make([]redisq.RedisSnapshot, 0, len(keys))
	for _, k := range keys {
		out = append(out, redisq.RedisSnapshot{Key: k, Type: "none"})
	}
	return out, nil
}

// 流转来的工单要在通知正文里多一行来源：否则 DBA 群会收到两条一模一样的
// 「新工单待审批」，第二条没人知道为什么要再批一次。
func TestChangeTicketSubmitLines_PromotedFrom(t *testing.T) {
	plain := changeTicketSubmitLines(&BuildTicketResult{
		TicketID: 12, DatasourceName: "shop-prod", Database: "shop", StatementCount: 2,
	})
	for _, l := range plain {
		if strings.Contains(l, "流转") {
			t.Fatalf("plain ticket should not mention 流转: %v", plain)
		}
	}

	promoted := changeTicketSubmitLines(&BuildTicketResult{
		TicketID: 13, DatasourceName: "shop-prod", Database: "shop", StatementCount: 2,
		PromotedFrom: &PromotedFrom{TicketID: 12, EnvName: "测试", ToEnvName: "生产"},
	})
	var found bool
	for _, l := range promoted {
		if strings.Contains(l, "#12") && strings.Contains(l, "测试") {
			found = true
		}
	}
	if !found {
		t.Fatalf("promoted ticket should mention source ticket and env: %v", promoted)
	}
	if len(promoted) != len(plain)+1 {
		t.Fatalf("promoted should have exactly one extra line: plain=%v promoted=%v", plain, promoted)
	}
}

// PromotedFrom 为零值时（TicketID=0）不追加来源行：
// 半构造的结果（有 EnvName 没 TicketID）不该在群里打出「由 #0 流转而来」。
func TestChangeTicketSubmitLines_PromotedFromZeroID(t *testing.T) {
	lines := changeTicketSubmitLines(&BuildTicketResult{
		TicketID: 14, DatasourceName: "shop-prod", Database: "shop", StatementCount: 1,
		PromotedFrom: &PromotedFrom{EnvName: "测试", ToEnvName: "生产"},
	})
	for _, l := range lines {
		if strings.Contains(l, "流转") {
			t.Fatalf("zero-id PromotedFrom should be ignored: %v", lines)
		}
	}
}

// promotedFromTicketID：nil 必须变成 nil，不能是 0 的指针——
// 0 会写进 promoted_from_ticket_id 并撞上外键（没有 id=0 的工单）。
func TestPromotedFromTicketID(t *testing.T) {
	if got := promotedFromTicketID(nil); got != nil {
		t.Errorf("nil PromotedFrom should map to nil, got %v", *got)
	}
	got := promotedFromTicketID(&PromotedFrom{TicketID: 42})
	if got == nil || *got != 42 {
		t.Fatalf("want 42, got %v", got)
	}
}

// 定时执行时间的三档校验：格式错、过去、超 30 天都要 400 且文案各自不同，
// 空值走立即执行。
func TestChangeTicket_Create_ScheduledAtValidation(t *testing.T) {
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	tooFar := time.Now().Add(31 * 24 * time.Hour).UTC().Format(time.RFC3339)
	ok := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	// 边界值：恰好 30 天应放行（判据是 `>`），这里留 1 分钟余量，
	// 因为用例里的 now 在用例定义时就算好，而服务端另有自己的 now——
	// 两者相差的毫秒会把这个「恰好」推过界。
	justUnder := time.Now().Add(maxScheduleAhead - time.Minute).UTC().Format(time.RFC3339)

	cases := []struct {
		name     string
		sched    string
		want     int
		contains string
	}{
		{"格式错", `"scheduled_at":"2026-12-09 02:00"`, http.StatusBadRequest, "定时执行时间格式不正确"},
		{"过去", `"scheduled_at":"` + past + `"`, http.StatusBadRequest, "必须晚于当前时刻"},
		{"超过 30 天", `"scheduled_at":"` + tooFar + `"`, http.StatusBadRequest, "不能超过 30 天"},
		{"恰好 30 天内 1 分钟", `"scheduled_at":"` + justUnder + `"`, http.StatusCreated, ""},
		{"空串按立即执行", `"scheduled_at":""`, http.StatusCreated, ""},
		{"两小时后", `"scheduled_at":"` + ok + `"`, http.StatusCreated, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newChangeFixture(t, "developer", false)
			body := `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1",` + c.sched + `}`
			code, resp := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", body)
			if code != c.want {
				t.Fatalf("status = %d, body = %v", code, resp)
			}
			if c.contains != "" && !strings.Contains(resp["error"].(string), c.contains) {
				t.Fatalf("error = %q, want contains %q", resp["error"], c.contains)
			}
		})
	}
}

// 定时单落库后，父单要带着计划时间；立即执行单必须是 nil。
// 这条守的是「请求字段真的传到了 CreateTicketInput」——只测状态码会漏掉中间一层。
func TestChangeTicket_Create_ScheduledAtPersisted(t *testing.T) {
	// Truncate 是**必需**的，不是装饰：time.RFC3339 布局不含小数秒，
	// at.Format(RFC3339) 会把纳秒丢掉，服务端解析回来的是整秒。
	// 不截断的话，下面的 Equal 断言会因为这点小数恒不相等。
	at := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)
	f := newChangeFixture(t, "developer", false)
	body := `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1","scheduled_at":"` +
		at.Format(time.RFC3339) + `"}`
	code, resp := f.do(t, loginAndGetToken(t, f.engine, "alice", "correct"), http.MethodPost, "/api/v1/change-tickets", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", code, resp)
	}
	tk := f.tickets.items[int64(resp["id"].(float64))]
	if tk.ScheduledAt == nil || !tk.ScheduledAt.Equal(at) {
		t.Fatalf("ScheduledAt = %v, want %v", tk.ScheduledAt, at)
	}

	f2 := newChangeFixture(t, "developer", false)
	code, resp = f2.do(t, loginAndGetToken(t, f2.engine, "alice", "correct"), http.MethodPost,
		"/api/v1/change-tickets", `{"datasource_id":1,"database":"shop","description":"t","sql_text":"UPDATE a SET x = 1"}`)
	if code != http.StatusCreated {
		t.Fatalf("status = %d", code)
	}
	if tk := f2.tickets.items[int64(resp["id"].(float64))]; tk.ScheduledAt != nil {
		t.Fatalf("plain ticket ScheduledAt = %v, want nil", tk.ScheduledAt)
	}
}
// seedDirectScheduled 建一张带计划时间的单（模拟"已提交、待审批"）。
func seedDirectScheduled(t *testing.T, m *memTickets, uid int64, at time.Time, stmts ...[2]string) int64 {
	t.Helper()
	tk := &model.ChangeTicket{
		UserID: uid, DatasourceID: 1, Database: "shop", Description: "定时",
		ScheduledAt: &at,
	}
	sqls := make([]string, 0, len(stmts))
	for _, p := range stmts {
		sqls = append(sqls, p[0])
		tk.Items = append(tk.Items, model.ChangeTicketItem{SQLText: p[0], RollbackSQL: p[1]})
	}
	tk.SQLText = strings.Join(sqls, ";\n")
	id, err := m.CreateTicket(context.Background(), tk)
	if err != nil {
		t.Fatalf("seed scheduled: %v", err)
	}
	return id
}

// 审批一张**还没到点**的定时单：审批生效、一次语句都不执行、
// 响应带 deferred，工单停在 approved 等调度器。
//
// 这条是回归保护：删掉 Approve 里的定时分支，语句会被立刻执行。
func TestChangeTicket_ApproveScheduledDoesNotRunNow(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	at := time.Now().Add(3 * time.Hour).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"})

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"到点跑"}`)
	if code != http.StatusOK {
		t.Fatalf("approve status = %d, body = %v", code, body)
	}
	if body["deferred"] != true {
		t.Fatalf("body = %v, want deferred", body)
	}
	if len(f.stub.got) != 0 {
		t.Fatalf("executed sql = %v, want none", f.stub.got)
	}
	if tk := f.tickets.items[id]; tk.Status != model.TicketApproved {
		t.Fatalf("status = %s, want approved", tk.Status)
	}
	// 回归保护（非变异哨兵）：当前没有任何代码会在审批路径上写 scheduled_fired_at，
	// 所以这条现在恒真。它守的是将来——认领（ClaimScheduled）只该由调度器调用，
	// 一旦有人误挂到 Approve 上，这张单就再也不会被 DueScheduled 选中。
	if tk := f.tickets.items[id]; tk.ScheduledFiredAt != nil {
		t.Fatalf("ScheduledFiredAt = %v, want nil (must not be claimed by approve)", tk.ScheduledFiredAt)
	}
	// stopped 与 deferred 一起构成前端判据：showRunResult 先看 deferred 走 warning，
	// 少一个就会落到 success 分支，让人以为语句已经执行。
	if body["stopped"] != true {
		t.Fatalf("body = %v, want stopped", body)
	}
	if msg, _ := body["error"].(string); msg == "" || !strings.Contains(msg, "定时") {
		t.Fatalf("error = %q, want contains 定时", body["error"])
	}
	// 未到点的正文必须说清「无需手动操作」：只说「会定时执行」，
	// 值班人可能顺手点一下「执行」，语句就提前跑生产库了。
	if msg, _ := body["error"].(string); !strings.Contains(msg, "无需手动操作") {
		t.Fatalf("error = %q, want contains 无需手动操作", body["error"])
	}
}

// 审批一张**已经过点**的定时单：同样不执行，但文案要说明「计划时间已过」，
// 让人知道该点「执行」而不是等。
func TestChangeTicket_ApproveScheduledPastDue(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	at := time.Now().Add(-30 * time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"})

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"压了两天"}`)
	if code != http.StatusOK || body["deferred"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if len(f.stub.got) != 0 {
		t.Fatalf("executed sql = %v, want none", f.stub.got)
	}
	if !strings.Contains(body["error"].(string), "已过") {
		t.Fatalf("error = %q, want contains 已过", body["error"])
	}
}

// 审批一张**已被调度器认领**的定时单：文案必须说「平台正在处理」，
// 既不能说「会在计划时间自动执行」，更不能说「已过点、请点执行」。
//
// 这条守的是三档的**顺序**：先判 fired_at，再判到没到点。
// 若反过来（只看时间），正在跑的定时单会拿到「请点执行」，
// 审批人照着点会撞上执行占位回 409，进而以为审批没生效、反复重试。
//
// 变异哨兵：把 change_ticket_handler.go 里 `if existing.ScheduledFiredAt != nil`
// 那一段整块删掉 → 必须变红（会落到「已过点」文案）。
func TestChangeTicket_ApproveScheduledAlreadyClaimed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 计划时间已过、且已被认领：这正是「调度器正在跑」的现场。
	at := time.Now().Add(-10 * time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"})
	fired := time.Now().UTC()
	f.tickets.items[id].ScheduledFiredAt = &fired

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"点了两次"}`)
	if code != http.StatusOK || body["deferred"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if len(f.stub.got) != 0 {
		t.Fatalf("executed sql = %v, want none", f.stub.got)
	}
	msg, _ := body["error"].(string)
	// 断言「已受理/已接管」而不是「正在执行」：认领与开跑之间进程可能崩掉，
	// 这一档的实情是「平台受理了，结果未知」，说「正在跑」会让人白等半小时。
	if !strings.Contains(msg, "已经受理") {
		t.Fatalf("error = %q, want contains 已经受理", msg)
	}
	// 已认领的单绝不能请人去点执行——点了必撞占位 409。
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)
	if guideToExec.MatchString(msg) {
		t.Fatalf("已被认领的定时单不该让人手动执行, error = %q", msg)
	}
	// 也不能说「平台会/将在计划时间自动执行」：计划时间已经过了，
	// 平台上就在跑，这句会让审批人坐着等一个不会再来一次的事件。
	if strings.Contains(msg, "平台会在计划时间") {
		t.Fatalf("error = %q, 已认领的单不能说「平台会在计划时间自动执行」", msg)
	}
	if !strings.Contains(msg, "不需要再做任何操作") {
		t.Fatalf("error = %q, want contains 不需要再做任何操作", msg)
	}
}

// 审批一张**已确认漏跑**的定时单：文案必须说「平台不会再自动执行、请点执行」。
//
// 漏跑单与「正在跑」的单共用 fired_at 非空这一事实（MarkScheduleMissed 写同一列），
// 只能靠 24h 补跑窗口区分。判错这一档的后果是：审批人被告知「平台已经在处理」，
// 于是坐着等一个永远不会来的执行结果，这张单就躺着一动不动。
//
// 变异哨兵：把 handler 里那句 `!existing.ScheduledAt.After(now-scheduleCatchUpWindow)`
// 判据整块删掉（退化成只看 fired_at 非空）→ 必须变红。
func TestChangeTicket_ApproveScheduledMissed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	// 计划时间在 25 小时前：已出 24h 补跑窗口。
	at := time.Now().Add(-25 * time.Hour).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"})
	missed := time.Now().Add(-time.Hour).UTC()
	f.tickets.items[id].ScheduledFiredAt = &missed

	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{"comment":"补批"}`)
	if code != http.StatusOK || body["deferred"] != true {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if len(f.stub.got) != 0 {
		t.Fatalf("executed sql = %v, want none", f.stub.got)
	}
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "不会再自动执行") {
		t.Fatalf("error = %q, want contains 不会再自动执行", msg)
	}
	// 漏跑单必须请人去执行——它已经没人管了。
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)
	if !guideToExec.MatchString(msg) {
		t.Fatalf("漏跑单必须请人手动执行, error = %q", msg)
	}
	// 绝不能出现「已经开始处理 / 正在执行」：这是谎话，且会让人坐着等。
	for _, lie := range []string{"已经开始处理", "正在执行", "正在跑"} {
		if strings.Contains(msg, lie) {
			t.Fatalf("漏跑单不能说 %q, error = %q", lie, msg)
		}
	}
}

// 审批定时单的群消息必须与响应正文同口径：已认领（在跑）的不能说「需手动点执行」，
// 已漏跑的不能说「正在执行」。
//
// 这条守的是「两处文案一起改」。只改 handler 不改 notify_hook 的话，网页说
// 「平台正在跑」、群里说「请手动点执行」，两个值班人会各自按自己看到的那句行事。
//
// 变异哨兵：把 changeApproveScheduledLines 改回只判 `ScheduledAt.After(now)`
// 两档 → 前两个子用例必须变红。
func TestChangeApproveScheduledLines_ClaimedAndMissed(t *testing.T) {
	// 造数据与分档共用同一个 now：边界值（恰好 now-24h）必须与判据看到
	// 的时钟同源，否则毫秒漂移会让它随机落到两侧。
	//
	// 注意：下面对 changeApproveScheduledLines 传 now、而不是让它内部再取
	// 一次 time.Now()，是为了让「群消息与响应正文共用同一时刻」成为**结构性
	// 事实**。这条约束单测抓不到（两次时钟相差微秒级，构造不出稳定红），
	// 只能靠签名里必须有 now 参数来保证——改回内部取时钟不会有任何用例变红。
	now := time.Now().Truncate(time.Second)
	future := now.Add(3 * time.Hour)
	recentPast := now.Add(-time.Hour)
	longPast := now.Add(-25 * time.Hour)
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)

	t.Run("已接管的不催人手动执行", func(t *testing.T) {
		fired := now.Add(-time.Minute)
		tk := &model.ChangeTicket{
			ID: 7, DatasourceName: "生产库", Database: "shop",
			Items:            []model.ChangeTicketItem{{Seq: 1}},
			ScheduledAt:      &recentPast,
			ScheduledFiredAt: &fired,
		}
		joined := strings.Join(changeApproveScheduledLines(tk, now), "\n")
		if !strings.Contains(joined, "平台已接管") {
			t.Fatalf("want 平台已接管:\n%s", joined)
		}
		if guideToExec.MatchString(joined) {
			t.Fatalf("正在跑的定时单不该让人手动执行:\n%s", joined)
		}
	})

	t.Run("已漏跑", func(t *testing.T) {
		fired := now.Add(-20 * time.Hour)
		tk := &model.ChangeTicket{
			ID: 7, DatasourceName: "生产库", Database: "shop",
			Items:            []model.ChangeTicketItem{{Seq: 1}},
			ScheduledAt:      &longPast,
			ScheduledFiredAt: &fired,
		}
		joined := strings.Join(changeApproveScheduledLines(tk, now), "\n")
		if !strings.Contains(joined, "补跑窗口") {
			t.Fatalf("want 补跑窗口:\n%s", joined)
		}
		if !guideToExec.MatchString(joined) {
			t.Fatalf("漏跑单必须请人手动执行:\n%s", joined)
		}
		if strings.Contains(joined, "正在执行") {
			t.Fatalf("漏跑单不能说正在执行:\n%s", joined)
		}
	})

	t.Run("未到点仍在老口径", func(t *testing.T) {
		tk := &model.ChangeTicket{
			ID: 7, DatasourceName: "生产库", Database: "shop",
			Items:       []model.ChangeTicketItem{{Seq: 1}},
			ScheduledAt: &future,
		}
		joined := strings.Join(changeApproveScheduledLines(tk, now), "\n")
		if !strings.Contains(joined, "到点自动执行") || guideToExec.MatchString(joined) {
			t.Fatalf("未到点应为「到点自动执行」且不含手动指引:\n%s", joined)
		}
	})
}

// 没有计划时间的单仍然「审批通过即执行」——这条守住立即执行的老路径。
func TestChangeTicket_ApproveImmediateStillRuns(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	alice := loginAndGetToken(t, f.engine, "alice", "correct")
	id := seedDirect(t, f.tickets, 1, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"})
	code, body := f.do(t, alice, http.MethodPost, fmt.Sprintf("/api/v1/change-tickets/%d/approve", id), `{}`)
	if code != http.StatusOK || body["status"] != string(model.TicketExecuted) {
		t.Fatalf("status = %d, body = %v", code, body)
	}
}


// deferred 通知的原因行：对还没到点的定时单，绝不能出现「请手动点执行」。
//
// 这条消息发到群里就撤不回来。若定时单落到兜底文案，看到的人会去点
// 「执行」，语句就在计划时间之前跑了生产库——这比消息难看严重得多。
func TestDeferredReasonLine(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)

	// 禁用措辞用正则而不是字面量：只看「手动点」会漏掉
	// 「请手动执行」「在工单里点执行」「由 DBA 执行」这些同义改写，
	// 而它们的后果一样——看到的人会去点，语句提前跑。
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)

	cases := []struct {
		name     string
		ticket   *model.ChangeTicket
		why      string
		contains string
		forbid   bool // true 表示不得出现任何「让人去点执行」的措辞
	}{
		{"定时未到点", &model.ChangeTicket{ScheduledAt: &future}, "定时", "不需要手动操作", true},
		{"定时已过点", &model.ChangeTicket{ScheduledAt: &past}, "定时", "计划执行时间已过", false},
		{"状态竞争优先于定时", &model.ChangeTicket{ScheduledAt: &future}, "该工单正在执行或回滚", "正在被执行或回滚", true},
		{"被改动优先于定时", &model.ChangeTicket{ScheduledAt: &future}, "工单状态刚被别人改动", "刚被别人改动", true},
		{"普通单兜底", &model.ChangeTicket{}, "自动执行没有开始", "手动点「执行」", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := deferredReasonLine(c.ticket, c.why, time.Now())
			if !strings.Contains(got, c.contains) {
				t.Fatalf("got %q, want contains %q", got, c.contains)
			}
			if c.forbid && guideToExec.MatchString(got) {
				t.Fatalf("got %q, 不该出现「让人去点执行」的措辞", got)
			}
		})
	}
}

// 「定时已过点」必须确实让人去点执行——这一支的处置与未到点相反，
// 少写这句，DBA 会一直等一个永远不会来的自动执行。
func TestDeferredReasonLine_PastDueAsksOperator(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)
	got := deferredReasonLine(&model.ChangeTicket{ScheduledAt: &past}, "定时", time.Now())
	if !guideToExec.MatchString(got) {
		t.Fatalf("已过点的定时单必须请人手动执行, got %q", got)
	}
}

// 已认领的定时单在「已通过但没执行」这条群消息里也不能被催着点执行。
//
// 变异哨兵：把这处分支改回「只判 ScheduledAt.After(now)」→ 前两个子用例红。
//
// 为什么现在才补：这条分支在审批路径上不可达（Approve 会提前 return），
// 但 notifyDeferred 本身是普通路径，一旦将来有人把定时单接到这里，
// 对一张已认领的单说「请手动点执行」，点下去就撞执行占位回 409。
func TestDeferredReasonLine_ClaimedScheduled(t *testing.T) {
	now := time.Now()
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)

	// 已认领、仍在窗口内：平台已接管，不能给手动指引。
	recent := now.Add(-time.Hour)
	fired := now.Add(-time.Minute)
	got := deferredReasonLine(&model.ChangeTicket{ScheduledAt: &recent, ScheduledFiredAt: &fired}, "定时", now)
	if guideToExec.MatchString(got) {
		t.Fatalf("已认领的定时单不该给手动执行指引, got %q", got)
	}
	if !strings.Contains(got, "已接管") {
		t.Fatalf("已认领应说明平台已接管, got %q", got)
	}

	// 已认领但早已出窗（fired_at 是漏跑标记）：必须请人手动执行。
	longPast := now.Add(-30 * time.Hour)
	got = deferredReasonLine(&model.ChangeTicket{ScheduledAt: &longPast, ScheduledFiredAt: &fired}, "定时", now)
	if !guideToExec.MatchString(got) {
		t.Fatalf("漏跑的定时单必须请人手动执行, got %q", got)
	}

	// 未到点：等平台，同样不给手动指引。
	future := now.Add(3 * time.Hour)
	got = deferredReasonLine(&model.ChangeTicket{ScheduledAt: &future}, "定时", now)
	if guideToExec.MatchString(got) {
		t.Fatalf("未到点的定时单不该给手动执行指引, got %q", got)
	}
}


// 审批定时单的群消息必须写明「执行时间」与「到点自动执行」。
//
// 照搬立即执行那条正文（只写「已通过」）的话，群里看到的人会以为
// 语句已经跑过了——而这张单要到几小时后才动生产库。这条消息是
// 值班人唯一能提前介入的窗口，不能省。
func TestChangeApproveScheduledLines(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	future := now.Add(3 * time.Hour)
	tk := &model.ChangeTicket{
		ID: 7, DatasourceName: "生产库", Database: "shop",
		Items:       []model.ChangeTicketItem{{Seq: 1}},
		ScheduledAt: &future,
	}

	joined := strings.Join(changeApproveScheduledLines(tk, now), "\n")
	for _, want := range []string{"执行时间", "定时", "到点自动执行"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("群消息缺 %q://n%s", want, joined)
		}
	}
	// 未到点绝不能说「需手动点执行」：说了就会有人去点，语句提前跑。
	guideToExec := regexp.MustCompile(`请点|去点|需手动|请手动|点「执行」|点执行|由 ?DBA`)
	if guideToExec.MatchString(joined) {
		t.Fatalf("未到点的定时单不该让人手动执行:\n%s", joined)
	}

	// 已过点则相反，必须明确请人执行。
	past := now.Add(-3 * time.Hour)
	tk.ScheduledAt = &past
	joined = strings.Join(changeApproveScheduledLines(tk, now), "\n")
	if !strings.Contains(joined, "不会自动执行") || !guideToExec.MatchString(joined) {
		t.Fatalf("已过点的定时单必须说明不会自动执行并请人执行:\n%s", joined)
	}
}

// 定时触发路径没有 gin 上下文：RunScheduled 必须能把单子从头跑到尾，
// 不 panic，且审计带上 trigger=scheduled。
func TestChangeTicket_RunScheduledRunsWithoutGinContext(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	// 先审批（此时已过点，平台不会自动执行），模拟「审批人压了半小时」。
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	if _, err := f.handler.RunScheduled(context.Background(), id); err != nil {
		t.Fatalf("RunScheduled: %v", err)
	}
	if len(f.stub.got) != 2 {
		t.Fatalf("executed %d statements, want 2: %v", len(f.stub.got), f.stub.got)
	}
	if tk := f.tickets.items[id]; tk.Status != model.TicketExecuted {
		t.Fatalf("status = %s, want executed", tk.Status)
	}
	// 操作人必须是系统身份而不是申请人 / 审批人：定时路径没有任何人在
	// 页面上操作，审计的 actor 落到 1 或 2 就是把机器动作记到人头上。
	// 断言落在这里而不是子单列上：executed_by 在当前 schema 里不存在，
	// 判别力只有审计的 actor + detail.trigger 这一处。
	execs := 0
	for _, e := range rec.events {
		if e.Action != "change.execute" {
			continue
		}
		execs++
		if e.ActorID != scheduledActorID || e.ActorName != scheduledActorName {
			t.Fatalf("change.execute actor = %d/%q, want %d/%q",
				e.ActorID, e.ActorName, scheduledActorID, scheduledActorName)
		}
		if e.Detail["trigger"] != "scheduled" {
			t.Fatalf("change.execute detail.trigger = %v, want scheduled (detail=%v)", e.Detail["trigger"], e.Detail)
		}
	}
	if execs != 2 {
		t.Fatalf("change.execute 审计 %d 条, want 2", execs)
	}
}

// 调度器已经认领过（scheduled_fired_at 非空）的单，RunScheduled 仍要不 panic 地跑完：
// 认领只是写入触发时刻，真正的执行权由父单占位（BeginTicketExecute）决定。
//
// 这条守的是 Task 5 装配时的顺序：调度器先 Claim 再 Run，若 RunScheduled 因
// fired_at 已被写过而拒绝执行，所有到点的单都会永远停在 approved。
func TestChangeTicket_RunScheduledAfterClaim(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	f.tickets.mu.Lock()
	fired := time.Now().UTC()
	f.tickets.items[id].ScheduledFiredAt = &fired
	f.tickets.mu.Unlock()

	if _, err := f.handler.RunScheduled(context.Background(), id); err != nil {
		t.Fatalf("RunScheduled after claim: %v", err)
	}
	if len(f.stub.got) != 2 || f.tickets.items[id].Status != model.TicketExecuted {
		t.Fatalf("executed = %v, status = %s", f.stub.got, f.tickets.items[id].Status)
	}
}

// RunScheduled 对一张已被别人执行过的单必须是幂等的（返回 nil 或错误都行，
// 但**不能**再执行一遍）。这里断言「不会第二次连库」。
func TestChangeTicket_RunScheduledIsIdempotent(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := f.handler.RunScheduled(context.Background(), id); err != nil {
		t.Fatalf("first run: %v", err)
	}
	n := len(f.stub.got)
	if _, err := f.handler.RunScheduled(context.Background(), id); err == nil {
		t.Fatal("second RunScheduled must report an error (ticket is no longer approved)")
	}
	if len(f.stub.got) != n {
		t.Fatalf("second run executed %d more statements", len(f.stub.got)-n)
	}
}

// 「没抢到锁」在定时路径上必须显式报错，不能静默成功。
//
// 与 runAfterApprove 的区别：那条路径要回 200 + deferred 是因为页面上有人
// 等着审批结果；定时路径没人等，唯一的上游是调度器，它据此判断「本次没能执行」。
// 若这里回 nil，调度器会把一张其实没跑的单当作已执行。
func TestChangeTicket_RunScheduledLockBusyReportsError(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if !f.tickets.LockTicket(id) {
		t.Fatal("lock ticket")
	}
	if _, err := f.handler.RunScheduled(context.Background(), id); err == nil {
		t.Fatal("RunScheduled must report an error when the ticket is busy")
	}
	f.tickets.UnlockTicket(id)
	if len(f.stub.got) != 0 {
		t.Fatalf("executed sql = %v, want none", f.stub.got)
	}
	if tk := f.tickets.items[id]; tk.Status != model.TicketApproved {
		t.Fatalf("status = %s, want approved", tk.Status)
	}
}

// 语句执行失败时 RunScheduled 必须报错，不能因为 code==0 就当成功。
//
// 变异哨兵：把 change_schedule.go 里 `st != executed && st != rolled_back`
// 那段整块删掉，RunScheduled 会返回 nil —— 本用例必须变红。
// 调度器把一次生产库的失败执行当成「跑完了」，日志里只剩一条成功记录。
func TestChangeTicket_RunScheduledFailedReportsError(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// 让语句执行报错：ExecuteChange 一定会失败，子单落 failed、父单落 failed。
	f.stub.execErr = errors.New("syntax error at or near \"UPDAT\"")

	if _, err := f.handler.RunScheduled(context.Background(), id); err == nil {
		t.Fatal("RunScheduled 必须报错：语句执行失败时返回 nil 会让调度器当成成功")
	}
	if tk := f.tickets.items[id]; tk.Status == model.TicketExecuted {
		t.Fatalf("status = %s, want a failure status", tk.Status)
	}
}

// 结尾 freshGet 失败时 body 里没有 status：RunScheduled 必须报错，不能静默成功。
//
// 这是 Task 4 复核发现的 P1。真实场景：语句已经执行、状态已经落库为 failed、
// 群里已经发了「执行失败」，但结尾那次重读失败 → body 缺 status。
// 此时返回 nil 的话，调度器日志里这一轮只留下「跑完了」，事后完全查不出
// 这次失败发生过（审计散在各子单里，没人会去对）。
//
// 变异哨兵：把 `if !ok || st == ""` 这一支删掉（或改成 `return o, nil`），
// 本用例变红。
func TestChangeTicket_RunScheduledMissingStatusReportsError(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// 只让**结尾**那次 Get 失败：语句照常执行、状态照常落库，
	// 只有 runTicket 结尾的 freshGet 失败——这正是 P1 的现场。
	f.tickets.mu.Lock()
	f.tickets.armGetErrOnFinishTicket = true
	f.tickets.mu.Unlock()
	defer func() {
		f.tickets.mu.Lock()
		f.tickets.armGetErrOnFinishTicket = false
		f.tickets.getErrOnFinishTicket = false
		f.tickets.mu.Unlock()
	}()

	_, err := f.handler.RunScheduled(context.Background(), id)
	if err == nil {
		t.Fatal("RunScheduled 必须报错：取不到最终状态时不能当成成功")
	}
	// 语句确实执行了——这正是「必须报错」的理由：不能说「没跑」。
	if len(f.stub.got) != 2 {
		t.Fatalf("executed = %v, want 2 (语句应已执行)", f.stub.got)
	}
}

// 定时路径的群消息只能发一条。
//
// runTicket 结尾原本同时调 notifyScheduledRun 与 notifyRunResult：
// 两条正文几乎一样，群里看到「已执行」两次，第一反应是「跑了两遍」——
// 而这是这张单最不该被怀疑的事。
//
// 变异哨兵：把结尾的 if/else 改回两句都调，本用例变红。
func TestChangeTicket_RunScheduledNotifiesOnce(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	cap := &captureNotifier{}
	installNotifier(t, cap, "https://dw.example.com")

	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := f.handler.RunScheduled(context.Background(), id); err != nil {
		t.Fatalf("RunScheduled: %v", err)
	}

	// 只数「执行结果」类事件：change.executed 一条就够。
	got := 0
	for _, e := range cap.events() {
		if e.Type == "change.executed" {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("change.executed 通知 %d 条, want 1（重复会让人以为跑了两遍）", got)
	}
}

// 定时执行的子单审计必须带上原申请人 user_id。
//
// actor 是 system:scheduler（uid=0），事后再问「这是谁要改的」时，
// 只凭 actor 答不出来，也不该去 join 工单表（工单可能已被清理）。
func TestChangeTicket_RunScheduledAuditCarriesRequester(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })

	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := f.handler.RunScheduled(context.Background(), id); err != nil {
		t.Fatalf("RunScheduled: %v", err)
	}
	// seedDirectScheduled 建单用的申请人是 uid 1。
	var found bool
	for _, e := range rec.events {
		if e.Action != "change.execute" {
			continue
		}
		found = true
		// JSON 里是数字，detail 是 map 所以拿到的是 float64 或 int64。
		if v, ok := e.Detail["requested_by"]; !ok || v == nil {
			t.Fatalf("change.execute detail 缺 requested_by（原申请人）, detail=%v", e.Detail)
		}
	}
	if !found {
		t.Fatal("没有 change.execute 审计")
	}
}

// 执行途中 panic 时 RunScheduled 必须返回 error，并且**不能**让 panic 逃出调用栈。
//
// 调度器是单个 goroutine：一次未被兜住的 panic 会带走整个 tick 循环，
// 之后所有定时单都不再执行；而定时路径没有 gin，gin 的 recover 也救不到它。
//
// 变异哨兵：删掉 RunScheduled 顶部的 defer/recover，本用例在测试进程里直接 panic
// （= 红）；把 recover 里那行 `err = …` 删掉，本用例拿到 nil（= 红）。
// 只写 `recover()` 不赋 err 是最容易犯的错：函数沿零值返回，等于报成功。
func TestChangeTicket_RunScheduledPanicReportsError(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// 让 adapter 在执行途中 panic：模拟连接池空指针 / 驱动内部越界。
	f.stub.panicOnExec = true

	_, err := f.handler.RunScheduled(context.Background(), id)
	if err == nil {
		t.Fatal("RunScheduled 必须返回 error：panic 被 recover 后不能沿零值当成功")
	}
	if !strings.Contains(err.Error(), "panic") {
		t.Fatalf("error = %q, 应说明是执行过程 panic", err)
	}
}

// 定时触发必须先留一条 change.schedule_fired，再调 runTicket。
//
// 回归保护 + 变异哨兵（整段删掉 / 挪到 runTicket 之后都会红）：
//   - 删掉：审计里一条 schedule_fired 都没有，事后只看得到操作人是 uid=0 的
//     change.execute，读起来像「有人用系统账号手工跑了生产库」；
//   - 挪到 runTicket 之后：执行失败时这条审计就丢了，
//     「平台到点触发过这张单」这件事没有任何痕迹。
//
// 用一张**正常执行**的单钉住两点：失败的定时单在别的用例里已经有覆盖，
// 那条路径会走自动回滚、审计事件很多，顺序断言反而看不清。
// 这里断言 fired 只有一条、且在所有 change.execute 之前。
func TestChangeTicket_RunScheduledAuditsFiredBeforeRun(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	at := time.Now().Add(-time.Minute).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})
	if err := f.tickets.Approve(context.Background(), id, 2, "ok"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	if _, err := f.handler.RunScheduled(context.Background(), id); err != nil {
		t.Fatalf("RunScheduled: %v", err)
	}

	firedIdx, firstExecIdx := -1, -1
	for i, e := range rec.events {
		switch e.Action {
		case "change.schedule_fired":
			if firedIdx >= 0 {
				t.Fatalf("change.schedule_fired 记了不止一条")
			}
			firedIdx = i
			if e.ActorID != scheduledActorID || e.ActorName != scheduledActorName {
				t.Fatalf("fired actor = %d/%q, want %d/%q", e.ActorID, e.ActorName, scheduledActorID, scheduledActorName)
			}
			if got := e.Detail["ticket_id"]; got != id {
				t.Fatalf("fired detail.ticket_id = %v, want %d", got, id)
			}
			if e.Detail["database"] != "shop" {
				t.Fatalf("fired detail.database = %v, want shop", e.Detail["database"])
			}
			if _, ok := e.Detail["user_id"]; !ok {
				t.Fatalf("fired detail 缺 user_id（这张单是谁提的）: %v", e.Detail)
			}
			// 变异哨兵：删掉 detail 里的 scheduled_at → 本断言变红。
			// 计划时间是定时单唯一的「为什么现在才跑」的证据，
			// 丢了它就只能拿工单表当前值去猜历史。
			if got := e.Detail["scheduled_at"]; got != at.Format(time.RFC3339) {
				t.Fatalf("fired detail.scheduled_at = %v, want %s", got, at.Format(time.RFC3339))
			}
		case "change.execute":
			if firstExecIdx < 0 {
				firstExecIdx = i
			}
		}
	}
	if firedIdx < 0 {
		t.Fatal("缺少 change.schedule_fired 审计")
	}
	if firstExecIdx < 0 {
		t.Fatal("缺少 change.execute 审计（顺序断言失去意义）")
	}
	if firedIdx > firstExecIdx {
		t.Fatalf("schedule_fired 必须记在 execute 之前：fired@%d exec@%d", firedIdx, firstExecIdx)
	}
}

// AuditScheduleMissed 记一条 schedule_missed，detail 与 fired 同一套字段。
//
// 回归保护：这是调度器的回调，形状与 fired 一致才不会让两条定时 action
// 各长一套字段（前端同一个模板渲染两边的 detail）。
// handler 没装配好（Tickets 为 nil）时必须安静返回：panic 会顺着回调逃进
// 调度 goroutine，之后所有定时单都不再执行。
func TestChangeTicket_AuditScheduleMissed(t *testing.T) {
	f := newChangeFixture(t, "dba", false)
	rec := &ctxCheckAuditor{}
	SetAuditor(rec)
	t.Cleanup(func() { SetAuditor(nil) })
	at := time.Now().Add(-30 * time.Hour).UTC()
	id := seedDirectScheduled(t, f.tickets, 1, at, [2]string{"UPDATE cfg SET v = 2", "UPDATE cfg SET v = 1"},
		[2]string{"UPDATE cfg SET v = 3", "UPDATE cfg SET v = 2"})

	f.handler.AuditScheduleMissed(context.Background(), id)

	var hit *querysvc.AuditEvent
	for i := range rec.events {
		if rec.events[i].Action == "change.schedule_missed" {
			hit = &rec.events[i]
		}
	}
	if hit == nil {
		t.Fatal("缺少 change.schedule_missed 审计")
	}
	if hit.Detail["ticket_id"] != id || hit.Detail["database"] != "shop" {
		t.Fatalf("missed detail = %v, want ticket_id %d / database shop", hit.Detail, id)
	}
	if _, ok := hit.Detail["user_id"]; !ok {
		t.Fatalf("missed detail 缺 user_id: %v", hit.Detail)
	}
	// 变异哨兵：删掉 detail 里的 scheduled_at → 本断言变红。
	// 三条定时 action 共用一套字段形状，前端同一个模板渲染。
	if got := hit.Detail["scheduled_at"]; got != at.Format(time.RFC3339) {
		t.Fatalf("missed detail.scheduled_at = %v, want %s", got, at.Format(time.RFC3339))
	}
	if hit.ActorID != scheduledActorID || hit.ActorName != scheduledActorName {
		t.Fatalf("missed actor = %d/%q, want %d/%q", hit.ActorID, hit.ActorName, scheduledActorID, scheduledActorName)
	}

	// 工单不存在：静默不写，也不 panic。
	rec.events = nil
	f.handler.AuditScheduleMissed(context.Background(), 99999)
	if len(rec.events) != 0 {
		t.Fatalf("不存在的工单不该写审计: %v", rec.events)
	}

	// Tickets 为 nil：静默返回，不 panic。
	h := &ChangeTicketHandler{}
	h.AuditScheduleMissed(context.Background(), id)
	if len(rec.events) != 0 {
		t.Fatalf("Tickets 为 nil 不该写审计: %v", rec.events)
	}
}

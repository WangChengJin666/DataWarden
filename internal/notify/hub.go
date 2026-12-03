package notify

import (
	"context"
	"sync"
	"sync/atomic"
)

// Hub 是一个**可热替换**的通知器。
//
// 为什么需要它：配置改为页面上维护之后，管理员保存后必须立刻生效，
// 而早先的装配方式（启动时构造一次、塞进 httpapi 的包级变量）改不了。
// 重启服务去让一次配置变更生效，运维是无法接受的。
//
// 设计要点：
//   - 读路径无锁竞争：用 atomic.Pointer 换成一个「不可变快照」，
//     notifyEvent 每次调用只做一次原子读。通知在请求路径上，不能因为
//     配置写入而排队。
//   - 换配置时不会「半截」：新渠道先在后台起好（Async 的协程），
//     再原子替换指针；旧渠道随后 Close，让队列里剩下的消息发完。
//   - Hub 自身恒非 nil、恒可调用。未配置时内部指向 Noop，
//     调用方不需要任何判空。
type Hub struct {
	cur atomic.Pointer[installed]
	// swapMu 串行化「记住上一代」这个动作：并发保存时旧实例必须都被关掉，
	// 否则每次保存漏掉的协程会一直挂着读空队列。
	swapMu sync.Mutex
	prev   []*Async
	// closed 表示 Hub 已关停（服务退出）。用它挡住「退出期间又装上一个新实例」。
	closed bool
}

// installed 是一代已装配的通知器。
//
// 单独包一层是为了把「渠道」与「它的关闭方法」绑在一起：
// 传入的 Notifier 不一定是 Async（测试里常常是同步替身），
// 只有我们自己包出来的 Async 才需要关停。
type installed struct {
	notifier Notifier
	async    *Async
}

// NewHub 构造空 Hub（内部为 Noop）。
func NewHub() *Hub {
	h := &Hub{}
	h.cur.Store(&installed{notifier: Noop{}})
	return h
}

// Name 让 Hub 自己也能当 Notifier 用；实际不会被调用（Notify 走当前快照）。
func (h *Hub) Name() string { return "hub" }

// Notify 把消息交给当前生效的渠道。
func (h *Hub) Notify(ctx context.Context, e Event) error {
	return h.cur.Load().notifier.Notify(ctx, e)
}

// Install 原子替换当前通知器，并返回拿到的那一代（便于调用方断言）。
//
// 传 nil 等于关闭通知。新实例如果本身是 Async，会由 Hub 负责在下次替换时关停。
func (h *Hub) Install(n Notifier) {
	if n == nil {
		n = Noop{}
	}
	next := &installed{notifier: n}
	if a, ok := n.(*Async); ok {
		next.async = a
	}

	// Hub 已关停（进程正在退出）就不再接收新实例：那个实例没有人在退出时
	// 关它，队列里的消息会随进程一起消失且不留痕迹。直接关掉更诚实。
	h.swapMu.Lock()
	if h.closed {
		h.swapMu.Unlock()
		if next.async != nil {
			next.async.Close()
		}
		return
	}
	old := h.cur.Load()
	h.prev = append(h.prev, next.async)
	// 再整体换掉指针，保证读路径看到的一定是完整的一代
	h.cur.Store(next)
	h.swapMu.Unlock()

	// 旧的那一代在**后台**关停。顺序：先换指针，再异步关——反过来会让
	// 「关停与切换之间进来的请求」投到一个已经关闭的队列上。
	//
	// 为什么不能在 Install 里同步 Close：Close 会等旧队列排干（最长 10 秒），
	// 而 Install 在 HTTP 保存配置的响应路径上——管理员会看到保存按钮卡十秒，
	// 然后重复点击，把刚装上的这一代也关掉。指针已经换过了，新消息走新实例，
	// 旧实例在后台慢慢排干不会串。
	if old != nil && old.async != nil && old.async != next.async {
		go old.async.Close()
	}
}

// Enabled 表示当前是否装了真实渠道（不是 Noop，也不是被包成 Noop 的 Async）。
//
// 只用于「配置页上显示当前状态」这类展示，**不要**在发送路径上拿它做判断：
// 判断真假与否都会在两次调用之间变化，而那两条路径本来就该分开。
func (h *Hub) Enabled() bool {
	_, isNoop := h.cur.Load().notifier.(Noop)
	return !isNoop
}

// Close 关停全部由 Hub 创建的后台协程。服务退出时调用。
//
// 这里**必须同步**逐个等：进程马上就要退出，协程没关完就被带走的话，
// 队列里剩下的消息连日志都来不及打。与 Install 的后台关停是两种语义，
// 刻意不共用同一个方法。
func (h *Hub) Close() {
	h.swapMu.Lock()
	pending := h.prev
	h.prev = nil
	h.closed = true
	h.cur.Store(&installed{notifier: Noop{}})
	h.swapMu.Unlock()

	for _, a := range pending {
		if a != nil {
			a.Close()
		}
	}
}

// IsClosed 表示这个 Hub 已经关停（进程在退出）。
//
// 只用于「关闭之后再 Install」这条路径的守卫：进程退出期间管理员不该还能把
// 通知打开，否则那个新实例没有人在退出时关它。
func (h *Hub) IsClosed() bool {
	h.swapMu.Lock()
	defer h.swapMu.Unlock()
	return h.closed
}

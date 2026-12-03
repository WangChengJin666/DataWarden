// Package notify 是消息通知渠道的抽象层。
//
// 设计边界的由来（改这个包之前先读）：
//
//   - **业务代码不 import 具体渠道**。httpapi 只依赖本包导出的 Event / Notifier，
//     钉钉的加签、markdown 拼装、errcode 判定全部封在包内，换渠道不改调用方。
//   - **发送不阻断业务**。审批接口是同步返回执行结果的，机器人挂掉、钉钉限流、
//     网络抖动都不能让它变慢或失败。所以对外推荐的是 Async：投递到队列就返回，
//     真正的 HTTP 调用在后台 goroutine 里做，失败只记日志与审计。
//   - **消息体只放「哪张单子、什么事件、去哪看」**。SQL 正文、人名、数据源
//     host 与账号一律不进消息体：群消息的历史留存、转发、截图都不受平台控制，
//     一旦写进去就再也收不回来。需要看细节的人点链接回平台，平台有审计。
package notify

import (
	"context"
	"log"
	"strings"
	"time"
)

// Event 是一次待发送的通知。
//
// 字段刻意都很短：它是「消息摘要」而不是「业务对象」。想在里面加字段前先问
// 「这段话出现在群里被人转发，有没有问题」——有，就不要加。
type Event struct {
	// Source 是来源模块，用于审计区分：grant（授权申请）/ change（数据更新工单）。
	Source string
	// Type 是事件名，与审计 action 同名：grant.submit / change.executed ...
	Type string
	// Title 是消息首行，「【授权申请】待审批」这类短句。
	Title string
	// Lines 是正文，每行一条「键：值」。值为空的行不会发送。
	Lines []string
	// URL 是跳转链接，空表示这条消息不带链接。
	URL string
}

// Notifier 是所有渠道的统一接口。
//
// 实现必须**自己处理超时**：调用方是后台 goroutine，不会替它设 deadline。
type Notifier interface {
	// Notify 发送一条通知。返回错误表示没能送到渠道，由调用方记审计。
	Notify(ctx context.Context, e Event) error
	// Name 是渠道名，用于日志与审计（dingtalk / multi）。
	Name() string
}

// Multi 把一条通知同时发到多个渠道。
//
// 一个渠道失败不影响其它渠道：多渠道路由的目的就是「钉钉挂了还有邮件」，
// 因为第一个渠道失败就放弃后面的，等于没做冗余。返回的错误是第一个失败的
// 原因（只够拼日志，细节在各渠道自己的日志里）。
type Multi struct {
	channels []Notifier
}

// NewMulti 用给定渠道构造多路通知。渠道为 nil 的项会被跳过。
func NewMulti(channels ...Notifier) *Multi {
	out := make([]Notifier, 0, len(channels))
	for _, c := range channels {
		if c != nil {
			out = append(out, c)
		}
	}
	return &Multi{channels: out}
}

// Name 实现 Notifier。
func (m *Multi) Name() string { return "multi" }

// Notify 实现 Notifier：逐个渠道发送，全部尝试过才返回。
func (m *Multi) Notify(ctx context.Context, e Event) error {
	var firstErr error
	for _, c := range m.channels {
		if err := c.Notify(ctx, e); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Noop 是什么都不做的通知器，用于「未配置任何渠道」的场景，
// 让调用方不必到处写 nil 判断。
type Noop struct{}

// Name 实现 Notifier。
func (Noop) Name() string { return "none" }

// Notify 实现 Notifier。
func (Noop) Notify(context.Context, Event) error { return nil }

// asyncQueueSize 是异步队列的容量。
//
// 取 256 而不是无界：无界队列在「机器人挂了 + 有人刷单」时会一路吃内存，
// 而队列满了丢消息的代价远小于把进程拖垮——消息是可观测性的补充，
// 不是业务事实，业务事实在 audit_log 里。
const asyncQueueSize = 256

// asyncSendTimeout 是单条通知的发送上限。
//
// 钉钉在限流时会把连接挂着不回（而不是立刻 4xx），没有超时的话后台
// goroutine 会一条条堵死，队列很快填满。5 秒足够一次正常的 webhook 往返。
const asyncSendTimeout = 5 * time.Second

// Async 把任意 Notifier 包成「投递即返回」。
//
// 它是被推荐的使用方式：审批接口 200ms 返回与 5s 返回的差别，用户是感觉得到的，
// 而「这条通知有没有发出去」用户并不知道，也几乎从不需要等它。
type Async struct {
	inner Notifier
	queue chan Event
}

// NewAsync 启动后台发送协程。ctx 结束（进程退出）时协程随之退出，
// 队列里未发送的通知直接丢弃——进程正在关闭，没有时间等它。
func NewAsync(ctx context.Context, inner Notifier) *Async {
	a := &Async{inner: inner, queue: make(chan Event, asyncQueueSize)}
	go a.loop(ctx)
	return a
}

// Name 实现 Notifier。
func (a *Async) Name() string { return "async:" + a.inner.Name() }

// Notify 实现 Notifier：投递到队列。队列满时**丢弃并返回错误**，
// 但绝不阻塞——调用方在 handler 的请求路径上，等不起。
func (a *Async) Notify(_ context.Context, e Event) error {
	select {
	case a.queue <- e:
		return nil
	default:
		return ErrQueueFull
	}
}

func (a *Async) loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-a.queue:
			sctx, cancel := context.WithTimeout(context.Background(), asyncSendTimeout)
			err := a.inner.Notify(sctx, e)
			cancel()
			if err != nil {
				// 发送失败只记日志：审计由调用方在投递时写（send 已投递），
				// 这里没有 actor 与请求上下文，写不了完整审计。
				log.Printf("notify send failed (channel=%s type=%s): %v", a.inner.Name(), e.Type, err)
			}
		}
	}
}

// ErrQueueFull 表示异步队列已满，这条通知被丢弃。
var ErrQueueFull = errQueueFull{}

type errQueueFull struct{}

func (errQueueFull) Error() string { return "通知队列已满，本条通知已丢弃" }

// joinNonEmpty 返回去掉空白行后的正文。
//
// 空值不发送：`变更说明：` 后面跟一片空白，比不发这一行更像是数据丢了。
func joinNonEmpty(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		out = append(out, l)
	}
	return out
}

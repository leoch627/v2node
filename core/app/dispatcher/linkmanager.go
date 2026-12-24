package dispatcher

import (
	"context"
	"sync"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/proxy/anytls"
	"github.com/xtls/xray-core/proxy/tuic"
)

type ManagedWriter struct {
	writer  buf.Writer
	manager *LinkManager
}

func (w *ManagedWriter) WriteMultiBuffer(mb buf.MultiBuffer) error {
	return w.writer.WriteMultiBuffer(mb)
}

func (w *ManagedWriter) Close() error {
	w.manager.RemoveWriter(w)
	return common.Close(w.writer)
}

type LinkManager struct {
	user   *protocol.MemoryUser
	links  map[*ManagedWriter]buf.Reader
	mu     sync.RWMutex
	closed bool
	ctx    context.Context // 用户被删除时取消
	cancel context.CancelFunc
}

// TUIC and AnyTLS do not attach an account cancellation context to streams.
func needsLinkTracking(user *protocol.MemoryUser) bool {
	switch user.Account.(type) {
	case *tuic.MemoryAccount, *anytls.MemoryAccount:
		return true
	default:
		return false
	}
}

func (d *DefaultDispatcher) RegisterUser(user *protocol.MemoryUser) {
	if !needsLinkTracking(user) {
		return
	}
	manager := &LinkManager{user: user}
	manager.ctx, manager.cancel = context.WithCancel(context.Background())
	if old, ok := d.linkManagers.Swap(user.Email, manager); ok {
		old.(*LinkManager).CloseAll()
	}
}

func (d *DefaultDispatcher) UnregisterUser(email string) {
	if old, ok := d.linkManagers.LoadAndDelete(email); ok {
		old.(*LinkManager).CloseAll()
	}
}

func (d *DefaultDispatcher) trackLink(user *protocol.MemoryUser, writer buf.Writer, reader buf.Reader) (buf.Writer, bool) {
	if !needsLinkTracking(user) {
		return writer, true
	}
	value, ok := d.linkManagers.Load(user.Email)
	if !ok {
		return writer, false
	}
	manager := value.(*LinkManager)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed || manager.user != user {
		return writer, false
	}
	if manager.links == nil {
		manager.links = make(map[*ManagedWriter]buf.Reader)
	}
	managed := &ManagedWriter{writer: writer, manager: manager}
	manager.links[managed] = reader
	return managed, true
}

// bindUser 让 ctx 在用户被删除时一起取消，使出站立即结束、上下行都断开。
// 只关链路不够：AnyTLS 的链路只登记了上行，TUIC 的读写端没有实现 Close。
// 出站处理结束后必须调用返回的 release。
func (d *DefaultDispatcher) bindUser(ctx context.Context) (context.Context, func()) {
	inbound := session.InboundFromContext(ctx)
	if inbound == nil || inbound.User == nil || len(inbound.User.Email) == 0 || !needsLinkTracking(inbound.User) {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	value, ok := d.linkManagers.Load(inbound.User.Email)
	if !ok || value.(*LinkManager).user != inbound.User {
		cancel() // 登记链路之后用户已被删除或替换
		return ctx, cancel
	}
	stop := context.AfterFunc(value.(*LinkManager).ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (m *LinkManager) RemoveWriter(writer *ManagedWriter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		delete(m.links, writer)
	}
}

func (m *LinkManager) CloseAll() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true

	links := m.links
	m.links = nil
	m.mu.Unlock()
	m.cancel()

	for w, r := range links {
		common.Close(w.writer)
		common.Interrupt(r)
	}
}

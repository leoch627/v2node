package dispatcher

import (
	"context"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/proxy/anytls"
	"github.com/xtls/xray-core/proxy/tuic"
)

// AnyTLS / TUIC 用户被删除时，已有连接的 ctx 必须被取消；之后的新连接直接取消
func TestBindUserCancelledOnUnregister(t *testing.T) {
	for name, account := range map[string]protocol.Account{
		"anytls": &anytls.MemoryAccount{}, "tuic": &tuic.MemoryAccount{},
	} {
		d := &DefaultDispatcher{}
		user := &protocol.MemoryUser{Email: "u", Account: account}
		d.RegisterUser(user)
		in := session.ContextWithInbound(context.Background(), &session.Inbound{User: user})
		ctx, release := d.bindUser(in)
		defer release()
		if ctx.Err() != nil {
			t.Fatalf("%s: cancelled before removal", name)
		}
		d.UnregisterUser("u")
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatalf("%s: connection survived user removal", name)
		}
		if late, _ := d.bindUser(in); late.Err() == nil {
			t.Fatalf("%s: removed user could open a connection", name)
		}
	}
}

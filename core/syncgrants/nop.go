package syncgrants

import (
	"context"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/auth/authproto"
)

// FromApp returns the registered service, or the always-writable no-op when the app has none.
func FromApp(a *app.App) Service {
	if s, ok := a.Component(CName).(Service); ok {
		return s
	}
	return Nop{}
}

// Nop allows every write and never reports a change.
type Nop struct{}

func (Nop) Name() string { return CName }

func (Nop) Init(*app.App) error { return nil }

func (Nop) Run(context.Context) error { return nil }

func (Nop) Close(context.Context) error { return nil }

func (Nop) CanWrite(authproto.Permission, string) bool { return true }

func (Nop) Refused(authproto.Permission, string) bool { return false }

func (Nop) Account() Account { return Account{SyncWrite: true, FileWrite: true} }

func (Nop) Subscribe(Stage, func(Change)) (cancel func()) { return func() {} }

func (Nop) WriteDenied(string, authproto.Permission, string) {}

func (Nop) CoordinatorDenied(string) {}

func (Nop) ExpectGrants() {}

func (Nop) Refresh() {}

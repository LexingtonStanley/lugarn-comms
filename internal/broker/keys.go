package broker

import (
	"context"
	"io"

	"github.com/LexingtonStanley/lugarn-comms/internal/keys"
	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// KeysExchange relays keys-hello, keys-reply and keys-submit to the Keys
// daemon's verb. Like KeysPull it reads no store and isn't app contact: the
// ops name no team, and last_app_contact_at stays the teams' own.
func (b *Broker) KeysExchange(ctx context.Context, r wire.KeysRequest) (wire.KeysWireResult, error) {
	inner, ok := keys.InnerFor(string(r.Op))
	if !ok || inner.Pull() {
		return wire.KeysWireResult{}, model.NewError(model.ErrorInvalidRequest, "unknown app op")
	}
	answer, err := b.opts.Keys.Exchange(ctx, inner, r.Wire)
	if err != nil {
		return wire.KeysWireResult{}, err
	}
	return wire.KeysWireResult{Wire: answer}, nil
}

// KeysPull relays keys-events and keys-audit.
func (b *Broker) KeysPull(ctx context.Context, r wire.KeysRequest) (wire.KeysItemsResult, error) {
	inner, ok := keys.InnerFor(string(r.Op))
	if !ok || !inner.Pull() {
		return wire.KeysItemsResult{}, model.NewError(model.ErrorInvalidRequest, "unknown app op")
	}
	items, err := b.opts.Keys.Pull(ctx, inner, r.Wire)
	if err != nil {
		return wire.KeysItemsResult{}, err
	}
	return wire.KeysItemsResult{Items: items}, nil
}

// KeysWait runs keys-wait. The app front door doesn't open a store for it
// (cmd/lugarn-comms), so it holds no database connection or lock while it
// waits; the broker implements it too so every service answers it alike.
func (b *Broker) KeysWait(ctx context.Context, _ wire.KeysWaitRequest, life io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
	return b.opts.Keys.Wait(ctx, life, emit)
}

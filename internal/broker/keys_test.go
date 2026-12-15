package broker

import (
	"context"
	"errors"
	"os/exec"
	"testing"

	"github.com/LexingtonStanley/lugarn-comms/internal/keys"
	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/store"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// The keys-* ops reach the runner without naming a team, and leave every
// team's last_app_contact_at alone. internal/keys tests the verb itself.
func TestKeysOpsAreNotAppContact(t *testing.T) {
	b, _ := setup(t)
	ctx := context.Background()
	var looked []string
	b.opts.Keys = keys.Runner{LookPath: func(name string) (string, error) {
		looked = append(looked, name)
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}}
	contact := func() *model.Time {
		var at *model.Time
		must(t, b.db.Read(ctx, func(tx *store.Tx) error {
			team, e := tx.GetTeam("t")
			if e == nil {
				at = team.LastAppContactAt
			}
			return e
		}))
		return at
	}
	if contact() != nil {
		t.Fatal("setup already touched app contact")
	}
	for _, op := range []wire.OpName{wire.OpNameKeysHello, wire.OpNameKeysReply, wire.OpNameKeysSubmit} {
		_, e := b.KeysExchange(ctx, wire.KeysRequest{Protocol: 1, Op: op, Wire: "QQ"})
		requireUnavailable(t, e)
	}
	for _, op := range []wire.OpName{wire.OpNameKeysEvents, wire.OpNameKeysAudit} {
		_, e := b.KeysPull(ctx, wire.KeysRequest{Protocol: 1, Op: op, Wire: "QQ"})
		requireUnavailable(t, e)
	}
	if len(looked) != 5 || looked[0] != "lugarn-keys" {
		t.Fatalf("looked up %q", looked)
	}
	if contact() != nil {
		t.Fatal("a keys op touched last_app_contact_at")
	}
	// The two methods refuse each other's ops, and anything else, before running.
	_, e := b.KeysExchange(ctx, wire.KeysRequest{Protocol: 1, Op: wire.OpNameKeysEvents, Wire: "QQ"})
	code(t, e, model.ErrorInvalidRequest)
	_, e = b.KeysPull(ctx, wire.KeysRequest{Protocol: 1, Op: wire.OpNameKeysSubmit, Wire: "QQ"})
	code(t, e, model.ErrorInvalidRequest)
	_, e = b.KeysExchange(ctx, wire.KeysRequest{Protocol: 1, Op: wire.OpNameStatus, Wire: "QQ"})
	code(t, e, model.ErrorInvalidRequest)
	if len(looked) != 5 {
		t.Fatalf("ran the verb for a mismatched op: %q", looked)
	}
}

func requireUnavailable(t *testing.T, e error) {
	t.Helper()
	var pe *model.Error
	if !errors.As(e, &pe) || pe.Code != model.ErrorKeysUnavailable || pe.Details["reason"] != "not_installed" {
		t.Fatalf("error = %v", e)
	}
}

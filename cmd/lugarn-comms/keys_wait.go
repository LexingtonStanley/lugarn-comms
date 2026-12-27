package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/LexingtonStanley/lugarn-comms/internal/appops"
	"github.com/LexingtonStanley/lugarn-comms/internal/hostprobe"
	"github.com/LexingtonStanley/lugarn-comms/internal/keys"
	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/service"
	"github.com/LexingtonStanley/lugarn-comms/internal/statedir"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// appKeysWait answers `app keys-wait`. It opens no store, so a waiter holds
// no database connection or lock for its life and any number can run at
// once. It still finds lugarn-keys on the person's merged PATH, as the other
// keys-* ops do.
//
// Whatever ends the broker must end the verb's process group with it, since
// a leftover waiter holds one of the daemon's eight places. SIGHUP joins
// SIGINT and SIGTERM in cancelling the wait. SIGPIPE is caught, so a broken
// stdout is an EPIPE the op sees and acts on, not a death that leaves the
// verb running. (A caught signal is reset to its default in the verb.)
func appKeysWait(ctx context.Context, stdin io.Reader, stdout io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stop()
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)
	return appops.Run(ctx, "keys-wait", stdin, stdout, keysWaitService(ctx))
}

func keysWaitService(ctx context.Context) service.App {
	dir, err := statedir.Resolve()
	if err == nil {
		dir, err = filepath.Abs(dir)
	}
	if err == nil {
		err = statedir.Ensure(dir)
	}
	if err != nil {
		return errorService{model.AsError(err)}
	}
	pathInfo, err := hostprobe.LoginPath(ctx, dir, false)
	if err != nil {
		return errorService{model.AsError(err)}
	}
	_ = os.Setenv("PATH", pathInfo.Merged())
	return keysWaiter{errorService{model.NewError(model.ErrorInvalidRequest, "unknown app op")}, keys.Runner{}}
}

// keysWaiter answers only KeysWait; appops never routes another op to it.
type keysWaiter struct {
	errorService
	keys keys.Runner
}

func (w keysWaiter) KeysWait(ctx context.Context, _ wire.KeysWaitRequest, life io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
	return w.keys.Wait(ctx, life, emit)
}

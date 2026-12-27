package appops

import (
	"context"
	"encoding/json"
	"io"
	"sync/atomic"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/service"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// keysWaitQueue is how many lines may wait for a stdout that isn't taking
// them. An honest verb writes about one line every 10 to 30 s, so a full
// queue means stdout has been stalled for minutes: it's treated as broken.
const keysWaitQueue = 64

// keysWaitFlush bounds the wait for the last line once the verb is gone.
const keysWaitFlush = time.Second

// keysWaitStream writes keys-wait's NDJSON: a line per word as it arrives,
// then, after ready, one end or error line while stdout still works. Before
// ready a failure is one error line. Lines are written by their own goroutine,
// so a stalled stdout never keeps the verb's group from being killed.
func keysWaitStream(parent context.Context, req wire.KeysWaitRequest, life io.Reader, stdout io.Writer, svc service.App) int {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	lines := make(chan any, keysWaitQueue)
	var broken atomic.Bool
	written := make(chan struct{})
	go func() {
		defer close(written)
		enc := json.NewEncoder(stdout)
		for line := range lines {
			if broken.Load() {
				continue
			}
			err := enc.Encode(line)
			if f, ok := stdout.(interface{ Flush() error }); ok && err == nil {
				err = f.Flush()
			}
			if err != nil {
				// A broken stdout ends the wait and its verb.
				broken.Store(true)
				cancel()
			}
		}
	}()
	send := func(line any) bool {
		select {
		case lines <- line:
			return true
		default:
			return false
		}
	}
	now := func() model.Time { return model.Time{Time: time.Now()} }
	ready := false
	end, err := svc.KeysWait(ctx, req, life, func(w wire.KeysWaitWord) {
		if w == wire.KeysWaitWordReady {
			ready = true
		}
		if !send(wire.KeysWaitWordLine{Type: w, At: now()}) {
			broken.Store(true)
			cancel()
		}
	})
	code := 0
	var last any
	switch {
	case broken.Load():
	case err != nil:
		e := model.AsError(err)
		last = wire.WatchErrorLine{Type: "error", At: now(), Error: *e}
		code = model.ExitCode(e.Code)
	case ready:
		last = wire.KeysWaitEndLine{Type: "end", At: now(), Reason: end}
	}
	if last != nil && !send(last) {
		broken.Store(true)
	}
	close(lines)
	timer := time.NewTimer(keysWaitFlush)
	defer timer.Stop()
	select {
	case <-written:
	case <-timer.C:
		broken.Store(true)
	}
	if broken.Load() {
		return 0
	}
	return code
}

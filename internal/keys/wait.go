package keys

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// Wait is `lugarn-keys phone wait`, which keys-wait runs. It isn't one of the
// keys-* exchange or pull ops: InnerFor never returns it.
const Wait Inner = "wait"

const (
	// ReadyBound bounds the wait for the verb's ready line. The verb gives up
	// by itself after 10 s with exit 69, and a Keys too old to know wait
	// answers its 404 after its daemon's 5 s body drain. The bound sits
	// clearly above both, so comms never kills a verb about to say why.
	ReadyBound = 15 * time.Second
	// IdleBound ends a wait when the phone has written no line for this long.
	// The verb ends itself after 90 s without one; this backstop, above it,
	// frees the daemon's place even if a verb doesn't.
	IdleBound = 100 * time.Second
	// MaxWaitLine is the longest line, without its newline, the relay
	// considers. The longest word is 7 bytes; a longer line is dropped whole.
	MaxWaitLine = 64
)

// The flood bounds are token buckets over everything the verb writes. The
// verb writes ready, at most one waiting, a beat every 30 s and at most one
// knock every 10 s: a burst of 3 lines and about 0.14 lines and 1 byte a
// second. The buckets sit far above that, so an honest verb never meets
// them, while a runaway one is killed within its first 32 lines or 4 KiB.
const (
	floodLines     = 32
	floodLineRate  = 1 // lines a second
	floodBytes     = 4096
	floodByteRate  = 256 // bytes a second
	maxLifeNewline = 4096
)

const (
	msgTooOld       = "Lugarn Keys on this computer is too old to wait for requests"
	msgWaitTimeout  = "lugarn-keys didn't get ready in time"
	tooOldPrefix    = "lugarn-keys phone wait: 404"
	waitWaitDelay   = time.Second
	reasonTooOld    = "too_old"
	reasonNoInstall = "not_installed"
)

// Wait runs `lugarn-keys phone wait` until it ends, passing each word it
// knows to emit as it arrives, ready first. life is the phone's stdin after
// its request: each newline on it reaches the verb as a bare newline, never
// the phone's bytes, and its end ends the wait.
//
// Before ready, a failure is an error and emit hasn't been called. After
// ready, Wait returns why the wait ended, or an error if the verb crashed,
// lost its daemon or flooded. Either way the verb's whole process group is
// gone when Wait returns. emit must not block.
func (r Runner) Wait(ctx context.Context, life io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
	path, err := r.find()
	if err != nil {
		return "", unavailable(reasonNoInstall)
	}
	if err = ctx.Err(); err != nil {
		return wire.KeysWaitEndStopped, nil
	}
	bound := ReadyBound
	if r.Bound > 0 {
		bound = r.Bound
	}
	idleBound := IdleBound
	if r.Idle > 0 {
		idleBound = r.Idle
	}
	// Cancelling ctx (the broker told to stop) kills the verb's group through
	// os/exec's Cancel, and its exit then reads as stopped.
	runCtx, kill := context.WithCancel(ctx)
	defer kill()
	// Closed by kill, so once the main loop stops taking words the stdout
	// copier can't stay parked on one: cmd.Wait waits for it without a bound.
	quit := runCtx.Done()

	cmd := exec.CommandContext(runCtx, path, "phone", string(Wait))
	cmd.Args = []string{Binary, "phone", string(Wait)}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", unavailable(reasonNoInstall)
	}
	words := make(chan wire.KeysWaitWord)
	out := &waitOutput{words: words, quit: quit, kill: kill}
	out.lines = bucket{tokens: floodLines, max: floodLines, rate: floodLineRate}
	out.bytes = bucket{tokens: floodBytes, max: floodBytes, rate: floodByteRate}
	stderr := &head{}
	cmd.Stdout = out
	cmd.Stderr = stderr
	cmd.WaitDelay = waitWaitDelay
	setup(cmd)
	var killed atomic.Bool
	cancel := cmd.Cancel
	cmd.Cancel = func() error { killed.Store(true); return cancel() }
	if err = cmd.Start(); err != nil {
		return "", unavailable(reasonNoInstall)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	// The phone's lines are counted, never copied: the verb gets one bare
	// newline per line. Reading and feeding are apart, so a verb that stops
	// reading can't keep the phone's EOF from being seen.
	var pending atomic.Int64
	poke := make(chan struct{}, 1)
	seen := make(chan struct{}, 1)
	lifeEnded := make(chan struct{})
	go func() {
		defer close(lifeEnded)
		buf := make([]byte, 4096)
		for {
			n, err := life.Read(buf)
			if c := bytes.Count(buf[:n], []byte{'\n'}); c > 0 {
				pending.Add(int64(c))
				nudge(poke)
				nudge(seen)
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		newlines := bytes.Repeat([]byte{'\n'}, maxLifeNewline)
		for {
			select {
			case <-poke:
			case <-quit:
				return
			}
			for n := pending.Swap(0); n > 0; {
				k := min(n, maxLifeNewline)
				if _, err := stdin.Write(newlines[:k]); err != nil {
					return
				}
				n -= k
			}
		}
	}()

	readyTimer := time.NewTimer(bound)
	defer readyTimer.Stop()
	idle := time.NewTimer(idleBound)
	defer idle.Stop()
	ready := false
	lifeOver := lifeEnded
	stdinClosed := false
	var why wire.KeysWaitEnd
	timedOut := false
	var waitErr error
loop:
	for {
		select {
		case w := <-words:
			switch {
			case !ready && w == wire.KeysWaitWordReady:
				ready = true
				readyTimer.Stop()
				emit(w)
				if stdinClosed {
					// The phone left before ready: say ready, then end.
					why = wire.KeysWaitEndStdinClosed
					break loop
				}
			case ready && w != wire.KeysWaitWordReady:
				emit(w)
			}
			// Before ready nothing else counts; a second ready is dropped.
		case <-seen:
			idle.Reset(idleBound)
		case <-lifeOver:
			if ready {
				why = wire.KeysWaitEndStdinClosed
				break loop
			}
			// Before ready the verb still waits for its daemon's answer after
			// stdin's EOF, so a refusal is reported: close its stdin and let
			// it answer, within the ready bound.
			lifeOver = nil
			stdinClosed = true
			_ = stdin.Close()
		case <-idle.C:
			why = wire.KeysWaitEndIdle
			break loop
		case <-readyTimer.C:
			if !ready {
				timedOut = true
				break loop
			}
		case waitErr = <-exited:
			exited = nil
			break loop
		}
	}
	if exited != nil {
		// Comms ends it: kill the group, then collect the verb.
		kill()
		_ = stdin.Close()
		waitErr = <-exited
	}
	// Kill whatever the verb left behind in its process group.
	finish(cmd)

	switch {
	case out.flooded.Load():
		return "", output()
	case timedOut:
		return "", model.NewError(model.ErrorTimeout, msgWaitTimeout).WithDetail("seconds", int64((bound+time.Second-1)/time.Second))
	case why != "":
		return why, nil
	case killed.Load():
		if ctx.Err() != nil {
			return wire.KeysWaitEndStopped, nil
		}
		return "", output()
	}
	return waitExit(cmd, waitErr, ready, stderr)
}

// waitExit maps the verb's own exit (Janus, 27 Dec 2026). Before ready: 69 is
// the daemon down, 1 with a 400 line a refusal, 1 with a 404 line a Keys too
// old to know wait, 64 a usage error. After ready: 0 is an ordinary close and
// 69 a broken connection to the daemon. Anything else is keys_output.
func waitExit(cmd *exec.Cmd, err error, ready bool, stderr *head) (wire.KeysWaitEnd, error) {
	state := cmd.ProcessState
	var exit *exec.ExitError
	if state == nil && err != nil && !errors.As(err, &exit) {
		return "", unavailable(reasonNoInstall)
	}
	if state == nil || !state.Exited() {
		return "", output() // killed by a signal
	}
	code := state.ExitCode()
	if ready {
		switch code {
		case 0:
			return wire.KeysWaitEndClosed, nil
		case exitUnavailable:
			return "", unavailable("daemon_down")
		}
		return "", output()
	}
	switch code {
	case exitUnavailable:
		return "", unavailable("daemon_down")
	case exitRefused:
		if code, ok := refusal(Wait, stderr); ok {
			return "", model.NewError(model.ErrorKeysRefused, msgRefused).WithDetail("keys_code", code)
		}
		if tooOld(stderr) {
			return "", model.NewError(model.ErrorKeysUnavailable, msgTooOld).WithDetail("reason", reasonTooOld)
		}
	case exitUsage:
		return "", model.NewError(model.ErrorInternal, msgUsage).WithDetail("cause", "keys_usage")
	}
	// Exit 0 before ready included: the verb ended without opening.
	return "", output()
}

// tooOld matches stderr starting `lugarn-keys phone wait: 404`, followed by
// the daemon's body or nothing: what a Keys without wait says today.
func tooOld(stderr *head) bool {
	rest, ok := strings.CutPrefix(string(stderr.data), tooOldPrefix)
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == '\n')
}

func nudge(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// waitOutput splits the verb's stdout into lines and passes each known word
// on as it arrives. A line over MaxWaitLine is dropped whole, and a line
// still open when the verb exits is dropped. Passing a flood bound kills the
// verb at once.
type waitOutput struct {
	line    []byte
	long    bool
	lines   bucket
	bytes   bucket
	words   chan<- wire.KeysWaitWord
	quit    <-chan struct{}
	kill    func()
	flooded atomic.Bool
}

func (o *waitOutput) Write(p []byte) (int, error) {
	if o.flooded.Load() {
		return 0, errOverflow
	}
	now := time.Now()
	if !o.bytes.take(float64(len(p)), now) {
		return o.flood()
	}
	for _, c := range p {
		if c != '\n' {
			if o.long {
				continue
			}
			if len(o.line) == MaxWaitLine {
				o.long = true
				o.line = o.line[:0]
				continue
			}
			o.line = append(o.line, c)
			continue
		}
		if !o.lines.take(1, now) {
			return o.flood()
		}
		w := wire.KeysWaitWord(o.line)
		known := !o.long && w.Valid()
		o.line = o.line[:0]
		o.long = false
		if !known {
			// From outside comms: dropped, never logged or repeated.
			continue
		}
		select {
		case o.words <- w:
		case <-o.quit:
			return 0, errOverflow
		}
	}
	return len(p), nil
}

func (o *waitOutput) flood() (int, error) {
	o.flooded.Store(true)
	o.kill()
	return 0, errOverflow
}

// bucket is a token bucket: up to max tokens, refilled at rate a second.
type bucket struct {
	tokens, max, rate float64
	last              time.Time
}

func (b *bucket) take(n float64, now time.Time) bool {
	if !b.last.IsZero() {
		b.tokens = min(b.max, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	}
	b.last = now
	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}

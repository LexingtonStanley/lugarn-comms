package keys

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// waitRun is one Runner.Wait in the background, with the phone's stdin as a
// pipe the test writes and closes.
type waitRun struct {
	t     *testing.T
	v     verb
	phone *io.PipeWriter
	words chan wire.KeysWaitWord
	done  chan struct{}
	end   wire.KeysWaitEnd
	err   error
	mu    sync.Mutex
	got   []wire.KeysWaitWord
}

// script writes the fake verb's steps, one a line.
func (v verb) script(steps ...string) verb {
	v.t.Helper()
	if err := os.WriteFile(filepath.Join(v.work, "script"), []byte(strings.Join(steps, "\n")), 0o600); err != nil {
		v.t.Fatal(err)
	}
	return v
}

func (v verb) await(name string) {
	v.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(v.work, name)); err == nil {
			return
		}
		if time.Now().After(deadline) {
			v.t.Fatalf("the fake never made %s", name)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (v verb) touch(name string) {
	v.t.Helper()
	if err := os.WriteFile(filepath.Join(v.work, name), nil, 0o600); err != nil {
		v.t.Fatal(err)
	}
}

// pids lists the pids recorded as files named prefix.<pid>.
func (v verb) pids(prefix string) []int {
	v.t.Helper()
	files, _ := filepath.Glob(filepath.Join(v.work, prefix+".*"))
	var out []int
	for _, f := range files {
		if pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Ext(f), ".")); err == nil {
			out = append(out, pid)
		}
	}
	return out
}

// life is everything the verb has read on its stdin so far.
func (v verb) life() string {
	var all string
	for _, pid := range v.pids("life") {
		b, _ := os.ReadFile(filepath.Join(v.work, "life."+strconv.Itoa(pid)))
		all += string(b)
	}
	return all
}

// gone checks that the verb and every child it started are no longer running.
func (v verb) gone() {
	v.t.Helper()
	pids := append(v.pids("verb"), v.pids("child")...)
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		for alive(pid) {
			if time.Now().After(deadline) {
				v.t.Fatalf("process %d is still running", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func startWait(t *testing.T, v verb, r Runner, ctx context.Context) *waitRun {
	t.Helper()
	pr, pw := io.Pipe()
	w := &waitRun{t: t, v: v, phone: pw, words: make(chan wire.KeysWaitWord, 1024), done: make(chan struct{})}
	t.Cleanup(func() { _ = pw.Close() })
	go func() {
		defer close(w.done)
		w.end, w.err = r.Wait(ctx, pr, func(word wire.KeysWaitWord) {
			w.mu.Lock()
			w.got = append(w.got, word)
			w.mu.Unlock()
			select {
			case w.words <- word:
			default:
				t.Error("emit blocked")
			}
		})
	}()
	return w
}

func (w *waitRun) next() wire.KeysWaitWord {
	w.t.Helper()
	select {
	case word := <-w.words:
		return word
	case <-time.After(10 * time.Second):
		w.t.Fatal("no word arrived")
	}
	return ""
}

func (w *waitRun) wait() (wire.KeysWaitEnd, error) {
	w.t.Helper()
	select {
	case <-w.done:
	case <-time.After(20 * time.Second):
		w.t.Fatal("Wait didn't return")
	}
	return w.end, w.err
}

func (w *waitRun) seen() []wire.KeysWaitWord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]wire.KeysWaitWord(nil), w.got...)
}

func (w *waitRun) wantWords(want ...wire.KeysWaitWord) {
	w.t.Helper()
	if got := w.seen(); !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
		w.t.Fatalf("words %q want %q", got, want)
	}
}

func (w *waitRun) wantEnd(want wire.KeysWaitEnd) {
	w.t.Helper()
	end, err := w.wait()
	if err != nil || end != want {
		w.t.Fatalf("end %q, error %v; want %q", end, err, want)
	}
	w.v.gone()
}

func (w *waitRun) wantErr(code model.ErrorCode, key, value string) *model.Error {
	w.t.Helper()
	_, err := w.wait()
	e := wantError(w.t, err, code, key, value)
	w.v.gone()
	return e
}

const (
	ready   = wire.KeysWaitWordReady
	waiting = wire.KeysWaitWordWaiting
	beat    = wire.KeysWaitWordBeat
	knock   = wire.KeysWaitWordKnock
)

// Each known word passes, in order, with argv exactly [lugarn-keys, phone,
// wait]; the verb's exit 0 after ready is an ordinary close.
func TestWaitWords(t *testing.T) {
	v := setupFake(t, "wait").script(`out "ready\n"`, `out "waiting\n"`, `out "beat\n"`, `out "knock\n"`, `out "beat\n"`, `exit 0`)
	w := startWait(t, v, quick, context.Background())
	w.wantEnd(wire.KeysWaitEndClosed)
	w.wantWords(ready, waiting, beat, knock, beat)
	if want := []string{"lugarn-keys", "phone", "wait"}; !reflect.DeepEqual(v.argv(), want) {
		t.Fatalf("argv %q want %q", v.argv(), want)
	}
}

// Only the four words, exactly, pass: anything else from outside comms is
// dropped, as is anything before ready and a second ready.
func TestWaitDropsUnknownWords(t *testing.T) {
	v := setupFake(t, "wait").script(
		`out "beat\n"`, `out "knock\n"`, `out "nudge\n"`, // before ready
		`out "ready\n"`,
		`out "nudge\n"`, `out "READY\n"`, `out "beat \n"`, `out " knock\n"`, `out "knock\r\n"`,
		`out "\n"`, `out "ready\n"`, `out "knock\x00\n"`, `out "{\"type\":\"knock\"}\n"`,
		`out "knock\n"`, `exit 0`)
	w := startWait(t, v, quick, context.Background())
	w.wantEnd(wire.KeysWaitEndClosed)
	w.wantWords(ready, knock)
}

// A line over 64 bytes is dropped whole, even one that starts with a word;
// a line of exactly 64 is read (and dropped as unknown); the next line counts.
func TestWaitLongLine(t *testing.T) {
	v := setupFake(t, "wait").script(
		`out "ready\n"`,
		`out "knock`+strings.Repeat(" ", 60)+`\n"`, // 65 bytes
		`repeat 250 "beat"`, `out "\n"`,            // 1000 bytes
		`out "`+strings.Repeat("A", 64)+`\n"`,
		`out "knock\n"`, `exit 0`)
	w := startWait(t, v, quick, context.Background())
	w.wantEnd(wire.KeysWaitEndClosed)
	w.wantWords(ready, knock)
}

// A verb flooding lines is killed at once, with its group, as keys_output.
func TestWaitFloodLines(t *testing.T) {
	v := setupFake(t, "wait").script(`child`, `out "ready\n"`, `ignore-eof`, `await go`, `flood`)
	w := startWait(t, v, quick, context.Background())
	// Ready first: a flood read in one piece with it passes the byte bound
	// before any line is split.
	if w.next() != ready {
		t.Fatal("no ready")
	}
	v.touch("go")
	w.wantErr(model.ErrorInternal, "cause", "keys_output")
	if n := len(w.seen()); n < 1 || n > floodLines+1 {
		t.Fatalf("%d words passed before the flood was cut off", n)
	}
}

// A verb writing more bytes than the bound, even with no newline, is killed.
func TestWaitFloodBytes(t *testing.T) {
	v := setupFake(t, "wait").script(`out "ready\n"`, `ignore-eof`, `await go`, `repeat 5000 "A"`, `hold`)
	w := startWait(t, v, quick, context.Background())
	if w.next() != ready {
		t.Fatal("no ready")
	}
	v.touch("go")
	w.wantErr(model.ErrorInternal, "cause", "keys_output")
	w.wantWords(ready)
}

// A flood before ready is an error too.
func TestWaitFloodBeforeReady(t *testing.T) {
	v := setupFake(t, "wait").script(`ignore-eof`, `flood`)
	w := startWait(t, v, quick, context.Background())
	w.wantErr(model.ErrorInternal, "cause", "keys_output")
	w.wantWords()
}

// A line still open when the verb exits is dropped.
func TestWaitPartialLineAtExit(t *testing.T) {
	v := setupFake(t, "wait").script(`out "ready\n"`, `out "knock"`, `exit 0`)
	w := startWait(t, v, quick, context.Background())
	w.wantEnd(wire.KeysWaitEndClosed)
	w.wantWords(ready)
}

// A line split across writes is put back together.
func TestWaitSplitLine(t *testing.T) {
	v := setupFake(t, "wait").script(`out "rea"`, `sleep 30`, `out "dy\nkn"`, `sleep 30`, `out "o"`, `sleep 30`, `out "ck\nbeat\nwai"`, `sleep 30`, `out "ting\n"`, `exit 0`)
	w := startWait(t, v, quick, context.Background())
	w.wantEnd(wire.KeysWaitEndClosed)
	w.wantWords(ready, knock, beat, waiting)
}

// Each word reaches emit as soon as the verb writes it: the verb writes the
// next only after the test has seen the last, so any buffering hangs here.
func TestWaitWordsArriveAtOnce(t *testing.T) {
	v := setupFake(t, "wait").script(`out "ready\n"`, `await go1`, `out "knock\n"`, `await go2`, `out "beat\n"`, `await go3`, `exit 0`)
	w := startWait(t, v, quick, context.Background())
	for i, want := range []wire.KeysWaitWord{ready, knock, beat} {
		if got := w.next(); got != want {
			t.Fatalf("word %d: %q want %q", i, got, want)
		}
		v.touch("go" + strconv.Itoa(i+1))
	}
	w.wantEnd(wire.KeysWaitEndClosed)
}

// The phone's lines reach the verb as bare newlines, one each, never its bytes.
func TestWaitStdinLinesAreBareNewlines(t *testing.T) {
	v := setupFake(t, "wait").script(`out "ready\n"`, `hold`)
	w := startWait(t, v, quick, context.Background())
	if w.next() != ready {
		t.Fatal("no ready")
	}
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for v.life() != want {
			if time.Now().After(deadline) {
				t.Fatalf("verb's stdin %q want %q", v.life(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	for _, chunk := range []string{"hello world\n", "\n", `{"op":"submit","wire":"QQ"}` + "\n$(touch x)\n", "no newline yet"} {
		if _, err := io.WriteString(w.phone, chunk); err != nil {
			t.Fatal(err)
		}
	}
	waitFor("\n\n\n\n")
	if _, err := io.WriteString(w.phone, " and then\n"+strings.Repeat("\n", 10000)); err != nil {
		t.Fatal(err)
	}
	waitFor(strings.Repeat("\n", 10005))
	_ = w.phone.Close()
	w.wantEnd(wire.KeysWaitEndStdinClosed)
}

// The phone's EOF ends the verb's whole group, even a verb that ignores its
// own stdin's EOF, and a child that outlives it.
func TestWaitStdinEOFEndsGroup(t *testing.T) {
	v := setupFake(t, "wait").script(`ignore-eof`, `child`, `out "ready\n"`, `hold`)
	w := startWait(t, v, quick, context.Background())
	if w.next() != ready {
		t.Fatal("no ready")
	}
	_ = w.phone.Close()
	w.wantEnd(wire.KeysWaitEndStdinClosed)
	if len(v.pids("child")) != 1 && runtime.GOOS != "windows" {
		t.Fatal("the fake didn't start its child")
	}
}

// Before ready, the phone's EOF closes the verb's stdin but lets it answer,
// as the real verb does: a refusal still reaches the phone, as does ready
// (followed at once by the end); a verb that never answers meets the bound.
// Each way, nothing is left running.
func TestWaitStdinEOFBeforeReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []string
		end   wire.KeysWaitEnd
		code  model.ErrorCode
		words []wire.KeysWaitWord
	}{
		{"refused", []string{`err "lugarn-keys phone wait: 400 waiters_full\n"`, `exit 1`}, "", model.ErrorKeysRefused, nil},
		{"daemon down", []string{`exit 69`}, "", model.ErrorKeysUnavailable, nil},
		{"ready", []string{`out "ready\n"`, `hold`}, wire.KeysWaitEndStdinClosed, "", []wire.KeysWaitWord{ready}},
		// The word behind ready has nobody to take it: Wait must still return.
		{"ready and waiting", []string{`out "ready\nwaiting\n"`, `hold`}, wire.KeysWaitEndStdinClosed, "", []wire.KeysWaitWord{ready}},
		{"no answer", []string{`hold`}, "", model.ErrorTimeout, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]string{`ignore-eof`, `child`, `mark started`, `await-eof`, `mark eof`}, tc.steps...)
			v := setupFake(t, "wait").script(steps...)
			w := startWait(t, v, Runner{Bound: 2 * time.Second}, context.Background())
			v.await("started")
			_ = w.phone.Close()
			v.await("eof")
			if tc.code != "" {
				w.wantErr(tc.code, "", "")
			} else {
				w.wantEnd(tc.end)
			}
			w.wantWords(tc.words...)
		})
	}
}

// Cancelling (the broker's signal) ends the group, before or after ready.
func TestWaitCancelEndsGroup(t *testing.T) {
	for _, afterReady := range []bool{false, true} {
		t.Run(strconv.FormatBool(afterReady), func(t *testing.T) {
			steps := []string{`ignore-eof`, `child`, `mark started`, `hold`}
			if afterReady {
				steps = []string{`ignore-eof`, `child`, `out "ready\n"`, `hold`}
			}
			v := setupFake(t, "wait").script(steps...)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := startWait(t, v, quick, ctx)
			if afterReady {
				if w.next() != ready {
					t.Fatal("no ready")
				}
			} else {
				v.await("started")
			}
			cancel()
			w.wantEnd(wire.KeysWaitEndStopped)
		})
	}
}

// With no line from the phone for the idle bound, comms ends the wait
// itself, whether or not the verb does; each line pushes the bound back.
func TestWaitIdle(t *testing.T) {
	v := setupFake(t, "wait").script(`ignore-eof`, `out "ready\n"`, `hold`)
	r := Runner{Bound: quick.Bound, Idle: 400 * time.Millisecond}
	start := time.Now()
	w := startWait(t, v, r, context.Background())
	if w.next() != ready {
		t.Fatal("no ready")
	}
	for i := 0; i < 6; i++ {
		time.Sleep(150 * time.Millisecond)
		if _, err := io.WriteString(w.phone, "\n"); err != nil {
			t.Fatal(err)
		}
	}
	w.wantEnd(wire.KeysWaitEndIdle)
	if d := time.Since(start); d < 1300*time.Millisecond {
		t.Fatalf("ended after %v despite the phone's lines", d)
	}
}

// The ready bound passes: timeout, with the bound's seconds.
func TestWaitReadyTimeout(t *testing.T) {
	v := setupFake(t, "wait").script(`ignore-eof`, `child`, `out "beat\n"`, `hold`)
	w := startWait(t, v, Runner{Bound: 300 * time.Millisecond}, context.Background())
	e := w.wantErr(model.ErrorTimeout, "", "")
	if e.Details["seconds"] != int64(1) {
		t.Fatalf("details %v", e.Details)
	}
	w.wantWords()
}

func TestWaitReadyBoundOverTheVerbs(t *testing.T) {
	// Today's Keys answers wait's 404 after its daemon's 5 s body drain, and
	// the new verb gives up by itself after 10 s with exit 69.
	if ReadyBound < 13*time.Second || ReadyBound > 20*time.Second {
		t.Fatalf("ReadyBound %v isn't clearly above the verb's own 10 s", ReadyBound)
	}
}

// Each failure before ready is one error, by the verb's exit (Janus, 27 Dec).
func TestWaitFailuresBeforeReady(t *testing.T) {
	// Scaled to a 3 s test bound as the real ones are to 15 s: the too-old
	// fake answers after a third of it (today's Keys, 5 s), and the verb gives
	// up by itself after two thirds (10 s). Neither may read as a timeout.
	r := Runner{Bound: 3 * time.Second}
	for _, tc := range []struct {
		name       string
		steps      []string
		code       model.ErrorCode
		key, value string
	}{
		{"daemon down", []string{`err "lugarn-keys phone: the daemon isn't answering: ` + canary + `\n"`, `exit 69`}, model.ErrorKeysUnavailable, "reason", "daemon_down"},
		{"waiters full", []string{`err "lugarn-keys phone wait: 400 waiters_full\n"`, `exit 1`}, model.ErrorKeysRefused, "keys_code", "waiters_full"},
		{"verb gives up", []string{`sleep 2000`, `exit 69`}, model.ErrorKeysUnavailable, "reason", "daemon_down"},
		{"inside agent", []string{`err "lugarn-keys phone wait: 400 inside_agent\n"`, `exit 1`}, model.ErrorKeysRefused, "keys_code", "inside_agent"},
		{"too old", []string{`sleep 1000`, `err "lugarn-keys phone wait: 404 404 page not found\n"`, `exit 1`}, model.ErrorKeysUnavailable, "reason", "too_old"},
		{"too old, bare", []string{`err "lugarn-keys phone wait: 404 "`, `exit 1`}, model.ErrorKeysUnavailable, "reason", "too_old"},
		{"usage", []string{`err "usage: lugarn-keys phone <hello|reply|submit|events|audit>\n"`, `exit 64`}, model.ErrorInternal, "cause", "keys_usage"},
		{"another op's 404", []string{`err "lugarn-keys phone hello: 404 \n"`, `exit 1`}, model.ErrorInternal, "cause", "keys_output"},
		{"4040", []string{`err "lugarn-keys phone wait: 4040\n"`, `exit 1`}, model.ErrorInternal, "cause", "keys_output"},
		{"another status", []string{`err "lugarn-keys phone wait: 413 too big\n"`, `exit 1`}, model.ErrorInternal, "cause", "keys_output"},
		{"refusal with more", []string{`err "lugarn-keys phone wait: 400 waiters_full\n` + canary + `\n"`, `exit 1`}, model.ErrorInternal, "cause", "keys_output"},
		{"exit 0 without ready", []string{`out "beat\n"`, `exit 0`}, model.ErrorInternal, "cause", "keys_output"},
		{"exit 3", []string{`exit 3`}, model.ErrorInternal, "cause", "keys_output"},
		{"signal", []string{`signal`}, model.ErrorInternal, "cause", "keys_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := setupFake(t, "wait").script(tc.steps...)
			w := startWait(t, v, r, context.Background())
			w.wantErr(tc.code, tc.key, tc.value)
			w.wantWords()
		})
	}
	t.Run("not installed", func(t *testing.T) {
		v := setupFake(t, "wait")
		t.Setenv("PATH", t.TempDir())
		w := startWait(t, v, r, context.Background())
		w.wantErr(model.ErrorKeysUnavailable, "reason", "not_installed")
	})
}

// After ready: 69 is the daemon's connection breaking, said as an error;
// anything else but 0 is keys_output.
func TestWaitEndsAfterReady(t *testing.T) {
	for _, tc := range []struct {
		name       string
		last       string
		code       model.ErrorCode
		key, value string
	}{
		{"daemon lost", `exit 69`, model.ErrorKeysUnavailable, "reason", "daemon_down"},
		{"exit 1", `exit 1`, model.ErrorInternal, "cause", "keys_output"},
		{"exit 64", `exit 64`, model.ErrorInternal, "cause", "keys_output"},
		{"signal", `signal`, model.ErrorInternal, "cause", "keys_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := setupFake(t, "wait").script(`out "ready\n"`, `out "beat\n"`, tc.last)
			w := startWait(t, v, quick, context.Background())
			w.wantErr(tc.code, tc.key, tc.value)
			w.wantWords(ready, beat)
		})
	}
}

// Two waiters run at once: nothing in comms serialises them.
func TestWaitTwoAtOnce(t *testing.T) {
	v := setupFake(t, "wait").script(`out "ready\n"`, `hold`)
	a := startWait(t, v, quick, context.Background())
	b := startWait(t, v, quick, context.Background())
	if a.next() != ready || b.next() != ready {
		t.Fatal("no ready")
	}
	if n := len(v.pids("verb")); n != 2 {
		t.Fatalf("%d verbs running", n)
	}
	_ = a.phone.Close()
	_ = b.phone.Close()
	a.wantEnd(wire.KeysWaitEndStdinClosed)
	b.wantEnd(wire.KeysWaitEndStdinClosed)
}

// The line bound is what keeps a newline-free line from growing the buffer:
// the relay never holds more than MaxWaitLine bytes of one, however long.
func TestWaitLineBufferBound(t *testing.T) {
	quit := make(chan struct{})
	defer close(quit)
	o := &waitOutput{quit: quit, kill: func() {}}
	o.lines = bucket{tokens: floodLines, max: floodLines, rate: floodLineRate}
	o.bytes = bucket{tokens: 1 << 20, max: 1 << 20}
	for i := 0; i < 64; i++ {
		if _, err := o.Write([]byte(strings.Repeat("knock", 200))); err != nil {
			t.Fatal(err)
		}
		if len(o.line) > MaxWaitLine {
			t.Fatalf("holding %d bytes of one line", len(o.line))
		}
	}
	if !o.long {
		t.Fatal("the line wasn't marked as too long")
	}
}

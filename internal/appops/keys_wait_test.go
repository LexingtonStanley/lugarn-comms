package appops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/service"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

const waitRequest = `{"protocol":1,"op":"keys-wait","request_id":"w"}`

// waitLines decodes keys-wait output strictly, line by line, and checks each
// line carries exactly the fields its type has.
func waitLines(t *testing.T, out []byte) []wire.KeysWaitLine {
	t.Helper()
	var lines []wire.KeysWaitLine
	for _, raw := range bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		line, err := wire.DecodeKeysWaitLine(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		var fields map[string]any
		if err = json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		want := 2
		if _, ok := line.(*wire.KeysWaitWordLine); !ok {
			want = 3
		}
		if len(fields) != want || fields["at"] == nil {
			t.Fatalf("fields of %s", raw)
		}
		lines = append(lines, line)
	}
	return lines
}

func types(lines []wire.KeysWaitLine) []string {
	var out []string
	for _, l := range lines {
		switch l := l.(type) {
		case *wire.KeysWaitWordLine:
			out = append(out, string(l.Type))
		case *wire.KeysWaitEndLine:
			out = append(out, "end:"+string(l.Reason))
		case *wire.WatchErrorLine:
			out = append(out, "error:"+string(l.Error.Code))
		}
	}
	return out
}

func waitFake(f func(context.Context, io.Reader, func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error)) *service.Fake {
	return &service.Fake{KeysWaitFunc: func(ctx context.Context, _ wire.KeysWaitRequest, life io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
		return f(ctx, life, emit)
	}}
}

func emitAll(emit func(wire.KeysWaitWord), words ...wire.KeysWaitWord) {
	for _, w := range words {
		emit(w)
	}
}

// Each word is a line, and after ready the ending is said in one last line.
func TestKeysWaitLines(t *testing.T) {
	ready, waiting, beat, knock := wire.KeysWaitWordReady, wire.KeysWaitWordWaiting, wire.KeysWaitWordBeat, wire.KeysWaitWordKnock
	for _, tc := range []struct {
		name  string
		words []wire.KeysWaitWord
		end   wire.KeysWaitEnd
		err   *model.Error
		exit  int
		want  []string
	}{
		{"closed", []wire.KeysWaitWord{ready, waiting, beat, knock}, wire.KeysWaitEndClosed, nil, 0, []string{"ready", "waiting", "beat", "knock", "end:closed"}},
		{"stdin closed", []wire.KeysWaitWord{ready}, wire.KeysWaitEndStdinClosed, nil, 0, []string{"ready", "end:stdin_closed"}},
		{"idle", []wire.KeysWaitWord{ready}, wire.KeysWaitEndIdle, nil, 0, []string{"ready", "end:idle"}},
		{"stopped", []wire.KeysWaitWord{ready, knock}, wire.KeysWaitEndStopped, nil, 0, []string{"ready", "knock", "end:stopped"}},
		{"daemon lost", []wire.KeysWaitWord{ready, beat}, "", model.NewError(model.ErrorKeysUnavailable, "x").WithDetail("reason", "daemon_down"), 51, []string{"ready", "beat", "error:keys_unavailable"}},
		{"crash", []wire.KeysWaitWord{ready}, "", model.NewError(model.ErrorInternal, "x").WithDetail("cause", "keys_output"), 1, []string{"ready", "error:internal"}},
		{"too old", nil, "", model.NewError(model.ErrorKeysUnavailable, "x").WithDetail("reason", "too_old"), 51, []string{"error:keys_unavailable"}},
		{"refused", nil, "", model.NewError(model.ErrorKeysRefused, "x").WithDetail("keys_code", "waiters_full"), 50, []string{"error:keys_refused"}},
		{"timeout", nil, "", model.NewError(model.ErrorTimeout, "x").WithDetail("seconds", 10), 43, []string{"error:timeout"}},
		{"stdin closed before ready", nil, wire.KeysWaitEndStdinClosed, nil, 0, nil},
		{"stopped before ready", nil, wire.KeysWaitEndStopped, nil, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := waitFake(func(_ context.Context, _ io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
				emitAll(emit, tc.words...)
				if tc.err != nil {
					return "", tc.err
				}
				return tc.end, nil
			})
			var out bytes.Buffer
			if got := Run(context.Background(), "keys-wait", strings.NewReader(waitRequest), &out, fake); got != tc.exit {
				t.Fatalf("exit %d want %d: %s", got, tc.exit, &out)
			}
			lines := waitLines(t, out.Bytes())
			if got := types(lines); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("lines %q want %q\n%s", got, tc.want, &out)
			}
			if tc.err != nil {
				e := lines[len(lines)-1].(*wire.WatchErrorLine).Error
				if !reflect.DeepEqual(e.Details, tc.err.Details) && string(mustJSON(t, e.Details)) != string(mustJSON(t, tc.err.Details)) {
					t.Fatalf("details %v want %v", e.Details, tc.err.Details)
				}
			}
		})
	}
}

// The request is the envelope only, and a bad one is one error line, as watch's is.
func TestKeysWaitInvalidRequest(t *testing.T) {
	called := false
	fake := waitFake(func(context.Context, io.Reader, func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
		called = true
		return wire.KeysWaitEndClosed, nil
	})
	for name, body := range map[string]string{
		"wire":     `{"protocol":1,"op":"keys-wait","wire":"QQ"}`,
		"team":     `{"protocol":1,"op":"keys-wait","team":"t"}`,
		"op":       `{"protocol":1,"op":"keys-events"}`,
		"protocol": `{"op":"keys-wait"}`,
		"not json": `keys-wait`,
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			got := Run(context.Background(), "keys-wait", strings.NewReader(body), &out, fake)
			if got != 2 {
				t.Fatalf("exit %d: %s", got, &out)
			}
			if lines := types(waitLines(t, out.Bytes())); !reflect.DeepEqual(lines, []string{"error:invalid_request"}) {
				t.Fatalf("%q", lines)
			}
		})
	}
	if called {
		t.Fatal("the verb ran for an invalid request")
	}
}

// Whatever follows the request on stdin, on its line or later, is the
// phone's sign of life, handed to the waiter rather than refused.
func TestKeysWaitLifeAfterRequest(t *testing.T) {
	var got []byte
	fake := waitFake(func(_ context.Context, life io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
		emit(wire.KeysWaitWordReady)
		got, _ = io.ReadAll(life)
		return wire.KeysWaitEndStdinClosed, nil
	})
	var out bytes.Buffer
	if code := Run(context.Background(), "keys-wait", strings.NewReader(waitRequest+"\n\nanything\n"), &out, fake); code != 0 {
		t.Fatalf("exit %d: %s", code, &out)
	}
	if string(got) != "\n\nanything\n" {
		t.Fatalf("life %q", got)
	}
}

// Each line reaches stdout while the wait goes on, not when it ends.
func TestKeysWaitLinesAtOnce(t *testing.T) {
	stdoutR, stdoutW := io.Pipe()
	next := make(chan struct{})
	fake := waitFake(func(_ context.Context, _ io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
		for _, w := range []wire.KeysWaitWord{wire.KeysWaitWordReady, wire.KeysWaitWordKnock} {
			emit(w)
			select {
			case <-next:
			case <-time.After(10 * time.Second):
				return "", errors.New("the line didn't arrive at once")
			}
		}
		return wire.KeysWaitEndClosed, nil
	})
	done := make(chan int, 1)
	go func() { done <- Run(context.Background(), "keys-wait", strings.NewReader(waitRequest), stdoutW, fake) }()
	lines := bufio.NewReader(stdoutR)
	for _, want := range []string{`"ready"`, `"knock"`, `"end"`} {
		line, err := lines.ReadString('\n')
		if err != nil || !strings.Contains(line, want) {
			t.Fatalf("%q %v want %s", line, err, want)
		}
		if want != `"end"` {
			next <- struct{}{}
		}
	}
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
}

type failingWriter struct {
	mu     sync.Mutex
	writes int
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.writes > 1 {
		return 0, errors.New("broken pipe")
	}
	return len(p), nil
}

// A broken stdout cancels the wait (which kills the verb), and nothing more is written.
func TestKeysWaitBrokenStdout(t *testing.T) {
	cancelled := false
	fake := waitFake(func(ctx context.Context, _ io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
		emit(wire.KeysWaitWordReady)
		emit(wire.KeysWaitWordKnock)
		select {
		case <-ctx.Done():
			cancelled = true
			return wire.KeysWaitEndStopped, nil
		case <-time.After(10 * time.Second):
			return "", errors.New("not cancelled")
		}
	})
	w := &failingWriter{}
	if code := Run(context.Background(), "keys-wait", strings.NewReader(waitRequest), w, fake); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !cancelled {
		t.Fatal("the broken stdout didn't cancel the wait")
	}
	if w.writes != 2 {
		t.Fatalf("%d writes after the pipe broke", w.writes-2)
	}
}

type stuckWriter struct{ release chan struct{} }

func (w stuckWriter) Write(p []byte) (int, error) { <-w.release; return len(p), nil }

// A stdout that takes nothing can't wedge the wait: once lines back up, the
// wait is cancelled, and the op returns without waiting on the stalled write.
func TestKeysWaitStalledStdout(t *testing.T) {
	cancelled := make(chan struct{})
	fake := waitFake(func(ctx context.Context, _ io.Reader, emit func(wire.KeysWaitWord)) (wire.KeysWaitEnd, error) {
		emit(wire.KeysWaitWordReady)
		for i := 0; i < keysWaitQueue+2; i++ {
			emit(wire.KeysWaitWordBeat)
		}
		select {
		case <-ctx.Done():
			close(cancelled)
			return wire.KeysWaitEndStopped, nil
		case <-time.After(10 * time.Second):
			return "", errors.New("not cancelled")
		}
	})
	w := stuckWriter{make(chan struct{})}
	defer close(w.release)
	start := time.Now()
	if code := Run(context.Background(), "keys-wait", strings.NewReader(waitRequest), w, fake); code != 0 {
		t.Fatalf("exit %d", code)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("the wait wasn't cancelled")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

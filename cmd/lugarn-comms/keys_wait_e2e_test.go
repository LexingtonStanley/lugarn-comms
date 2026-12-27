//go:build !windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// fakeWaitScript plays `lugarn-keys phone wait` as Janus specified it on
// 27 Dec: ready, waiting, then for each line on stdin a beat, an unknown word
// and a knock; exit 0 at stdin's EOF. It records its pid as verb.<pid>, each
// stdin line it got in life.<pid>, and with mode child a sleeper in its
// process group as child.<pid>, which only a group kill ends.
const fakeWaitScript = `#!/bin/sh
dir="$LUGARN_KEYS_E2E_DIR"
[ "$1 $2 $#" = "phone wait 2" ] || exit 64
: > "$dir/verb.$$"
mode="$LUGARN_KEYS_WAIT_MODE"
case "$mode" in
too_old) sleep 5; printf 'lugarn-keys phone wait: 404 404 page not found\n' >&2; exit 1 ;;
full) printf 'lugarn-keys phone wait: 400 waiters_full\n' >&2; exit 1 ;;
agent) printf 'lugarn-keys phone wait: 400 inside_agent\n' >&2; exit 1 ;;
down) echo "lugarn-keys phone: the daemon isn't answering" >&2; exit 69 ;;
child) sleep 1000 </dev/null >/dev/null 2>&1 & : > "$dir/child.$!" ;;
esac
printf 'ready\nwaiting\n'
n=0
while IFS= read -r line; do
	n=$((n+1))
	printf '[%s]\n' "$line" >> "$dir/life.$$"
	case "$mode:$n" in
	close:2) exit 0 ;;
	lost:2) exit 69 ;;
	esac
	printf 'beat\nnudge %s\nknock\n' "$n"
done
exit 0
`

type waiter struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *os.File
	lines  *bufio.Reader
	exit   chan int
}

func startWaiter(t *testing.T, f *e2e, work, mode string) *waiter {
	t.Helper()
	cmd := f.cmd("app", "keys-wait")
	cmd.Env = append(cmd.Env, "LUGARN_KEYS_E2E_DIR="+work, "LUGARN_KEYS_WAIT_MODE="+mode)
	stdin, e := cmd.StdinPipe()
	emust(t, e)
	r, w, e := os.Pipe()
	emust(t, e)
	cmd.Stdout = w
	emust(t, cmd.Start())
	_ = w.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = r.Close() })
	_, e = io.WriteString(stdin, `{"protocol":1,"op":"keys-wait","request_id":"e2e"}`+"\n")
	emust(t, e)
	wt := &waiter{t: t, cmd: cmd, stdin: stdin, stdout: r, lines: bufio.NewReader(r), exit: make(chan int, 1)}
	go func() {
		e := cmd.Wait()
		var exit *exec.ExitError
		switch {
		case e == nil:
			wt.exit <- 0
		case errors.As(e, &exit):
			wt.exit <- exit.ExitCode()
		default:
			wt.exit <- -2
		}
	}()
	return wt
}

// line reads the next line as a type: a word, "end:<reason>" or "error:<code>".
func (w *waiter) line() (string, *model.Error) {
	w.t.Helper()
	_ = w.stdout.SetReadDeadline(time.Now().Add(20 * time.Second))
	raw, e := w.lines.ReadBytes('\n')
	if e != nil {
		w.t.Fatalf("reading a line: %v (%q)", e, raw)
	}
	line, e := wire.DecodeKeysWaitLine(raw)
	emust(w.t, e)
	switch l := line.(type) {
	case *wire.KeysWaitWordLine:
		return string(l.Type), nil
	case *wire.KeysWaitEndLine:
		return "end:" + string(l.Reason), nil
	case *wire.WatchErrorLine:
		return "error:" + string(l.Error.Code), &l.Error
	}
	return "", nil
}

func (w *waiter) want(lines ...string) {
	w.t.Helper()
	for _, want := range lines {
		if got, _ := w.line(); got != want {
			w.t.Fatalf("line %q want %q", got, want)
		}
	}
}

func (w *waiter) wantExit(code int) {
	w.t.Helper()
	select {
	case got := <-w.exit:
		if got != code {
			w.t.Fatalf("exit %d want %d", got, code)
		}
	case <-time.After(20 * time.Second):
		w.t.Fatal("the broker didn't exit")
	}
}

// opened reads what every waiter starts with: ready and waiting, then the
// verb's answer to the newline that ends the request's own line, which is a
// sign of life like any other.
func (w *waiter) opened() {
	w.t.Helper()
	w.want("ready", "waiting", "beat", "knock")
}

func (w *waiter) send(s string) {
	w.t.Helper()
	_, e := io.WriteString(w.stdin, s)
	emust(w.t, e)
}

func pids(t *testing.T, work, prefix string) []int {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(work, prefix+".*"))
	var out []int
	for _, f := range files {
		pid, e := strconv.Atoi(strings.TrimPrefix(filepath.Ext(f), "."))
		emust(t, e)
		out = append(out, pid)
	}
	return out
}

// nothingLeft checks every verb and child the fake recorded has gone.
func nothingLeft(t *testing.T, work string) {
	t.Helper()
	all := append(pids(t, work, "verb"), pids(t, work, "child")...)
	if len(all) == 0 {
		t.Fatal("the fake recorded no process")
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, pid := range all {
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				t.Fatalf("process %d is still running", pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func lifeLines(t *testing.T, work string) string {
	t.Helper()
	var all string
	for _, pid := range pids(t, work, "life") {
		b, e := os.ReadFile(filepath.Join(work, "life."+strconv.Itoa(pid)))
		emust(t, e)
		all += string(b)
	}
	return all
}

// keys-wait through the built binary, with a fake verb on the merged PATH.
func TestBinaryKeysWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	keysDir := t.TempDir()
	emust(t, os.WriteFile(filepath.Join(keysDir, "lugarn-keys"), []byte(fakeWaitScript), 0o700))
	withFake := keysDir + string(os.PathListSeparator) + probeSearch
	fresh := func(search string) (*e2e, string) {
		return &e2e{home: t.TempDir(), search: search, ctx: ctx}, t.TempDir()
	}

	t.Run("words, life and EOF, with no store", func(t *testing.T) {
		f, work := fresh(withFake)
		w := startWaiter(t, f, work, "child")
		w.opened()
		// Lines and bytes of any kind are only signs of life: the verb gets
		// bare newlines, and its unknown word never reaches the phone.
		w.send("hello $(touch pwned)\n")
		w.want("beat", "knock")
		w.send(`{"op":"keys-submit"}` + "\n\n")
		w.want("beat", "knock", "beat", "knock")
		if got := lifeLines(t, work); got != "[]\n[]\n[]\n[]\n" {
			t.Fatalf("the verb's stdin was %q", got)
		}
		emust(t, w.stdin.Close())
		w.want("end:stdin_closed")
		w.wantExit(0)
		nothingLeft(t, work)
		// It opened no store: nothing in a fresh home but the PATH capture.
		if _, e := os.Stat(filepath.Join(f.home, "comms.db")); !os.IsNotExist(e) {
			t.Fatalf("keys-wait opened the store: %v", e)
		}
	})

	t.Run("the daemon's close", func(t *testing.T) {
		f, work := fresh(withFake)
		w := startWaiter(t, f, work, "close")
		w.opened()
		w.send("\n")
		w.want("end:closed")
		w.wantExit(0)
		nothingLeft(t, work)
	})

	t.Run("the daemon lost", func(t *testing.T) {
		f, work := fresh(withFake)
		w := startWaiter(t, f, work, "lost")
		w.opened()
		w.send("\n")
		got, e := w.line()
		if got != "error:keys_unavailable" || e.Details["reason"] != "daemon_down" {
			t.Fatalf("%s %+v", got, e)
		}
		w.wantExit(51)
	})

	t.Run("failures before ready", func(t *testing.T) {
		for _, tc := range []struct {
			mode, search, code, key, value string
			exit                           int
		}{
			{"full", withFake, "keys_refused", "keys_code", "waiters_full", 50},
			{"agent", withFake, "keys_refused", "keys_code", "inside_agent", 50},
			{"down", withFake, "keys_unavailable", "reason", "daemon_down", 51},
			// Today's Keys answers wait's 404 after 5 s, inside the 10 s bound.
			{"too_old", withFake, "keys_unavailable", "reason", "too_old", 51},
			{"ok", probeSearch, "keys_unavailable", "reason", "not_installed", 51},
		} {
			t.Run(tc.mode+"/"+tc.value, func(t *testing.T) {
				t.Parallel()
				f, work := fresh(tc.search)
				w := startWaiter(t, f, work, tc.mode)
				got, e := w.line()
				if got != "error:"+tc.code || e.Details[tc.key] != tc.value || len(e.Details) != 1 {
					t.Fatalf("%s %+v", got, e)
				}
				if strings.Contains(e.Message, "lugarn-keys phone") || strings.Contains(e.Message, "answering") {
					t.Fatal("stderr reached the message")
				}
				w.wantExit(tc.exit)
				if _, e := w.lines.ReadByte(); e != io.EOF {
					t.Fatal("more after the error line")
				}
			})
		}
	})

	// A broken stdout ends the whole group: the broker sees EPIPE, not a
	// SIGPIPE that would kill it and leave the sleeper holding a place.
	t.Run("broken stdout", func(t *testing.T) {
		f, work := fresh(withFake)
		w := startWaiter(t, f, work, "child")
		w.opened()
		emust(t, w.stdout.Close())
		w.send("\n")
		w.wantExit(0)
		nothingLeft(t, work)
	})

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		t.Run("signal "+sig.String(), func(t *testing.T) {
			f, work := fresh(withFake)
			w := startWaiter(t, f, work, "child")
			w.opened()
			emust(t, w.cmd.Process.Signal(sig))
			w.want("end:stopped")
			w.wantExit(0)
			nothingLeft(t, work)
		})
	}

	// A broker killed outright can't kill anything: the verb's stdin, a pipe
	// only the broker held, reaches EOF, and the verb ends itself.
	t.Run("killed parent", func(t *testing.T) {
		f, work := fresh(withFake)
		w := startWaiter(t, f, work, "ok")
		w.opened()
		emust(t, w.cmd.Process.Kill())
		w.wantExit(-1)
		nothingLeft(t, work)
	})

	t.Run("two at once", func(t *testing.T) {
		f, work := fresh(withFake)
		a := startWaiter(t, f, work, "ok")
		b := startWaiter(t, f, work, "ok")
		a.want("ready", "waiting")
		b.want("ready", "waiting")
		if n := len(pids(t, work, "verb")); n != 2 {
			t.Fatalf("%d verbs", n)
		}
		b.send("\n")
		b.want("beat", "knock")
		a.send("\n")
		a.want("beat", "knock")
		emust(t, a.stdin.Close())
		emust(t, b.stdin.Close())
		a.want("end:stdin_closed")
		b.want("end:stdin_closed")
		a.wantExit(0)
		b.wantExit(0)
		nothingLeft(t, work)
	})

	t.Run("hello says keys-wait", func(t *testing.T) {
		f, _ := fresh(withFake)
		hello := f.app(t, "hello", map[string]any{"protocols": []int{1}, "app": map[string]any{"version": "e2e"}}).Result.(*wire.HelloResult)
		if !slices.Contains(hello.Capabilities, "keys-wait") || !slices.Contains(hello.Capabilities, "keys") {
			t.Fatalf("capabilities %q", hello.Capabilities)
		}
	})

	t.Run("invalid request", func(t *testing.T) {
		f, work := fresh(withFake)
		r := process(f.cmd("app", "keys-wait"), []byte(`{"protocol":1,"op":"keys-wait","wire":"QQ"}`))
		out := checked(t, r, 2)
		var line wire.WatchErrorLine
		emust(t, json.Unmarshal(out, &line))
		if line.Type != "error" || line.Error.Code != model.ErrorInvalidRequest {
			t.Fatalf("%s", out)
		}
		if len(pids(t, work, "verb")) != 0 {
			t.Fatal("the verb ran")
		}
	})
}

package keys

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
)

// canary is in every hostile stderr; it must never reach an error.
const canary = "SECRET-CANARY-0xC0FFEE"

type verb struct {
	t    *testing.T
	work string
}

// setupFake puts only the fake lugarn-keys on PATH and selects its behaviour.
// The relay looks the binary up exactly as production does.
func setupFake(t *testing.T, mode string) verb {
	t.Helper()
	work := t.TempDir()
	t.Setenv("PATH", fakeDir)
	t.Setenv(fakeEnv, mode)
	t.Setenv("LUGARN_KEYS_FAKE_DIR", work)
	return verb{t, work}
}

func (v verb) answer(stdout, stderr string, exit int) verb {
	v.t.Helper()
	for name, data := range map[string]string{"stdout": stdout, "stderr": stderr, "exit": strconv.Itoa(exit)} {
		if err := os.WriteFile(filepath.Join(v.work, name), []byte(data), 0o600); err != nil {
			v.t.Fatal(err)
		}
	}
	return v
}

func (v verb) ran() bool {
	_, err := os.Stat(filepath.Join(v.work, "argv.json"))
	return err == nil
}

func (v verb) stdin() string {
	v.t.Helper()
	b, err := os.ReadFile(filepath.Join(v.work, "stdin"))
	if err != nil {
		v.t.Fatal(err)
	}
	return string(b)
}

func (v verb) argv() []string {
	v.t.Helper()
	b, err := os.ReadFile(filepath.Join(v.work, "argv.json"))
	if err != nil {
		v.t.Fatal(err)
	}
	var argv []string
	if err = json.Unmarshal(b, &argv); err != nil {
		v.t.Fatal(err)
	}
	return argv
}

// quick bounds every test that isn't about the bound, so a bug can't hang CI.
var quick = Runner{Bound: 20 * time.Second}

func wantError(t *testing.T, err error, code model.ErrorCode, key, value string) *model.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("no error; want %s", code)
	}
	var e *model.Error
	if !errors.As(err, &e) {
		t.Fatalf("not a protocol error: %v", err)
	}
	b, _ := json.Marshal(e)
	if e.Code != code {
		t.Fatalf("got %s want %s", b, code)
	}
	if key != "" && e.Details[key] != value {
		t.Fatalf("got %s want details.%s = %q", b, key, value)
	}
	if strings.Contains(string(b), canary) || strings.Contains(string(b), "lugarn-keys phone") {
		t.Fatalf("stderr leaked into the error: %s", b)
	}
	return e
}

func TestExchangeSuccess(t *testing.T) {
	for _, inner := range []Inner{Hello, Reply, Submit} {
		t.Run(string(inner), func(t *testing.T) {
			v := setupFake(t, "script").answer("ANSWER_ok-1\n", "", 0)
			got, err := quick.Exchange(context.Background(), inner, "UkVRVUVTVA")
			if err != nil || got != "ANSWER_ok-1" {
				t.Fatalf("%q %v", got, err)
			}
			if want := []string{"lugarn-keys", "phone", string(inner)}; !reflect.DeepEqual(v.argv(), want) {
				t.Fatalf("argv %q want %q", v.argv(), want)
			}
			if v.stdin() != "UkVRVUVTVA" {
				t.Fatalf("stdin %q", v.stdin())
			}
		})
	}
}

func TestPullSuccess(t *testing.T) {
	for _, inner := range []Inner{Events, Audit} {
		t.Run(string(inner), func(t *testing.T) {
			v := setupFake(t, "script").answer("b25l\ndHdv\nthree_-\n", "", 0)
			got, err := quick.Pull(context.Background(), inner, "UFVMTA")
			if err != nil || !reflect.DeepEqual(got, []string{"b25l", "dHdv", "three_-"}) {
				t.Fatalf("%q %v", got, err)
			}
			if want := []string{"lugarn-keys", "phone", string(inner)}; !reflect.DeepEqual(v.argv(), want) {
				t.Fatalf("argv %q want %q", v.argv(), want)
			}
		})
	}
	t.Run("nothing new", func(t *testing.T) {
		setupFake(t, "script").answer("", "", 0)
		got, err := quick.Pull(context.Background(), Events, "UFVMTA")
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("%#v %v", got, err)
		}
	})
}

// stdin gets exactly wire, then EOF: the fake reads to EOF before answering,
// so a relay that left stdin open would time out instead.
func TestStdinIsWireThenEOF(t *testing.T) {
	v := setupFake(t, "script").answer("QQ\n", "", 0)
	r := Runner{Bound: 5 * time.Second}
	if _, err := r.Exchange(context.Background(), Submit, "abc-_XYZ019"); err != nil {
		t.Fatal(err)
	}
	if v.stdin() != "abc-_XYZ019" {
		t.Fatalf("stdin %q", v.stdin())
	}
}

func TestWireBounds(t *testing.T) {
	t.Run("349526 accepted", func(t *testing.T) {
		v := setupFake(t, "script").answer("QQ\n", "", 0)
		wire := strings.Repeat("A", MaxWire)
		if _, err := quick.Exchange(context.Background(), Submit, wire); err != nil {
			t.Fatal(err)
		}
		if v.stdin() != wire {
			t.Fatalf("stdin was %d bytes", len(v.stdin()))
		}
	})
	for name, wire := range map[string]string{
		"349527":           strings.Repeat("A", MaxWire+1),
		"empty":            "",
		"padding":          "QQ==",
		"one pad":          "QUI=",
		"standard base64":  "a+b/",
		"space":            "QQ QQ",
		"newline":          "QQ\n",
		"shell":            "$(touch pwned);`id`|rm -rf ~&&echo",
		"non-ascii":        "QQé",
		"nul":              "QQ\x00",
		"padded to bound":  strings.Repeat("A", MaxWire-2) + "==",
		"bad char at last": strings.Repeat("A", MaxWire-1) + "+",
	} {
		t.Run(name, func(t *testing.T) {
			v := setupFake(t, "script").answer("QQ\n", "", 0)
			_, err := quick.Exchange(context.Background(), Submit, wire)
			e := wantError(t, err, model.ErrorInvalidRequest, "at", "/wire")
			if e.Message != msgBadWire {
				t.Fatal(e.Message)
			}
			if v.ran() {
				t.Fatal("the verb ran for an invalid wire")
			}
			_, err = quick.Pull(context.Background(), Events, wire)
			wantError(t, err, model.ErrorInvalidRequest, "at", "/wire")
			if v.ran() {
				t.Fatal("the verb ran for an invalid wire")
			}
		})
	}
}

// The verb is executed directly: shell syntax on stdin is just bytes. exec
// skips the wire check (which already refuses these characters) to show it.
func TestNoShell(t *testing.T) {
	v := setupFake(t, "script").answer("QQ\n", "", 0)
	t.Chdir(v.work)
	hostile := "$(touch pwned1); `touch pwned2` | touch pwned3 && touch pwned4 > pwned5 \"'\\\n%PATH%"
	if _, err := quick.exec(context.Background(), Submit, hostile); err != nil {
		t.Fatal(err)
	}
	if v.stdin() != hostile {
		t.Fatalf("stdin %q", v.stdin())
	}
	if want := []string{"lugarn-keys", "phone", "submit"}; !reflect.DeepEqual(v.argv(), want) {
		t.Fatalf("argv %q", v.argv())
	}
	entries, _ := os.ReadDir(v.work)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "pwned") {
			t.Fatalf("a shell ran: %s exists", e.Name())
		}
	}
}

func TestAnswerBounds(t *testing.T) {
	lines := func(t *testing.T, n, size int) {
		setupFake(t, "lines")
		t.Setenv("LUGARN_KEYS_FAKE_LINES", strconv.Itoa(n))
		t.Setenv("LUGARN_KEYS_FAKE_LEN", strconv.Itoa(size))
	}
	t.Run("256 items", func(t *testing.T) {
		lines(t, 256, 10)
		got, err := quick.Pull(context.Background(), Events, "QQ")
		if err != nil || len(got) != 256 || got[255] != "AAAAAAAAAA" {
			t.Fatalf("%d items, %v", len(got), err)
		}
	})
	t.Run("257 items", func(t *testing.T) {
		lines(t, 257, 10)
		_, err := quick.Pull(context.Background(), Audit, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
	// Two lines of 4 MiB less one byte, each with its newline: exactly 8 MiB.
	t.Run("8 MiB", func(t *testing.T) {
		lines(t, 2, MaxAnswer/2-1)
		got, err := quick.Pull(context.Background(), Events, "QQ")
		if err != nil || len(got) != 2 || len(got[0]) != MaxAnswer/2-1 {
			t.Fatalf("%d items, %v", len(got), err)
		}
	})
	t.Run("8 MiB and two bytes", func(t *testing.T) {
		lines(t, 2, MaxAnswer/2)
		_, err := quick.Pull(context.Background(), Events, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
	t.Run("one 8 MiB line for an exchange", func(t *testing.T) {
		lines(t, 1, MaxAnswer)
		_, err := quick.Exchange(context.Background(), Hello, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
	// A verb that never stops writing is killed at the bound, not at the timeout.
	for _, mode := range []string{"flood-lines", "flood-bytes"} {
		for _, inner := range []Inner{Events, Submit} {
			t.Run(mode+" "+string(inner), func(t *testing.T) {
				setupFake(t, mode)
				start := time.Now()
				_, err := Runner{Bound: 50 * time.Second}.run(context.Background(), inner, "QQ")
				wantError(t, err, model.ErrorInternal, "cause", "keys_output")
				if took := time.Since(start); took > 15*time.Second {
					t.Fatalf("took %v: not killed at the bound", took)
				}
			})
		}
	}
}

func TestExchangeLineCount(t *testing.T) {
	for name, tc := range map[string]struct {
		stdout string
		ok     bool
	}{
		"zero lines":       {"", false},
		"empty line":       {"\n", false},
		"two lines":        {"QQ\nQQ\n", false},
		"blank second":     {"QQ\n\n", false},
		"no final newline": {"QQ", true},
		"CRLF":             {"QQ\r\n", false},
		"padding":          {"QQ==\n", false},
		"standard base64":  {"a+b/\n", false},
		"text":             {"ok: QQ\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			setupFake(t, "script").answer(tc.stdout, "", 0)
			got, err := quick.Exchange(context.Background(), Reply, "QQ")
			if tc.ok {
				if err != nil || got != "QQ" {
					t.Fatalf("%q %v", got, err)
				}
				return
			}
			wantError(t, err, model.ErrorInternal, "cause", "keys_output")
		})
	}
	t.Run("pull with a bad line", func(t *testing.T) {
		setupFake(t, "script").answer("QQ\nnot base64!\n", "", 0)
		_, err := quick.Pull(context.Background(), Events, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
	t.Run("pull with an empty line", func(t *testing.T) {
		setupFake(t, "script").answer("QQ\n\nQQ\n", "", 0)
		_, err := quick.Pull(context.Background(), Events, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
}

func TestRefusal(t *testing.T) {
	line := func(inner, code string) string { return "lugarn-keys phone " + inner + ": 400 " + code + "\n" }
	t.Run("exact line", func(t *testing.T) {
		setupFake(t, "script").answer("", line("submit", "stale_counter"), 1)
		_, err := quick.Exchange(context.Background(), Submit, "QQ")
		e := wantError(t, err, model.ErrorKeysRefused, "keys_code", "stale_counter")
		if e.Message != msgRefused || len(e.Details) != 1 {
			t.Fatalf("%#v", e)
		}
	})
	t.Run("32-character code", func(t *testing.T) {
		code := "a" + strings.Repeat("b_9", 10) + "z"
		setupFake(t, "script").answer("", line("events", code), 1)
		_, err := quick.Pull(context.Background(), Events, "QQ")
		wantError(t, err, model.ErrorKeysRefused, "keys_code", code)
	})
	t.Run("one-letter code", func(t *testing.T) {
		setupFake(t, "script").answer("", line("audit", "x"), 1)
		_, err := quick.Pull(context.Background(), Audit, "QQ")
		wantError(t, err, model.ErrorKeysRefused, "keys_code", "x")
	})
	// Every one of these is exit 1 with stderr that isn't exactly the line.
	hostile := map[string]string{
		"multi-line":            line("submit", "stale_counter") + canary + "\n",
		"line after junk":       canary + "\n" + line("submit", "stale_counter"),
		"capital in code":       line("submit", "Stale_counter"),
		"33-character code":     line("submit", "a"+strings.Repeat("b", 32)),
		"leading digit":         line("submit", "9lives"),
		"hyphen in code":        line("submit", "stale-counter"),
		"fake second 400":       "lugarn-keys phone submit: 500 " + canary + "\n" + line("submit", "stale_counter"),
		"two 400 lines":         line("submit", "stale_counter") + line("submit", "expired"),
		"wrong inner":           line("events", "stale_counter"),
		"no newline":            strings.TrimSuffix(line("submit", "stale_counter"), "\n"),
		"CRLF":                  strings.TrimSuffix(line("submit", "stale_counter"), "\n") + "\r\n",
		"trailing space":        strings.TrimSuffix(line("submit", "stale_counter"), "\n") + " \n",
		"413":                   "lugarn-keys phone submit: 413 too large\n",
		"500":                   "lugarn-keys phone submit: 500 internal\n",
		"unreadable body":       line("submit", "unreadable body"),
		"daemon down text":      "lugarn-keys phone: the daemon isn't answering: " + canary + "\n",
		"empty":                 "",
		"code then canary":      line("submit", "stale_counter"+canary),
		"4 KiB flood":           strings.Repeat(canary, 4096/len(canary)+1) + "\n",
		"line beyond 4 KiB":     strings.Repeat("x", MaxStderr) + line("submit", "stale_counter"),
		"exact line plus flood": line("submit", "stale_counter") + strings.Repeat(canary, 400),
	}
	for name, stderr := range hostile {
		t.Run(name, func(t *testing.T) {
			setupFake(t, "script").answer("", stderr, 1)
			_, err := quick.Exchange(context.Background(), Submit, "QQ")
			wantError(t, err, model.ErrorInternal, "cause", "keys_output")
		})
	}
	t.Run("refusal without reading stdin", func(t *testing.T) {
		setupFake(t, "no-read").answer("", line("submit", "malformed"), 1)
		_, err := quick.Exchange(context.Background(), Submit, strings.Repeat("A", MaxWire))
		wantError(t, err, model.ErrorKeysRefused, "keys_code", "malformed")
	})
}

// Exit 1's stdout, written before or after the verb exits, is never an answer.
func TestStdoutWithExit1(t *testing.T) {
	refusal := "lugarn-keys phone submit: 400 stale_counter\n"
	t.Run("before exit, refused", func(t *testing.T) {
		setupFake(t, "script").answer("QQ\n", refusal, 1)
		_, err := quick.Exchange(context.Background(), Submit, "QQ")
		wantError(t, err, model.ErrorKeysRefused, "keys_code", "stale_counter")
	})
	t.Run("before exit, other stderr", func(t *testing.T) {
		setupFake(t, "script").answer("QQ\n", canary, 1)
		_, err := quick.Exchange(context.Background(), Submit, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
	t.Run("after exit, refused", func(t *testing.T) {
		setupFake(t, "exit-then-write").answer("", refusal, 1)
		_, err := quick.Exchange(context.Background(), Submit, "QQ")
		wantError(t, err, model.ErrorKeysRefused, "keys_code", "stale_counter")
	})
	t.Run("after exit, pull", func(t *testing.T) {
		setupFake(t, "exit-then-write").answer("", "lugarn-keys phone events: 400 expired\n", 1)
		_, err := quick.Pull(context.Background(), Events, "QQ")
		wantError(t, err, model.ErrorKeysRefused, "keys_code", "expired")
	})
}

func TestExitStatuses(t *testing.T) {
	for _, tc := range []struct {
		exit      int
		code      model.ErrorCode
		key, want string
	}{
		{64, model.ErrorInternal, "cause", "keys_usage"},
		{69, model.ErrorKeysUnavailable, "reason", "daemon_down"},
		{2, model.ErrorInternal, "cause", "keys_output"},
		{70, model.ErrorInternal, "cause", "keys_output"},
		{255, model.ErrorInternal, "cause", "keys_output"},
	} {
		t.Run(strconv.Itoa(tc.exit), func(t *testing.T) {
			setupFake(t, "script").answer("QQ\n", canary+"\n", tc.exit)
			_, err := quick.Exchange(context.Background(), Hello, "QQ")
			wantError(t, err, tc.code, tc.key, tc.want)
			_, err = quick.Pull(context.Background(), Audit, "QQ")
			wantError(t, err, tc.code, tc.key, tc.want)
		})
	}
	t.Run("not installed", func(t *testing.T) {
		setupFake(t, "script")
		t.Setenv("PATH", t.TempDir())
		_, err := quick.Exchange(context.Background(), Hello, "QQ")
		e := wantError(t, err, model.ErrorKeysUnavailable, "reason", "not_installed")
		if e.Message != msgUnavailable {
			t.Fatal(e.Message)
		}
	})
	t.Run("not installed, empty PATH", func(t *testing.T) {
		setupFake(t, "script")
		t.Setenv("PATH", "")
		_, err := quick.Pull(context.Background(), Events, "QQ")
		wantError(t, err, model.ErrorKeysUnavailable, "reason", "not_installed")
	})
	t.Run("relative PATH entry", func(t *testing.T) {
		v := setupFake(t, "script").answer("QQ\n", "", 0)
		rel, err := filepath.Rel(v.work, fakeDir)
		if err != nil {
			t.Skip(err)
		}
		t.Chdir(v.work)
		t.Setenv("PATH", rel)
		_, err = quick.Exchange(context.Background(), Hello, "QQ")
		wantError(t, err, model.ErrorKeysUnavailable, "reason", "not_installed")
		if v.ran() {
			t.Fatal("ran a binary found through a relative PATH entry")
		}
	})
	t.Run("signal", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no signals on Windows")
		}
		setupFake(t, "signal")
		_, err := quick.Exchange(context.Background(), Submit, "QQ")
		wantError(t, err, model.ErrorInternal, "cause", "keys_output")
	})
}

func TestTimeout(t *testing.T) {
	for _, mode := range []string{"hang", "hang-child"} {
		t.Run(mode, func(t *testing.T) {
			v := setupFake(t, mode)
			start := time.Now()
			_, err := Runner{Bound: 500 * time.Millisecond}.Pull(context.Background(), Events, "QQ")
			wantError(t, err, model.ErrorTimeout, "", "")
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("took %v", took)
			}
			if mode != "hang-child" || runtime.GOOS == "windows" {
				return
			}
			b, err := os.ReadFile(filepath.Join(v.work, "child.pid"))
			if err != nil {
				t.Fatal(err)
			}
			pid, _ := strconv.Atoi(string(b))
			deadline := time.Now().Add(5 * time.Second)
			for alive(pid) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if alive(pid) {
				t.Fatalf("the verb's child %d outlived the timeout", pid)
			}
		})
	}
	t.Run("default bounds", func(t *testing.T) {
		for inner, want := range map[Inner]time.Duration{Hello: 100 * time.Second, Reply: 100 * time.Second, Submit: 100 * time.Second, Events: 100 * time.Second, Audit: 100 * time.Second} {
			if inner.Bound() != want {
				t.Errorf("%s bound %v want %v", inner, inner.Bound(), want)
			}
		}
	})
	t.Run("cancelled by the caller", func(t *testing.T) {
		setupFake(t, "hang")
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := quick.Exchange(ctx, Hello, "QQ")
		// The broker itself is going away: no verb outcome to report.
		if err == nil || model.AsError(err).Code != model.ErrorInternal {
			t.Fatalf("%v", err)
		}
	})
}

func TestInnerFor(t *testing.T) {
	for op, want := range map[string]Inner{"keys-hello": Hello, "keys-reply": Reply, "keys-submit": Submit, "keys-events": Events, "keys-audit": Audit} {
		if got, ok := InnerFor(op); !ok || got != want {
			t.Errorf("%s: %q %v", op, got, ok)
		}
	}
	for _, op := range []string{"hello", "keys-", "keys-id", "keys-Hello", "events"} {
		if _, ok := InnerFor(op); ok {
			t.Errorf("%s accepted", op)
		}
	}
	if _, err := quick.Exchange(context.Background(), Events, "QQ"); err == nil {
		t.Error("Exchange ran a pull op")
	}
	if _, err := quick.Pull(context.Background(), Submit, "QQ"); err == nil {
		t.Error("Pull ran an exchange op")
	}
}

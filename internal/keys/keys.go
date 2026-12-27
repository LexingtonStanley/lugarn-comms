// Package keys relays the phone's Lugarn Keys objects to `lugarn-keys phone
// <inner>` and back (docs/protocol.md, "keys-hello, keys-reply, keys-submit,
// keys-events, keys-audit"), and runs `lugarn-keys phone wait` for keys-wait.
//
// The transport is untrusted: the signed bytes are the authority, checked on
// the phone and by the daemon. So the relay never decodes, verifies or logs
// what passes through it. It checks only base64url syntax and the verb's own
// bounds, and maps the verb's exit status to fixed errors. Nothing the verb
// writes to stderr reaches a message: at most a refusal code, after an exact
// match.
package keys

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
)

// Binary is the verb's executable name, looked up on the person's PATH.
const Binary = "lugarn-keys"

const (
	// MaxWire is the unpadded base64url length of Keys' 262,144-byte object cap
	// (WIRE §1.3), the largest object the phone sends.
	MaxWire = 349526
	// MaxItems and MaxAnswer are the verb's own bounds on one answer.
	MaxItems  = 256
	MaxAnswer = 8 << 20
	// MaxStderr is how much of the verb's stderr is read; the rest is discarded.
	MaxStderr = 4096
)

// RunBound is every inner op's run-time bound. It sits above the verb's own
// 90 s control-client timeout (lugarn-keys c22ac62: a submit applying a kill
// with a snapshot holds the phone mutex for up to 75 s, and other phone ops
// queue behind it), so the verb's answer or its exit 69 always arrives first
// and this bound only catches a wedged verb. Killing a verb that's merely slow
// would lose the phone's answer to a change the daemon still applies.
const RunBound = 100 * time.Second

// Exit statuses of `lugarn-keys phone` (sysexits.h).
const (
	exitRefused     = 1
	exitUsage       = 64
	exitUnavailable = 69
)

// Fixed messages, one per outcome. None ever includes the verb's output.
const (
	msgBadWire     = "wire must be 1 to 349526 unpadded base64url characters"
	msgRefused     = "Lugarn Keys refused the request"
	msgUnavailable = "Lugarn Keys isn't available on this computer"
	msgOutput      = "lugarn-keys gave an answer comms can't pass on"
	msgUsage       = "lugarn-keys didn't accept how comms ran it"
	msgTimeout     = "lugarn-keys didn't answer in time"
)

var refusalCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Inner is the `lugarn-keys phone` verb an app op runs.
type Inner string

const (
	Hello  Inner = "hello"
	Reply  Inner = "reply"
	Submit Inner = "submit"
	Events Inner = "events"
	Audit  Inner = "audit"
)

// InnerFor maps a keys-* app op to its verb.
func InnerFor(op string) (Inner, bool) {
	inner, ok := strings.CutPrefix(op, "keys-")
	if !ok {
		return "", false
	}
	switch v := Inner(inner); v {
	case Hello, Reply, Submit, Events, Audit:
		return v, true
	}
	return "", false
}

// Pull reports whether the verb answers a list (events, audit) rather than one object.
func (i Inner) Pull() bool { return i == Events || i == Audit }

// Bound is the verb's run-time bound, the same for every inner op.
func (i Inner) Bound() time.Duration { return RunBound }

func (i Inner) maxItems() int {
	if i.Pull() {
		return MaxItems
	}
	return 1
}

// Runner runs the verb. Its zero value is the production runner.
type Runner struct {
	// LookPath finds the verb; nil searches PATH like harness resolution does.
	LookPath func(name string) (string, error)
	// Bound replaces every op's run-time bound when positive, and wait's
	// bound before ready. Tests only.
	Bound time.Duration
	// Idle replaces wait's IdleBound when positive. Tests only.
	Idle time.Duration
}

// Exchange runs hello, reply or submit and returns the verb's single answer.
func (r Runner) Exchange(ctx context.Context, inner Inner, wire string) (string, error) {
	if inner.Pull() {
		return "", model.NewError(model.ErrorInternal, "not an exchange op")
	}
	items, err := r.run(ctx, inner, wire)
	if err != nil {
		return "", err
	}
	return items[0], nil
}

// Pull runs events or audit and returns the verb's answers in order; none is valid.
func (r Runner) Pull(ctx context.Context, inner Inner, wire string) ([]string, error) {
	if !inner.Pull() {
		return nil, model.NewError(model.ErrorInternal, "not a pull op")
	}
	return r.run(ctx, inner, wire)
}

// ValidWire reports whether s is a request wire: 1 to MaxWire base64url characters.
func ValidWire(s string) bool { return len(s) <= MaxWire && base64url(s) }

func base64url(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (r Runner) run(ctx context.Context, inner Inner, wire string) ([]string, error) {
	if !ValidWire(wire) {
		return nil, model.NewError(model.ErrorInvalidRequest, msgBadWire).WithDetail("at", "/wire")
	}
	return r.exec(ctx, inner, wire)
}

// exec runs the verb with wire on stdin, unchecked. run checks wire first;
// tests call exec directly to show stdin is passed literally.
func (r Runner) exec(ctx context.Context, inner Inner, stdin string) ([]string, error) {
	path, err := r.find()
	if err != nil {
		return nil, unavailable("not_installed")
	}
	if err = ctx.Err(); err != nil {
		return nil, model.AsError(err)
	}
	bound := inner.Bound()
	if r.Bound > 0 {
		bound = r.Bound
	}
	timed, cancelTimer := context.WithTimeout(ctx, bound)
	defer cancelTimer()
	// A separate cancel kills the verb as soon as its answer passes a bound.
	runCtx, kill := context.WithCancel(timed)
	defer kill()

	cmd := exec.CommandContext(runCtx, path, "phone", string(inner))
	// argv is exactly [lugarn-keys, phone, <inner>]; Path is the resolved file,
	// executed directly, never through a shell. The environment is the broker's
	// own, which carries the person's merged PATH.
	cmd.Args = []string{Binary, "phone", string(inner)}
	cmd.Stdin = strings.NewReader(stdin)
	stdout := &answer{max: inner.maxItems(), over: kill}
	stderr := &head{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Bound the pipe drain if a descendant keeps an inherited handle open.
	cmd.WaitDelay = time.Second
	setup(cmd)
	// Note when comms kills the verb (a bound passed, or the broker is
	// stopping), so its death isn't read as the verb's own exit status.
	var killed atomic.Bool
	cancel := cmd.Cancel
	cmd.Cancel = func() error { killed.Store(true); return cancel() }
	err = cmd.Run()
	// Kill whatever the verb left behind in its process group.
	finish(cmd)

	if killed.Load() {
		switch {
		case stdout.overflow:
			return nil, output()
		case ctx.Err() != nil:
			return nil, model.AsError(ctx.Err())
		case errors.Is(timed.Err(), context.DeadlineExceeded):
			return nil, model.NewError(model.ErrorTimeout, msgTimeout).WithDetail("seconds", int64((bound+time.Second-1)/time.Second))
		}
		return nil, output()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) && cmd.ProcessState == nil {
		// Found but not runnable (a broken file, another architecture).
		return nil, unavailable("not_installed")
	}
	state := cmd.ProcessState
	if state == nil || !state.Exited() {
		return nil, output() // killed by a signal
	}
	// The verb's own exit status decides. stdout matters only after exit 0:
	// with any other status, whatever reached stdout (even past a bound, from a
	// descendant writing after the verb exited) is discarded.
	switch state.ExitCode() {
	case 0:
		if err != nil || stdout.overflow {
			// A descendant held stdout open past the wait delay.
			return nil, output()
		}
		return stdout.items(inner.maxItems())
	case exitRefused:
		if code, ok := refusal(inner, stderr); ok {
			return nil, model.NewError(model.ErrorKeysRefused, msgRefused).WithDetail("keys_code", code)
		}
		return nil, output()
	case exitUsage:
		return nil, model.NewError(model.ErrorInternal, msgUsage).WithDetail("cause", "keys_usage")
	case exitUnavailable:
		return nil, unavailable("daemon_down")
	}
	return nil, output()
}

func (r Runner) find() (string, error) {
	if r.LookPath != nil {
		return r.LookPath(Binary)
	}
	return lookPath(Binary)
}

// lookPath finds name on PATH as harness resolution does: exec.LookPath on
// POSIX, and only a native name.exe in an absolute PATH entry on Windows.
func lookPath(name string) (string, error) {
	if runtime.GOOS != "windows" {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		path := filepath.Join(dir, name+".exe")
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// refusal matches stderr against exactly `lugarn-keys phone <inner>: 400 <code>\n`.
func refusal(inner Inner, stderr *head) (string, bool) {
	if stderr.dropped {
		return "", false
	}
	s := string(stderr.data)
	rest, ok := strings.CutPrefix(s, "lugarn-keys phone "+string(inner)+": 400 ")
	if !ok {
		return "", false
	}
	code, ok := strings.CutSuffix(rest, "\n")
	if !ok || !refusalCode.MatchString(code) {
		return "", false
	}
	return code, true
}

func unavailable(reason string) *model.Error {
	return model.NewError(model.ErrorKeysUnavailable, msgUnavailable).WithDetail("reason", reason)
}

func output() *model.Error {
	return model.NewError(model.ErrorInternal, msgOutput).WithDetail("cause", "keys_output")
}

// answer collects stdout up to MaxAnswer bytes and max lines. Passing either
// bound marks it overflowed and kills the verb at once.
type answer struct {
	data     []byte
	newlines int
	max      int
	over     func()
	overflow bool
}

func (a *answer) Write(p []byte) (int, error) {
	if a.overflow {
		return 0, errOverflow
	}
	if len(a.data)+len(p) > MaxAnswer {
		return a.fail()
	}
	a.data = append(a.data, p...)
	a.newlines += bytes.Count(p, []byte{'\n'})
	// A line has started once any byte follows the previous newline.
	lines := a.newlines
	if len(a.data) > 0 && a.data[len(a.data)-1] != '\n' {
		lines++
	}
	if lines > a.max {
		return a.fail()
	}
	return len(p), nil
}

func (a *answer) fail() (int, error) {
	a.overflow = true
	a.data = nil
	a.over()
	return 0, errOverflow
}

var errOverflow = errors.New("answer exceeds the verb's bounds")

// items splits the answer into lines, dropping the last newline, and checks
// each is base64url. An exchange needs exactly one; a pull may have none.
func (a *answer) items(max int) ([]string, error) {
	text := strings.TrimSuffix(string(a.data), "\n")
	var lines []string
	if len(a.data) > 0 {
		lines = strings.Split(text, "\n")
	}
	if len(lines) > max || max == 1 && len(lines) != 1 {
		return nil, output()
	}
	for _, line := range lines {
		if !base64url(line) {
			return nil, output()
		}
	}
	if lines == nil {
		lines = []string{}
	}
	return lines, nil
}

// head keeps the first MaxStderr bytes and discards the rest, noting that it did.
type head struct {
	data    []byte
	dropped bool
}

func (h *head) Write(p []byte) (int, error) {
	n := len(p)
	if left := MaxStderr - len(h.data); left > 0 {
		if len(p) > left {
			p = p[:left]
			h.dropped = true
		}
		h.data = append(h.data, p...)
	} else if n > 0 {
		h.dropped = true
	}
	return n, nil
}

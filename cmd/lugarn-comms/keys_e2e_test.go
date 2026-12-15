package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/store"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// fakeKeysScript plays `lugarn-keys phone <inner>`. It records its argv and
// stdin, then answers by what the phone sent: REFUSE is refused, DOWN finds
// no daemon, anything else gets an answer.
const fakeKeysScript = `#!/bin/sh
dir="$LUGARN_KEYS_E2E_DIR"
printf '%s\n' "$0" "$@" > "$dir/argv.$2"
cat > "$dir/stdin.$2"
in=$(cat "$dir/stdin.$2")
case "$in" in
UkVGVVNF) printf 'lugarn-keys phone %s: 400 stale_counter\n' "$2" >&2; exit 1 ;;
RE9XTg) echo "lugarn-keys phone: the daemon isn't answering" >&2; exit 69 ;;
esac
case "$2" in
events) printf 'b25l\ndHdv\nthree_-\n' ;;
audit) ;;
*) printf 'QU5TV0VS\n' ;;
esac
`

// The keys-* ops through the built binary: the broker finds lugarn-keys on
// the merged PATH, relays exactly, maps exit statuses to exit codes, and
// leaves last_app_contact_at alone.
func TestBinaryKeysOps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	keysDir, work := t.TempDir(), t.TempDir()
	f := &e2e{home: t.TempDir(), search: probeSearch, ctx: ctx}
	t.Setenv("LUGARN_KEYS_E2E_DIR", work)
	request := func(op, w string) []byte {
		b, e := json.Marshal(map[string]any{"protocol": 1, "op": op, "request_id": "e2e", "wire": w})
		emust(t, e)
		return b
	}
	keys := func(t *testing.T, op, w string, exit int) wire.Response {
		t.Helper()
		return decode[wire.Response](t, checked(t, process(f.cmd("app", op), request(op, w)), exit))
	}

	hello := f.app(t, "hello", map[string]any{"protocols": []int{1}, "app": map[string]any{"version": "e2e"}}).Result.(*wire.HelloResult)
	if !slices.Contains(hello.Capabilities, "keys") {
		t.Fatalf("no keys capability: %q", hello.Capabilities)
	}
	contents, e := os.ReadFile(filepath.Join("..", "..", "schema", "examples", "team-spec", "writer-reviewer.json"))
	emust(t, e)
	spec := decode[model.TeamSpec](t, contents)
	for i := range spec.Members {
		spec.Members[i].Folder = t.TempDir()
	}
	f.app(t, "apply-team", map[string]any{"spec": spec, "if_revision": 0})
	contact := func() string {
		db, e := store.Open(ctx, filepath.Join(f.home, "comms.db"))
		emust(t, e)
		defer db.Close()
		var at string
		emust(t, db.Read(ctx, func(tx *store.Tx) error {
			team, e := tx.GetTeam(spec.ID)
			if e == nil && team.LastAppContactAt != nil {
				at = team.LastAppContactAt.Format(time.RFC3339Nano)
			}
			return e
		}))
		return at
	}
	before := contact()
	if before == "" {
		t.Fatal("apply-team didn't record app contact")
	}

	t.Run("not installed", func(t *testing.T) {
		r := keys(t, "keys-submit", "UkVR", 51)
		if r.Error.Code != model.ErrorKeysUnavailable || r.Error.Details["reason"] != "not_installed" || *r.RequestID != "e2e" {
			t.Fatalf("%+v", r.Error)
		}
	})

	// lugarn-comms itself, named lugarn-keys, refuses `phone` with exit 64. This
	// runs on every OS, Windows included, where the shell fake can't.
	t.Run("usage", func(t *testing.T) {
		dir := t.TempDir()
		name := "lugarn-keys"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		data, e := os.ReadFile(binaryPath)
		emust(t, e)
		emust(t, os.WriteFile(filepath.Join(dir, name), data, 0o700))
		f.search = dir + string(os.PathListSeparator) + probeSearch
		defer func() { f.search = probeSearch }()
		for _, op := range []string{"keys-hello", "keys-events"} {
			r := keys(t, op, "UkVR", 1)
			if r.Error.Code != model.ErrorInternal || r.Error.Details["cause"] != "keys_usage" {
				t.Fatalf("%+v", r.Error)
			}
		}
	})

	if runtime.GOOS == "windows" {
		t.Log("the shell fake needs POSIX; internal/keys covers Windows with a native fake")
		return
	}
	emust(t, os.WriteFile(filepath.Join(keysDir, "lugarn-keys"), []byte(fakeKeysScript), 0o700))
	f.search = keysDir + string(os.PathListSeparator) + probeSearch

	t.Run("answers", func(t *testing.T) {
		for _, op := range []string{"keys-hello", "keys-reply", "keys-submit"} {
			r := keys(t, op, "UkVR-_", 0)
			if got := r.Result.(*wire.KeysWireResult); got.Wire != "QU5TV0VS" {
				t.Fatalf("%s: %+v", op, got)
			}
		}
		r := keys(t, "keys-events", "UkVR-_", 0)
		if got := r.Result.(*wire.KeysItemsResult); !slices.Equal(got.Items, []string{"b25l", "dHdv", "three_-"}) {
			t.Fatalf("%+v", got)
		}
		r = keys(t, "keys-audit", "UkVR-_", 0)
		if got := r.Result.(*wire.KeysItemsResult); got.Items == nil || len(got.Items) != 0 {
			t.Fatalf("%+v", got)
		}
		for _, inner := range []string{"hello", "reply", "submit", "events", "audit"} {
			argv, e := os.ReadFile(filepath.Join(work, "argv."+inner))
			emust(t, e)
			lines := strings.Split(strings.TrimSuffix(string(argv), "\n"), "\n")
			if len(lines) != 3 || filepath.Base(lines[0]) != "lugarn-keys" || lines[1] != "phone" || lines[2] != inner {
				t.Fatalf("argv %q", lines)
			}
			stdin, e := os.ReadFile(filepath.Join(work, "stdin."+inner))
			emust(t, e)
			if string(stdin) != "UkVR-_" {
				t.Fatalf("stdin %q", stdin)
			}
		}
	})
	t.Run("refused", func(t *testing.T) {
		r := keys(t, "keys-submit", "UkVGVVNF", 50)
		if r.Error.Code != model.ErrorKeysRefused || r.Error.Details["keys_code"] != "stale_counter" || len(r.Error.Details) != 1 {
			t.Fatalf("%+v", r.Error)
		}
	})
	t.Run("daemon down", func(t *testing.T) {
		r := keys(t, "keys-events", "RE9XTg", 51)
		if r.Error.Code != model.ErrorKeysUnavailable || r.Error.Details["reason"] != "daemon_down" {
			t.Fatalf("%+v", r.Error)
		}
		if strings.Contains(r.Error.Message, "answering") {
			t.Fatal("stderr reached the message")
		}
	})
	t.Run("invalid wire never runs the verb", func(t *testing.T) {
		emust(t, os.Remove(filepath.Join(work, "argv.submit")))
		keys(t, "keys-submit", strings.Repeat("A", 349527), 2)
		keys(t, "keys-submit", "UkVR;touch pwned", 2)
		if _, e := os.Stat(filepath.Join(work, "argv.submit")); !os.IsNotExist(e) {
			t.Fatal("the verb ran for an invalid wire")
		}
		keys(t, "keys-submit", strings.Repeat("A", 349526), 0)
		stdin, e := os.ReadFile(filepath.Join(work, "stdin.submit"))
		emust(t, e)
		if len(stdin) != 349526 {
			t.Fatalf("stdin was %d bytes", len(stdin))
		}
	})
	if after := contact(); after != before {
		t.Fatalf("keys ops moved last_app_contact_at from %s to %s", before, after)
	}
}

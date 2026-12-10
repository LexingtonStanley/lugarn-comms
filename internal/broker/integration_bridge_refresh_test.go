package broker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
)

// upgradeInstall replaces the installed file the way the app's Upgrade does
// on POSIX: write the new build beside it, then mv -f over it.
func upgradeInstall(t *testing.T, install string, content []byte) {
	t.Helper()
	next := install + ".download"
	must(t, os.WriteFile(next, content, 0700))
	must(t, os.Rename(next, install))
}

func bridgeEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, e := os.ReadDir(dir)
	must(t, e)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func TestBridgeRefreshFollowsAnUpgrade(t *testing.T) {
	for _, mode := range []string{"link", "copy"} {
		for _, aside := range []bool{false, true} {
			name := mode
			if aside {
				name += "/rename-aside"
			}
			t.Run(name, func(t *testing.T) {
				install := filepath.Join(t.TempDir(), "Lugarn Apps", "lugarn-comms")
				must(t, os.MkdirAll(filepath.Dir(install), 0700))
				must(t, os.WriteFile(install, []byte("broker v0.1.4"), 0700))
				dir := filepath.Join(t.TempDir(), "lugarn-runner-test")
				must(t, os.Mkdir(dir, 0700))
				target := filepath.Join(dir, bridgeBinaryName())
				if mode == "link" {
					if e := os.Link(install, target); e != nil {
						t.Skip(e)
					}
				} else {
					must(t, os.WriteFile(target, []byte("broker v0.1.4"), 0700))
				}
				before, e := os.Stat(target)
				must(t, e)
				replaced, e := refreshBridgeBinary(install, target, aside)
				must(t, e)
				after, e := os.Stat(target)
				must(t, e)
				if replaced || !os.SameFile(before, after) {
					t.Fatal("a current bridge was replaced")
				}
				// The running runner holds the old file open, as its image would be.
				// (Windows: a plain open handle, unlike an image, refuses renames.)
				var running *os.File
				if runtime.GOOS != "windows" {
					running, e = os.Open(target)
					must(t, e)
					defer running.Close()
				}
				// Same size, different bytes: a copy's size can't prove it current.
				upgradeInstall(t, install, []byte("broker v0.1.5"))
				replaced, e = refreshBridgeBinary(install, target, aside)
				must(t, e)
				raw, e := os.ReadFile(target)
				must(t, e)
				if !replaced || string(raw) != "broker v0.1.5" {
					t.Fatalf("bridge after upgrade = %q (replaced %v)", raw, replaced)
				}
				if mode == "link" {
					a, _ := os.Stat(install)
					b, _ := os.Stat(target)
					if !os.SameFile(a, b) {
						t.Fatal("a linkable bridge should be the installed file again")
					}
				}
				if running != nil {
					old := make([]byte, 64)
					n, _ := running.ReadAt(old, 0)
					if string(old[:n]) != "broker v0.1.4" {
						t.Fatalf("the running file changed under the runner: %q", old[:n])
					}
				}
				if got := bridgeEntries(t, dir); len(got) != 1 || got[0] != bridgeBinaryName() {
					t.Fatal("refresh left files behind", got)
				}
				if replaced, e = refreshBridgeBinary(install, target, aside); e != nil || replaced {
					t.Fatal("second refresh", replaced, e)
				}
			})
		}
	}
}

func TestBridgeRefreshKeepsBridgeWithoutAnInstall(t *testing.T) {
	install := filepath.Join(t.TempDir(), "lugarn-comms")
	dir := t.TempDir()
	target := filepath.Join(dir, bridgeBinaryName())
	must(t, os.WriteFile(target, []byte("broker v0.1.4"), 0700))
	// Windows' Upgrade renames the old file aside before moving the new one in.
	for _, aside := range []bool{false, true} {
		if replaced, e := refreshBridgeBinary(install, target, aside); e == nil || replaced {
			t.Fatal("a missing install must keep the bridge", replaced, e)
		}
		raw, e := os.ReadFile(target)
		must(t, e)
		if string(raw) != "broker v0.1.4" || len(bridgeEntries(t, dir)) != 1 {
			t.Fatal("bridge changed without an install", string(raw), bridgeEntries(t, dir))
		}
	}
	must(t, os.Mkdir(install, 0700))
	if _, e := refreshBridgeBinary(install, target, false); e == nil {
		t.Fatal("a directory is not an install")
	}
}

func TestBridgeRemovalCopesWithRefreshSpares(t *testing.T) {
	i, temp := bridgeFixture(t)
	dir := makeBridge(t, i, temp, 0)
	for _, name := range []string{"lugarn-comms.old-0123456789abcdef.exe", "lugarn-comms.new-fedcba9876543210"} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte("old image"), 0600))
	}
	must(t, removeBridge(dir))
	if _, e := os.Lstat(dir); !os.IsNotExist(e) {
		t.Fatal("bridge with spares survives", e)
	}
	dir = makeBridge(t, i, temp, 0)
	must(t, os.WriteFile(filepath.Join(dir, "lugarn-comms.old-0123456789abcdef.exe"), []byte("old image"), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("unexpected"), 0600))
	if e := removeBridge(dir); e != os.ErrInvalid {
		t.Fatal("unexpected entries must be refused", e)
	}
	if !i.ownsBridge(dir) {
		t.Fatal("refusal lost the owner marker")
	}
}

// bridgedRunner is a runner process whose executable is its bridge, as the
// launcher leaves it when the install path isn't plain.
func bridgedRunner(t *testing.T) (*Integration, string, string) {
	t.Helper()
	b, _ := setup(t)
	install := filepath.Join(t.TempDir(), "Lugarn Apps", "lugarn-comms")
	must(t, os.MkdirAll(filepath.Dir(install), 0700))
	must(t, os.WriteFile(install, []byte("broker v0.1.4"), 0700))
	dir, e := os.MkdirTemp(b.opts.StateDir, "lugarn-runner-")
	must(t, e)
	target := filepath.Join(dir, bridgeBinaryName())
	must(t, linkOrCopyBinary(install, target))
	i, e := NewIntegration(b, IntegrationOptions{Binary: target, HomeDir: t.TempDir()})
	must(t, e)
	must(t, i.markBridge(dir))
	i.windowsPanes = false
	must(t, i.savePlacement("t", runnerPlacement{BridgeDir: dir, Binary: target, Install: install}))
	return i, install, target
}

func TestRunnerRefreshesItsBridgeBeforeEveryLaunch(t *testing.T) {
	i, install, target := bridgedRunner(t)
	must(t, i.Runner("t", RunnerOptions{}).onAcquire(context.Background()))
	upgradeInstall(t, install, []byte("broker v0.1.5"))
	session := "00000000-0000-4000-8000-000000000001"
	id, e := i.b.opts.ID()
	must(t, e)
	l, e := i.adapter.launch(context.Background(), TurnLaunch{Harness: model.HarnessClaude, Profile: model.ProfileReadOnly, Workdir: t.TempDir(), StateDir: i.b.opts.StateDir, LaunchID: id, MemberID: "writer", Binary: "/bin/true", Session: &session, NewSession: true})
	must(t, e)
	if l.Binary != target {
		t.Fatal("members must keep the bridge's path", l.Binary)
	}
	raw, e := os.ReadFile(target)
	must(t, e)
	if string(raw) != "broker v0.1.5" {
		t.Fatalf("launch execs the old bridge: %q", raw)
	}
}

func TestRunnerAdoptsOnlyItsOwnBridge(t *testing.T) {
	i, install, target := bridgedRunner(t)
	// A runner started from the install path itself (by hand, say) must not
	// rewrite the bridge its placement names.
	i.opts.Binary = install
	must(t, i.Runner("t", RunnerOptions{}).onAcquire(context.Background()))
	upgradeInstall(t, install, []byte("broker v0.1.5"))
	i.refreshBridge()
	raw, e := os.ReadFile(target)
	must(t, e)
	if string(raw) != "broker v0.1.4" {
		t.Fatal("refreshed a bridge this process doesn't run from")
	}
	// A placement from an older broker has no Install: nothing to refresh from.
	i, install, target = bridgedRunner(t)
	p, e := i.placement("t")
	must(t, e)
	p.Install = ""
	must(t, i.savePlacement("t", p))
	must(t, i.Runner("t", RunnerOptions{}).onAcquire(context.Background()))
	upgradeInstall(t, install, []byte("broker v0.1.5"))
	i.refreshBridge()
	if raw, _ = os.ReadFile(target); string(raw) != "broker v0.1.4" {
		t.Fatal("refreshed without a recorded install")
	}
}

func TestBridgeRefreshIsSafeAcrossConcurrentLaunches(t *testing.T) {
	i, install, target := bridgedRunner(t)
	must(t, i.Runner("t", RunnerOptions{}).onAcquire(context.Background()))
	for _, version := range []string{"broker v0.1.5", "broker v0.1.6"} {
		upgradeInstall(t, install, []byte(version))
		var wg sync.WaitGroup
		for n := 0; n < 8; n++ {
			wg.Add(1)
			go func() { defer wg.Done(); i.refreshBridge() }()
		}
		wg.Wait()
		raw, e := os.ReadFile(target)
		must(t, e)
		if string(raw) != version {
			t.Fatalf("bridge = %q, want %q", raw, version)
		}
		if got := bridgeEntries(t, filepath.Dir(target)); runtime.GOOS != "windows" && len(got) != 2 {
			t.Fatal("concurrent refreshes left files", got)
		}
	}
}

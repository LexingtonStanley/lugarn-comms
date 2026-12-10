package broker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"

	"github.com/LexingtonStanley/lugarn-comms/internal/statedir"
)

// An upgrade replaces the installed broker in place: mv -f on POSIX, and on
// Windows the running file is renamed aside and the new one moved in. Nothing
// is restarted. A runner on a plain install path execs that path, so what it
// starts after an upgrade (members' MCP servers, pane bootstraps) is the new
// binary. A bridged runner execs its bridge, which still holds the old file,
// and an old MCP server refuses the store the new binary has migrated. So
// before a bridged runner execs anything from its bridge, it makes the bridge
// the installed file again, at the same path (decision 97).

// Refresh leaves these names in a bridge directory: staging copies on every
// OS (normally renamed into place at once) and, on Windows, the running file
// renamed aside. removeBridge removes them with the bridge.
var bridgeSpare = regexp.MustCompile(`^lugarn-comms\.(?:new|old)-[0-9a-f]{16}(?:\.exe)?$`)

func bridgeBinaryName() string {
	if runtime.GOOS == "windows" {
		return "lugarn-comms.exe"
	}
	return "lugarn-comms"
}

// bridgeRefresh is the runner's own bridge, adopted from its placement. It
// serializes refreshes: members launch concurrently.
type bridgeRefresh struct {
	mu      sync.Mutex
	dir     string
	install string
}

// adoptBridge records the bridge the launching broker made for this runner,
// and the installed executable it stands in for. It applies only when this
// process really runs from that bridge directory.
func (i *Integration) adoptBridge(p runnerPlacement) {
	if p.BridgeDir == "" || p.Install == "" || !filepath.IsAbs(p.Install) || !filepath.IsAbs(p.BridgeDir) {
		return
	}
	own, e := os.Stat(filepath.Dir(i.opts.Binary))
	if e != nil {
		return
	}
	dir, e := os.Stat(p.BridgeDir)
	if e != nil || !os.SameFile(own, dir) {
		return
	}
	i.bridge.mu.Lock()
	i.bridge.dir, i.bridge.install = p.BridgeDir, p.Install
	i.bridge.mu.Unlock()
}

// refreshBridge runs before every member launch and headless turn. A missing
// or unreadable install keeps the old bridge: the launch goes ahead as before.
func (i *Integration) refreshBridge() {
	i.bridge.mu.Lock()
	defer i.bridge.mu.Unlock()
	if i.bridge.dir == "" {
		return
	}
	replaced, e := refreshBridgeBinary(i.bridge.install, filepath.Join(i.bridge.dir, bridgeBinaryName()), runtime.GOOS == "windows")
	if e != nil {
		log.Print("runner bridge kept: the installed broker could not be linked or copied into it")
	} else if replaced {
		log.Print("runner bridge now holds the installed broker (it was replaced, as by an upgrade)")
	}
}

// refreshBridgeBinary makes target the same file as install, or an identical
// copy, keeping target's path. aside is Windows' rule: a running image can be
// renamed but not replaced, so the old file moves aside first.
func refreshBridgeBinary(install, target string, aside bool) (bool, error) {
	source, e := os.Stat(install)
	if e != nil {
		return false, e
	}
	if !source.Mode().IsRegular() {
		return false, os.ErrInvalid
	}
	if current, e := os.Stat(target); e == nil {
		same, e := sameBinary(install, target, source, current)
		if e != nil {
			return false, e
		}
		if same {
			return false, nil
		}
	} else if !os.IsNotExist(e) {
		return false, e
	}
	dir := filepath.Dir(target)
	staged, e := spareName(dir, "new")
	if e != nil {
		return false, e
	}
	if e = linkOrCopyBinary(install, staged); e != nil {
		_ = os.Remove(staged)
		return false, e
	}
	if aside {
		old, e := spareName(dir, "old")
		if e != nil {
			_ = os.Remove(staged)
			return false, e
		}
		if e = os.Rename(target, old); e != nil && !os.IsNotExist(e) {
			_ = os.Remove(staged)
			return false, e
		}
		if e = os.Rename(staged, target); e != nil {
			_ = os.Rename(old, target)
			_ = os.Remove(staged)
			return false, e
		}
	} else if e = os.Rename(staged, target); e != nil {
		_ = os.Remove(staged)
		return false, e
	}
	removeSpares(dir) // Windows images still running stay for a later pass.
	return true, nil
}

// sameBinary is true for the same file (a hard link that survived) or a copy
// with identical bytes. A copy's size and mtime alone can't prove it current.
func sameBinary(a, b string, ai, bi os.FileInfo) (bool, error) {
	if os.SameFile(ai, bi) {
		return true, nil
	}
	if !bi.Mode().IsRegular() || ai.Size() != bi.Size() {
		return false, nil
	}
	fa, e := os.Open(a)
	if e != nil {
		return false, e
	}
	defer fa.Close()
	fb, e := os.Open(b)
	if e != nil {
		return false, e
	}
	defer fb.Close()
	x, y := make([]byte, 1<<16), make([]byte, 1<<16)
	for {
		n, ea := io.ReadFull(fa, x)
		m, eb := io.ReadFull(fb, y)
		if n != m || !bytes.Equal(x[:n], y[:m]) {
			return false, nil
		}
		done := errors.Is(ea, io.EOF) || errors.Is(ea, io.ErrUnexpectedEOF)
		if done != (errors.Is(eb, io.EOF) || errors.Is(eb, io.ErrUnexpectedEOF)) {
			return false, nil
		}
		if done {
			return true, nil
		}
		if ea != nil {
			return false, ea
		}
		if eb != nil {
			return false, eb
		}
	}
}

// linkOrCopyBinary is the same rule runnerBridge uses: a hard link when the
// file system allows one, else a private copy (never configuration or
// credentials, only the broker executable).
func linkOrCopyBinary(source, target string) error {
	if os.Link(source, target) == nil {
		return nil
	}
	raw, e := os.ReadFile(source)
	if e != nil {
		return e
	}
	if e = statedir.WriteSecret(target, raw); e != nil {
		return e
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(target, 0700)
	}
	return nil
}

func spareName(dir, kind string) (string, error) {
	var b [8]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	name := "lugarn-comms." + kind + "-" + hex.EncodeToString(b[:])
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name), nil
}

// removeSpares removes what it can; a Windows image still running stays.
func removeSpares(dir string) {
	entries, e := os.ReadDir(dir)
	if e != nil {
		return
	}
	for _, entry := range entries {
		if bridgeSpare.MatchString(entry.Name()) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

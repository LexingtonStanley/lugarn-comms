//go:build !windows

package keys

import (
	"os"
	"syscall"
)

func killSelf() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }

// alive reports whether pid still exists (a zombie counts as gone once reaped).
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

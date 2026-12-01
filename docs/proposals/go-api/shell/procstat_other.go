//go:build !linux && !darwin

package shell

import (
	"syscall"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// detachedSupported is false: launch identity needs Linux /proc or macOS sysctl.
const detachedSupported = false

// procStat has no /proc or darwin sysctl to read.
func procStat(int) (ticks uint64, state byte, ok bool) { return 0, 0, false }

func groupAlive(int) bool { return false }

func killGroup(int, syscall.Signal) error { return nil }

func hostDetachMode() wf.DetachFact {
	return wf.DetachFact{Mode: wf.DetachNone, Systemd: "detached runner unsupported on this OS"}
}

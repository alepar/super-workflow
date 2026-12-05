//go:build darwin

package wf

import (
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// headlessGroupVerified: the supervisor lists a process group through
// sysctl kern.proc.pgrp.
var headlessGroupVerified = true // a var: a test seam

// darwinSZOMB is XNU's p_stat of a zombie (bsd/sys/proc.h).
const darwinSZOMB = 5

// procStart is not read on macOS.
func procStart(int) uint64 { return 0 }

// procLive reports whether pid runs; a reused pid is not told apart.
func procLive(pid int, _ uint64) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

// sandboxedOS reports the per-command sandbox this process runs inside on
// macOS, "" when none is detected. Pure-Go probe (no CGO): inspects the
// Seatbelt and App Sandbox environment markers set by macOS sandboxes.
func sandboxedOS() string {
	return darwinSandboxed(os.Getenv)
}

func darwinSandboxed(getenv func(string) string) string {
	if sb := strings.TrimSpace(getenv("CODEX_SANDBOX")); sb != "" {
		return sb
	}
	if net := strings.TrimSpace(getenv("CODEX_SANDBOX_NETWORK_DISABLED")); net != "" && net != "0" {
		return "seatbelt"
	}
	if strings.TrimSpace(getenv("APP_SANDBOX_CONTAINER_ID")) != "" {
		return "app-sandbox"
	}
	return ""
}

// listGroupOS reports, from the kernel's list of process group pgid, whether
// a process other than its leader belongs to it. A zombie is no member: it
// runs nothing. ok is false when the list could not be read: nothing was
// observed.
func listGroupOS(pgid int) (members, ok bool) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, false
	}
	for _, kp := range kps {
		if int(kp.Proc.P_pid) != pgid && kp.Proc.P_stat != darwinSZOMB {
			return true, true
		}
	}
	return false, true
}

//go:build darwin

package shell

import (
	"errors"
	"math"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// detachedSupported reports whether the detached runner can identify a launch:
// on macOS it uses sysctl kinfo_proc start times and states.
const detachedSupported = true

// XNU bsd/sys/proc.h process states (p_stat).
const (
	darwinSIDL   = 1
	darwinSRUN   = 2
	darwinSSLEEP = 3
	darwinSSTOP  = 4
	darwinSZOMB  = 5
)

// procStat reads the kernel's kinfo_proc for pid: a microsecond start-time
// token (from p_starttime) and the mapped process state ('Z' for SZOMB). ok
// is false when the process is gone or the sysctl fails.
func procStat(pid int) (ticks uint64, state byte, ok bool) {
	if pid <= 0 {
		return 0, 0, false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, 0, false
	}
	ticks, ok = darwinStartTicks(kp.Proc.P_starttime.Sec, kp.Proc.P_starttime.Usec)
	if !ok {
		return 0, 0, false
	}
	return ticks, darwinState(kp.Proc.P_stat), true
}

func darwinStartTicks(sec int64, usec int32) (uint64, bool) {
	const maxSec = math.MaxUint64 / 1_000_000
	if sec < 0 || usec < 0 || usec >= 1_000_000 || uint64(sec) > maxSec {
		return 0, false
	}
	t := uint64(sec)*1_000_000 + uint64(usec)
	if t == 0 {
		// 0 means "no start ticks" (legacy record) in owned.
		return 1, true
	}
	return t, true
}

func darwinState(s int8) byte {
	switch s {
	case darwinSZOMB:
		return 'Z'
	case darwinSRUN:
		return 'R'
	case darwinSSLEEP:
		return 'S'
	case darwinSSTOP:
		return 'T'
	case darwinSIDL:
		return 'I'
	default:
		return '?'
	}
}

// groupAlive reports whether process group pgid has at least one live member.
// On XNU, kill(-pgid, 0) returns EPERM when a group exists but holds only
// unreaped zombies; kern.proc.pgrp disambiguates that from a live foreign group.
func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	if err == nil {
		return true
	}
	if !errors.Is(err, syscall.EPERM) {
		return false
	}
	kps, kerr := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if kerr != nil {
		return true
	}
	for _, kp := range kps {
		if kp.Proc.P_stat != darwinSZOMB {
			return true
		}
	}
	return false
}

// killGroup signals every process in pgid, ignoring ESRCH and XNU's EPERM when
// the group holds only unreaped zombies.
func killGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if errors.Is(err, syscall.EPERM) && !groupAlive(pgid) {
		return nil
	}
	return err
}

func hostDetachMode() wf.DetachFact {
	return wf.DetachFact{Mode: wf.DetachProcess, Systemd: wf.DetachNative}
}

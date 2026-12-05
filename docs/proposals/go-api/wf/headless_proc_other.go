//go:build !linux && !darwin

package wf

import "syscall"

// headlessGroupVerified is false: this OS gives the supervisor no way to
// list a process group, so it cannot say when a child's tool processes are
// gone. The single-shot spawn, whose recovery waits for that, is refused.
var headlessGroupVerified = false // a var: a test seam

// procStart is unknown here.
func procStart(int) uint64 { return 0 }

// procLive reports whether pid runs; a reused pid cannot be told here.
func procLive(pid int, _ uint64) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

// sandboxedOS is not probed on this OS.
func sandboxedOS() string { return "" }

// listGroupOS observes nothing here: a group that exists cannot be listed.
func listGroupOS(int) (members, ok bool) { return false, false }

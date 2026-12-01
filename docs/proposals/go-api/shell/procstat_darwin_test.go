//go:build darwin

package shell

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// ppidOf is the parent pid of pid from sysctl kinfo_proc.
func ppidOf(t *testing.T, pid int) int {
	t.Helper()
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		t.Fatal(err)
	}
	return int(kp.Eproc.Ppid)
}

func checkNoTransientUnit(*testing.T, int) {}

func TestProcStatDarwin(t *testing.T) {
	ticks, state, ok := procStat(os.Getpid())
	if !ok || ticks == 0 || state == 'Z' {
		t.Fatalf("procStat(self) = (%d, %q, %v), want live process with non-zero start ticks", ticks, state, ok)
	}
	for _, bad := range []int{0, -1} {
		if _, _, ok := procStat(bad); ok {
			t.Errorf("procStat(%d) = ok, want false", bad)
		}
	}
}

func TestDarwinStartTicksAndState(t *testing.T) {
	if got, ok := darwinStartTicks(1700000000, 123456); !ok || got != 1700000000123456 {
		t.Errorf("darwinStartTicks(1700000000, 123456) = (%d, %v)", got, ok)
	}
	if got, ok := darwinStartTicks(0, 0); !ok || got != 1 {
		t.Errorf("darwinStartTicks(0, 0) = (%d, %v), want (1, true)", got, ok)
	}
	for _, tc := range []struct {
		sec  int64
		usec int32
	}{
		{-1, 0},
		{1, -1},
		{1, 1_000_000},
		{1 << 50, 0},
	} {
		if _, ok := darwinStartTicks(tc.sec, tc.usec); ok {
			t.Errorf("darwinStartTicks(%d, %d) = ok, want false", tc.sec, tc.usec)
		}
	}
	for _, tc := range []struct {
		in   int8
		want byte
	}{
		{darwinSZOMB, 'Z'},
		{darwinSRUN, 'R'},
		{darwinSSLEEP, 'S'},
		{darwinSSTOP, 'T'},
		{darwinSIDL, 'I'},
		{99, '?'},
	} {
		if got := darwinState(tc.in); got != tc.want {
			t.Errorf("darwinState(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGroupAliveAndKillGroupDarwin(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	pgid := cmd.Process.Pid
	if !groupAlive(pgid) {
		t.Fatalf("groupAlive(%d) = false for live group", pgid)
	}
	if err := killGroup(pgid, syscall.SIGKILL); err != nil {
		t.Fatalf("killGroup(SIGKILL) = %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for groupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if groupAlive(pgid) {
		t.Fatalf("groupAlive(%d) stayed true after SIGKILL", pgid)
	}
	// Signaling a zombie-only or dead group must not return EPERM.
	if err := killGroup(pgid, syscall.SIGKILL); err != nil {
		t.Fatalf("killGroup on exited group = %v, want nil", err)
	}
	_ = cmd.Wait()
	waited = true
}

func TestHostDetachModeDarwin(t *testing.T) {
	got := hostDetachMode()
	if got.Mode != wf.DetachProcess || got.Systemd != wf.DetachNative {
		t.Fatalf("hostDetachMode() = %+v, want Mode=%q Systemd=%q", got, wf.DetachProcess, wf.DetachNative)
	}
}

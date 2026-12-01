//go:build linux

package shell

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
)

// ppidOf is the parent pid of pid: field 4 of /proc/<pid>/stat.
func ppidOf(t *testing.T, pid int) int {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	var ppid int
	if _, err := fmt.Sscan(f[1], &ppid); err != nil {
		t.Fatalf("stat %q: %v", b, err)
	}
	return ppid
}

func checkNoTransientUnit(t *testing.T, pid int) {
	t.Helper()
	if cg := cgroupOf(t, pid); strings.Contains(cg, "/wf-") {
		t.Fatalf("double-fork runner is in a transient unit: %s", cg)
	}
}

//go:build !linux && !darwin

package shell

import "testing"

func ppidOf(t *testing.T, _ int) int {
	t.Helper()
	t.Skip("ppid lookup unsupported on this OS")
	return 0
}

func checkNoTransientUnit(*testing.T, int) {}

package bd_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/bd"
)

// The tests' own bd calls (tempTracker's bd init, a test's direct bd) run
// with metrics off, as the adapter's do: bd's metrics flush writes under
// HOME, which is a test TempDir, and a flush still writing as the test
// returns fails the TempDir cleanup (an earlier revision: "directory not empty").
func TestTrackerSetupWritesNoMetrics(t *testing.T) {
	dir := tempTracker(t)
	_, _ = bd.Runtime(bd.Config{}).Read(dir, bd.ListByLabel("x").Desc())
	events := filepath.Join(os.Getenv("HOME"), ".beads", "eventsData")
	if entries, err := os.ReadDir(events); err == nil && len(entries) > 0 {
		t.Fatalf("bd wrote %d metrics files under the test's HOME (%s)", len(entries), events)
	}
}

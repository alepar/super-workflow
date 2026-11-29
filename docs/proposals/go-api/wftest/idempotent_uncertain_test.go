package wftest_test

import (
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type (
	idemWork    struct{}
	idemDone    struct{}
	idemStopped struct{}
)

// TestCheckIdempotentCommand: a keyed idempotent command whose apply crashes
// the coordinator every time must still reach an outcome. Crash recovery
// re-runs the open intent once, then asks Check.
func TestCheckIdempotentCommand(t *testing.T) {
	for _, form := range []string{"unkeyed", "key", "key+idempotent"} {
		t.Run(form, func(t *testing.T) {
			rep := wftest.Check(func() *wftest.Sim {
				d := wf.New("idem-loop")
				w := wf.NewCommand[idemWork](d, "work")
				switch form {
				case "key":
					w = w.Key("work")
				case "key+idempotent":
					w = w.Key("work").Idempotent()
				}
				ok := wf.NewTerminal[idemDone](d, wf.Success)
				no := wf.NewTerminal[idemStopped](d, wf.Stopped)
				w.Retry(wf.Attempts[idemWork](2, w.To(no, "did not run").Ends("no work")))
				w.RouteExit(w.To(ok, "worked"), w.To(no, "failed").Ends("no work"))
				return wftest.New(d)
			}, wftest.CheckConfig{})
			for _, p := range rep.RealProblems {
				t.Error(p)
			}
		})
	}
}

//go:build badexample

// Negative example (lint): an agent state opts out of coordinator recovery via
// GraphRecovery() while routing its failure edges straight into a stop terminal.
//
// want: agent-recovery
package main

import "github.com/alepar/super-workflow/docs/proposals/go-api/wf"

type (
	Work struct{}
	Done struct{}
	Stop struct{}
)

func def() *wf.Def {
	d := wf.New("bad-agent-recovery")
	work := wf.NewAgent[Work, string](d)
	done := wf.NewTerminal[Done](d, wf.Success)
	stop := wf.NewTerminal[Stop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	// BAD: GraphRecovery() disables coordinator recovery, but failure edges end at stop.
	work.Spec(wf.PromptText("work"), wf.Retry[Work](wf.Const(2), work.To(stop, "gave up")).GraphRecovery())
	work.Then(work.To(done, "done"))
	return d
}

func main() { wf.Main(def()) }

package wf_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// next --json carries the hand-out's one status on each instruction, and
// may-end-turn agrees with the turn that status asks for.
func TestNextJSONCarriesTheStatusTheTurnQueryAgreesWith(t *testing.T) {
	status := func(cli *turnCLI) (wf.NextStatus, []wf.Instruction) {
		t.Helper()
		_, raw, stderr := cli.call("A", cli.args("next", "1", "--json")...)
		var ins []wf.Instruction
		if err := json.Unmarshal([]byte(raw), &ins); err != nil || len(ins) == 0 {
			t.Fatalf("next = %s (%v): %s", raw, err, stderr)
		}
		for _, in := range ins {
			if in.Status != ins[0].Status {
				t.Fatalf("one hand-out has statuses %q and %q", ins[0].Status, in.Status)
			}
		}
		return ins[0].Status, ins
	}
	agrees := func(cli *turnCLI, s wf.NextStatus) {
		t.Helper()
		want := map[wf.NextTurn]string{wf.TurnContinue: "continue", wf.TurnEnd: "allow"}[s.Turn()]
		if got := cli.must("A", cli.args("may-end-turn")...); !strings.HasPrefix(got, want+" ") {
			t.Errorf("status %q asks the turn to %s; may-end-turn = %q", s, s.Turn(), got)
		}
	}

	offers := newTurnCLI(t, clAgentDef("status-offers"))
	offers.must("A", offers.args("attach-coordinator", "--initial")...)
	if s, _ := status(offers); s != wf.NextStatusOffers {
		t.Fatalf("an offer has status %q", s)
	} else {
		agrees(offers, s)
	}
	offers.must("", offers.args("stop", "--reason", "test")...)
	if s, _ := status(offers); s != wf.NextStatusStopped {
		t.Fatalf("a stopped run has status %q", s)
	} else {
		agrees(offers, s)
	}

	// A person's question ends the turn once its receipt is recorded.
	gate := newTurnCLI(t, clGateDef())
	gate.must("A", gate.args("attach-coordinator", "--initial")...)
	s, ins := status(gate)
	if s != wf.NextStatusPerson {
		t.Fatalf("a reserved question has status %q", s)
	}
	gate.must("A", gate.args("acknowledge-handoff", "--receipt", strconv.FormatInt(ins[0].HandoffReceipt, 10))...)
	agrees(gate, s)
}

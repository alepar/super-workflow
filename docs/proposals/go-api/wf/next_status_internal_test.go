package wf

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The table is closed: a row per status, no row besides, each with a turn
// and something to print.
func TestNextStatusTableIsClosed(t *testing.T) {
	if len(nextRules) != len(NextStatuses) {
		t.Fatalf("%d rules for %d statuses", len(nextRules), len(NextStatuses))
	}
	seen := map[NextStatus]bool{}
	for _, s := range NextStatuses {
		rule, ok := nextRules[s]
		if !ok || seen[s] {
			t.Fatalf("status %q: rule present %v, repeated %v", s, ok, seen[s])
		}
		seen[s] = true
		if rule.Turn != TurnContinue && rule.Turn != TurnEnd {
			t.Errorf("status %q has turn %q", s, rule.Turn)
		}
		if rule.Text == "" && !rule.Remind {
			t.Errorf("status %q prints nothing", s)
		}
		if rule.Remind && rule.Turn != TurnContinue {
			t.Errorf("status %q ends the turn and reminds to drive", s)
		}
	}
}

// Every instruction, of every kind and with every flag the renderer reads,
// has exactly one status.
func TestEveryInstructionHasOneStatus(t *testing.T) {
	kinds := []InstructionKind{InstructionAgent, InstructionHumanGate, InstructionWait, InstructionManualVerification,
		InstructionEnded, InstructionWaiting, InstructionStopped, InstructionRecovery}
	for _, kind := range kinds {
		for bits := range 16 {
			in := Instruction{Kind: kind, CoordinatorAnswers: bits&1 != 0, Transient: bits&2 != 0, Person: bits&4 != 0}
			if bits&8 != 0 {
				in.Question = "q"
			}
			var want NextStatus
			switch kind {
			case InstructionAgent:
				want = NextStatusOffers
			case InstructionWait:
				want = NextStatusWait
			case InstructionEnded:
				want = NextStatusEnded
			case InstructionWaiting:
				want = NextStatusHeld
			case InstructionRecovery:
				want = NextStatusRecovery
			case InstructionHumanGate:
				want = NextStatusPerson
				if in.CoordinatorAnswers {
					want = NextStatusChoose
				}
			case InstructionManualVerification:
				want = NextStatusPerson
				if in.CoordinatorAnswers {
					want = NextStatusChoose
				} else if in.Transient {
					want = NextStatusRecheck
				} else if !in.Person {
					want = NextStatusSettle
				}
			case InstructionStopped:
				want = NextStatusStopped
				if in.Question != "" {
					want = NextStatusPerson
					if in.CoordinatorAnswers {
						want = NextStatusChoose
					}
				}
			}
			if got := in.status(); got != want {
				t.Errorf("%s %+v: status %q, want %q", kind, bits, got, want)
			}
		}
	}
}

// Every result next can return, and every mix of its parts besides, has
// exactly one status of the set, and the drive reminder follows from that
// status exactly as the renderer decided it before the table: never under a
// running child, a halt, a stall question, or a gate, verification, ended,
// stopped or waiting instruction.
func TestEveryNextResultHasOneStatus(t *testing.T) {
	parts := []Instruction{
		{Kind: InstructionAgent, Name: "a#1", Brief: "b"},
		{Kind: InstructionHumanGate, State: "g", Prompt: "p"},
		{Kind: InstructionHumanGate, State: "g", Prompt: "p", CoordinatorAnswers: true},
		{Kind: InstructionManualVerification, State: "m", Prompt: "p", Person: true},
		{Kind: InstructionManualVerification, State: "m", Prompt: "p"},
		{Kind: InstructionManualVerification, State: "m", Prompt: "p", Transient: true},
		{Kind: InstructionEnded, Terminal: "done", Outcome: Success},
		{Kind: InstructionStopped, Prompt: "stopped"},
		{Kind: InstructionWaiting, Prompt: "held"},
		{Kind: InstructionRecovery, Name: "a#1", Prompt: "p"},
		{Kind: InstructionWait, Prompt: "w"},
	}
	l := func(verb string, args ...string) string { return "wf " + verb }
	reminder := NextDriveReminder + "\n"
	for mask := range 1 << len(parts) {
		var ins []Instruction
		for i, p := range parts {
			if mask&(1<<i) != 0 {
				ins = append(ins, p)
			}
		}
		for bits := range 32 {
			r := NextResult{Instructions: ins, Timeout: bits&1 != 0, Freed: bits&2 != 0, childRunning: bits&4 != 0}
			if bits&8 != 0 {
				r.Blocked = &BlockedView{State: "s", Reason: "r"}
			}
			if bits&16 != 0 {
				r.Stalled = []StalledView{{Name: "a#1"}}
			}
			status := r.Status()
			if !slices.Contains(NextStatuses, status) {
				t.Fatalf("mask %b bits %b: status %q is outside the set", mask, bits, status)
			}
			want := !r.childRunning && r.Blocked == nil && len(r.Stalled) == 0
			for _, in := range ins {
				switch in.Kind {
				case InstructionHumanGate, InstructionManualVerification, InstructionEnded, InstructionStopped, InstructionWaiting:
					want = false
				}
			}
			if r.Timeout {
				// A wait that passed prints its one line, whatever else the
				// result holds.
				want = !r.childRunning
				if status != NextStatusWait {
					t.Fatalf("a timeout has status %q", status)
				}
			}
			out := RenderNext(r, "claude", l)
			if got := strings.HasSuffix(out, reminder); got != want || strings.Count(out, NextDriveReminder) > 1 {
				t.Fatalf("mask %b bits %b, status %q: reminder %v, want %v:\n%s", mask, bits, status, got, want, out)
			}
			if rule := nextRules[status]; rule.Turn == TurnEnd && strings.Contains(out, NextDriveReminder) {
				t.Fatalf("status %q ends the turn and its output reminds to drive:\n%s", status, out)
			}
		}
	}
	// A reserved question is the whole reply, with the status of a person's
	// answer and no reminder.
	q := NextResult{Instructions: []Instruction{{Kind: InstructionStopped, Question: "q", Prompt: "ask"}}}
	if out := RenderNext(q, "claude", l); q.Status() != NextStatusPerson || out != "ask\n" {
		t.Errorf("reserved question: status %q, output %q", q.Status(), out)
	}
	if got := (NextResult{}).Status(); got != NextStatusIdle {
		t.Errorf("an empty result has status %q", got)
	}
}

func TestNextMoreFooterOmitsDriveReminder(t *testing.T) {
	l := func(verb string, args ...string) string { return "wf " + verb }
	agent := Instruction{Kind: InstructionAgent, Name: "a#1", Brief: "b", Advice: "detach: none"}
	truncated := NextResult{Instructions: []Instruction{agent}, More: 5}
	out := RenderNext(truncated, "claude", l)
	wantTail := "5 more are ready: " + NextMore + "\n"
	if !strings.HasSuffix(out, wantTail) {
		t.Errorf("truncated output does not end with %q:\n%s", wantTail, out)
	}
	if strings.Contains(out, NextDriveReminder) {
		t.Errorf("truncated output with More > 0 still contains NextDriveReminder:\n%s", out)
	}

	untruncated := NextResult{Instructions: []Instruction{agent}, More: 0}
	out0 := RenderNext(untruncated, "claude", l)
	if !strings.HasSuffix(out0, NextDriveReminder+"\n") {
		t.Errorf("untruncated output with More == 0 lacks NextDriveReminder:\n%s", out0)
	}
}

// The query allows a turn end on the run's own state only where the status
// that state shows the coordinator ends the turn.
func TestTurnQueryDecidesFromTheStatusTable(t *testing.T) {
	for reason, status := range turnEndStatus {
		if status.Turn() != TurnEnd || turnDecision(reason) != "allow" {
			t.Errorf("reason %s names status %q, whose turn is %q", reason, status, status.Turn())
		}
	}
	if turnDecision("coordinator_work") != "continue" {
		t.Error("coordinator_work allows the end")
	}
}

// The turn sentences live in next_status.go alone: no other file of the
// package holds one in a string literal.
func TestTurnSentencesHaveOneCopy(t *testing.T) {
	sentences := []string{NextNothing, NextFreed, NextMore, NextDriveReminder, NextWaitAgain, NextTurnRule, NextStopContinue,
		NextHandoffReceipt, nextForkSettledText, nextHeldApprovalText, "run next again, and next waits for a sign of life"}
	for _, s := range NextStatuses {
		if text := nextRules[s].Text; text != "" && s != NextStatusStalled {
			sentences = append(sentences, text)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file == "next_status.go" || strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			for _, s := range sentences {
				if strings.Contains(text, s) {
					t.Errorf("%s holds a second copy of %q", file, s)
				}
			}
			return true
		})
	}
}

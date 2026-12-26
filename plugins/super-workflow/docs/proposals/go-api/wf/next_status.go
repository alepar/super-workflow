package wf

// NextStatus is the one status of a next result: what the run has for the
// coordinator, from a closed set. What the coordinator does with its turn
// (run next again, or report and end) is rendered from the status, by this
// file alone: the next renderer, the may-end-turn query, the Stop hook and
// the bootstrap all read it here.
type NextStatus string

// The statuses, in the order a result holding several is named by: the
// first that applies (NextResult.Status).
const (
	NextStatusEnded    NextStatus = "ended"    // the run reached a terminal
	NextStatusStopped  NextStatus = "stopped"  // wf stop, a breakpoint, the run budget or a settled until-unit fork
	NextStatusHeld     NextStatus = "held"     // every remaining unit is held for a human (the waiting instruction)
	NextStatusPerson   NextStatus = "person"   // a gate, a reserved question or an outside effect a person answers
	NextStatusSettle   NextStatus = "settle"   // an effect the coordinator verifies itself
	NextStatusChoose   NextStatus = "choose"   // a fanout fork's gate or effect the coordinator answers itself
	NextStatusRecheck  NextStatus = "recheck"  // an effect whose check failed for now: the next call checks again
	NextStatusBlocked  NextStatus = "blocked"  // a halt that waits on a human's retry
	NextStatusStalled  NextStatus = "stalled"  // a claimed unit the coordinator is asked about
	NextStatusRecovery NextStatus = "recovery" // a unit the coordinator recovers by its choice
	NextStatusOffers   NextStatus = "offers"   // units to start
	NextStatusFreed    NextStatus = "freed"    // a child finished and ready units wait beyond the count asked for
	NextStatusWait     NextStatus = "wait"     // nothing for the coordinator yet: the engine drives a wait, or the call's wait passed
	NextStatusIdle     NextStatus = "idle"     // a call that asked for no units, or a JSON hand-out, found nothing
)

// NextStatuses is the closed set, in naming order.
var NextStatuses = []NextStatus{
	NextStatusEnded, NextStatusStopped, NextStatusHeld, NextStatusPerson, NextStatusSettle, NextStatusChoose,
	NextStatusRecheck, NextStatusBlocked, NextStatusStalled, NextStatusRecovery, NextStatusOffers, NextStatusFreed,
	NextStatusWait, NextStatusIdle,
}

// NextTurn is what a status asks of the coordinator's turn.
type NextTurn string

const (
	// TurnContinue: act on what next printed, then run next again.
	TurnContinue NextTurn = "continue"
	// TurnEnd: report what next printed and end the session; a person or
	// the run's operator moves the run on.
	TurnEnd NextTurn = "end"
)

// nextRule is one status's row: its turn, the sentence next prints for it
// (Text; a %s is the place of a value the renderer fills) and whether
// NextDriveReminder follows a result of the status.
type nextRule struct {
	Turn   NextTurn
	Text   string
	Remind bool
}

// The sentences. Each is printed from here and nowhere else.
const (
	// NextNothing is the line next prints when its timeout passed with nothing
	// for the coordinator, after "nothing yet after <wait>: " (H2).
	NextNothing = "run next again; next returns as soon as there is something, so sleeping or checking status in between gains nothing"

	// NextFreed is the line blocking next prints when a child settled and ready
	// units wait beyond the n it was given.
	NextFreed = "a child finished and units are ready: run next again"

	// NextMore follows the count of ready units a next left out because its
	// output would not fit the harness's limit.
	NextMore = "call next again immediately after launching these — do not wait for them to finish"

	// NextDriveReminder ends a result whose rule has Remind, unless a child
	// the coordinator started is running (NextResult.driveReminder).
	NextDriveReminder = "continue driving: if no child you started is running, run next before ending your turn."

	// NextWaitAgain ends the prompt of a wait instruction, which only a JSON
	// hand-out returns: a blocking next waits such a state out itself.
	NextWaitAgain = "call next again after the retry-after."

	// NextTurnRule is the bootstrap's one sentence on ending a turn.
	NextTurnRule = "End your turn only when children are running and no more ready offers remain, the run ends, or next says to wait or stop."

	// NextStopContinue heads the next command a Stop hook answers with while
	// may-end-turn says continue.
	NextStopContinue = "Continue the workflow with:"

	// NextHandoffReceipt precedes the acknowledge-handoff line under a
	// person's requests the coordinator has not acknowledged.
	NextHandoffReceipt = "After showing the person's requests, record receipt before ending your turn:"

	nextEndedText    = "The run is over: write your final report now, quoting this line."
	nextStoppedText  = "Report that the run is stopped, quoting this line, and end the session; run nothing further. A coordinator does not clear its own stop: the run's operator, another session, does."
	nextHeldText     = "The run is waiting on a human: every remaining unit is held. Report each cause and end the session; nothing moves until a held unit is released."
	nextPersonText   = "This needs a human: ask yours and give the command above their answer, or report it and end the session."
	nextSettleText   = "Yours to settle, not a person's: check the effect in the world, run the command above with your verdict and what you checked, then next again. If what you can check does not decide it, leave it unsettled and report why: the run waits here."
	nextChooseText   = "Choose the answer yourself, as the person who started the run would, and run the command above with your choice."
	nextRecheckText  = "Its check failed for now and runs again: do not settle it; run next again."
	nextBlockedText  = "The run waits on a human: report this cause and end the session. On their answer, run one of these, then this command again."
	nextStalledText  = "run next again, and next waits for a sign of life or %s, then asks again"
	nextRecoveryText = "Yours to answer, not a human's: choose on the evidence above and run one of its recover lines (for resume, make the harness call first), then this command again. Never leave it unanswered."

	// Two statuses have a second sentence, for a second cause.
	// nextForkSettledText is the stopped sentence of a settled until-unit fork.
	nextForkSettledText = "End the session; run no further work."
	// nextHeldApprovalText is the held sentence when a held unit reported an
	// action its coordinator may approve with its harness's own prompt.
	nextHeldApprovalText = "The run is waiting on held units. Clear a blocker or report it and end your turn."
)

// nextRules is the table: one row per status.
var nextRules = map[NextStatus]nextRule{
	NextStatusEnded:    {Turn: TurnEnd, Text: nextEndedText},
	NextStatusStopped:  {Turn: TurnEnd, Text: nextStoppedText},
	NextStatusHeld:     {Turn: TurnEnd, Text: nextHeldText},
	NextStatusPerson:   {Turn: TurnEnd, Text: nextPersonText},
	NextStatusSettle:   {Turn: TurnContinue, Text: nextSettleText},
	NextStatusChoose:   {Turn: TurnContinue, Text: nextChooseText},
	NextStatusRecheck:  {Turn: TurnContinue, Text: nextRecheckText},
	NextStatusBlocked:  {Turn: TurnEnd, Text: nextBlockedText},
	NextStatusStalled:  {Turn: TurnContinue, Text: nextStalledText},
	NextStatusRecovery: {Turn: TurnContinue, Text: nextRecoveryText, Remind: true},
	NextStatusOffers:   {Turn: TurnContinue, Remind: true},
	NextStatusFreed:    {Turn: TurnContinue, Text: NextFreed, Remind: true},
	NextStatusWait:     {Turn: TurnContinue, Text: NextNothing, Remind: true},
	NextStatusIdle:     {Turn: TurnContinue, Remind: true},
}

// Turn is what s asks of the coordinator's turn.
func (s NextStatus) Turn() NextTurn { return nextRules[s].Turn }

// text is the sentence next prints for s.
func (s NextStatus) text() string { return nextRules[s].Text }

// rank is s's place in the naming order: the lower, the sooner it names a
// result holding several.
func (s NextStatus) rank() int {
	for i, v := range NextStatuses {
		if v == s {
			return i
		}
	}
	return len(NextStatuses)
}

// status is the status of one instruction by itself.
func (in Instruction) status() NextStatus {
	switch in.Kind {
	case InstructionAgent:
		return NextStatusOffers
	case InstructionHumanGate:
		if in.CoordinatorAnswers {
			return NextStatusChoose
		}
		return NextStatusPerson
	case InstructionManualVerification:
		switch {
		case in.CoordinatorAnswers:
			return NextStatusChoose
		case in.Transient:
			return NextStatusRecheck
		case !in.Person:
			return NextStatusSettle
		}
		return NextStatusPerson
	case InstructionEnded:
		return NextStatusEnded
	case InstructionStopped:
		// A reserved question is delivered as the whole reply, in a
		// stopped instruction that carries it.
		switch {
		case in.Question == "":
			return NextStatusStopped
		case in.CoordinatorAnswers:
			return NextStatusChoose
		}
		return NextStatusPerson
	case InstructionWaiting:
		return NextStatusHeld
	case InstructionRecovery:
		return NextStatusRecovery
	case InstructionWait:
		return NextStatusWait
	}
	return NextStatusIdle
}

// Status is the one status of r: a wait that passed, else the first status
// in naming order among its instructions, its halt, its stall questions and
// its freed capacity, else idle.
func (r NextResult) Status() NextStatus {
	if r.Timeout {
		return NextStatusWait
	}
	s := NextStatusIdle
	take := func(v NextStatus) {
		if v.rank() < s.rank() {
			s = v
		}
	}
	for _, in := range r.Instructions {
		take(in.status())
	}
	if r.Blocked != nil {
		take(NextStatusBlocked)
	}
	if len(r.Stalled) > 0 {
		take(NextStatusStalled)
	}
	if r.Freed {
		take(NextStatusFreed)
	}
	return s
}

// driveReminder is NextDriveReminder's line when r's status has it, no
// child the coordinator started is running, and no ready agent offers were
// left out under More (whose own footer demands an immediate next), else "".
func (r NextResult) driveReminder() string {
	if r.childRunning || !nextRules[r.Status()].Remind {
		return ""
	}
	if r.More > 0 && hasAgent(r.Instructions) {
		return ""
	}
	return NextDriveReminder + "\n"
}

// instructionsStatus is the status of a JSON hand-out, which holds only
// instructions (a wait state's among them).
func instructionsStatus(ins []Instruction) NextStatus {
	return NextResult{Instructions: ins}.Status()
}

// turnEndStatus names, for each reason may-end-turn allows a turn end on
// by the run's own state, the next status that state shows the coordinator.
// The query allows the end only where the status's rule says TurnEnd.
// continuation_stalled is not here: it is the Stop hook's own limit, not
// a status of the run.
var turnEndStatus = map[string]NextStatus{
	"ended":                NextStatusEnded,
	"operator_boundary":    NextStatusStopped,
	"bounded_fork_settled": NextStatusStopped,
	"person_handoff":       NextStatusPerson,
	"run_halted":           NextStatusBlocked,
}

// turnDecision is the query's decision for a reason in turnEndStatus.
func turnDecision(reason string) string {
	if nextRules[turnEndStatus[reason]].Turn == TurnEnd {
		return "allow"
	}
	return "continue"
}

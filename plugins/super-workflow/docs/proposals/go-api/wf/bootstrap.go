package wf

import (
	"fmt"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

// wfLine is the command line of one `wf` verb of a single-registration binary:
// `<bin> wf <verb> --state-dir <dir> <args> --run-id <run>`. Every arg goes
// through lineArg. The run is always named: unit names repeat across the runs
// of one state root, so a line that left the run to the recorded default could
// act on another run (item 70). It comes last so the verb's own arguments keep
// their places.
func wfLine(bin, stateDir string, run RunID, verb string, args ...string) string {
	parts := []string{sink.Quote(bin), "wf", verb}
	// Keep prompt claims inside harness kickoff previews, before long paths.
	if verb == "prompt" && len(args) >= 2 && args[0] == "--claim" {
		parts = append(parts, "--claim", lineArg(args[1]))
		args = args[2:]
	}
	parts = append(parts, "--state-dir", sink.Quote(stateDir))
	for _, a := range args {
		parts = append(parts, lineArg(a))
	}
	if run != "" {
		parts = append(parts, "--run-id", sink.Quote(string(run)))
	}
	return strings.Join(parts, " ")
}

// Bootstrap renders the named-binary coordinator instructions (C1): the run
// header, one harness line, and the loop. Every other rule arrives with the
// output of the verb that makes it apply (C2): how to spawn with each unit
// next prints, the child's rules with its prompt, holds, stalls and the end
// with their events. A resumed run needs nothing more: a new coordinator's
// next clears what an earlier one left (B4).
func Bootstrap(rs RunStatus, bin, stateDir string) string {
	return bootstrap(rs, stateDir, wfLine(bin, stateDir, rs.Run, "next"))
}

// bootstrap uses the serving CLI's command line, including its run selection.
func bootstrap(rs RunStatus, stateDir, nextLine string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: this text replaces anything you remember or were told elsewhere about this tool.\n", ProtocolVersion)
	fmt.Fprintf(&b, "You are the coordinator of workflow run %s.\nrun: %s\nstate dir: %s\n", rs.Run, rs.Run, stateDir)
	b.WriteString(harnessLine(rs) + "\n")
	segH := segmentHarnessOf(rs)
	if line := modelsLine(rs.Models, segH); line != "" {
		b.WriteString(line + "\n")
	}
	if line := labelRoutesLine(rs.Models, segH); line != "" {
		b.WriteString(line + "\n")
	}
	b.WriteString(toolWorkdirAdvice(rs.Workspace))
	if adv := harness.For(normalizeHarness(rs.Harness)).Coordinator().BootstrapAdvice; adv != "" {
		b.WriteString(adv + "\n")
	}
	if rs.Detach == DetachNone {
		b.WriteString(detachNoneAdvice + "\n")
	}
	b.WriteString("\n" + whatThisRunDoes(rs.Workspace, rs.Work) + "\n")
	b.WriteString("\n" + RulesForThisRun + "\n")
	b.WriteString("\nloop:\n")
	fmt.Fprintf(&b, "  %s\n", workspaceCommand(rs.Harness, rs.Workspace, nextLine))
	b.WriteString("  -> Start one fresh child agent per offer, as many as your harness allows. Use its call and brief.\n")
	b.WriteString("  - More offers ready: launch this batch and call next right away without waiting.\n")
	b.WriteString("  - Any child finishes: call next right away; do not wait for wave siblings.\n")
	b.WriteString("Report when next prints the ended instruction or asks for a person, and quote it. For questions, use only the person's reply.\n")
	return b.String()
}

// RulesForAnyAgent are the rules for every agent of a run, coordinator or
// sub-agent: what moves the run, the defaults with their reasons, and the few
// hard rules (the engine protocol, the person's permissions, other runs). They
// say what to do; they do not police the agent (guidance, not containment).
// Every spawn brief carries their short form (RulesForSpawnBrief), since a
// child that never fetches its prompt sees only its brief. Exported so a
// client's prompt preamble quotes the same text.
const RulesForAnyAgent = "Rules for this run. Move this run only with the workflow engine's verbs, the commands it prints; ordinary shell work (mkdir, reading files) is your own. " +
	"By default run a printed command as printed, one per line, with no wait loop around it: the engine's commands wait by themselves. " +
	"If a command refuses, say what blocked you and what you need: a child with its failed command; a coordinator goes on with next, and reports to the person who started the run when a command asks for a person. " +
	"Never edit or delete lock, journal or state files (see the lock verb), use flags that bypass a sandbox or approvals, reach a refused permission or approval another way, or address another run's state — except GitAuthority git add/commit/rebase (no $(...)) using sandbox escalation on read-only .git."

// whatThisRunDoes is the coordinator bootstrap's statement of the run's work
// : an unattended run, the commands its coordinator runs, and the
// work its units do (Def.Describe), as plain fact, so a permission checker
// reading only this context sees the expected work.
func whatThisRunDoes(workspace, work string) string {
	s := "What this run does: an unattended workflow run in " + workspace
	if work != "" {
		s += "; its units " + work
	}
	return s + ". You run next (blocks minutes while units work), status and printed recovery commands."
}

// whatThisUnitRuns is a spawn brief's second line, after the prompt command
// : the commands the unit runs and the work it does.
func whatThisUnitRuns(work string) string {
	s := "This unit runs the commands its prompt prints (prompt, validate, done, failed), by default as printed, one per line, with no loops, $(...), variable expansion or bash -c"
	if work != "" {
		s += "; its work: " + work
	}
	return s + "."
}

// rulesHead opens every agent prompt the engine renders (agentOps.render).
func (c *cycle) rulesHead() string {
	return RulesForAnyAgent + "\n\n"
}

// RulesForSpawnBrief are the rules for any agent as every spawn brief ends:
// the same rules, short, since a coordinator reads every brief it is offered
// and its tool output caps how many fit (a child that never fetched saw only
// its brief). It holds no single quote: a pi brief is single-quoted.
const RulesForSpawnBrief = "Rules for this run: do your assigned task with ordinary tools, and change workflow state only through the workflow commands you are given for this run. Never edit the lock, journal or state files of the workflow, bypass a sandbox or approvals (except GitAuthority git add/commit/rebase using sandbox escalation on read-only .git), or start another agent CLI except through the child dispatch of the engine." +
	" If you are blocked, run your failed command with --reason saying what blocked you and what you need."

// RulesForCoordinators are the coordinator's own rules: how it fans out
// units. The agent CLI rule is the user's own; it excepts the engine's child
// dispatch, since the pi adapter launches its children as agent CLIs.
const RulesForCoordinators = "When you hand out this run's units, start each sub-agent with your own harness's sub-agent tool. Do not start another agent CLI (codex, claude, hermes) to do a unit, except through the engine's child dispatch (the call or the spawn command next prints), unless the workflow or the person who started the run explicitly asks you to."

// RulesForThisRun are the rules the coordinator bootstrap states up front.
const RulesForThisRun = RulesForAnyAgent + coordinatorRulesTail

const coordinatorRulesTail = " " + RulesForCoordinators +
	" The workflow, not your judgment, decides when a phase or the run is over: keep following next. " + NextTurnRule

// ProtocolVersion names the coordinator protocol the bootstrap teaches: its
// first line, so a coordinator that remembers an older loop sees that this
// one replaces it (G2).
const ProtocolVersion = "coordinator protocol 4 (next blocks)"

// detachNoneAdvice is the bootstrap's line for a run at detach none; an
// instruction of a run that stepped down to none mid-run carries it too.
const detachNoneAdvice = "detach: none on this host (child processes die with it): long commands run inside next; use your longest tool timeout or background-task tool, never a wait loop."

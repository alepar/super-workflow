package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// applyExternals applies the chosen edge's external effects in order: bind,
// effect_intent, Adapters.Apply, effect_result. A failed effect skips the
// edge's remaining external effects; transit then stops the edge (edgeFailed)
// unless it is Optional. An intent with no result (a crash between intent and
// result) is recovered first: checked by Key and not re-applied when done,
// re-applied when not done (once: see recoverEdgeIntent), Uncertain otherwise. waiting is true when an
// Uncertain effect holds the instance for a settlement, or when the instance
// took a fallback edge or halted instead. A Check error is transient: the
// effect stays open, nothing is journaled, and the next drive checks again.
func (c *cycle) applyExternals(in *instance, ex []EffectData) (waiting bool, err error) {
	p := in.Pending
	for idx := p.Done; idx < len(ex) && !p.Skip; idx = p.Done {
		if p.Open != 0 {
			openSeq := p.Open
			if c.intentInFlight(openSeq) {
				c.noteDetached(in, detachedNote{wait: true, why: fmt.Sprintf("Waiting for effect %d running in another process; "+NextWaitAgain, openSeq)})
				return true, nil
			}
			if resolved, err := c.recoverEdgeIntent(in, openSeq, idx, p.OpenEffect); err != nil || !resolved {
				return true, err
			}
			removeStaleIntentLock(c.resultDir(), openSeq)
			if in.Pending != p {
				return true, nil
			}
			continue
		}
		bound, err := c.scope(in).bindEffect(ex[idx])
		if err == nil && bound.Args != nil {
			err = c.checkForkValue(bound.Args, "effect "+bound.Adapter+"."+bound.Op)
		}
		if err != nil {
			return true, c.halt(in, err.Error())
		}
		blocked, err := c.worktreeRemovalBlocked(bound)
		if err != nil {
			return true, err
		}
		if blocked {
			if err := c.emit(in, JournalCleanupDeferred, 0, CleanupDeferredData{Index: idx, Effect: bound}); err != nil {
				return true, err
			}
			continue
		}
		prior := c.lastKeyedOutcome(in, bound)
		if err := c.emit(in, JournalEffectIntent, 0, EffectIntentData{Index: idx, Effect: bound}); err != nil {
			return true, err
		}
		intent := c.lastSeq
		if mayHaveLanded(prior) {
			// The same effect ran before in this run and may have
			// reached the world although it reported no success (it failed,
			// or its call timed out): check by its Key before applying again,
			// exactly as for an intent a crash left without a result.
			if resolved, err := c.checkThenApply(in, intent, idx, bound, "its last attempt in this run was "+prior, nil); err != nil || !resolved {
				return true, err
			}
			continue
		}
		if err := c.applyEdgeEffect(in, intent, idx, bound); err != nil {
			return true, err
		}
	}
	return false, nil
}

// applyEffect performs the effect of the intent with Seq intent and journals
// its effect_result. Unavailable and failed are recorded as such; neither is an
// error of the cycle.
func (c *cycle) applyEffect(in *instance, intent int64, idx int, e EffectData) error {
	return c.applyAs(in, intent, idx, e, false)
}

// maxExitError bounds the stderr carried into a failed shell edge effect's error.
const maxExitError = 2000

// applyEdgeEffect is applyEffect for an effect on an edge. A shell command that
// exits non-zero is a failed effect_result there (its Result is kept), because
// nothing on an edge reads an exit code: exit-as-data stays for Command states.
func (c *cycle) applyEdgeEffect(in *instance, intent int64, idx int, e EffectData) error {
	return c.applyAs(in, intent, idx, e, true)
}

// cutResult cuts rr's streams to their tails, writing the full output to
// <run dir>/effects/<intent>[.<idx>].out; ok is false when nothing was cut.
// Observations (shell.Observe) are never cut: their output is data a caller
// parses, not a receipt.
func (c *cycle) cutResult(rr RunResult, intent int64, idx int) (RunResult, bool) {
	out, cutOut := CutStream(rr.Stdout)
	errs, cutErr := CutStream(rr.Stderr)
	dir := c.resultDir()
	if (!cutOut && !cutErr) || dir == "" {
		// Without a run dir there is nowhere to keep the full copy: the journal
		// keeps it whole rather than lose it.
		return rr, false
	}
	name := strconv.FormatInt(intent, 10)
	if idx > 0 {
		name += "." + strconv.Itoa(idx)
	}
	p := filepath.Join(dir, "effects", name+".out")
	if os.MkdirAll(filepath.Dir(p), 0o755) != nil || os.WriteFile(p, FullOutput(rr.Stdout, rr.Stderr), 0o644) != nil {
		return rr, false
	}
	rr.Output, rr.Stdout, rr.Stderr = p, out, errs
	return rr, true
}

func (c *cycle) applyAs(in *instance, intent int64, idx int, e EffectData, edge bool) error {
	args, err := c.resolvePathValues(e.Args)
	if err != nil {
		return err
	}
	ws := c.workspace()
	at := EffectContext{Run: c.run, Instance: in.ID, State: c.st.qualified(in), Sandboxed: c.st.forked}
	ext := externalOf(e, args.(map[string]any))

	if s, ok := c.e.j.(lockSuspender); ok && !c.dry && c.resultDir() != "" {
		if releaseIntent, lerr := acquireIntentLock(c.resultDir(), intent); lerr == nil {
			removeLock := false
			defer func() { releaseIntent(removeLock) }()
			if err := c.flushCache(nil); err != nil {
				return err
			}
			beforeSeq := c.lastSeq
			instID := in.ID
			resume, serr := s.suspendLock(c.run)
			if serr != nil {
				return serr
			}
			if resume != nil {
				res, aerr := c.e.reg.ApplyAt(ws, at, ext)
				stStore := c.store()
				isSQLite := stStore != nil && stStore.isSQLiteRun(c.run)
				var pre *prefolded
				if !isSQLite {
					// Legacy JSONL: warm the read cache outside the run lock so
					// re-acquiring the lock parses 0 bytes when uncontended, and
					// pre-fold if another caller appended while suspended.
					if ur, ok := c.e.j.(unlockedReader); ok {
						if uRecs, uerr := ur.ReadUnlocked(c.run); uerr == nil && int64(len(uRecs)) > beforeSeq {
							pre = c.e.preFold(c.run)
						}
					}
				}
				if rerr := resume(); rerr != nil {
					return rerr
				}
				reloaded := false
				if isSQLite {
					maxSeq, merr := stStore.maxEventSeq(c.run, true)
					if merr != nil {
						return merr
					}
					if maxSeq < beforeSeq {
						return fmt.Errorf("%w: run %s has %d records after effect %d, %d before", ErrCorruptJournal, c.run, maxSeq, intent, beforeSeq)
					}
					if maxSeq > beforeSeq {
						recs, rerr := c.e.j.Records(c.run)
						if rerr != nil {
							return rerr
						}
						if rerr := c.reload(recs); rerr != nil {
							return rerr
						}
						reloaded = true
						in = c.st.insts[instID]
					}
				} else {
					recs, rerr := c.e.j.Records(c.run)
					if rerr != nil {
						return rerr
					}
					if int64(len(recs)) < beforeSeq {
						return fmt.Errorf("%w: run %s has %d records after effect %d, %d before", ErrCorruptJournal, c.run, len(recs), intent, beforeSeq)
					}
					if int64(len(recs)) > beforeSeq {
						if rerr := c.reloadWith(pre, recs); rerr != nil {
							return rerr
						}
						reloaded = true
						in = c.st.insts[instID]
					}
				}
				stillOpen := in != nil && !in.Settled && ((edge && in.Pending != nil && in.Pending.Open == intent) || (!edge && in.Cmd != nil && in.Cmd.Seq == intent && in.Cmd.Result == nil))
				if stillOpen {
					if err := c.emitEffectResult(in, intent, idx, e, edge, res, aerr); err != nil {
						return err
					}
				}
				removeLock = true
				if reloaded {
					if c.coordinatorNext {
						if ferr := turnFence(c.allRecords(), c.caller); ferr != nil {
							return ferr
						}
					}
					return errRedrive
				}
				return nil
			}
			removeLock = true
		}
	}
	res, aerr := c.e.reg.ApplyAt(ws, at, ext)
	return c.emitEffectResult(in, intent, idx, e, edge, res, aerr)
}

func (c *cycle) emitEffectResult(in *instance, intent int64, idx int, e EffectData, edge bool, res json.RawMessage, aerr error) error {
	rd := EffectResultData{Intent: intent, Index: idx, OK: aerr == nil, Outcome: "applied"}
	switch {
	case errors.Is(aerr, ErrSandboxRefused):
		rd.Outcome, rd.Error = "refused", aerr.Error()
	case errors.Is(aerr, ErrTimedOut), errors.Is(aerr, ErrUncertain):
		// The request may have reached the remote before the kill, or the
		// adapter found an object it cannot read as this effect's or not.
		rd.Outcome, rd.Error = "uncertain", aerr.Error()
	case errors.Is(aerr, ErrUnavailable):
		rd.Outcome, rd.Error = "unavailable", aerr.Error()
	case aerr != nil:
		rd.Outcome, rd.Error = "failed", aerr.Error()
		// A failed Apply may still report (a conflicting merge's
		// post_done_mutation): keep it on the effect_result too.
		if len(res) > 0 && json.Valid(res) {
			rd.Result = res
		}
	case len(res) > 0:
		if json.Valid(res) {
			rd.Result = res
		} else {
			rd.Result, _ = json.Marshal(string(res))
		}
		var rr RunResult
		if e.Adapter == "shell" && e.Op == "run" && json.Unmarshal(rd.Result, &rr) == nil {
			// An inline command's streams are cut as the detached runner cuts
			// them, its full output kept beside the effect's other files.
			if cut, ok := c.cutResult(rr, intent, idx); ok {
				rr = cut
				rd.Result, _ = json.Marshal(rr)
			}
		}
		if edge && e.Adapter == "shell" && json.Unmarshal(rd.Result, &rr) == nil && rr.Exit != 0 {
			rd.OK, rd.Outcome = false, "failed"
			rd.Error = fmt.Sprintf("exit %d: %s", rr.Exit, tail(strings.TrimSpace(rr.Stderr), maxExitError))
		}
	}
	if err := c.emit(in, JournalEffectResult, 0, rd); err != nil {
		return err
	}
	if pm := postDoneMutationOf(res); pm != nil {
		pm.Unit = in.Cur
		if p := c.st.unitPath(in); p != "" {
			pm.Unit = p + "/" + in.Cur
		}
		return c.emit(in, JournalPostDoneMutation, 0, *pm)
	}
	return nil
}

// postDoneMutationOf is the post_done_mutation an Apply result reports, if
// any (see PostDoneMutationReport).
func postDoneMutationOf(res json.RawMessage) *PostDoneMutationData {
	var r PostDoneMutationReport
	if len(res) == 0 || res[0] != '{' || json.Unmarshal(res, &r) != nil {
		return nil
	}
	return r.PostDoneMutation
}

// recoverEdgeIntent settles the edge effect whose intent has no result. A
// NonIdempotent effect is Uncertain with no check; a keyed one is checked: done
// journals a "done" result, not done is applied again, unknown is Uncertain, and a
// check error is transient (the effect stays open, unjournaled, and is checked
// again by the next drive). The apply is a fresh Inline effect_intent naming
// the open one and counting one more crashed apply (EffectRerun.Crashed); an
// open intent already at crashedApplyBound is not applied again, and a check
// that does not answer done is Uncertain. resolved is false when the effect is
// Uncertain (held, or the state took its OnClass(Uncertain) route).
func (c *cycle) recoverEdgeIntent(in *instance, intent int64, idx int, e EffectData) (resolved bool, err error) {
	crashed := 0
	if r := in.Pending.OpenRerun; r != nil {
		crashed = r.Crashed
	}
	return c.checkThenApply(in, intent, idx, e, "it has an intent with no result", &crashed)
}

// checkThenApply settles the open intent of a keyed effect whose earlier
// application is in doubt (why says how) by its Check, as recoverEdgeIntent
// documents. A done check journals the result the runtime found, if it
// reports one (CheckResultRuntime). A sandboxed run's refused check is
// unknown, never transient: it would be refused again. crashed is nil for an
// intent not yet applied (the doubt is an earlier intent's result): a not-done
// check applies it under its own seq. Otherwise the intent was applied and the
// coordinator stopped: crashed is the count its Rerun carries.
func (c *cycle) checkThenApply(in *instance, intent int64, idx int, e EffectData, why string, crashed *int) (resolved bool, err error) {
	if e.NonIdempotent {
		return false, c.uncertain(in, fmt.Sprintf("effect %d (%s.%s) is not idempotent and %s", intent, e.Adapter, e.Op, why))
	}
	args, resolveErr := c.resolvePathValues(e.Args)
	if resolveErr != nil {
		return false, resolveErr
	}
	st, res, cerr := c.e.reg.CheckResultAt(c.workspace(), EffectContext{Run: c.run, Instance: in.ID, State: c.st.qualified(in), Sandboxed: c.st.forked}, externalOf(e, args.(map[string]any)))
	if errors.Is(cerr, ErrSandboxRefused) {
		return false, c.uncertain(in, fmt.Sprintf("effect %d (%s.%s): %s, and its check was refused: %v", intent, e.Adapter, e.Op, why, cerr))
	}
	if cerr != nil {
		c.markTransient(in, cerr)
		return false, nil
	}
	switch {
	case st == EffectDone:
		return true, c.emit(in, JournalEffectResult, 0, EffectResultData{Intent: intent, Index: idx, OK: true, Outcome: "done", Result: res})
	case st == EffectNotDone:
		blocked, err := c.worktreeRemovalBlocked(e)
		if err != nil {
			return false, err
		}
		if blocked {
			return true, c.emit(in, JournalCleanupDeferred, 0, CleanupDeferredData{Index: idx, Intent: intent, Effect: e})
		}
		if crashed == nil {
			return true, c.applyEdgeEffect(in, intent, idx, e)
		}
		if *crashed >= crashedApplyBound {
			return false, c.uncertain(in, fmt.Sprintf("effect %d (%s.%s): the coordinator stopped during each of its last %d applies, so it is not applied again", intent, e.Adapter, e.Op, *crashed+1))
		}
		rerun := &EffectRerun{Of: intent, Reason: fmt.Sprintf("the coordinator stopped before effect %d journaled a result", intent), Inline: true, Crashed: *crashed + 1}
		if err := c.emit(in, JournalEffectIntent, 0, EffectIntentData{Index: idx, Effect: e, Rerun: rerun}); err != nil {
			return false, err
		}
		return true, c.applyEdgeEffect(in, c.lastSeq, idx, e)
	}
	return false, c.uncertain(in, fmt.Sprintf("effect %d (%s.%s): %s, and its check answered %s", intent, e.Adapter, e.Op, why, EffectUnknown))
}

// mayHaveLanded reports whether an effect_result outcome leaves open whether
// the effect reached the world: it ran and failed, or its call timed out.
// "unavailable" and "refused" never ran.
func mayHaveLanded(outcome string) bool { return outcome == "failed" || outcome == "uncertain" }

// effectFailed reports whether an effect_result outcome stops its edge.
func effectFailed(outcome string) bool {
	switch outcome {
	case "failed", "unavailable", "uncertain", "refused":
		return true
	}
	return false
}

// lastKeyedOutcome is the outcome of the latest effect_result in this run
// for the same effect as e; "" when none ran. A keyed effect is the same
// when adapter, op and Key match: keys name the effect in the world, so the
// match is run-wide, across states and instances. A NonIdempotent effect has
// no key: it is the same when it is NonIdempotent too, of the same instance,
// with the same adapter, op and args (a retry of the same edge).
func (c *cycle) lastKeyedOutcome(in *instance, e EffectData) string {
	if e.Key == "" && !e.NonIdempotent {
		return ""
	}
	if !e.NonIdempotent && c.sqliteActive() && len(c.dryRecs) == 0 {
		if outcome, err := c.store().lastKeyedEffectOutcome(c.run, e.Adapter, e.Op, keySpellings(e), !c.lockFree); err == nil {
			return outcome
		}
	}
	var args []byte
	if e.NonIdempotent {
		args, _ = json.Marshal(e.Args)
	}
	recs := c.allRecords()
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Kind != JournalEffectResult {
			continue
		}
		var rd EffectResultData
		if json.Unmarshal(recs[i].Data, &rd) != nil || rd.Intent < 1 || rd.Intent > int64(len(recs)) {
			continue
		}
		ir := recs[rd.Intent-1]
		var id EffectIntentData
		if ir.Kind != JournalEffectIntent || json.Unmarshal(ir.Data, &id) != nil {
			continue
		}
		// A key matches under either spelling (LegacyKey): a result an
		// earlier version journaled is this effect's.
		sameKey := e.Key == "" && id.Effect.Key == ""
		for _, k := range keySpellings(e) {
			sameKey = sameKey || slices.Contains(keySpellings(id.Effect), k)
		}
		if id.Effect.Adapter != e.Adapter || id.Effect.Op != e.Op || !sameKey || id.Effect.NonIdempotent != e.NonIdempotent {
			continue
		}
		if e.NonIdempotent {
			if b, _ := json.Marshal(id.Effect.Args); ir.Instance != in.ID || !bytes.Equal(b, args) {
				continue
			}
		}
		return rd.Outcome
	}
	return ""
}

// uncertain classes the open effect Uncertain. It is never re-applied: the
// state takes its own or definition-default Uncertain route when present; otherwise
// nothing is journaled and Next yields a manual-verification instruction until
// Settle.
func (c *cycle) uncertain(in *instance, why string) error {
	n := in.node()
	if _, ok := classRoute(n, Uncertain); ok {
		return c.fail(in, n, Uncertain, []string{why}, "")
	}
	return nil
}

func keyOfData(e EffectData) Key {
	switch {
	case e.NonIdempotent:
		return NonIdempotent(e.Reason)
	case e.Key != "":
		return boundKey(e.Key)
	}
	return nil
}

// externalOf is the bound effect e as its adapter receives it.
func externalOf(e EffectData, args map[string]any) ExternalEffect {
	return ExternalEffect{Adapter: e.Adapter, Op: e.Op, Args: args, Key: keyOfData(e), legacyKey: e.LegacyKey}
}

// keySpellings are e's key as Key and, when set, LegacyKey.
func keySpellings(e EffectData) []string {
	var out []string
	for _, k := range []string{e.Key, e.LegacyKey} {
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

// openIntent is the instance's effect intent that has no result, if any.
func openIntent(in *instance) (seq int64, e EffectData, ok bool) {
	switch {
	case in.Pending != nil && in.Pending.Open != 0:
		return in.Pending.Open, in.Pending.OpenEffect, true
	case in.Cmd != nil && in.Cmd.Result == nil:
		return in.Cmd.Seq, in.Cmd.Effect, true
	}
	return 0, EffectData{}, false
}

// verification is the manual-verification instruction for the instance's open
// Uncertain effect. It is the coordinator's to settle: it checks the world and
// settles with what it checked as the evidence. Only an effect the
// definition marks outside the run (Outside: a push, a merge to base) is a
// person's (Person).
func (c *cycle) verification(in *instance, seq int64, e EffectData) Instruction {
	args, _ := json.Marshal(e.Args)
	key := e.Key
	if e.NonIdempotent {
		key = "none (non-idempotent: " + e.Reason + ")"
	}
	if why, transient := c.transient[in.ID]; transient {
		// A check that failed for now is run again on the next call: nothing
		// here is the coordinator's to settle, so it carries no settle line.
		return Instruction{
			Run: c.run, State: c.st.qualified(in), Kind: InstructionManualVerification, Attempt: in.Attempt,
			Prompt: fmt.Sprintf("Effect %d of %s has an intent with no result, and its check could not be read now.\nadapter: %s\nop: %s\nargs: %s\nkey: %s\nCheck failed transiently: %s; it is checked again on the next call.", seq, c.st.qualified(in), e.Adapter, e.Op, args, key, why),
			Child:  in.ID, Effect: seq, Workspace: c.workspace(), Transient: true, Person: c.declaredOutside(in, e),
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Effect %d of %s may or may not have been applied: its intent is journaled but its result is not, and it cannot be re-run safely.\n", seq, c.st.qualified(in))
	fmt.Fprintf(&b, "adapter: %s\nop: %s\nargs: %s\nkey: %s\n", e.Adapter, e.Op, args, key)
	settle := c.commandLine(c.e.opts.SettleLine(c.run, seq))
	outside := c.declaredOutside(in, e)
	if outside {
		settle += " --evidence <evidence> --operator <name> --reason <why>"
		b.WriteString("It acts outside the run. Verify in the world whether it took effect, then settle it as applied or not applied, the person's verdict as <settlement>, with what they checked as <evidence>, from their own session:\n" + settle)
	} else {
		settle += " --evidence <evidence>"
		b.WriteString("Check in the world whether it took effect, in the run's workspace: the files it writes (the paths in its args: present, and written by this run?), the git state it would leave (git status, the branch and its log), and any record it would create. ")
		b.WriteString("Then settle it yourself: <settlement> is --applied or --not-applied, and <evidence> is what you checked and what it showed, quoted for the shell; it is kept with the settlement. ")
		if in.Cmd != nil && in.Cmd.Seq == seq {
			b.WriteString("A command settled as applied also takes --exit N and, when its stdout routes, --stdout-file f. ")
		}
		b.WriteString("Run:\n" + settle)
	}
	if note, ok := c.detached[in.ID]; ok && note.why != "" {
		fmt.Fprintf(&b, "\n%s.", note.why)
	}
	return Instruction{
		Run: c.run, State: c.st.qualified(in), Kind: InstructionManualVerification, Attempt: in.Attempt,
		Prompt: b.String(), Submit: settle, Child: in.ID, Effect: seq, Workspace: c.workspace(),
		Person: outside,
	}
}

// settle journals the settlement of the open effect intent seq. A command's
// routing reads its exit code and stdout, so applying one needs rr (SettleRun).
// A not-applied settlement is a failed step, never a dead end: a keyed,
// idempotent command not yet re-issued on this visit is issued again once,
// with nothing spent and whether or not the state has a retry policy (nothing
// happened, so nothing was spent). Any other not-applied effect (a second one,
// an unkeyed or non-idempotent command, an edge effect) classes the step
// Blocked: it takes the state's OnClass(Blocked) route, the cause bound as
// {blockedCause}; a state with no Blocked route halts with the exhaustion halt
// (notAppliedHalt).
func (c *cycle) settle(seq int64, applied bool, rr *RunResult, evidence string, by *Operator) error {
	var in *instance
	for _, id := range c.st.order {
		if s, _, ok := openIntent(c.st.insts[id]); ok && s == seq {
			in = c.st.insts[id]
		}
	}
	if in == nil {
		for _, r := range c.allRecords() {
			if r.Kind == JournalEffectIntent && r.Seq == seq {
				if ch := c.st.insts[r.Instance]; ch != nil && ch.Settled {
					return fmt.Errorf("%w: effect %d: the child is settled", ErrRejected, seq)
				}
			}
			if r.Kind == JournalEffectSettled {
				var d EffectSettledData
				if json.Unmarshal(r.Data, &d) == nil && d.Intent == seq {
					return fmt.Errorf("%w: effect %d is already settled", ErrRejected, seq)
				}
			}
		}
		return fmt.Errorf("%w: run %s has no open effect intent %d", ErrRejected, c.run, seq)
	}
	if err := c.checkUntilUnitMutation(in); err != nil {
		return err
	}
	if c.intentInFlight(seq) {
		return fmt.Errorf("%w: effect %d is still running in another process", ErrRejected, seq)
	}
	if by != nil {
		// SettleAs: what was checked comes with the settlement, and an effect
		// outside the run is an operator's to settle, never a coordinator
		// session's.
		if strings.TrimSpace(evidence) == "" {
			return fmt.Errorf("%w: settle: effect %d: say what you checked and what it showed: --evidence <evidence>", ErrRejected, seq)
		}
		_, open, _ := openIntent(in)
		if c.declaredOutside(in, open) {
			if err := by.refusal("settle", c.run, coordinatorIdentities(c.allRecords()), settlingOutside); err != nil {
				return err
			}
		}
	}
	edge := in.Pending != nil && in.Pending.Open == seq
	switch {
	case applied && !edge && rr == nil:
		return fmt.Errorf("%w: effect %d is a command whose routing reads its exit code and stdout: settle --applied --exit N [--stdout-file f]", ErrRejected, seq)
	case edge && rr != nil:
		return fmt.Errorf("%w: effect %d is an edge effect: it has no exit code to settle", ErrRejected, seq)
	}
	d := EffectSettledData{Intent: seq, Applied: applied, Result: rr, Evidence: strings.TrimSpace(evidence)}
	if by != nil {
		d.Operator, d.Reason, d.Harness, d.Session = strings.TrimSpace(by.Name), strings.TrimSpace(by.Reason), by.Harness, by.Session
	}
	if !applied {
		why := fmt.Sprintf("effect %d settled as not applied", seq)
		switch {
		case !edge && c.reissuable(in):
			d.Refused, d.Reissued = &RefusedData{Reasons: []string{why}}, true
		default:
			rd, err := c.decide(in, in.node(), Blocked, []string{why}, "")
			if err != nil {
				return err
			}
			if rd.Halt && rd.Plan == nil {
				if err := c.notAppliedHalt(in, &rd); err != nil {
					return err
				}
			}
			d.Refused = &rd
		}
	}
	from := c.st.qualified(in)
	if err := c.emit(in, JournalEffectSettled, 0, d); err != nil {
		return err
	}
	removeStaleIntentLock(c.resultDir(), seq)
	if d.Refused != nil {
		if err := c.noteExhausted(in, from, *d.Refused); err != nil {
			return err
		}
	}
	return c.drive()
}

// notAppliedHalt turns the Blocked halt of a not-applied effect at a state
// with no Blocked route into the state's declared exhausted edge, when it has
// a retry policy (C3: the declared route wins); a state with none keeps the
// plain halt.
func (c *cycle) notAppliedHalt(in *instance, rd *RefusedData) error {
	if r := retryOf(in.node()); r != nil {
		take, err := c.resolveExhausted(in, in.node(), r, ExhaustedBudget)
		if err != nil {
			rd.Reasons = append(slices.Clone(rd.Reasons), err.Error())
			return nil
		}
		rd.Halt = false
		rd.Exhausted = ExhaustedBudget // recorded by noteExhausted
		return c.routeTo(in, rd, take)
	}
	return nil
}

// reissuable reports whether the open command intent of in may be issued again
// for free after a not-applied settlement: its effect is keyed (so idempotent)
// and no not-applied settlement re-issued it on this visit.
func (c *cycle) reissuable(in *instance) bool {
	e := in.Cmd.Effect
	return e.Key != "" && !e.NonIdempotent && !in.Reissued
}

// tail is s cut to its last n bytes (on a rune boundary).
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

// declaredOutside reports whether the open effect e of in is outside the
// run. The open edge effect is the plan's external effect at the pending
// position (Pending.Done), the planned effect with its key template: its
// Outside flag says so; otherwise the definition the run is on now decides,
// by the same effect declared on that edge (an intent journaled before its
// effect was marked carries no flag). An effect whose declaration cannot be
// found on that edge (a changed edge, a removed state) is a person's: a
// person settles what is unclear.
func (c *cycle) declaredOutside(in *instance, e EffectData) bool {
	if e.Outside {
		return true
	}
	if in.Pending == nil || in.Pending.Open == 0 {
		return false // a command is never outside the run
	}
	n := in.node()
	if n == nil || n.def == nil {
		return true
	}
	pos := in.Pending.Done
	for _, step := range in.Pending.Plan.Steps {
		for _, x := range step.Effects {
			if x.Kind == "inc" {
				continue
			}
			if pos > 0 {
				pos--
				continue
			}
			if x.Outside {
				return true
			}
			from := n.def.find(step.From)
			if from == nil {
				return true
			}
			v, ok := stateViewOf(Inspect(c.st.def), from)
			if !ok || step.Index < 0 || step.Index >= len(v.Edges) {
				return true
			}
			declared := x.Adapter + "." + x.Op + " key=" + renderedKey(x)
			for _, s := range v.Edges[step.Index].Effects {
				if s == declared || strings.HasPrefix(s, declared+" ") {
					return strings.HasSuffix(s, outsideMarker)
				}
			}
			return true
		}
	}
	return true
}

// renderedKey is the key of a planned effect as render spells it.
func renderedKey(x EffectData) string {
	switch {
	case x.NonIdempotent:
		return "non-idempotent"
	case x.Key == "":
		return "?"
	}
	return x.Key
}

// stateViewOf is the view of node n in v or its children.
func stateViewOf(v DefView, n *node) (StateView, bool) {
	for _, s := range v.States {
		if s.node == n {
			return s, true
		}
	}
	for _, ch := range v.Children {
		if s, ok := stateViewOf(ch, n); ok {
			return s, true
		}
	}
	return StateView{}, false
}

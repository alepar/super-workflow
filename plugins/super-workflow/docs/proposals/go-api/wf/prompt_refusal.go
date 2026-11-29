package wf

import (
	"errors"
	"fmt"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// PromptRefusedError is a unit's first prompt fetch that the engine refused
// because it cannot build that unit's prompt, whoever fetches it again: a
// PromptOverflowError, a definition error, or a render that journaled its own
// failure (Err says which). The fetch has journaled the attempt's outcome, so
// the state's route decides what comes next and nothing is left for the
// fetching child to run.
type PromptRefusedError struct {
	Unit string
	Err  error
}

func (e *PromptRefusedError) Error() string {
	return fmt.Sprintf("unit %s: the engine could not build this prompt, so the run recorded the attempt as failed and routes the unit: %v", e.Unit, e.Err)
}

func (e *PromptRefusedError) Unwrap() error { return e.Err }

// errPromptNotRendered is a render whose failure the render itself journaled
// (an Unavailable input, a definition error, an off-candidates selector).
var errPromptNotRendered = fmt.Errorf("%w: the prompt cannot be rendered: see the journal", ErrRejected)

// refuseUnbuilt settles the attempt of unit u when its first fetch failed
// because the engine refuses to build its prompt. Before the claim nothing
// expires (a slow child loses no work), so a refusal of the engine's own that
// left no record would be offered again without end: the same state builds
// the same prompt. Only typed refusals settle:
//   - a render that journaled its own failure is settled already;
//   - a PromptOverflowError or a definition error: the fetching child claims
//     the unit, and the attempt fails Blocked with err as its reason (a
//     definition error halts, as failErr does). The failure skips the
//     state's backoff schedule: waiting changes nothing the build reads.
//
// Any other error (I/O allocating the result path or writing the prompt, a
// changed definition) is no refusal of the unit: it is returned as it is, the
// unit stays handed, and a later fetch or re-offer tries again.
func (c *cycle) refuseUnbuilt(in *instance, u *unit, name string, who harness.Caller, err error) error {
	var overflow *PromptOverflowError
	switch {
	case errors.Is(err, errPromptNotRendered):
		c.driveAfterDecision(in)
		return &PromptRefusedError{Unit: name, Err: err}
	case !errors.As(err, &overflow) && !definitionError(err):
		return err
	}
	if u.State == UnitHanded {
		if e := c.emit(in, JournalAttemptStarted, 0, AttemptStartedData{Name: name, Harness: who.Harness, Session: who.Session, Agent: who.Agent, Root: who.Root, Env: who.FromEnv}); e != nil {
			return errors.Join(err, e)
		}
	}
	var e error
	if definitionError(err) {
		e = c.halt(in, "definition error: "+err.Error())
	} else {
		e = c.failAs(in, in.node(), Blocked, []string{err.Error()}, "", failRefusal)
	}
	if e != nil {
		return errors.Join(err, e)
	}
	c.driveAfterDecision(in)
	return &PromptRefusedError{Unit: name, Err: err}
}

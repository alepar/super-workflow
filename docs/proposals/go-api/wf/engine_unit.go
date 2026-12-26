package wf

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// UnitState is the closed set of states of one unit: one agent attempt.
type UnitState int

// Unit states.
const (
	UnitPending UnitState = iota + 1
	UnitHanded
	UnitStarted
	UnitRunning
	UnitStalled
	UnitDone
	UnitFailed
	UnitLost
	UnitWithdrawn
	UnitWaiting
	UnitHeld
)

var unitStateNames = [...]string{
	UnitPending:   "pending",
	UnitHanded:    "handed",
	UnitStarted:   "started",
	UnitRunning:   "running",
	UnitStalled:   "stalled",
	UnitDone:      "done",
	UnitFailed:    "failed",
	UnitLost:      "lost",
	UnitWithdrawn: "withdrawn",
	UnitWaiting:   "waiting",
	UnitHeld:      "held",
}

// String returns the lower-case state name.
func (s UnitState) String() string {
	if s >= 1 && int(s) < len(unitStateNames) {
		return unitStateNames[s]
	}
	return fmt.Sprintf("UnitState(%d)", int(s))
}

// live reports whether the unit holds an agent: handed, started, running or
// stalled.
func (s UnitState) live() bool {
	return s == UnitHanded || s == UnitStarted || s == UnitRunning || s == UnitStalled
}

// claimed reports whether the unit has been claimed: started, running or
// stalled.
func (s UnitState) claimed() bool { return s >= UnitStarted && s <= UnitStalled }

// terminal reports whether the unit has settled.
func (s UnitState) terminal() bool {
	return s == UnitDone || s == UnitFailed || s == UnitWithdrawn
}

// unit is the dispatch record of one agent attempt inside the fold.
//
// Owns: the stable name (instance path, item key, seat or state, then
// "#attempt", produced by one naming function and journaled in handed_out); the
// state (pending, handed, started, running, stalled, done, failed, lost,
// withdrawn or waiting); the claim (harness, session, agent, transcript); the
// hand-out, start, fetch and last-heartbeat stamps; the per-state lost counts
// and the predecessor line; and, on runState, the run-wide name index: name to
// instance and attempt, the retired names, and the name-to-token map that keeps
// Submit working.
// Hides: how a name maps to the internal token, and which transitions are
// legal. A claim is refused unless the unit is handed, or its metadata is
// compatible with the existing claim. Below the lost cap, lost returns the unit to pending at attempt+1 with
// no retry spent. At the cap, attempt_lost with cause "lost cap" settles the
// attempt failed.
// Does not: read a clock or a transcript, or decide an expiry. Transitions
// happen only in runState.apply, from journaled records. Expiries come from
// deadline, and the Engine journals them.
// Relationships: composed into instance beside Token, Issued and Lease (which
// the existing verbs still read until they move over). The Engine verbs and the
// status rows read it. Dependencies point from the Engine to runState to the
// unit.
// Lifecycle: rebuilt by every fold. It lives for one locked cycle and is never
// shared across goroutines.
// Errors: a name that was never handed out, a retired name, or a unit claimed by
// another live agent becomes ErrRejected (exit 4). Callers never compare tokens
// or names themselves.
// Extend by: a new state is one UnitState value plus its apply cases; callers
// never compare tokens or names, and only apply changes a unit's state.
type unit struct {
	Packet *PromptPacket `json:",omitempty"`
	// Served are the pages of the packet's feed the engine has served, and
	// Cursor the page it served last: the next fetch gets the one after it.
	Served        map[int]bool  `json:",omitempty"`
	Cursor        int           `json:",omitempty"`
	PageFetchedAt time.Time     `json:",omitzero"`
	Name          string        `json:",omitempty"`
	State         UnitState     `json:",omitempty"`
	Attempt       int           `json:",omitempty"` // the instance attempt this unit runs
	Token         string        `json:",omitempty"`
	Claim         *unitClaim    `json:",omitempty"`
	HandedAt      time.Time     `json:",omitzero"` // stamps are the records' At, never a clock
	HandExpires   time.Time     `json:",omitzero"`
	StartedAt     time.Time     `json:",omitzero"`
	FetchedAt     time.Time     `json:",omitzero"`
	Bodies        []string      `json:",omitempty"` // the instruction bodies its prompt fetches delivered (E1), each a path the child is told to read
	Whole         bool          `json:",omitempty"` // a fetch handed it the whole prompt (prompt --json)
	BeatAt        time.Time     `json:",omitzero"`
	StalledAt     time.Time     `json:",omitzero"` // UnitStalled: when the engine reported it
	AskedAt       time.Time     `json:",omitzero"` // UnitStalled: when next last asked the stall question (zero: not yet)
	LeaseExpires  time.Time     `json:",omitzero"`
	Unprogressed  int           `json:",omitempty"` // the coordinator's active answers, one per stall episode, with no engine event from the child between them (HeartbeatData.Unprogressed)
	Answered      bool          `json:",omitempty"` // the coordinator answered active since the last stall report: the episode is counted
	Asks          int           `json:",omitempty"` // UnitStalled: how many times next asked this episode's question
	Observed      string        `json:",omitempty"` // the coordinator's latest heartbeat active --note on this attempt (HeartbeatData.Note)
	RestartedAt   time.Time     `json:",omitzero"`  // the latest attempt_started on the already claimed unit
	Predecessor   string        `json:",omitempty"` // the retired name this attempt replaced
	BoundCaller   *Claim        `json:",omitempty"`
	Bound         string        `json:",omitempty"` // the claim token bound by the first tokened prompt fetch
	Offered       []string      `json:",omitempty"` // the claim tokens this unit's handed_out records minted
	Output        string        `json:",omitempty"` // the allocated result path its hand-out recorded, relative to out/
	Held          *UnitHeldData `json:",omitempty"` // UnitHeld: why a blocked failure holds it
	HandSession   string        `json:",omitempty"` // the coordinator session the latest hand-out went to
	HandSegment   int64         `json:",omitempty"` // the harness segment (its start seq) the latest hand-out was made in
	HandCall      int64         `json:",omitempty"` // the next call of the latest hand-out (HandedOutData.Call)
	Unstarted     string        `json:",omitempty"` // the Cause of the latest never-started note since the latest hand-out: a re-list with the same evidence journals no other
	Reoffers      int           `json:",omitempty"` // hand-outs again to the same coordinator session while unclaimed; history only, nothing is capped by it
	SessionSince  time.Time     `json:",omitzero"`  // the first hand-out to the latest coordinator session
	// Origins maps each claim token in Offered to the coordinator session and
	// next call (its recorded Call, 0 before hand-outs had one) of the
	// hand-out that minted it: a fetch credits the offer whose token it
	// presented, not the latest one.
	Origins map[string]offerOrigin `json:",omitempty"`
	// HandHarness and HandRoot are the harness and the records root of the
	// coordinator the latest hand-out went to, from its environment at next:
	// where the child's records are read for usage and liveness, and what a
	// caller of another harness is noted against. FirstHandedAt is the unit's
	// first hand-out: a child of any of its offers started after it.
	HandHarness   string    `json:",omitempty"`
	HandRoot      string    `json:",omitempty"`
	FirstHandedAt time.Time `json:",omitzero"`
	// ChildHarness is the harness the latest hand-out dispatched the unit
	// to when it is not the coordinator's (HandOutSpawn.Harness): its child
	// is a headless process of it, and its caller is expected to be of it.
	ChildHarness string `json:",omitempty"`
	// Headless is the spawn verb's latest start of the unit's headless
	// child (headless_started), nil before one.
	Headless   *HeadlessStartedData `json:",omitempty"`
	HeadlessAt time.Time            `json:",omitzero"` // when it was started (the record's At)
	// Recovery is the open recovery offer of a claimed child that ended
	// without done (F1): the attempt stays open until the coordinator answers.
	Recovery *RecoveryOfferedData `json:",omitempty"`
	// RecoveryAnswer is the coordinator's answer to that offer, journaled and
	// not yet applied (its degraded record and its loss or failure follow);
	// ResumedAt is the transcript's mtime when it answered resume, so the same
	// end is not offered again before the child writes.
	RecoveryAnswer string `json:",omitempty"`
	RecoveryCause  string `json:",omitempty"` // the answered offer's cause
	RecoveryEnded  string `json:",omitempty"` // the answered offer's headless end kind (e.g. "limit")
	RecoveryClass  string `json:",omitempty"` // give-up: operator-chosen OutcomeClass override
	// RecoveryRecorded: the answer's degraded record is journaled; the
	// answer stays pending until its loss or failure is.
	RecoveryRecorded bool   `json:",omitempty"`
	ResumedAt        string `json:",omitempty"`
	ResumeText       string `json:",omitempty"` // resume: extra operator text for the resumed child
	// PendingResume is set after RecoveryAnswered(resume) on a headless child
	// until the replacement headless process starts (HeadlessStartedData with
	// ResumeOf != "").
	PendingResume *headlessResumePending `json:",omitempty"`
	// ResumeClaim is the latest hand-out claim token minted to spawn the
	// PendingResume launch; "" while queued and not yet handed out.
	ResumeClaim string `json:",omitempty"`
	// launchCause records why this unit attempt was launched, pinned at creation
	// (unexported so it stays out of runState.digest(), mirrored in cachedInstance).
	launchCause LaunchCause
}

type headlessResumePending struct {
	Session    string              `json:",omitempty"`
	Prior      HeadlessStartedData `json:",omitempty"`
	ResumeText string              `json:",omitempty"`
}

// awaitingHandOutSpawn reports whether u has a live hand-out waiting for its
// child (or resumed headless child) to be spawned or claimed.
func awaitingHandOutSpawn(u *unit) bool {
	return u != nil && (u.State == UnitHanded || (u.State.claimed() && u.PendingResume != nil && u.ResumeClaim != ""))
}

type unitClaim struct {
	Harness, Session, Agent, Transcript string
	Context                             ContextMode
	Root                                string `json:",omitempty"`
	Env                                 bool   `json:",omitempty"` // a prompt fetch read the child's environment
}

// merge adds missing ownership metadata; an established value cannot change.
func (cl unitClaim) merge(add unitClaim) (unitClaim, bool) {
	for _, field := range []struct {
		old  *string
		next string
	}{
		{&cl.Harness, add.Harness}, {&cl.Session, add.Session},
		{&cl.Agent, add.Agent}, {&cl.Transcript, add.Transcript},
		{(*string)(&cl.Context), string(add.Context)}, {&cl.Root, add.Root},
	} {
		if field.next == "" {
			continue
		}
		if *field.old != "" && *field.old != field.next {
			return unitClaim{}, false
		}
		*field.old = field.next
	}
	cl.Env = cl.Env || add.Env
	return cl, true
}

// offer records a claim token a hand-out of u minted; empty (an old record) is
// none.
func (u *unit) offer(claim, session string, call, segment int64, spawn *HandOutSpawn) {
	if claim != "" {
		u.Offered = append(u.Offered, claim)
		if u.Origins == nil {
			u.Origins = map[string]offerOrigin{}
		}
		origin := offerOrigin{Session: session, Call: call, Segment: segment}
		if spawn != nil {
			origin.ErrLog = spawn.ErrLog
			if spawn.TemplateTarget != nil || spawn.ModelClass != "" || spawn.Model != "" || spawn.Effort != "" {
				sp := *spawn
				origin.Spawn = &sp
			}
		}
		u.Origins[claim] = origin
	}
}

// offerOrigin is the coordinator session, next call and harness segment of
// one hand-out.
type offerOrigin struct {
	Session string        `json:",omitempty"`
	Call    int64         `json:",omitempty"`
	Segment int64         `json:",omitempty"`
	ErrLog  string        `json:",omitempty"` // the stderr file the hand-out chose, "" when its adapter has none
	Spawn   *HandOutSpawn `json:",omitempty"` // recorded launch for a template offer
}

// errLogOf is the stderr file the hand-out that minted token recorded.
func (u *unit) errLogOf(token string) string { return u.Origins[token].ErrLog }

// childHarness is the harness a handed_out record dispatched its unit to
// when it is not the coordinator's.
func (d *HandedOutData) childHarness() string {
	if d.Spawn == nil {
		return ""
	}
	return d.Spawn.Harness
}

// conflict names the first field of add that contradicts cl.
func (cl unitClaim) conflict(unit string, add unitClaim) string {
	for _, f := range []struct{ name, old, next string }{
		{"harness", cl.Harness, add.Harness}, {"session", cl.Session, add.Session},
		{"agent", cl.Agent, add.Agent}, {"transcript", cl.Transcript, add.Transcript},
		{"context", string(cl.Context), string(add.Context)},
	} {
		if f.next != "" && f.old != "" && f.old != f.next {
			return fmt.Sprintf("conflicting metadata for unit %s: %s %q is already attached, not %q", unit, f.name, f.old, f.next)
		}
	}
	return "conflicting metadata for unit " + unit
}

// wave claims deliver prompts inline and deliberately have no transcript.
func (u *unit) waveClaim() bool {
	return u.Claim != nil && *u.Claim == (unitClaim{Harness: waveSession, Session: waveSession, Agent: waveSession})
}

// unitRef is one entry of the run-wide name index.
type unitRef struct {
	Instance, State string
	Attempt         int
}

// initIndex allocates the name index; the fold calls it before writing.
func (st *runState) initIndex() {
	if st.names == nil {
		st.names, st.retired, st.nameToken = map[string]unitRef{}, map[string]bool{}, map[string]string{}
		st.endedUnits = map[string]endedUnit{}
		st.acceptedClaims = map[string]acceptedClaim{}
		st.failedClaims = map[string]failedClaim{}
	}
}

// acceptedClaim is a unit whose done was accepted, keyed by its bound claim.
type acceptedClaim struct {
	Name string
}

// failedClaim is a unit that ended failed, keyed by its bound claim, and the
// class and reasons of the record that ended it.
type failedClaim struct {
	Name           string
	Class          OutcomeClass
	Reasons        []string
	ApprovalAction string
}

// noteFailedClaim records u's bound claim as ended by its child's own failed
// (a ChildFailed record; unmarked and older records never qualify); the
// caller ends the unit right after.
func (st *runState) noteFailedClaim(u *unit, class OutcomeClass, reasons []string) {
	if u.Bound == "" {
		return
	}
	st.initIndex()
	st.failedClaims[u.Bound] = failedClaim{Name: u.Name, Class: class, Reasons: reasons}
}

// addUnitTokens records tokens spent by the named unit's attempt.
func (st *runState) addUnitTokens(name string, n int) {
	if st.unitTokens == nil {
		st.unitTokens = map[string]int{}
	}
	st.unitTokens[name] += n
}

// unitPath is the instance's name segments below the root, built from what
// each instance on the way down recorded (its spawning state, entry, key and
// generation), never read back out of its id. A Sub child is "<state>" on
// the first entry and "<state>.<entry>" after; a Map child is
// "<state>/<key>" (the key escaped as in its id, idKey) on the first entry
// and generation, and "<state>[<key>]" with "~<gen>" and ".<entry>" after,
// the spellings unit names have always had.
func (st *runState) unitPath(in *instance) string {
	var segs []string
	for x := in; x != nil && x.ID != ""; x = st.insts[x.Parent] {
		parent := st.insts[x.Parent]
		if parent == nil {
			break
		}
		segs = append(segs, unitSegment(parent, parent.def.find(x.Spawner), x))
	}
	slices.Reverse(segs)
	return strings.Join(segs, "/")
}

// within reports whether instance id is ancestor or below it, by the
// recorded parents (an unknown id is within nothing).
func (st *runState) within(id, ancestor string) bool {
	for x := st.insts[id]; x != nil; x = st.insts[x.Parent] {
		if x.ID == ancestor {
			return true
		}
		if x.ID == "" {
			return false
		}
	}
	return false
}

// unitSegment is x's segment of a unit path, x spawned by parent's state n.
// An id the current constructors did not mint (a journal from before them:
// "kid-1") is its own segment, as it always was.
func unitSegment(parent *instance, n *node, x *instance) string {
	isMap := n != nil && isKeyedChildKind(n)
	minted := subSegment(x.Spawner, x.Entry)
	if isMap {
		minted = mapSegment(x.Spawner, x.Key, x.gen, x.Entry)
	}
	if prefix := childPrefix(parent); x.ID != prefix+minted {
		if seg, ok := strings.CutPrefix(x.ID, prefix); ok {
			return seg
		}
		return x.ID
	}
	switch {
	case !isMap && x.Entry > 1:
		return x.Spawner + "." + strconv.Itoa(x.Entry)
	case !isMap:
		return x.Spawner
	case x.gen <= 1 && x.Entry <= 1:
		return x.Spawner + "/" + idKey(x.Key)
	}
	seg := x.Spawner + "[" + idKey(x.Key) + "]"
	if x.gen > 1 {
		seg += "~" + strconv.Itoa(x.gen)
	}
	if x.Entry > 1 {
		seg += "." + strconv.Itoa(x.Entry)
	}
	return seg
}

// unitName is the stable name of the next unit of in at its current state:
// the instance path, "/", the state, "#", and the smallest ordinal k >= 1 whose
// name is not yet in the name index (so revisits and reissues never reuse a
// name). The instance path drops the root, turns a Map child's "<state>[<key>]"
// segment into "<state>/<key>" and a Sub child's "<state>#<n>" into "<state>"
// (n == 1) or "<state>.<n>".
func (st *runState) unitName(in *instance) string {
	base := in.Cur
	if p := st.unitPath(in); p != "" {
		base = p + "/" + in.Cur
	}
	for k := 1; ; k++ {
		name := base + "#" + strconv.Itoa(k)
		if _, used := st.names[name]; !used && !st.retired[name] {
			return name
		}
	}
}

// unitByName finds the live unit called name. A retired or unknown name is
// not found.
func (st *runState) unitByName(name string) (*instance, *unit, bool) {
	ref, ok := st.names[name]
	if !ok || st.retired[name] {
		return nil, nil, false
	}
	in := st.insts[ref.Instance]
	if in == nil || in.Unit == nil || in.Unit.Name != name {
		return nil, nil, false
	}
	return in, in.Unit, true
}

// nameUsed reports whether name is in the index or retired.
func (st *runState) nameUsed(name string) bool {
	_, used := st.names[name]
	return used || st.retired[name]
}

// awaitsHandOut reports whether the instance has an open agent instruction
// whose unit is not handed out yet: it has none, it is pending (fresh or a
// lost reissue), or the previous attempt's unit settled and the instruction
// was reissued under a new token.
func (in *instance) awaitsHandOut() bool {
	if in.Phase != phaseIssued || in.Issued == nil || in.Settled {
		return false
	}
	u := in.Unit
	return u == nil || u.State == UnitPending || (u.State.terminal() && u.Token != in.Token)
}

// tokenForName is the internal token a live unit name maps to.
func (st *runState) tokenForName(name string) (string, bool) {
	if _, _, ok := st.unitByName(name); !ok {
		return "", false
	}
	tok, ok := st.nameToken[name]
	return tok, ok
}

// endedUnit is what a retired name keeps: its final state, claim, and hand-out
// context so a late wf started or post-settlement TranscriptResolver harvest
// can still attach metadata and usage to it.
type endedUnit struct {
	State        string
	Claim        unitClaim
	Headless     *HeadlessStartedData `json:",omitempty"`
	Backoff      bool                 // old engines could journal liveness after this retirement
	Bound        string               `json:",omitempty"`
	HandedAt     time.Time            `json:",omitzero"`
	HandHarness  string               `json:",omitempty"`
	HandSession  string               `json:",omitempty"`
	HandRoot     string               `json:",omitempty"`
	ErrLog       string               `json:",omitempty"`
	ChildHarness string               `json:",omitempty"`
}

// retire takes a unit's name out of use for good. A unit that was claimed and
// ended (state non-empty) keeps its claim and hand-out context.
func (st *runState) retire(u *unit, state string) {
	if u.Name == "" {
		return
	}
	st.initIndex()
	st.retired[u.Name] = true
	if state != "" && u.Claim != nil {
		bound := u.Bound
		if bound == "" && len(u.Offered) > 0 {
			bound = u.Offered[len(u.Offered)-1]
		}
		handedAt := u.HandedAt
		if !u.FirstHandedAt.IsZero() && len(u.Offered) > 1 {
			handedAt = u.FirstHandedAt
		}
		st.endedUnits[u.Name] = endedUnit{
			State:        state,
			Claim:        *u.Claim,
			Headless:     effectiveHeadlessOf(u),
			Bound:        bound,
			HandedAt:     handedAt,
			HandHarness:  u.HandHarness,
			HandSession:  handParent(u, bound),
			HandRoot:     u.HandRoot,
			ErrLog:       u.errLogOf(bound),
			ChildHarness: u.ChildHarness,
		}
	}
}

// endUnit settles the instance's unit as to (UnitDone, UnitFailed or
// UnitWithdrawn) and
// retires its name. It does nothing when there is no unit or it already
// settled.
func (in *instance) endUnit(st *runState, to UnitState) {
	if in.Unit == nil || in.Unit.State.terminal() {
		return
	}
	in.Unit.Recovery, in.Unit.RecoveryAnswer, in.Unit.RecoveryRecorded = nil, "", false // an open offer ends with its unit
	in.Unit.State = to
	st.retire(in.Unit, to.String())
	in.Unit.PendingResume, in.Unit.ResumeClaim = nil, ""
}

// historicalBackoffLiveness recognizes records older engines could append after
// backoff left a claimed unit live. They must not revive that retired unit or
// affect its replacement. Public verbs still require a live claim.
func (st *runState) historicalBackoffLiveness(data any) bool {
	var name string
	switch d := data.(type) {
	case *HeartbeatData:
		name = d.Name
	case *AttemptStartedData:
		name = d.Name
	case *PromptFetchedData:
		name = d.Name
	case *AttemptLostData:
		name = d.Name
	case *RecoveryOfferedData:
		name = d.Unit
	case *RecoveryAnsweredData:
		name = d.Unit
	default:
		return false
	}
	return st.endedUnits[name].Backoff
}

// applyUnit folds the dispatch records. It returns false when d is not one.
func (st *runState) applyUnit(r JournalRecord, in *instance, data any) (bool, error) {
	switch d := data.(type) {
	case *HandedOutData:
		if in.Phase != phaseIssued || d.Token != in.Token {
			return true, corrupt(r, "handed_out %q does not match the open instruction", d.Name)
		}
		st.initIndex()
		st.noteChildSession(harness.SpawnSession(d.Harness, d.Claim))
		if d.Session != "" || d.Harness != "" {
			if st.coordinators == nil {
				st.coordinators = map[string]string{}
			}
			st.coordinators[d.Session] = d.Harness
			st.noteCoordinator(d.Session)
			if d.Session != "" {
				if st.lastCoordinator != d.Session {
					st.lastCoordinator = d.Session
					st.lastCoordProgram = false
				}
				if st.coordLastAt == nil {
					st.coordLastAt = map[string]time.Time{}
				}
				st.coordLastAt[d.Session] = r.At
			}
		}
		if u := in.Unit; u != nil && u.State == UnitHanded && u.Name == d.Name {
			// A re-offer: the hand-out window closed before any claim, so the
			// same unit is handed out again under the same name.
			if d.Session != "" && d.Session == u.HandSession {
				u.Reoffers++
			} else {
				u.Reoffers, u.SessionSince = 0, r.At // a new coordinator's first offer
			}
			u.HandedAt, u.HandExpires, u.HandSession, u.HandCall = r.At, d.Expires, d.Session, d.call(r)
			u.Unstarted = "" // a new offer: its evidence starts over
			u.HandSegment = st.countHandOut(d)
			u.HandHarness, u.HandRoot = d.Harness, d.Root
			u.ChildHarness, u.Headless = d.childHarness(), nil
			if d.Output != "" {
				u.Output = d.Output
			}
			u.offer(d.Claim, d.Session, d.Call, u.HandSegment, d.Spawn)
			return true, nil
		}
		if u := in.Unit; u != nil && u.State.claimed() && u.Name == d.Name && u.PendingResume != nil {
			// A hand-out for a queued headless resume: keep the unit's claim,
			// bound token, attempt and output path intact while minting a fresh
			// spawn claim token for the resumed process.
			if d.Session != "" && d.Session == u.HandSession {
				u.Reoffers++
			} else {
				u.Reoffers, u.SessionSince = 0, r.At
			}
			u.HandedAt, u.HandExpires, u.HandSession, u.HandCall = r.At, d.Expires, d.Session, d.call(r)
			u.Unstarted = ""
			u.HandSegment = st.countHandOut(d)
			u.HandHarness, u.HandRoot = d.Harness, d.Root
			if ch := d.childHarness(); ch != "" {
				u.ChildHarness = ch
			}
			u.Headless = nil
			u.ResumeClaim = d.Claim
			u.offer(d.Claim, d.Session, d.Call, u.HandSegment, d.Spawn)
			return true, nil
		}
		if _, used := st.names[d.Name]; used || st.retired[d.Name] {
			return true, corrupt(r, "unit name %q already used", d.Name)
		}
		pred := ""
		if in.Unit != nil {
			switch {
			case in.Unit.State == UnitPending:
				pred = in.Unit.Predecessor
			case !in.Unit.State.terminal():
				return true, corrupt(r, "handed_out %q over a %s unit", d.Name, in.Unit.State)
			}
		}
		in.Unit = &unit{Name: d.Name, State: UnitHanded, Attempt: in.Attempt, Token: d.Token,
			HandedAt: r.At, HandExpires: d.Expires, Predecessor: pred, Output: d.Output, HandSession: d.Session,
			HandHarness: d.Harness, HandRoot: d.Root, ChildHarness: d.childHarness(), FirstHandedAt: r.At, SessionSince: r.At, HandCall: d.call(r), HandSegment: st.countHandOut(d),
			launchCause: cmp.Or(in.nextLaunchCause, LaunchCauseInitial)}
		in.Unit.offer(d.Claim, d.Session, d.Call, in.Unit.HandSegment, d.Spawn)
		st.names[d.Name] = unitRef{Instance: in.ID, State: in.Cur, Attempt: in.Attempt}
		st.nameToken[d.Name] = d.Token
	case *HeadlessStartedData:
		_, u, ok := st.unitByName(d.Name)
		if !ok || !slices.Contains(u.Offered, d.Claim) {
			return true, corrupt(r, "headless_started: no live unit %q offered with claim %s", d.Name, d.Claim)
		}
		hs := *d
		u.Headless, u.HeadlessAt = &hs, r.At
		if d.ResumeOf != "" {
			if d.Pid > 0 {
				if o, ok := u.Origins[d.Claim]; ok && o.Session != "" && o.Call != 0 {
					st.noteFetchedCall(o.Session, o.Call)
				}
			}
			u.PendingResume = nil
			u.ResumeClaim = ""
			u.RestartedAt = r.At
			u.Unprogressed = 0
			if !d.LeaseExpires.IsZero() {
				u.LeaseExpires = d.LeaseExpires
			}
			if u.State == UnitStalled {
				u.State = UnitRunning
			}
		}
	case *AttemptStartedData:
		_, u, ok := st.unitByName(d.Name)
		if !ok {
			return true, corrupt(r, "attempt_started: no live unit %q", d.Name)
		}
		switch {
		case u.State == UnitHanded:
			u.State = UnitStarted
			u.Claim = &unitClaim{Harness: d.Harness, Session: d.Session, Agent: d.Agent, Transcript: d.Transcript, Context: d.Context, Root: d.Root, Env: d.Env}
			u.StartedAt, u.LeaseExpires = r.At, d.Expires
		case u.State.claimed() && u.Claim != nil:
			merged, ok := u.Claim.merge(unitClaim{Harness: d.Harness, Session: d.Session, Agent: d.Agent, Transcript: d.Transcript, Context: d.Context, Root: d.Root, Env: d.Env})
			if !ok {
				return true, corrupt(r, "attempt_started: conflicting ownership for unit %q", d.Name)
			}
			u.Claim = &merged
			u.RestartedAt = r.At
			u.Unprogressed = 0 // the child's started: an engine event from it
		default:
			return true, corrupt(r, "attempt_started: unit %q is %s", d.Name, u.State)
		}
	case *PromptFetchedData:
		_, u, ok := st.unitByName(d.Name)
		if !ok || !u.State.claimed() {
			return true, corrupt(r, "prompt_fetched: no started unit %q", d.Name)
		}
		if d.Packet != nil {
			if d.Packet.Run != r.Run || d.Packet.Unit != d.Name || d.Packet.Attempt != in.Attempt {
				return true, corrupt(r, "prompt packet belongs to another run, unit or attempt")
			}
			if len(d.Packet.Pages) == 0 {
				return true, corrupt(r, "invalid prompt packet pages")
			}
			// A flat feed replaces a packet an earlier engine recorded in
			// the paged shape; nothing else changes a unit's packet.
			if u.Packet != nil && u.Packet.Digest != d.Packet.Digest && (u.Packet.Feed == promptFeed || d.Packet.Feed != promptFeed) {
				return true, corrupt(r, "prompt packet changed")
			}
			u.Packet, u.Served, u.Cursor = d.Packet, nil, 0
		}
		if d.Page > 0 {
			if u.Packet == nil || d.PacketDigest != u.Packet.Digest {
				return true, corrupt(r, "prompt page digest mismatch")
			}
			// A page of the earlier paged shape is a sign of life only.
			if feedOf(u) != nil {
				if d.Page > len(u.Packet.Pages) {
					return true, corrupt(r, "prompt page out of range")
				}
				if u.Served == nil {
					u.Served = map[int]bool{}
				}
				u.Served[d.Page], u.Cursor = true, d.Page
			}
			u.PageFetchedAt = r.At
		}
		// The fetch that binds a token credits the offer that minted it. A
		// tokenless fetch (a person's, a library's, an old record), a token no
		// hand-out recorded, or one minted by a hand-out from before Call
		// (whose call is not known) credits nothing.
		if o, ok := u.Origins[d.Claim]; ok && u.Bound == "" && d.Claim != "" && o.Session != "" && o.Call != 0 {
			st.noteFetchedCall(o.Session, o.Call)
		}
		u.FetchedAt = r.At
		u.Unprogressed = 0 // a fetch is the child's own sign of life
		u.Whole = u.Whole || d.Whole
		if d.PromptDir != "" {
			if body := filepath.Join(d.PromptDir, promptBodyFile); !slices.Contains(u.Bodies, body) {
				u.Bodies = append(u.Bodies, body)
			}
		}
		if u.Bound == "" && d.Claim != "" {
			u.Bound = d.Claim
			u.BoundCaller = d.Caller
		}
		// A fetch is a sign of life: it starts a started unit, and a re-fetch
		// of a bound unit (held to its bound token, so it is the child's own;
		// its record names no claim) answers a stalled unit's question.
		if u.State == UnitStarted || u.State == UnitStalled && u.Bound != "" {
			u.State = UnitRunning
		}
	case *HeartbeatData:
		_, u, ok := st.unitByName(d.Name)
		if !ok || !u.State.claimed() {
			return true, corrupt(r, "heartbeat: no started unit %q", d.Name)
		}
		switch d.Status {
		case "active":
			if d.By == "transcript" {
				// A transcript write: the unit is alive, but writing says
				// nothing of whether it fetched its prompt, so a started unit
				// keeps its spawn window.
				if u.State == UnitStalled {
					u.State = UnitRunning
				}
			} else {
				u.State = UnitRunning
			}
			switch d.By {
			case "coordinator":
				u.Unprogressed, u.Answered = d.Unprogressed, true
				if d.Note != "" {
					u.Observed = d.Note
				}
			case "transcript":
				// A harness's file moved: liveness, not an engine event from
				// the child (rule 5), so the count runs on.
			default:
				u.Unprogressed = 0 // the child's own verb: progress
			}
			u.BeatAt = r.At
			if !d.Written.IsZero() {
				u.BeatAt = d.Written
			}
			if !d.Expires.IsZero() {
				u.LeaseExpires = d.Expires
			}
		case "stalled":
			if u.State != UnitStarted && u.State != UnitRunning {
				return true, corrupt(r, "heartbeat: stalled unit %q is %s", d.Name, u.State)
			}
			u.State, u.StalledAt, u.AskedAt = UnitStalled, r.At, time.Time{}
			u.Answered, u.Asks = false, 0 // a new stall episode
		case "asked":
			if u.State != UnitStalled {
				return true, corrupt(r, "heartbeat: asked about unit %q, which is %s", d.Name, u.State)
			}
			u.AskedAt = r.At
			u.Asks++
		case "died":
			u.BeatAt = r.At
		default:
			return true, corrupt(r, "heartbeat: status %q", d.Status)
		}
	case *AttemptLostData:
		_, u, ok := st.unitByName(d.Name)
		if !ok || !u.State.live() {
			return true, corrupt(r, "attempt_lost: no live unit %q", d.Name)
		}
		openRefusals := in.Refusals
		wasClaimed := u.State.claimed()
		if d.Cause != LostCauseFork { // a fork's orphan is not this run's loss
			st.recordRetiredHeadless(u)
			if d.UnitUsage != nil && wasClaimed && u.Claim != nil && !u.waveClaim() {
				st.recordUnitUsageWith(in, u, *d.UnitUsage, UnitOutcomeLost, openRefusals, r.At, false)
			}
			if d.Cause != LostCauseStopped {
				if in.Lost == nil {
					in.Lost = map[string]int{}
				}
				in.Lost[u.State.String()]++
			}
		}
		u.Recovery, u.RecoveryAnswer, u.RecoveryRecorded = nil, "", false
		u.PendingResume, u.ResumeClaim = nil, ""
		in.LastRefusedUnit = ""
		if d.Cause == LostCauseForkMCPMismatch {
			in.ForkParityFailed = true
		}
		if d.Cause == LostCauseCap {
			in.CapPending = d.Reason
			if in.CapPending == "" {
				in.CapPending = "lost cap: " + d.Name
			}
		}
		if u.State == UnitHanded {
			st.turns-- // a unit lost before its start costs no turn
		}
		if wasClaimed {
			in.nextLaunchCause = LaunchCauseLost
		}
		st.retire(u, "")
		if d.Cause == LostCauseCap {
			u.State = UnitFailed
			return true, nil
		}
		in.Unit = &unit{State: UnitPending, Attempt: in.Attempt + 1, Predecessor: u.Name}
		in.reissue()
	case *WithdrawnData:
		_, u, ok := st.unitByName(d.Name)
		if !ok && in.awaitsHandOut() && !st.nameUsed(d.Name) {
			// Withdrawn before it was ever handed out: the unit exists only
			// now, already settled, under the name it would have been given.
			st.initIndex()
			pred := ""
			if in.Unit != nil {
				pred = in.Unit.Predecessor
			}
			in.Unit = &unit{Name: d.Name, State: UnitWithdrawn, Attempt: in.Attempt, Token: in.Token, Predecessor: pred}
			st.names[d.Name] = unitRef{Instance: in.ID, State: in.Cur, Attempt: in.Attempt}
			st.turns-- // the instruction's turn was never started
			st.retire(in.Unit, "")
			return true, nil
		}
		// A started unit can only be withdrawn once its instance settled for a
		// join while it ran (a late failure).
		if !ok || (u.State != UnitPending && u.State != UnitHanded && !(in.Settled && u.State.claimed())) {
			return true, corrupt(r, "withdrawn: no pending or handed unit %q", d.Name)
		}
		openRefusals := in.Refusals
		if !u.State.claimed() {
			st.turns-- // a unit withdrawn before its start costs no turn
		} else if !st.forkOrphans[d.Name] {
			st.recordRetiredHeadless(u)
			if d.UnitUsage != nil && u.Claim != nil && !u.waveClaim() {
				st.recordUnitUsageWith(in, u, *d.UnitUsage, UnitOutcomeWithdrawn, openRefusals, r.At, false)
			}
		}
		u.State = UnitWithdrawn
		st.retire(u, "")
		u.PendingResume, u.ResumeClaim = nil, ""
	case *UnitHeldData:
		u := in.Unit
		if u == nil {
			u = &unit{Name: d.Name, Attempt: in.Attempt, Token: in.Token, launchCause: cmp.Or(in.nextLaunchCause, LaunchCauseInitial)}
			in.Unit = u
		}
		if u.State.terminal() {
			return true, corrupt(r, "unit_held: unit %q is %s", u.Name, u.State)
		}
		openRefusals := in.Refusals
		if d.ApprovalAction != "" {
			d.approvalHold = r.Seq
			if u.Bound != "" {
				st.initIndex()
				st.failedClaims[u.Bound] = failedClaim{Name: u.Name, ApprovalAction: d.ApprovalAction}
			}
		}
		if u.Claim != nil && !u.waveClaim() {
			st.recordRetiredHeadless(u)
			if d.UnitUsage != nil {
				st.recordUnitUsageWith(in, u, *d.UnitUsage, UnitOutcomeHeld, openRefusals, r.At, false)
			}
		}
		u.State, u.Held = UnitHeld, d
		in.LastRefusedUnit = ""
	case *LateVoteData:
		_, u, ok := st.unitByName(d.Name)
		if !ok || !u.State.claimed() {
			return true, corrupt(r, "late_vote: no started unit %q", d.Name)
		}
		openRefusals := in.Refusals
		st.recordRetiredHeadless(u)
		if d.Tokens > 0 {
			st.tokens += d.Tokens
			st.addUnitTokens(d.Name, d.Tokens)
		}
		if d.UnitUsage != nil {
			st.recordUnitUsageWith(in, u, *d.UnitUsage, UnitOutcomeLateVote, openRefusals, r.At, false)
		} else {
			st.recordLegacyUnitUsage(in, u, r.State, UnitOutcomeLateVote, openRefusals, r.At)
		}
		u.State = UnitDone
		st.retire(u, UnitDone.String())
	case *MetadataAttachedData:
		add := unitClaim{Harness: d.Harness, Session: d.Session, Agent: d.Agent, Transcript: d.Transcript, Context: d.Context, Root: d.Root, Env: d.Env}
		agentOnly := d.Resolved && d.Agent != "" && add == (unitClaim{Agent: d.Agent})
		if _, u, ok := st.unitByName(d.Name); ok {
			if d.Tokens > 0 {
				return true, corrupt(r, "metadata_attached: usage for unit %q before it ended", d.Name)
			}
			if u.State == UnitHeld {
				if u.Claim == nil || u.waveClaim() || d.UnitUsage == nil || (add != (unitClaim{}) && !agentOnly) {
					return true, corrupt(r, "metadata_attached: unit %q is %s", d.Name, u.State)
				}
				if agentOnly {
					merged, ok := u.Claim.merge(add)
					if !ok {
						return true, corrupt(r, "metadata_attached: conflicting ownership for unit %q", d.Name)
					}
					u.Claim = &merged
				}
				st.recordRetiredHeadless(u)
				st.recordUnitUsageWith(in, u, *d.UnitUsage, "", 0, r.At, true)
				return true, nil
			}
			if !u.State.claimed() || u.Claim == nil {
				return true, corrupt(r, "metadata_attached: unit %q is %s", d.Name, u.State)
			}
			merged, ok := u.Claim.merge(add)
			if !ok {
				return true, corrupt(r, "metadata_attached: conflicting ownership for unit %q", d.Name)
			}
			u.Claim = &merged
			if !d.Resolved {
				u.RestartedAt = r.At // a late started is a sign of life; the engine's own find is not
				u.Unprogressed = 0
			}
			return true, nil
		}
		e, ok := st.endedUnits[d.Name]
		if !ok {
			if st.retired[d.Name] && d.UnitUsage != nil && d.Tokens == 0 && (add == (unitClaim{}) || agentOnly) {
				snap := *d.UnitUsage
				if snap.SessionID == "" && d.Agent != "" {
					snap.SessionID = d.Agent
				}
				st.recordUnitUsage(snap, r.At, true)
				return true, nil
			}
			return true, corrupt(r, "metadata_attached: no unit %q", d.Name)
		}
		merged, ok := e.Claim.merge(add)
		if !ok {
			return true, corrupt(r, "metadata_attached: conflicting ownership for unit %q", d.Name)
		}
		e.Claim = merged
		st.endedUnits[d.Name] = e
		if d.Tokens > 0 {
			st.tokens += d.Tokens
			st.addUnitTokens(d.Name, d.Tokens)
		}
		if d.UnitUsage != nil {
			snap := *d.UnitUsage
			if snap.SessionID == "" {
				if merged.Agent != "" {
					snap.SessionID = merged.Agent
				} else if e.Headless != nil && e.Headless.Session != "" {
					snap.SessionID = e.Headless.Session
				}
			}
			if snap.Effort == "" && e.Headless != nil {
				snap.Effort = e.Headless.Effort
			}
			st.recordUnitUsage(snap, r.At, true)
		} else {
			if d.Tokens > 0 {
				st.updateLegacyAttachedTokens(d.Name)
			}
			if merged.Agent != "" {
				if prev, has := st.usageUnits[d.Name]; has && prev.SessionID == "" {
					prev.SessionID = merged.Agent
					st.usageUnits[d.Name] = prev
				}
			}
		}
	case *EffectStartedData:
		if in.Cmd == nil || in.Cmd.Seq != d.Intent {
			return true, corrupt(r, "effect_started: no open command intent %d", d.Intent)
		}
		in.Cmd.Started = d
	default:
		return false, nil
	}
	return true, nil
}

// call is the next call d was made in: its Call, else (a record from before
// hand-outs carried one) its own Seq.
func (d *HandedOutData) call(r JournalRecord) int64 {
	if d.Call != 0 {
		return d.Call
	}
	return r.Seq
}

// noteFetchedCall records that a child fetched a unit handed to session in
// the next call call.
func (st *runState) noteFetchedCall(session string, call int64) {
	if st.fetchedCall == nil {
		st.fetchedCall = map[string]int64{}
	}
	if call > st.fetchedCall[session] {
		st.fetchedCall[session] = call
	}
}

// unstarted reports whether u, handed and unclaimed, was passed over by the
// coordinator it went to: a child of a unit handed to that session by a
// later next call fetched its prompt. A coordinator calls next again
// only after starting what it was offered, so a later offer's child running
// while this one never fetched means its spawn was refused or forgotten.
// Siblings of one call are no evidence: a serial spawner may still be
// starting this one. Calls are ordered by journal Seq; nothing here reads a
// clock.
func (st *runState) unstarted(u *unit) bool {
	return awaitingHandOutSpawn(u) && u.HandSession != "" && st.fetchedCall[u.HandSession] > u.HandCall
}

// countHandOut counts d's unit in the harness segment it was handed out in
// (its Segment, else, in a journal from before segments, the current one)
// and returns that segment's start.
func (st *runState) countHandOut(d *HandedOutData) int64 {
	start := d.Segment
	for i := len(st.segments) - 1; i >= 0; i-- {
		s := &st.segments[i]
		if start == 0 || s.Start == start {
			if s.units == nil {
				s.units = map[string]bool{}
			}
			s.units[d.Name] = true
			if s.Harness == "" && d.Session != "" && d.Harness != "" {
				// A segment with no coordinator record binds from its first
				// session-bearing hand-out: a journal from before segments,
				// where a known session resumed with no new record, and a
				// snapshot fork's history, whose coordinator records are
				// notes. A live run writes the record before any hand-out.
				s.Harness, s.Root, s.Session = normalizeHarness(d.Harness), d.Root, d.Session
			}
			return s.Start
		}
	}
	return start
}

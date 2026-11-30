package wf_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/bd"
	"github.com/alepar/super-workflow/docs/proposals/go-api/fsx"
	"github.com/alepar/super-workflow/docs/proposals/go-api/gh"
	"github.com/alepar/super-workflow/docs/proposals/go-api/git"
	"github.com/alepar/super-workflow/docs/proposals/go-api/shell"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// landing is what an effect_result outcome says about the outside system.
// The engine reads it when the same effect comes up again: "never ran" is
// applied again with no Check, "may have landed" is checked by its Key first
// (a NonIdempotent effect goes Uncertain), "landed" is a clean result.
type landing string

const (
	neverRan      landing = "never ran"
	mayHaveLanded landing = "may have landed"
	landed        landing = "landed"
)

// landingOf is the engine's reading of a journaled outcome (mayHaveLanded in
// engine_effects.go: failed and uncertain may have reached the world;
// unavailable and refused never ran).
func landingOf(t *testing.T, outcome string) landing {
	t.Helper()
	switch outcome {
	case "applied", "done":
		return landed
	case "failed", "uncertain":
		return mayHaveLanded
	case "unavailable", "refused":
		return neverRan
	}
	t.Fatalf("outcome %q is not one the engine journals for an apply", outcome)
	return ""
}

// replay is a runtime whose Apply returns one recorded answer: the engine
// then journals the outcome it gives that answer.
type replay struct {
	res json.RawMessage
	err error
}

func (replay) Ops() []string { return []string{"*"} }
func (replay) Read(string, wf.ObservationDesc) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (r replay) Apply(string, wf.ExternalEffect) (json.RawMessage, error) { return r.res, r.err }
func (replay) Check(string, wf.ExternalEffect) (wf.EffectStatus, error) {
	return wf.EffectUnknown, nil
}

// journaledOutcome is the outcome the engine journals for an edge effect of
// adapter.op whose Apply answered (res, err).
func journaledOutcome(t *testing.T, adapter, op string, res json.RawMessage, err error) string {
	t.Helper()
	d := edgeDef(false, wf.ExternalEffect{Adapter: adapter, Op: op, Args: map[string]any{}, Key: wf.KeyOf("pinned")})
	h := newHarness(t, d, replay{res: res, err: err})
	run := h.run(d, nil)
	h.submit(run, h.next(run)[0], `{}`)
	rs := effectResults(t, h, run)
	if len(rs) == 0 {
		t.Fatal("the engine journaled no effect_result")
	}
	return rs[0].Outcome
}

// stubRule is one branch of a stub CLI: when the call's arguments, joined by
// spaces, match the sh case pattern, the stub runs do and exits.
type stubRule struct{ pattern, do string }

// stubCLI writes a script standing in for an adapter's CLI. Every call leaves
// an empty file called.<arg1> and called.<arg1>_<arg2> in the returned
// directory before anything else, so a test can tell which subcommands were
// started. A call no rule matches runs rest.
func stubCLI(t *testing.T, rules []stubRule, rest string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	script := "#!/bin/sh\ntouch '" + dir + "'/called.\"$1\" '" + dir + "'/called.\"$1_$2\" 2>/dev/null\ncase \"$*\" in\n"
	for _, r := range rules {
		script += r.pattern + ")\n" + r.do + "\nexit 0\n;;\nesac\ncase \"$*\" in\n"
	}
	script += "esac\n" + rest + "\n"
	bin = filepath.Join(dir, "stub")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func started(t *testing.T, dir, call string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, "called."+call))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// applyThrough applies e through a registry holding rt, as the engine does.
func applyThrough(t *testing.T, rt wf.AdapterRuntime, ws string, at wf.EffectContext, e wf.ExternalEffect) (json.RawMessage, error) {
	t.Helper()
	reg := wf.NewAdapters()
	if err := reg.Register(rt); err != nil {
		t.Fatal(err)
	}
	return reg.ApplyAt(ws, at, e)
}

// classCase is one row: an adapter's Apply made to answer in one way, the
// outcome the engine journals for that answer, and whether the call that
// writes was started.
type classCase struct {
	name string
	// apply performs the effect and reports the answer and whether the
	// adapter started the call that writes to the outside system.
	apply   func(t *testing.T) (e wf.ExternalEffect, res json.RawMessage, err error, wrote bool)
	outcome string
	class   landing
	wrote   bool
	// pinned is set where the write was started and the outcome still reads
	// "never ran": current behaviour, recorded and not endorsed. The engine
	// applies such an effect again with no Check.
	pinned string
}

const hang = "sleep 5"
const stubTimeout = 300 * time.Millisecond

func lockFailure(what string) string {
	return "echo 'Error: " + what + "' >&2\nexit 1"
}

func bdCases() []classCase {
	key := wf.KeyOf("k")
	showOpen := stubRule{"show*", `echo '[{"id":"x-1","title":"T","status":"open"}]'`}
	c := func(name string, e wf.ExternalEffect, write string, rules []stubRule, outcome string, class landing, wrote bool) classCase {
		return classCase{name: "bd " + name, outcome: outcome, class: class, wrote: wrote,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				bin, dir := stubCLI(t, rules, "echo 'Error: unexpected call' >&2\nexit 1")
				res, err := applyThrough(t, bd.Runtime(bd.Config{Bin: bin, Timeout: stubTimeout}), t.TempDir(), wf.EffectContext{}, e)
				return e, res, err, started(t, dir, write)
			}}
	}
	create := bd.Create(key, bd.Issue{Title: "T"})
	status := bd.UpdateStatus(key, "x-1", bd.InProgress)
	return []classCase{
		c("create: created", create, "create", []stubRule{{"create*", `echo '{"id":"x-1","title":"T"}'`}}, "applied", landed, true),
		{name: "bd create: bd not on PATH", outcome: "unavailable", class: neverRan,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				res, err := applyThrough(t, bd.Runtime(bd.Config{Bin: "no-such-bd-for-this-test"}), t.TempDir(), wf.EffectContext{}, create)
				return create, res, err, false
			}},
		c("create: a NUL in an argument, refused before any call", bd.Create(key, bd.Issue{Title: "T\x00"}), "create", nil, "failed", mayHaveLanded, false),
		c("create: non-zero exit", create, "create", []stubRule{{"create*", lockFailure("validation failed")}}, "failed", mayHaveLanded, true),
		c("create: killed at the adapter's timeout", create, "create", []stubRule{{"create*", hang}}, "uncertain", mayHaveLanded, true),
		c("create: exit 0 with output that does not decode", create, "create", []stubRule{{"create*", "echo created"}}, "failed", mayHaveLanded, true),
		// Once a write starts (or after a write lands), transient lock/timeout
		// diagnostics return ErrUncertain so the engine retries on the
		// Unavailable schedule and asks Check first instead of re-applying blind.
		c("create: non-zero exit naming a lock", create, "create", []stubRule{{"create*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
		c("create: non-zero exit naming bd's own timeout", create, "create", []stubRule{{"create*", lockFailure("lock acquisition timed out")}}, "uncertain", mayHaveLanded, true),
		c("update_status: the read before the write fails transiently", status, "update", []stubRule{{"show*", lockFailure("database is locked")}}, "unavailable", neverRan, false),
		c("update_status: the write names a lock", status, "update", []stubRule{showOpen, {"update*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
		c("close: the write names a lock", bd.Close(key, "x-1", "done"), "close", []stubRule{showOpen, {"close*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
		c("set_metadata: written, then the read back fails transiently", bd.SetMetadata(key, "x-1", map[string]string{"a": "b"}), "update",
			[]stubRule{{"update*", "echo '{}'"}, {"show*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
		c("dep_add: edge added, then the reason write names a lock", bd.DepAdd(key, "x-1", "x-2", "because"), "dep_add",
			[]stubRule{showOpen, {`"dep add"*`, "echo '{}'"}, {"update*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
		c("dep_add_batch: edges added, then the reason write names a lock", bd.DepAddBatch(key, "x-1", []bd.Blocker{{ID: "x-2", Reason: "because"}, {ID: "x-3", Reason: "also"}}), "dep_add",
			[]stubRule{showOpen, {`"dep add"*`, "echo '{}'"}, {"update*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
		c("supersede: the write names a lock", bd.Supersede(key, "x-1", "x-2"), "supersede",
			[]stubRule{{`"show --json -- x-1"`, `echo '[{"id":"x-1","title":"T","status":"open"}]'`}, {`"show --json -- x-2"`, `echo '[{"id":"x-2","title":"T2","status":"open"}]'`}, {"supersede*", lockFailure("database is locked")}}, "uncertain", mayHaveLanded, true),
	}
}

func ghCases() []classCase {
	const marked = `<!-- effect-key: k -->`
	login := stubRule{`"api user"`, `echo '{"login":"me"}'`}
	none := stubRule{`"issue list"*`, "echo '[]'"}
	found := func(title string) stubRule {
		return stubRule{`"issue list"*`, "cat <<'EOF'\n" + `[{"number":7,"title":"` + title + `","body":"B\n\n` + marked + `","state":"OPEN","author":{"login":"me"}}]` + "\nEOF"}
	}
	create := gh.IssueCreate(wf.KeyOf("k"), "o/r", "T", "B")
	c := func(name string, e wf.ExternalEffect, at wf.EffectContext, rules []stubRule, outcome string, class landing, wrote bool) classCase {
		return classCase{name: "gh " + name, outcome: outcome, class: class, wrote: wrote,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				bin, dir := stubCLI(t, rules, "echo 'unexpected call' >&2\nexit 1")
				res, err := applyThrough(t, gh.Runtime(gh.Config{Bin: bin, Timeout: stubTimeout}), t.TempDir(), at, e)
				return e, res, err, started(t, dir, "issue_create")
			}}
	}
	live := wf.EffectContext{}
	return []classCase{
		c("issue_create: created", create, live, []stubRule{login, none, {`"issue create"*`, "echo https://github.com/o/r/issues/7"}}, "applied", landed, true),
		{name: "gh issue_create: gh not on PATH", outcome: "unavailable", class: neverRan,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				res, err := applyThrough(t, gh.Runtime(gh.Config{Bin: "no-such-gh-for-this-test"}), t.TempDir(), live, create)
				return create, res, err, false
			}},
		c("issue_create: a sandboxed run", create, wf.EffectContext{Sandboxed: true}, nil, "refused", neverRan, false),
		c("issue_create: found by its marker, not created again", create, live, []stubRule{login, found("T")}, "applied", landed, false),
		c("issue_create: its marker under another title", create, live, []stubRule{login, found("other")}, "uncertain", mayHaveLanded, false),
		// A failure before the create is classed as if the create could
		// have run: the safe direction, it costs a Check.
		c("issue_create: the login read fails", create, live, []stubRule{{`"api user"`, "exit 1"}}, "failed", mayHaveLanded, false),
		c("issue_create: the marker search is killed at the timeout", create, live, []stubRule{login, {`"issue list"*`, hang}}, "uncertain", mayHaveLanded, false),
		c("issue_create: non-zero exit", create, live, []stubRule{login, none, {`"issue create"*`, "exit 1"}}, "failed", mayHaveLanded, true),
		c("issue_create: killed at the timeout", create, live, []stubRule{login, none, {`"issue create"*`, hang}}, "uncertain", mayHaveLanded, true),
		c("issue_create: exit 0 with no issue number", create, live, []stubRule{login, none, {`"issue create"*`, "echo created"}}, "failed", mayHaveLanded, true),
		c("an op that is not an effect", wf.ExternalEffect{Adapter: "gh", Op: "issue_view", Key: wf.KeyOf("k")}, live, nil, "failed", mayHaveLanded, false),
	}
}

// gitRepo is a repository with one commit on main (file f), a branch side
// that conflicts with a change committed on main, and f modified in the
// working tree. It returns the directory and side's commit.
func gitRepo(t *testing.T, modified bool) (dir, side string) {
	t.Helper()
	dir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "t")
	run("config", "user.email", "t@example.invalid")
	write("base\n")
	run("add", "f")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "side")
	write("side\n")
	run("commit", "-q", "-am", "side")
	side = run("rev-parse", "HEAD")
	side = side[:len(side)-1]
	run("checkout", "-q", "main")
	write("main\n")
	run("commit", "-q", "-am", "main")
	if modified {
		write("modified\n")
	}
	return dir, side
}

func gitCases(t *testing.T) []classCase {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	key := wf.KeyOf("k")
	commit := git.Commit(key, ".", "message")
	c := func(name string, effect func(side string) wf.ExternalEffect, write string, modified bool, rules []stubRule, outcome string, class landing, wrote bool) classCase {
		return classCase{name: "git " + name, outcome: outcome, class: class, wrote: wrote,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				ws, side := gitRepo(t, modified)
				e := effect(side)
				bin, dir := stubCLI(t, rules, "exec '"+realGit+"' \"$@\"")
				res, err := applyThrough(t, git.Runtime(git.Config{Bin: bin, Timeout: stubTimeout}), ws, wf.EffectContext{}, e)
				return e, res, err, started(t, dir, write)
			}}
	}
	fixed := func(e wf.ExternalEffect) func(string) wf.ExternalEffect {
		return func(string) wf.ExternalEffect { return e }
	}
	return []classCase{
		c("commit: committed", fixed(commit), "commit", true, nil, "applied", landed, true),
		c("commit: nothing to commit", fixed(commit), "commit", false, nil, "applied", landed, false),
		{name: "git commit: git not on PATH", outcome: "unavailable", class: neverRan,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				res, err := applyThrough(t, git.Runtime(git.Config{Bin: "no-such-git-for-this-test"}), t.TempDir(), wf.EffectContext{}, commit)
				return commit, res, err, false
			}},
		c("commit: staging fails", fixed(commit), "commit", true, []stubRule{{"add*", "exit 1"}}, "failed", mayHaveLanded, false),
		c("commit: non-zero exit", fixed(commit), "commit", true, []stubRule{{"commit*", "exit 1"}}, "failed", mayHaveLanded, true),
		c("commit: killed at the timeout", fixed(commit), "commit", true, []stubRule{{"commit*", hang}}, "uncertain", mayHaveLanded, true),
		c("commit: committed, then reading HEAD fails", fixed(commit), "commit", true, []stubRule{{`"rev-parse HEAD"`, "exit 1"}}, "failed", mayHaveLanded, true),
		c("merge: conflict, aborted", func(side string) wf.ExternalEffect { return git.Merge(key, ".", side, "", false) }, "merge", false, nil, "failed", mayHaveLanded, true),
		c("merge: the task ref cannot be read, before the merge", func(side string) wf.ExternalEffect { return git.Merge(key, ".", side, "refs/heads/side", false) }, "merge", false,
			[]stubRule{{"*--quiet*refs/heads/side*", "exit 128"}}, "unavailable", neverRan, false),
		c("worktree_add: non-zero exit", fixed(git.WorktreeAdd(key, "wt", "feature", "main")), "worktree_add", false, []stubRule{{`"worktree add"*`, "exit 1"}}, "failed", mayHaveLanded, true),
		c("an op that is not an effect", fixed(wf.ExternalEffect{Adapter: "git", Op: "head", Args: map[string]any{}, Key: key}), "commit", false, nil, "failed", mayHaveLanded, false),
	}
}

func shellCases() []classCase {
	key := wf.KeyOf("k")
	c := func(name string, at wf.EffectContext, outcome string, class landing, wrote bool, argv ...string) classCase {
		return classCase{name: "shell " + name, outcome: outcome, class: class, wrote: wrote,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				ws := t.TempDir()
				e := shell.Effect(key, shell.Run(argv...))
				res, err := applyThrough(t, shell.Runtime(shell.Config{Timeout: stubTimeout}), ws, at, e)
				_, serr := os.Stat(filepath.Join(ws, "ran"))
				return e, res, err, serr == nil
			}}
	}
	live := wf.EffectContext{}
	return []classCase{
		c("run: exit 0", live, "applied", landed, true, "sh", "-c", "touch ran"),
		// On an edge nothing reads an exit code, so the engine journals a
		// non-zero exit as failed; a Command state routes the same result
		// as data.
		c("run: non-zero exit, on an edge", live, "failed", mayHaveLanded, true, "sh", "-c", "touch ran; exit 3"),
		c("run: killed at the runtime's timeout", live, "failed", mayHaveLanded, true, "sh", "-c", "touch ran; sleep 5"),
		c("run: program not on PATH", live, "unavailable", neverRan, false, "no-such-program-for-this-test"),
		// Only a program looked up on PATH is unavailable when missing; one
		// named by path fails as any other start error does.
		c("run: program path does not exist", live, "failed", mayHaveLanded, false, "./no-such-program"),
		c("run: empty argv", live, "failed", mayHaveLanded, false),
		c("run: a sandboxed run with no bd shim", wf.EffectContext{Sandboxed: true}, "failed", mayHaveLanded, false, "sh", "-c", "touch ran"),
	}
}

func fsxCases() []classCase {
	e := wf.ExternalEffect{Adapter: "fsx", Op: "exists", Args: map[string]any{}, Key: wf.KeyOf("k")}
	c := func(name string, at wf.EffectContext, outcome string, class landing) classCase {
		return classCase{name: "fsx " + name, outcome: outcome, class: class,
			apply: func(t *testing.T) (wf.ExternalEffect, json.RawMessage, error, bool) {
				res, err := applyThrough(t, fsx.Runtime(fsx.Config{}), t.TempDir(), at, e)
				return e, res, err, false
			}}
	}
	return []classCase{
		c("any op: fsx has no effects", wf.EffectContext{}, "failed", mayHaveLanded),
		// fsx takes no run context, so the registry refuses it for a fork.
		c("any op: a sandboxed run", wf.EffectContext{Sandboxed: true}, "refused", neverRan),
	}
}

// Each answer an in-tree adapter's Apply can give is journaled under one
// outcome, and the outcome decides what the engine does when the effect
// comes up again. An outcome that reads "never ran" for an Apply that
// started its write is the dangerous direction: the engine applies again
// with no Check. Those rows are pinned, not endorsed; the opposite error (a
// call that never started, classed as possibly landed) only costs a Check.
func TestAdapterResultClasses(t *testing.T) {
	var cases []classCase
	cases = append(cases, bdCases()...)
	cases = append(cases, ghCases()...)
	cases = append(cases, gitCases(t)...)
	cases = append(cases, shellCases()...)
	cases = append(cases, fsxCases()...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, res, err, wrote := tc.apply(t)
			outcome := journaledOutcome(t, e.Adapter, e.Op, res, err)
			if outcome != tc.outcome {
				t.Fatalf("outcome = %q, want %q (Apply error: %v)", outcome, tc.outcome, err)
			}
			class := landingOf(t, outcome)
			if class != tc.class {
				t.Fatalf("outcome %q reads %q, the row says %q", outcome, class, tc.class)
			}
			if wrote != tc.wrote {
				t.Fatalf("write started = %v, want %v (Apply error: %v)", wrote, tc.wrote, err)
			}
			wrong := wrote && class == neverRan
			switch {
			case wrong && tc.pinned == "":
				t.Fatalf("the write was started and the outcome %q reads %q: the engine would apply it again with no Check", outcome, class)
			case !wrong && tc.pinned != "":
				t.Fatalf("pinned as misclassified (%s) and it no longer is: remove the pin", tc.pinned)
			}
		})
	}
}

// TestBDCreateLockRetryChecksBeforeReapplying verifies end-to-end that when
// bd.create exits non-zero with a lock diagnostic, the engine journals
// "uncertain", retries on the Unavailable schedule, and runs CheckResultAt
// before applying again: a create that already committed settles "done" with
// the bead JSON and never calls bd create a second time; one that did not
// commit re-applies cleanly.
func TestBDCreateLockRetryChecksBeforeReapplying(t *testing.T) {
	for _, committed := range []bool{true, false} {
		name := "did_not_commit"
		if committed {
			name = "committed_before_lock_error"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bd")
			committedFlag := "0"
			if committed {
				committedFlag = "1"
			}
			script := `#!/bin/sh
dir='` + dir + `'
case "$1" in
create)
  echo x >> "$dir/creates"
  if [ ! -f "$dir/first_done" ]; then
    touch "$dir/first_done"
    if [ '` + committedFlag + `' = "1" ]; then
      touch "$dir/exists"
    fi
    echo 'Error: database is locked' >&2
    exit 1
  fi
  touch "$dir/exists"
  echo '{"id":"bd-2","title":"T","status":"open","labels":["key:k"]}'
  exit 0
  ;;
list)
  echo x >> "$dir/checks"
  if [ -f "$dir/exists" ]; then
    echo '[{"id":"bd-1","title":"T","status":"open","labels":["key:k"]}]'
  else
    echo '[]'
  fi
  exit 0
  ;;
*)
  echo "unexpected call: $*" >&2
  exit 1
  ;;
esac
`
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			eff := bd.Create(wf.KeyOf("k"), bd.Issue{Title: "T"})
			d := edgeDef(false, eff)
			h := newHarness(t, d, bd.Runtime(bd.Config{Bin: bin, Timeout: stubTimeout}))
			run := h.run(d, nil)
			// First submission triggers bd.create -> lock error -> uncertain -> scheduled backoff.
			h.submit(run, h.next(run)[0], `{}`)
			rs := effectResults(t, h, run)
			if len(rs) != 1 || rs[0].Outcome != "uncertain" {
				t.Fatalf("first effect_results = %+v, want one uncertain", rs)
			}
			// Advance past the Unavailable backoff: the next drive retries the
			// pending edge effect through CheckResultAt and ends the run.
			h.now = h.now.Add(time.Hour)
			if ins := h.next(run); len(ins) != 0 {
				t.Fatalf("after backoff: next = %+v, want none (run should end)", ins)
			}
			if st, err := h.e.Status(run); err != nil || st.Phase != wf.RunEnded {
				t.Fatalf("status after retry = %+v, %v; want phase=%s", st, err, wf.RunEnded)
			}
			// Verify Check ran before any second create.
			if _, err := os.Stat(filepath.Join(dir, "checks")); err != nil {
				t.Fatalf("expected bd list Check before re-apply: %v", err)
			}
			createsRaw, err := os.ReadFile(filepath.Join(dir, "creates"))
			if err != nil {
				t.Fatal(err)
			}
			createCount := bytes.Count(createsRaw, []byte("x"))
			rs = effectResults(t, h, run)
			if len(rs) != 2 {
				t.Fatalf("effect_results = %+v, want 2", rs)
			}
			if committed {
				if createCount != 1 {
					t.Fatalf("bd create ran %d times when bead already committed; want 1 (duplicate bead!)", createCount)
				}
				if rs[1].Outcome != "done" || !rs[1].OK {
					t.Fatalf("second effect_result = %+v, want OK outcome=done", rs[1])
				}
				var got bd.Issue
				if err := json.Unmarshal(rs[1].Result, &got); err != nil || got.ID != "bd-1" || got.Title != "T" {
					t.Fatalf("done result = %s (%v), want bead bd-1 from CheckResultAt", rs[1].Result, err)
				}
			} else {
				if createCount != 2 {
					t.Fatalf("bd create ran %d times when bead did not commit; want 2", createCount)
				}
				if rs[1].Outcome != "applied" || !rs[1].OK {
					t.Fatalf("second effect_result = %+v, want OK outcome=applied", rs[1])
				}
			}
		})
	}
}

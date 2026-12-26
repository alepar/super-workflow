package wf_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	ffPreScout struct{}
	ffScout    struct{}
	ffReview   struct{}
	ffCompute  struct{}
	ffCommand  struct{}
	ffSub      struct{}
	ffMap      struct{}
	ffGraph    struct{}
	ffDone     struct{}
	ffStop     struct{}

	ffOut struct {
		Summary string   `json:"summary" description:"Summary text"`
		Items   []string `json:"items,omitempty" description:"Fan-out items"`
	}
)

func hasProblemRule(ps []wf.Problem, want wf.RuleID) bool {
	for _, p := range ps {
		if p.Rule == want {
			return true
		}
	}
	return false
}

func TestForkFromInspectRenderHashAndLint(t *testing.T) {
	t.Parallel()

	buildAgentPair := func(withFork bool) *wf.Def {
		d := wf.New("ff-pair")
		scout := wf.NewAgent[ffScout, ffOut](d)
		rev := wf.NewAgent[ffReview, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Then(scout.To(rev, "next"))

		rev.Spec(wf.PromptText("review"), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
		if withFork {
			rev.Dispatch(wf.ForkFrom(scout))
		}
		rev.Then(rev.To(done, "done"))
		return d
	}

	baseDef := buildAgentPair(false)
	forkDef := buildAgentPair(true)
	if ps := baseDef.Lint(); len(ps) != 0 {
		t.Fatalf("baseDef.Lint() = %v", ps)
	}
	if ps := forkDef.Lint(); len(ps) != 0 {
		t.Fatalf("forkDef.Lint() = %v", ps)
	}
	if baseDef.Hash() == forkDef.Hash() {
		t.Fatalf("ForkFrom must change definition hash (%s)", baseDef.Hash())
	}
	view := wf.Inspect(forkDef)
	if got := view.States[1].Dispatch; got != "fork-from=ffScout" {
		t.Fatalf("StateView.Dispatch = %q, want fork-from=ffScout", got)
	}
	if rendered := forkDef.Render(); !strings.Contains(rendered, "dispatch: fork-from=ffScout") {
		t.Fatalf("Render missing dispatch line:\n%s", rendered)
	}

	// Ancestor ForkFrom on Map and SpawnGraph: valid lint, Inspect, and Hash invariance when unset.
	buildComposite := func(mapFork, graphFork, childOverride bool) *wf.Def {
		mkChild := func(name string, up wf.State) wf.Child[string, ffOut] {
			cd := wf.New(name)
			a := wf.NewAgent[ffReview, ffOut](cd)
			okT := wf.NewTerminal[ffDone](cd, wf.Success)
			stopT := wf.NewTerminal[ffStop](cd, wf.Stopped)
			cd.OnFailure(wf.Blocked, stopT)
			cd.OnFailure(wf.Unavailable, stopT)
			a.Spec(wf.PromptText("child"), wf.Retry[ffReview](wf.Const(1), a.To(stopT, "x")))
			if up != nil {
				a.Dispatch(wf.ForkFrom(up))
			}
			a.Then(a.To(okT, "ok"))
			wf.Yield(okT, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
			wf.Yield(stopT, func(wf.Ctx) ffOut { return ffOut{} })
			return wf.Typed[string, ffOut](cd)
		}

		d := wf.New("ff-composite")
		scout := wf.NewAgent[ffScout, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		var childUp wf.State
		if childOverride {
			childUp = scout
		}
		m := wf.NewMap[ffMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, mkChild("map-child", childUp))
		if mapFork {
			m.Dispatch(wf.ForkFrom(scout))
		}
		g := wf.NewSpawnGraph[ffGraph](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{Nodes: []wf.NodeSpec{{ID: "n1", Template: "t1", Input: "a"}}}, nil
		})
		g.Template("t1", mkChild("graph-child", childUp).Def())
		g.Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 2})
		if graphFork {
			g.Dispatch(wf.ForkFrom(scout))
		}

		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Then(scout.To(m, "fanout"))
		m.Join(wf.AllSettled(), m.To(g, "to-graph"), m.To(stop, "map-partial"))
		g.Join(wf.AllSettled(), g.To(done, "done"), g.To(stop, "graph-partial"))
		return d
	}

	compPlain := buildComposite(false, false, false)
	compFork := buildComposite(true, true, true)
	if ps := compPlain.Lint(); len(ps) != 0 {
		t.Fatalf("compPlain.Lint() = %v", ps)
	}
	if ps := compFork.Lint(); len(ps) != 0 {
		t.Fatalf("compFork.Lint() = %v", ps)
	}
	if compPlain.Hash() == compFork.Hash() {
		t.Fatal("Map/SpawnGraph ForkFrom must change definition hash")
	}
	compView := wf.Inspect(compFork)
	if compView.States[3].Dispatch != "fork-from=ffScout" || compView.States[4].Dispatch != "fork-from=ffScout" {
		t.Fatalf("composite StateView.Dispatch = (%q, %q)", compView.States[3].Dispatch, compView.States[4].Dispatch)
	}

	// Invalid ForkFrom declarations must all report RuleDispatchHint.
	t.Run("lint_rejections", func(t *testing.T) {
		otherDef := buildAgentPair(false)
		foreignAgent := wf.NewAgent[ffPreScout, ffOut](otherDef)
		_ = foreignAgent

		cases := map[string]func() *wf.Def{
			"nil upstream": func() *wf.Def {
				d := buildAgentPair(false)
				// Add nil ForkFrom to second state.
				d2 := wf.New("nil-up")
				a := wf.NewAgent[ffScout, ffOut](d2)
				done := wf.NewTerminal[ffDone](d2, wf.Success)
				stop := wf.NewTerminal[ffStop](d2, wf.Stopped)
				d2.OnFailure(wf.Blocked, stop)
				a.Spec(wf.PromptText("p"), wf.Retry[ffScout](wf.Const(1), a.To(stop, "x")))
				a.Dispatch(wf.ForkFrom(nil))
				a.Then(a.To(done, "ok"))
				_ = d
				return d2
			},
			"self fork": func() *wf.Def {
				d := wf.New("self-up")
				a := wf.NewAgent[ffScout, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				a.Spec(wf.PromptText("p"), wf.Retry[ffScout](wf.Const(1), a.To(stop, "x")))
				a.Dispatch(wf.ForkFrom(a))
				a.Then(a.To(done, "ok"))
				return d
			},
			"non-agent compute upstream": func() *wf.Def {
				d := wf.New("comp-up")
				comp := wf.NewCompute[ffCompute, ffOut](d, func(wf.Ctx) (ffOut, error) { return ffOut{}, nil })
				a := wf.NewAgent[ffReview, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				comp.Then(comp.To(a, "next"))
				a.Spec(wf.PromptText("p"), wf.Retry[ffReview](wf.Const(1), a.To(stop, "x")))
				a.Dispatch(wf.ForkFrom(comp))
				a.Then(a.To(done, "ok"))
				return d
			},
			"non-agent command upstream": func() *wf.Def {
				d := wf.New("cmd-up")
				cmd := wf.NewCommand[ffCommand](d, "true")
				a := wf.NewAgent[ffReview, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				cmd.Then(cmd.To(a, "next"))
				a.Spec(wf.PromptText("p"), wf.Retry[ffReview](wf.Const(1), a.To(stop, "x")))
				a.Dispatch(wf.ForkFrom(cmd))
				a.Then(a.To(done, "ok"))
				return d
			},
			"downstream state": func() *wf.Def {
				d := wf.New("down-up")
				scout := wf.NewAgent[ffScout, ffOut](d)
				rev := wf.NewAgent[ffReview, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				scout.Spec(wf.PromptText("s"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
				scout.Dispatch(wf.ForkFrom(rev))
				scout.Then(scout.To(rev, "next"))
				rev.Spec(wf.PromptText("r"), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
				rev.Then(rev.To(done, "ok"))
				return d
			},
			"unrelated definition": func() *wf.Def {
				foreign := wf.New("foreign")
				fa := wf.NewAgent[ffPreScout, ffOut](foreign)
				fdone := wf.NewTerminal[ffDone](foreign, wf.Success)
				fstop := wf.NewTerminal[ffStop](foreign, wf.Stopped)
				foreign.OnFailure(wf.Blocked, fstop)
				fa.Spec(wf.PromptText("f"), wf.Retry[ffPreScout](wf.Const(1), fa.To(fstop, "x")))
				fa.Then(fa.To(fdone, "ok"))

				d := wf.New("host")
				a := wf.NewAgent[ffScout, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				a.Spec(wf.PromptText("p"), wf.Retry[ffScout](wf.Const(1), a.To(stop, "x")))
				a.Dispatch(wf.ForkFrom(fa))
				a.Then(a.To(done, "ok"))
				return d
			},
			"ancestor state downstream of spawner": func() *wf.Def {
				d := wf.New("anc-down")
				late := wf.NewAgent[ffScout, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)

				cd := wf.New("sub-child")
				ca := wf.NewAgent[ffReview, ffOut](cd)
				cok := wf.NewTerminal[ffDone](cd, wf.Success)
				cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
				cd.OnFailure(wf.Blocked, cstop)
				ca.Spec(wf.PromptText("c"), wf.Retry[ffReview](wf.Const(1), ca.To(cstop, "x")))
				ca.Dispatch(wf.ForkFrom(late))
				ca.Then(ca.To(cok, "ok"))
				wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{} })
				wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })

				sub := wf.NewSub[ffSub](d, wf.Typed[string, ffOut](cd), func(wf.Ctx) string { return "in" })
				sub.Exits(wf.OnExit[ffDone](sub.To(late, "next")), wf.OnExit[ffStop](sub.To(stop, "stop")))
				late.Spec(wf.PromptText("l"), wf.Retry[ffScout](wf.Const(1), late.To(stop, "x")))
				late.Then(late.To(done, "done"))
				return d
			},
			"duplicate ForkFrom": func() *wf.Def {
				d := wf.New("dup-ff")
				scout := wf.NewAgent[ffScout, ffOut](d)
				rev := wf.NewAgent[ffReview, ffOut](d)
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				scout.Spec(wf.PromptText("s"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
				scout.Then(scout.To(rev, "next"))
				rev.Spec(wf.PromptText("r"), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
				rev.Dispatch(wf.ForkFrom(scout), wf.ForkFrom(scout))
				rev.Then(rev.To(done, "ok"))
				return d
			},
			"non-ForkFrom option on Map": func() *wf.Def {
				cd := wf.New("mc")
				ca := wf.NewAgent[ffReview, ffOut](cd)
				cok := wf.NewTerminal[ffDone](cd, wf.Success)
				cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
				cd.OnFailure(wf.Blocked, cstop)
				ca.Spec(wf.PromptText("c"), wf.Retry[ffReview](wf.Const(1), ca.To(cstop, "x")))
				ca.Then(ca.To(cok, "ok"))
				wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{} })
				wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })

				d := wf.New("bad-map-disp")
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				m := wf.NewMap[ffMap](d, wf.FromValues("a"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
				m.Dispatch(wf.Writable())
				m.Join(wf.AllSettled(), m.To(done, "ok"), m.To(stop, "partial"))
				return d
			},
			"non-ForkFrom option on SpawnGraph": func() *wf.Def {
				cd := wf.New("gc")
				ca := wf.NewAgent[ffReview, ffOut](cd)
				cok := wf.NewTerminal[ffDone](cd, wf.Success)
				cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
				cd.OnFailure(wf.Blocked, cstop)
				ca.Spec(wf.PromptText("c"), wf.Retry[ffReview](wf.Const(1), ca.To(cstop, "x")))
				ca.Then(ca.To(cok, "ok"))
				wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{} })
				wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })

				d := wf.New("bad-sg-disp")
				done := wf.NewTerminal[ffDone](d, wf.Success)
				stop := wf.NewTerminal[ffStop](d, wf.Stopped)
				g := wf.NewSpawnGraph[ffGraph](d, func(wf.Ctx) (wf.GraphSpec, error) {
					return wf.GraphSpec{Nodes: []wf.NodeSpec{{ID: "n1", Template: "t1", Input: "a"}}}, nil
				})
				g.Template("t1", wf.Typed[string, ffOut](cd).Def())
				g.Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 2})
				g.Dispatch(wf.ModelTier(wf.TierLight))
				g.Join(wf.AllSettled(), g.To(done, "ok"), g.To(stop, "partial"))
				return d
			},
		}
		for name, mk := range cases {
			t.Run(name, func(t *testing.T) {
				ps := mk().Lint()
				if !hasProblemRule(ps, wf.RuleDispatchHint) {
					t.Fatalf("expected RuleDispatchHint, got %v", ps)
				}
			})
		}
	})
}

// ffScriptedProc is a thread-safe HeadlessProcess test double that serves
// per-launch stdout streams and per-pid liveness transitions.
type ffScriptedProc struct {
	mu      sync.Mutex
	starts  int
	argvs   [][]string
	stdins  []string
	outs    map[int]string
	states  map[int]wf.HeadlessState
	stops   map[int]int
	onStart func(idx int, pid int, argv []string, stdout string)
}

func newFFProc() *ffScriptedProc {
	return &ffScriptedProc{
		outs:   map[int]string{},
		states: map[int]wf.HeadlessState{},
		stops:  map[int]int{},
	}
}

func (p *ffScriptedProc) Start(argv, _ []string, _, stdin, stdout, _, _ string) (int, uint64, error) {
	inBytes, _ := os.ReadFile(stdin)
	if err := os.MkdirAll(filepath.Dir(stdout), 0o755); err != nil {
		return 0, 0, err
	}
	p.mu.Lock()
	p.starts++
	idx := p.starts
	pid := 7000 + idx
	p.argvs = append(p.argvs, slices.Clone(argv))
	p.stdins = append(p.stdins, string(inBytes))
	p.outs[pid] = stdout
	p.states[pid] = wf.HeadlessExited
	hook := p.onStart
	p.mu.Unlock()

	if hook != nil {
		hook(idx, pid, argv, stdout)
	}
	return pid, uint64(pid), nil
}

func (p *ffScriptedProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.states[h.Pid]; ok {
		return st
	}
	return wf.HeadlessExited
}

func (p *ffScriptedProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops[h.Pid]++
	p.states[h.Pid] = wf.HeadlessExited
	return nil
}

func (p *ffScriptedProc) Sandboxed() string { return "" }

func makeStubBins(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func codexTurnStream(threadID string, input, cached, output int64) string {
	return `{"type":"thread.started","thread_id":"` + threadID + `"}` + "\n" +
		`{"type":"turn.started"}` + "\n" +
		`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"READY"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":` + jsonNumber(input) + `,"cached_input_tokens":` + jsonNumber(cached) + `,"output_tokens":` + jsonNumber(output) + `}}` + "\n"
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestForkFromSameModelDirectForkEphemeralAndForkedFlag(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	assets := t.TempDir()
	const childTmpl = `{{#if FORKED}}
FORKED-DELTA-CONTEXT for {{item}}.
{{else}}
FULL-STANDALONE-CONTEXT for {{item}}.
{{/if}}
`
	if err := os.WriteFile(filepath.Join(assets, "review.tmpl.md"), []byte(childTmpl), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assets, "plain.tmpl.md"), []byte("Scout work.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cd := wf.New("rev-item")
	rev := wf.NewAgent[ffReview, ffOut](cd)
	cok := wf.NewTerminal[ffDone](cd, wf.Success)
	cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
	cd.OnFailure(wf.Blocked, cstop)
	cd.OnFailure(wf.Unavailable, cstop)
	rev.Spec(
		wf.PromptTemplate("{assets}/review.tmpl.md", wf.Forked(), wf.Label("item", wf.ChildInput())),
		wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")),
	)
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	rev.Then(rev.To(cok, "ok"))
	wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
	wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
	cd.Assets(assets)

	def := wf.New("ff-same-model")
	pre := wf.NewAgent[ffPreScout, ffOut](def)
	scout := wf.NewAgent[ffScout, ffOut](def)
	fan := wf.NewMap[ffMap](def, wf.FromValues("lane-a", "lane-b", "lane-c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
	done := wf.NewTerminal[ffDone](def, wf.Success)
	stop := wf.NewTerminal[ffStop](def, wf.Stopped)
	def.OnFailure(wf.Blocked, stop)
	def.OnFailure(wf.Unavailable, stop)

	pre.Spec(wf.PromptTemplate("{assets}/plain.tmpl.md"), wf.Retry[ffPreScout](wf.Const(1), pre.To(stop, "x")))
	pre.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	pre.Then(pre.To(scout, "to-scout"))

	scout.Spec(wf.PromptTemplate("{assets}/plain.tmpl.md"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(pre))
	scout.Then(scout.To(fan, "to-fan"))

	fan.Dispatch(wf.ForkFrom(scout))
	fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
	def.Assets(assets)

	if ps := def.Lint(); len(ps) != 0 {
		t.Fatalf("Lint: %v", ps)
	}

	// Verify offline `wf prompt render` defaults FORKED to false and accepts FORKED=true override.
	var stdout, stderr bytes.Buffer
	code := wf.CLI(wf.MainConfig{Defs: []wf.Registration{{Def: def}}}, []string{
		"prompt", "render", "--def", "ff-same-model", "--state", "ff-same-model/rev-item/ffReview",
		"--inputs", writeJSONFile(t, `{"item":"lane-a"}`),
	}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "FULL-STANDALONE-CONTEXT") || strings.Contains(stdout.String(), "FORKED-DELTA-CONTEXT") {
		t.Fatalf("offline prompt render default FORKED failed (code=%d):\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = wf.CLI(wf.MainConfig{Defs: []wf.Registration{{Def: def}}}, []string{
		"prompt", "render", "--def", "ff-same-model", "--state", "ff-same-model/rev-item/ffReview",
		"--inputs", writeJSONFile(t, `{"item":"lane-a","FORKED":true}`),
	}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "FORKED-DELTA-CONTEXT") || strings.Contains(stdout.String(), "FULL-STANDALONE-CONTEXT") {
		t.Fatalf("offline prompt render FORKED=true failed (code=%d):\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
	}

	state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
	proc := newFFProc()
	threads := []string{"thread-prescout", "thread-scout", "thread-c1", "thread-c2", "thread-c3"}
	proc.onStart = func(idx, _ int, _ []string, out string) {
		tid := threads[idx-1]
		_ = os.WriteFile(out, []byte(codexTurnStream(tid, int64(100*idx), 0, int64(10*idx))), 0o600)
	}

	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{def},
		RunID:           "r-same",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "claude",
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	wf.SkipForkSessionVerify(e)

	run, err := e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var drvOut bytes.Buffer
	drv := &wf.RunDriver{
		Run:         run,
		Coordinator: wf.Coordinator{Harness: "claude", Session: "coord-1"},
		Environ:     []string{"PATH=" + bin, "CODEX_HOME=/home/cx"},
		SingleShot:  true,
		ForkMin:     wf.DefaultForkMin,
		Out:         &drvOut,
	}

	// Step 1: PreScout starts fresh (no fork, no --ephemeral).
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
		t.Fatalf("PreScout Step = %v, %v", st, err)
	}
	if slices.Contains(proc.argvs[0], "fork") || slices.Contains(proc.argvs[0], "--ephemeral") {
		t.Fatalf("PreScout argv should be fresh: %q", proc.argvs[0])
	}
	if _, err := e.Done(run, "ffPreScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"pre"}`)}); err != nil {
		t.Fatal(err)
	}

	// Step 2: Scout forks PreScout, and because Map forks from Scout, Scout omits --ephemeral!
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
		t.Fatalf("Scout Step = %v, %v", st, err)
	}
	if !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[1], "thread-prescout") || slices.Contains(proc.argvs[1], "--ephemeral") {
		t.Fatalf("Scout argv must fork thread-prescout WITHOUT --ephemeral (it is a fork target): %q", proc.argvs[1])
	}
	if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"scout"}`)}); err != nil {
		t.Fatal(err)
	}

	// Step 3: Map[3] same-model ForkFrom(Scout) — zero seeds/bridges, all 3 leaf children fork thread-scout WITH --ephemeral!
	drvOut.Reset()
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
		t.Fatalf("Map Step = %v, %v", st, err)
	}
	if strings.Contains(drvOut.String(), "seeded ") || proc.starts != 5 {
		t.Fatalf("same-model ForkFrom must not start a bridge seed: starts=%d, out=%s", proc.starts, drvOut.String())
	}
	for i := 2; i < 5; i++ {
		argv, stdin := proc.argvs[i], proc.stdins[i]
		if !slices.Contains(argv, "fork") || !slices.Contains(argv, "thread-scout") || !slices.Contains(argv, "--ephemeral") {
			t.Fatalf("leaf child %d argv = %q, want fork thread-scout with --ephemeral", i, argv)
		}
		if !strings.Contains(stdin, "FORKED-DELTA-CONTEXT") || strings.Contains(stdin, "FULL-STANDALONE-CONTEXT") {
			t.Fatalf("leaf child %d stdin did not render FORKED=true:\n%s", i, stdin)
		}
	}

	recs, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	var pendingFork, startedFork *wf.HeadlessStartedData
	for _, record := range recs {
		if record.Kind != wf.JournalHeadlessStarted {
			continue
		}
		var launch wf.HeadlessStartedData
		if err := json.Unmarshal(record.Data, &launch); err != nil {
			t.Fatal(err)
		}
		if launch.Name == "ffPreScout#1" || launch.Name == "ffScout#1" {
			if launch.Ephemeral {
				t.Fatalf("non-leaf launch %s unexpectedly recorded Ephemeral=true: %+v", launch.Name, launch)
			}
			continue
		}
		if launch.Name != "ffMap/lane-a/ffReview#1" {
			continue
		}
		if launch.Pid == 0 {
			pendingFork = &launch
		} else {
			startedFork = &launch
		}
	}
	if startedFork == nil || startedFork.ForkBaseline == nil {
		t.Fatalf("test setup has no real fork baseline: %+v", startedFork)
	}
	if pendingFork == nil || pendingFork.ForkOf != startedFork.ForkOf || pendingFork.ForkBaseline == nil || *pendingFork.ForkBaseline != *startedFork.ForkBaseline {
		t.Fatalf("pre-launch reservation lost fork accounting: pending=%+v started=%+v", pendingFork, startedFork)
	}
	if !startedFork.Ephemeral || !pendingFork.Ephemeral {
		t.Fatalf("Codex leaf fork must record Ephemeral=true on pending and started: pending=%+v started=%+v", pendingFork, startedFork)
	}
	var forkedFetchHash, forkedClaim string
	for _, r := range recs {
		if r.Kind != wf.JournalPromptFetched {
			continue
		}
		var pf wf.PromptFetchedData
		if json.Unmarshal(r.Data, &pf) == nil && pf.Name == "ffMap/lane-a/ffReview#1" {
			forkedFetchHash = pf.PromptHash
			forkedClaim = pf.Claim
			break
		}
	}
	if forkedFetchHash == "" || forkedClaim == "" {
		t.Fatalf("missing initial JournalPromptFetched for ffMap/lane-a/ffReview#1: hash=%q claim=%q", forkedFetchHash, forkedClaim)
	}
	// Non-forked PromptFetch on the same claimed child must render FORKED=false and produce the exact same PromptHash!
	nonForkedFetch, err := e.PromptFetch(run, "ffMap/lane-a/ffReview#1", forkedClaim)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(nonForkedFetch.Prompt, "FULL-STANDALONE-CONTEXT") || strings.Contains(nonForkedFetch.Prompt, "FORKED-DELTA-CONTEXT") {
		t.Fatalf("non-forked PromptFetch should render FORKED=false:\n%s", nonForkedFetch.Prompt)
	}
	if forkedFetchHash != nonForkedFetch.PromptHash {
		t.Fatalf("PromptHash drift: forked single-shot=%q vs non-forked=%q", forkedFetchHash, nonForkedFetch.PromptHash)
	}

	// Subtest A: PersistLeafForks: true disables automatic --ephemeral on Codex leaf children.
	t.Run("persist_leaf_forks_opt_in", func(t *testing.T) {
		pState, pWs := t.TempDir(), t.TempDir()
		pProc := newFFProc()
		pProc.onStart = func(idx, _ int, _ []string, out string) {
			tid := threads[idx-1]
			_ = os.WriteFile(out, []byte(codexTurnStream(tid, int64(100*idx), 0, int64(10*idx))), 0o600)
		}
		pe := wf.NewEngine(wf.FileJournal(pState), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-same-persist",
			StateRoot:       pState,
			Workspace:       pWs,
			Harness:         "claude",
			Headless:        &wf.HeadlessConfig{PersistLeafForks: true},
			HeadlessProcess: pProc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(pState, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(pe)
		pRun, err := pe.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		pDrv := &wf.RunDriver{
			Run:         pRun,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "coord-p"},
			Environ:     []string{"PATH=" + bin, "CODEX_HOME=/home/cx"},
			SingleShot:  true,
			ForkMin:     wf.DefaultForkMin,
			Out:         &bytes.Buffer{},
		}
		if _, err := pDrv.Step(pe); err != nil {
			t.Fatal(err)
		}
		if _, err := pe.Done(pRun, "ffPreScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"pre"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := pDrv.Step(pe); err != nil {
			t.Fatal(err)
		}
		if _, err := pe.Done(pRun, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"scout"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := pDrv.Step(pe); err != nil {
			t.Fatal(err)
		}
		for i := 2; i < 5; i++ {
			argv := pProc.argvs[i]
			if !slices.Contains(argv, "fork") || !slices.Contains(argv, "thread-scout") || slices.Contains(argv, "--ephemeral") {
				t.Fatalf("PersistLeafForks leaf child %d argv = %q, want fork thread-scout without --ephemeral", i, argv)
			}
		}
		pRecs, err := wf.ReadJournal(pState, pRun)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range pRecs {
			if r.Kind != wf.JournalHeadlessStarted {
				continue
			}
			var hs wf.HeadlessStartedData
			if err := json.Unmarshal(r.Data, &hs); err != nil {
				t.Fatal(err)
			}
			if hs.Ephemeral {
				t.Fatalf("PersistLeafForks=true recorded Ephemeral=true on %s: %+v", hs.Name, hs)
			}
		}
	})

	// Subtest B: Claude leaf fork never sets Ephemeral or emits --ephemeral even without PersistLeafForks.
	t.Run("claude_leaf_fork_never_ephemeral", func(t *testing.T) {
		clDef := wf.New("ff-claude-leaf")
		clScout := wf.NewAgent[ffScout, ffOut](clDef)
		clLeaf := wf.NewAgent[ffReview, ffOut](clDef)
		clDone := wf.NewTerminal[ffDone](clDef, wf.Success)
		clStop := wf.NewTerminal[ffStop](clDef, wf.Stopped)
		clDef.OnFailure(wf.Blocked, clStop)
		clDef.OnFailure(wf.Unavailable, clStop)
		clScout.Spec(wf.PromptText("claude scout"), wf.Retry[ffScout](wf.Const(1), clScout.To(clStop, "x")))
		clScout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		clScout.Then(clScout.To(clLeaf, "next"))
		clLeaf.Spec(wf.PromptText("claude leaf"), wf.Retry[ffReview](wf.Const(1), clLeaf.To(clStop, "x")))
		clLeaf.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")), wf.ForkFrom(clScout))
		clLeaf.Then(clLeaf.To(clDone, "done"))

		cState, cWs := t.TempDir(), t.TempDir()
		cProc := newFFProc()
		cProc.onStart = func(_ int, _ int, argv []string, out string) {
			sid := argAfter(argv, "--session-id")
			_ = os.WriteFile(out, []byte(claudeAgentTurnStream(sid, "claude-opus-4-6", 500, 0, 0, 50)), 0o600)
		}
		ce := wf.NewEngine(wf.FileJournal(cState), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{clDef},
			RunID:           "r-cl-leaf",
			StateRoot:       cState,
			Workspace:       cWs,
			Harness:         "codex",
			HeadlessProcess: cProc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(cState, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(ce)
		cRun, err := ce.Run(clDef, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		cDrv := &wf.RunDriver{
			Run:         cRun,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "cx-coord"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			Out:         &bytes.Buffer{},
		}
		if _, err := cDrv.Step(ce); err != nil {
			t.Fatal(err)
		}
		if _, err := ce.Done(cRun, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := cDrv.Step(ce); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(cProc.argvs[1], "--fork-session") || slices.Contains(cProc.argvs[1], "--ephemeral") {
			t.Fatalf("claude leaf argv = %q, want --fork-session without --ephemeral", cProc.argvs[1])
		}
		cRecs, err := wf.ReadJournal(cState, cRun)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range cRecs {
			if r.Kind != wf.JournalHeadlessStarted {
				continue
			}
			var hs wf.HeadlessStartedData
			if err := json.Unmarshal(r.Data, &hs); err != nil {
				t.Fatal(err)
			}
			if hs.Ephemeral {
				t.Fatalf("Claude leaf fork must record Ephemeral=false: %+v", hs)
			}
		}
	})

	// Subtest C: Codex leaf fork reachable by auto-Reject still launches WITH --ephemeral
	// on Visit 1 and cleanly re-forks its upstream ForkFrom parent WITH --ephemeral on Visit 2.
	t.Run("codex_auto_reject_ephemeral_leaf_reforks_upstream_on_return", func(t *testing.T) {
		type rjCheck struct{ wf.State }
		rjDef := wf.New("ff-cx-autoreject")
		rjDef.Returns(wf.Const(1))
		rjScout := wf.NewAgent[ffScout, ffOut](rjDef)
		rjWork := wf.NewAgent[ffReview, ffOut](rjDef)
		rjVerify := wf.NewCompute[rjCheck, string](rjDef, func(c wf.Ctx) (string, error) {
			if wf.OutputOf(c, rjWork).Summary == "bad" {
				return "", wf.Reject("bad summary")
			}
			return "ok", nil
		})
		rjDone := wf.NewTerminal[ffDone](rjDef, wf.Success)
		rjStop := wf.NewTerminal[ffStop](rjDef, wf.Stopped)
		rjDef.OnFailure(wf.Blocked, rjStop)
		rjDef.OnFailure(wf.Unavailable, rjStop)
		rjScout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), rjScout.To(rjStop, "x")))
		rjScout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		rjScout.Then(rjScout.To(rjWork, "next"))
		wf.MaxVisits(wf.Const(3), rjWork.To(rjStop, "visits").Ends(wf.Stopped, "visits"))
		rjWork.Spec(wf.PromptText("work"), wf.Retry[ffReview](wf.Const(1), rjWork.To(rjStop, "x")))
		rjWork.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(rjScout))
		rjWork.Then(rjWork.To(rjVerify, "check"))
		rjVerify.Retry(wf.Retry[rjCheck](wf.Const(1), rjVerify.To(rjStop, "unverified").Ends(wf.Stopped, "unverified")))
		rjVerify.Then(rjVerify.To(rjDone, "done"))

		rState, rWs := t.TempDir(), t.TempDir()
		rProc := newFFProc()
		rThreads := []string{"t-rj-scout", "t-rj-w1", "t-rj-w2"}
		rProc.onStart = func(idx, _ int, _ []string, out string) {
			_ = os.WriteFile(out, []byte(codexTurnStream(rThreads[idx-1], int64(200*idx), 0, 20)), 0o600)
		}
		re := wf.NewEngine(wf.FileJournal(rState), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{rjDef},
			RunID:           "r-cx-autoreject",
			StateRoot:       rState,
			Workspace:       rWs,
			Harness:         "claude",
			HeadlessProcess: rProc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(rState, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(re)
		rRun, err := re.Run(rjDef, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rDrv := &wf.RunDriver{
			Run:         rRun,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "coord-rj"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			Out:         &bytes.Buffer{},
		}
		if _, err := rDrv.Step(re); err != nil {
			t.Fatal(err)
		}
		if _, err := re.Done(rRun, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		// Visit 1 of rjWork: leaf fork launches WITH --ephemeral even when downstream rjVerify can raise wf.Reject!
		if _, err := rDrv.Step(re); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(rProc.argvs[1], "t-rj-scout") || !slices.Contains(rProc.argvs[1], "--ephemeral") {
			t.Fatalf("visit 1 argv = %q, want fork t-rj-scout WITH --ephemeral", rProc.argvs[1])
		}
		if _, err := re.Done(rRun, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"bad"}`)}); err != nil {
			t.Fatal(err)
		}
		// Visit 2 of rjWork (after auto-Reject): cleanly re-forks upstream t-rj-scout WITH --ephemeral!
		if _, err := rDrv.Step(re); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(rProc.argvs[2], "t-rj-scout") || slices.Contains(rProc.argvs[2], "t-rj-w1") || !slices.Contains(rProc.argvs[2], "--ephemeral") {
			t.Fatalf("visit 2 argv = %q, want re-fork t-rj-scout WITH --ephemeral", rProc.argvs[2])
		}
		if _, err := re.Done(rRun, "ffReview#2", wf.Submission{Output: json.RawMessage(`{"summary":"good"}`)}); err != nil {
			t.Fatal(err)
		}
		rSt, err := re.Status(rRun)
		if err != nil || rSt.Phase != wf.RunEnded || rSt.Outcome != wf.Success {
			t.Fatalf("final status = %+v, %v", rSt, err)
		}
		for _, dg := range rSt.Degraded {
			if dg.Kind == wf.DegradedForkSessionMissing {
				t.Fatalf("unexpected DegradedForkSessionMissing on ephemeral auto-Reject fallback: %+v", dg)
			}
		}
	})
}

func TestForkFromCrossModelBridgeDirectBelowMinAndRetryFallback(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	runCase := func(t *testing.T, childHarness string, items []string, forkMin int, failBridge bool) (*ffScriptedProc, string, wf.RunID, *wf.Engine, *wf.RunDriver) {
		t.Helper()
		assets := t.TempDir()
		const childTmpl = `{{#if FORKED}}FORKED-BODY {{item}}{{else}}FRESH-BODY {{item}}{{/if}}` + "\n"
		if err := os.WriteFile(filepath.Join(assets, "child.tmpl.md"), []byte(childTmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assets, "scout.tmpl.md"), []byte("Scout.\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		cd := wf.New("xm-item")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(
			wf.PromptTemplate("{assets}/child.tmpl.md", wf.Forked(), wf.Label("item", wf.ChildInput())),
			wf.Retry[ffReview](wf.Const(2), rev.To(cstop, "x")),
		)
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed(childHarness)))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
		cd.Assets(assets)

		def := wf.New("ff-xmodel-" + childHarness)
		scout := wf.NewAgent[ffScout, ffOut](def)
		fan := wf.NewMap[ffMap](def, wf.FromValues(items...), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		done := wf.NewTerminal[ffDone](def, wf.Success)
		stop := wf.NewTerminal[ffStop](def, wf.Stopped)
		def.OnFailure(wf.Blocked, stop)
		def.OnFailure(wf.Unavailable, stop)

		scout.Spec(wf.PromptTemplate("{assets}/scout.tmpl.md"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)))
		scout.Then(scout.To(fan, "fan"))

		fan.Dispatch(wf.ForkFrom(scout))
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
		def.Assets(assets)

		coordHarness := "claude"
		if childHarness == "claude" {
			coordHarness = "codex"
		}
		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, argv []string, out string) {
			if childHarness == "codex" {
				if failBridge && idx == 2 {
					_ = os.WriteFile(out, []byte(`{"type":"thread.started","thread_id":"bridge-bad"}`+"\n"+`{"type":"error","message":"boom"}`+"\n"), 0o600)
					return
				}
				tid := "cx-scout"
				if idx == 2 && len(items) >= forkMin && forkMin > 0 {
					tid = "cx-bridge"
				} else if idx >= 2 {
					tid = "cx-child-" + jsonNumber(int64(idx))
				}
				_ = os.WriteFile(out, []byte(codexTurnStream(tid, 200, 0, 20)), 0o600)
				return
			}
			// Claude stream: 1-turn guarded stream for bridge (Seed), normal turn-ended stream for agents.
			if slices.Contains(argv, "--input-format") {
				if failBridge {
					_ = os.WriteFile(out, []byte(sdSeedGuard+sdSeedInit+`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{}}]}}`+"\n"+sdSeedOK), 0o600)
					return
				}
				_ = os.WriteFile(out, []byte(sdSeedGuard+sdSeedTurn), 0o600)
				return
			}
			_ = os.WriteFile(out, []byte(drTurnEnded), 0o600)
		}

		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-xm",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         coordHarness,
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: coordHarness, Session: "coord-xm"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     forkMin,
			Out:         &bytes.Buffer{},
		}
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("Scout Step = %v, %v", st, err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"s"}`)}); err != nil {
			t.Fatal(err)
		}
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("Fan Step = %v, %v", st, err)
		}
		return proc, state, run, e, drv
	}

	t.Run("below_ForkMin_forks_upstream_directly_without_bridge", func(t *testing.T) {
		proc, _, _, _, _ := runCase(t, "codex", []string{"a", "b"}, 3, false)
		// 1 scout + 2 direct cross-model children = 3 starts (no bridge!).
		if proc.starts != 3 {
			t.Fatalf("starts = %d, want 3 (no bridge below ForkMin)", proc.starts)
		}
		for i := 1; i < 3; i++ {
			if !slices.Contains(proc.argvs[i], "fork") || !slices.Contains(proc.argvs[i], "cx-scout") {
				t.Fatalf("child %d argv = %q, want direct fork of cx-scout", i, proc.argvs[i])
			}
			if !strings.Contains(proc.stdins[i], "FORKED-BODY") {
				t.Fatalf("child %d stdin missing FORKED-BODY:\n%s", i, proc.stdins[i])
			}
		}
	})

	for _, h := range []string{"codex", "claude"} {
		t.Run("at_ForkMin_runs_1_turn_bridge_then_forks_children_"+h, func(t *testing.T) {
			proc, state, run, e, drv := runCase(t, h, []string{"a", "b", "c"}, 3, false)
			// 1 scout + 1 bridge + 3 children = 5 starts.
			if proc.starts != 5 {
				t.Fatalf("%s: starts = %d, want 5 (1 scout + 1 bridge + 3 children)", h, proc.starts)
			}
			scoutSession := "cx-scout"
			bridgeSession := "cx-bridge"
			if h == "claude" {
				scoutSession = argAfter(proc.argvs[0], "--session-id")
				bridgeSession = argAfter(proc.argvs[1], "--session-id")
				if argAfter(proc.argvs[1], "--resume") != scoutSession || !slices.Contains(proc.argvs[1], "--fork-session") || !slices.Contains(proc.argvs[1], "--input-format") || !strings.Contains(argAfter(proc.argvs[1], "--settings"), "wf-seed-guard") {
					t.Fatalf("claude bridge argv = %q", proc.argvs[1])
				}
			} else {
				if !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[1], scoutSession) || slices.Contains(proc.argvs[1], "--ephemeral") {
					t.Fatalf("codex bridge argv = %q", proc.argvs[1])
				}
			}
			for i := 2; i < 5; i++ {
				if h == "claude" {
					if argAfter(proc.argvs[i], "--resume") != bridgeSession {
						t.Fatalf("claude child %d did not fork bridge %s: %q", i, bridgeSession, proc.argvs[i])
					}
				} else {
					// Even though rev declares Retry(Const(2)), leaf forks on Codex launch WITH --ephemeral
					// on Attempt 1 to preserve the parent bridge's prompt_cache_key.
					if !slices.Contains(proc.argvs[i], bridgeSession) || !slices.Contains(proc.argvs[i], "--ephemeral") {
						t.Fatalf("codex child %d did not fork bridge %s with --ephemeral: %q", i, bridgeSession, proc.argvs[i])
					}
				}
				if !strings.Contains(proc.stdins[i], "FORKED-BODY") {
					t.Fatalf("%s child %d stdin missing FORKED-BODY:\n%s", h, i, proc.stdins[i])
				}
			}

			// Verify retry after AttemptLost(LostCauseDied): children exited without done (turn-ended),
			// so next Step restarts them and re-forks the bridge session with FORKED=true (and no prior-turn resume note).
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if proc.starts != 8 {
				t.Fatalf("%s: after retry starts = %d, want 8", h, proc.starts)
			}
			for i := 5; i < 8; i++ {
				if h == "claude" {
					if argAfter(proc.argvs[i], "--resume") != bridgeSession || !slices.Contains(proc.argvs[i], "--fork-session") {
						t.Fatalf("claude retry child %d did not re-fork bridge %s: %q", i, bridgeSession, proc.argvs[i])
					}
				} else {
					if !slices.Contains(proc.argvs[i], "fork") || !slices.Contains(proc.argvs[i], bridgeSession) || !slices.Contains(proc.argvs[i], "--ephemeral") {
						t.Fatalf("codex retry child %d did not re-fork bridge %s with --ephemeral: %q", i, bridgeSession, proc.argvs[i])
					}
				}
				if !strings.Contains(proc.stdins[i], "FORKED-BODY") || strings.Contains(proc.stdins[i], "FRESH-BODY") {
					t.Fatalf("%s retry child %d stdin must render FORKED=true:\n%s", h, i, proc.stdins[i])
				}
				if strings.Contains(proc.stdins[i], "resumes a forked copy of your prior session") {
					t.Fatalf("%s retry child %d stdin must NOT claim prior-session resume:\n%s", h, i, proc.stdins[i])
				}
				if !strings.Contains(proc.stdins[i], "was lost while running") {
					t.Fatalf("%s retry child %d stdin missing lost-predecessor note:\n%s", h, i, proc.stdins[i])
				}
			}
			_ = state
			_ = run
		})
	}

	t.Run("failed_bridge_falls_back_to_direct_cross_model_fork", func(t *testing.T) {
		proc, _, _, _, _ := runCase(t, "codex", []string{"a", "b", "c"}, 3, true)
		if proc.starts != 5 {
			t.Fatalf("starts = %d, want 5", proc.starts)
		}
		for i := 2; i < 5; i++ {
			if !slices.Contains(proc.argvs[i], "fork") || !slices.Contains(proc.argvs[i], "cx-scout") {
				t.Fatalf("child %d should fall back to direct fork of cx-scout: %q", i, proc.argvs[i])
			}
			if !strings.Contains(proc.stdins[i], "FORKED-BODY") {
				t.Fatalf("child %d stdin should still have FORKED-BODY on direct fork:\n%s", i, proc.stdins[i])
			}
		}
	})
}

func TestForkFromDrainsRunningUpstreamOutsideLock(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED{{else}}FRESH{{/if}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := wf.New("ff-drain")
	scout := wf.NewAgent[ffScout, ffOut](d)
	rev := wf.NewAgent[ffReview, ffOut](d)
	done := wf.NewTerminal[ffDone](d, wf.Success)
	stop := wf.NewTerminal[ffStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	scout.Then(scout.To(rev, "next"))

	rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
	rev.Then(rev.To(done, "done"))
	d.Assets(assets)

	state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
	proc := newFFProc()
	var scoutPid int
	var scoutOut string
	proc.onStart = func(idx, pid int, _ []string, out string) {
		if idx == 1 {
			proc.mu.Lock()
			scoutPid = pid
			scoutOut = out
			proc.states[pid] = wf.HeadlessRunning
			proc.mu.Unlock()
			return
		}
		_ = os.WriteFile(out, []byte(codexTurnStream("thread-rev", 300, 0, 30)), 0o600)
	}

	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-drain",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "claude",
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	wf.SkipForkSessionVerify(e)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "c1"}
	env := []string{"PATH=" + bin}
	ins, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs scout: %v", err)
	}
	if _, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	// Scout calls Done while its process is still HeadlessRunning and stdout hasn't flushed yet!
	if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs rev: %v", err)
	}

	// Flush Scout's closing stream and mark HeadlessExited 80ms into SpawnWith's outside-lock drain.
	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = os.WriteFile(scoutOut, []byte(codexTurnStream("thread-scout-drained", 150, 0, 20)), 0o600)
		proc.mu.Lock()
		proc.states[scoutPid] = wf.HeadlessExited
		proc.mu.Unlock()
	}()

	res, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.ForkOf != "thread-scout-drained" || !slices.Contains(proc.argvs[1], "thread-scout-drained") || !strings.Contains(proc.stdins[1], "FORKED") {
		t.Fatalf("SpawnWith did not drain and fork Scout: res=%+v, argv=%q, stdin=%s", res, proc.argvs[1], proc.stdins[1])
	}
	proc.mu.Lock()
	stops := proc.stops[scoutPid]
	proc.mu.Unlock()
	if stops != 0 {
		t.Fatalf("upstream drain must not kill running Scout (stops=%d)", stops)
	}
}

func TestForkFromGracefulFallbacks(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	t.Run("cross_harness_and_codex_writable_and_home_mismatch_and_done_when", func(t *testing.T) {
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED{{else}}FRESH{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Cross-harness: claude Scout -> codex Review -> fresh launch, FORKED=false.
		{
			d := wf.New("ff-xh")
			scout := wf.NewAgent[ffScout, ffOut](d)
			rev := wf.NewAgent[ffReview, ffOut](d)
			done := wf.NewTerminal[ffDone](d, wf.Success)
			stop := wf.NewTerminal[ffStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)
			scout.Spec(wf.PromptText("s"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
			scout.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")))
			scout.Then(scout.To(rev, "next"))
			rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
			rev.Dispatch(wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
			rev.Then(rev.To(done, "done"))
			d.Assets(assets)

			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			proc := newFFProc()
			e := wf.NewEngine(wf.MemJournal(), wf.NewAdapters(), wf.EngineOptions{
				Defs: []*wf.Def{d}, RunID: "r1", StateRoot: state, Workspace: ws, Harness: "pi",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, _ := e.Run(d, nil, nil)
			co := wf.Coordinator{Harness: "pi", Session: "c1"}
			env := []string{"PATH=" + bin}
			ins, _ := e.HandOutAs(run, 1, co)
			_, _ = e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			_, _ = e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"s"}`)})
			ins, _ = e.HandOutAs(run, 1, co)
			res, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			if err != nil || res.ForkOf != "" || slices.Contains(proc.argvs[1], "fork") || !strings.Contains(proc.stdins[1], "FRESH") {
				t.Fatalf("cross-harness fallback failed: res=%+v err=%v argv=%q stdin=%s", res, err, proc.argvs[1], proc.stdins[1])
			}
		}

		// 2. Codex Writable child (WritableFork=true) forks with -C ws --add-dir state; Home mismatch falls back to fresh.
		for _, writable := range []bool{true, false} {
			d := wf.New("ff-cx-fb")
			scout := wf.NewAgent[ffScout, ffOut](d)
			rev := wf.NewAgent[ffReview, ffOut](d)
			done := wf.NewTerminal[ffDone](d, wf.Success)
			stop := wf.NewTerminal[ffStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)
			scout.Spec(wf.PromptText("s"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
			scout.Dispatch(wf.OnFamily(wf.FamilyNamed("codex")))
			scout.Then(scout.To(rev, "next"))
			rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
			opts := []wf.DispatchOption{wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout)}
			if writable {
				opts = append(opts, wf.Writable())
			}
			rev.Dispatch(opts...)
			rev.Then(rev.To(done, "done"))
			d.Assets(assets)

			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			proc := newFFProc()
			proc.onStart = func(_, _ int, _ []string, out string) {
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-s1", 100, 0, 10)), 0o600)
			}
			e := wf.NewEngine(wf.MemJournal(), wf.NewAdapters(), wf.EngineOptions{
				Defs: []*wf.Def{d}, RunID: "r2", StateRoot: state, Workspace: ws, Harness: "claude",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, _ := e.Run(d, nil, nil)
			co := wf.Coordinator{Harness: "claude", Session: "c1"}
			env1 := []string{"PATH=" + bin, "CODEX_HOME=/home/a"}
			env2 := env1
			if !writable {
				env2 = []string{"PATH=" + bin, "CODEX_HOME=/home/b"} // home mismatch
			}
			ins, _ := e.HandOutAs(run, 1, co)
			_, _ = e.SpawnWith(run, ins[0].Claim, co, env1, wf.SpawnOptions{SingleShot: true})
			_, _ = e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"s"}`)})
			ins, _ = e.HandOutAs(run, 1, co)
			res, err := e.SpawnWith(run, ins[0].Claim, co, env2, wf.SpawnOptions{SingleShot: true})
			if writable {
				if err != nil || res.ForkOf != "cx-s1" || !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[1], ws) || !slices.Contains(proc.argvs[1], "--add-dir") || !strings.Contains(proc.stdins[1], "FORKED") {
					t.Fatalf("codex writable fork failed: res=%+v err=%v argv=%q stdin=%s", res, err, proc.argvs[1], proc.stdins[1])
				}
			} else if err != nil || res.ForkOf != "" || slices.Contains(proc.argvs[1], "fork") || !strings.Contains(proc.stdins[1], "FRESH") {
				t.Fatalf("home mismatch fallback failed: res=%+v err=%v argv=%q stdin=%s", res, err, proc.argvs[1], proc.stdins[1])
			}
		}

		// 3. DoneWhen on upstream (visit 1 ran agent, visit 2 completed via DoneWhen) -> visit 2 Review launches fresh!
		{
			obs := wf.Observe[bool]("fake", "ready", nil)
			readyFlag := false
			reg := wf.NewAdapters()
			if err := reg.Register(boolObsAdapter{ready: &readyFlag}); err != nil {
				t.Fatal(err)
			}

			d := wf.New("ff-donewhen")
			round := d.Counter("round")
			scout := wf.NewAgent[ffScout, ffOut](d)
			rev := wf.NewAgent[ffReview, ffOut](d)
			done := wf.NewTerminal[ffDone](d, wf.Success)
			stop := wf.NewTerminal[ffStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)

			wf.DoneWhen(scout, obs, "ready")
			scout.Spec(wf.PromptText("s"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
			scout.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")))
			scout.Then(scout.To(rev, "next"))

			rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
			rev.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")), wf.ForkFrom(scout))
			back := rev.To(scout, "again").With(round.Inc())
			toDone := rev.To(done, "done")
			rev.Route(func(_ ffOut, c wf.Ctx) wf.Edge[ffReview] {
				if c.Count(round) == 0 {
					return back
				}
				return toDone
			}, back, toDone)
			d.Assets(assets)

			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			proc := newFFProc()
			e := wf.NewEngine(wf.MemJournal(), reg, wf.EngineOptions{
				Defs: []*wf.Def{d}, RunID: "r3", StateRoot: state, Workspace: ws, Harness: "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, _ := e.Run(d, nil, nil)
			co := wf.Coordinator{Harness: "codex", Session: "c1"}
			env := []string{"PATH=" + bin}

			// Visit 1: Scout runs as agent, Review forks Scout!
			ins, _ := e.HandOutAs(run, 1, co)
			spScout, _ := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			_, _ = e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"v1"}`)})
			ins, _ = e.HandOutAs(run, 1, co)
			res1, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			if err != nil || res1.ForkOf != spScout.Session || !strings.Contains(proc.stdins[1], "FORKED") {
				t.Fatalf("visit 1 Review should fork Scout: res=%+v err=%v", res1, err)
			}

			// Flip DoneWhen true for Visit 2 of Scout -> CompletedByObservation clears AcceptedUnits!
			readyFlag = true
			_, _ = e.Done(run, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"r1"}`)})
			ins, _ = e.HandOutAs(run, 1, co)
			if len(ins) != 1 || ins[0].Name != "ffReview#2" {
				t.Fatalf("expected ffReview#2 after DoneWhen on ffScout, got %+v", ins)
			}
			res2, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			if err != nil || res2.ForkOf != "" || slices.Contains(proc.argvs[2], "--resume") || !strings.Contains(proc.stdins[2], "FRESH") {
				t.Fatalf("visit 2 Review after DoneWhen must NOT fork visit 1 session: res=%+v err=%v argv=%q stdin=%s", res2, err, proc.argvs[2], proc.stdins[2])
			}
		}
	})
}

type boolObsAdapter struct{ ready *bool }

func (a boolObsAdapter) Ops() []string { return []string{"fake.ready"} }
func (a boolObsAdapter) Read(_ string, _ wf.ObservationDesc) (json.RawMessage, error) {
	return json.Marshal(*a.ready)
}
func (a boolObsAdapter) Apply(string, wf.ExternalEffect) (json.RawMessage, error) { return nil, nil }
func (a boolObsAdapter) Check(string, wf.ExternalEffect) (wf.EffectStatus, error) {
	return wf.EffectUnknown, nil
}

func TestForkFromCumulativeUsageSubtractionBudgetAndSQLiteCache(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	t.Run("codex_2_hop_subtraction_and_run_token_budget_and_sqlite_reopen", func(t *testing.T) {
		cd := wf.New("u-item").Labels("review")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(wf.PromptText("rev"), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("codex")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })

		d := wf.New("ff-usage-codex")
		scout := wf.NewAgent[ffScout, ffOut](d).Labels("scout")
		fan := wf.NewMap[ffMap](d, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(fan, "fan"))
		fan.Dispatch(wf.ForkFrom(scout))
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		// Start 1: Scout -> Input:1000 (1200-200), CacheRead:200, Output:100 => Total:1100
		// Start 2: Bridge -> cumulative Input:1050 (2250-1200), CacheRead:1200, Output:110 => Total:1160 (delta=60)
		// Start 3,4: Child 1,2 -> cumulative Input:1250 (3450-2200), CacheRead:2200, Output:190 => Total:1440 (delta=280 each)
		// Start 5: Child 3 -> rollover test (cumulative lower than bridge baseline: Total:500 => clamped delta=0)
		proc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				_ = os.WriteFile(out, []byte(codexTurnStream("t-scout", 1200, 200, 100)), 0o600)
			case 2:
				_ = os.WriteFile(out, []byte(codexTurnStream("t-bridge", 2250, 1200, 110)), 0o600)
			case 3, 4:
				_ = os.WriteFile(out, []byte(codexTurnStream("t-c"+jsonNumber(int64(idx)), 3450, 2200, 190)), 0o600)
			case 5:
				_ = os.WriteFile(out, []byte(codexTurnStream("t-c5", 400, 100, 50)), 0o600)
			}
		}

		j := wf.FileJournal(state)
		mkEngine := func(jr wf.Journal) *wf.Engine {
			eng := wf.NewEngine(jr, wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           "r-u-cx",
				StateRoot:       state,
				Workspace:       ws,
				Harness:         "claude",
				RunBudget:       wf.RunBudget{Tokens: 2000},
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(eng)
			return eng
		}
		e := mkEngine(j)
		// RunBudget.Tokens = 2000: true agent unit deltas = 1100 + 280 + 280 + 0 = 1660 (<= 2000).
		// Without cumulative subtraction, 1100 + 1440 + 1440 + 350 = 4330 would trip BudgetStopped!
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c1"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"s"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		for _, item := range []string{"a", "b", "c"} {
			if _, err := e.Done(run, "ffMap/"+item+"/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		e.DrainEndedHeadless(run, time.Second)
		st, err := e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		if st.Phase != wf.RunEnded || st.Outcome != wf.Success || st.BudgetStop != "" {
			t.Fatalf("Status = %+v, want ended Success without budget stop", st)
		}
		// 1100 (scout) + 280 + 280 + 0 (clamped) = 1660 unit tokens (bridge is a seed row, not a unit token).
		if st.Tokens != 1660 {
			t.Fatalf("Status.Tokens = %d, want 1660 (exact per-unit deltas)", st.Tokens)
		}

		// Open a fresh FileJournal over the same SQLite run.db to exercise state_cache decode/foldcheck with sqliteCacheVersion=4.
		j2 := wf.FileJournal(state)
		e2 := mkEngine(j2)
		rep, err := e2.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		// Total across all rows (including seed:t-bridge's 60 delta tokens) = 1660 + 60 = 1720.
		if rep.Total.TotalTokens != 1720 || rep.Total.UnitCount != 5 {
			t.Fatalf("UsageReport.Total = %+v, want 5 rows totalling 1720 tokens", rep.Total)
		}
	})

	t.Run("claude_cumulative_total_cost_usd_vs_since_last_and_rollover", func(t *testing.T) {
		for _, useSinceLast := range []bool{false, true} {
			d := wf.New("ff-usage-claude")
			scout := wf.NewAgent[ffScout, ffOut](d)
			rev := wf.NewAgent[ffReview, ffOut](d)
			done := wf.NewTerminal[ffDone](d, wf.Success)
			stop := wf.NewTerminal[ffStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)
			scout.Spec(wf.PromptText("s"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
			scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
			scout.Then(scout.To(rev, "next"))
			rev.Spec(wf.PromptText("r"), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
			rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")), wf.ForkFrom(scout))
			rev.Then(rev.To(done, "done"))

			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			proc := newFFProc()
			proc.onStart = func(idx, _ int, _ []string, out string) {
				if idx == 1 {
					// Scout costs $0.20
					_ = os.WriteFile(out, []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.20,"usage":{"input_tokens":100,"output_tokens":50}}`+"\n"), 0o600)
					return
				}
				if useSinceLast {
					// total_cost_usd is cumulative $0.28, since_last is delta $0.08 -> must NOT double-subtract!
					_ = os.WriteFile(out, []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.28,"usage":{"input_tokens":60,"output_tokens":30},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.08}}}`+"\n"), 0o600)
				} else {
					// No since_last: total_cost_usd is cumulative $0.28 -> subtract $0.20 => $0.08!
					_ = os.WriteFile(out, []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.28,"usage":{"input_tokens":60,"output_tokens":30}}`+"\n"), 0o600)
				}
			}
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs: []*wf.Def{d}, RunID: "r-cl", StateRoot: state, Workspace: ws, Harness: "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, _ := e.Run(d, nil, nil)
			co := wf.Coordinator{Harness: "codex", Session: "c1"}
			env := []string{"PATH=" + bin}
			ins, _ := e.HandOutAs(run, 1, co)
			_, _ = e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			_, _ = e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"s"}`)})
			ins, _ = e.HandOutAs(run, 1, co)
			_, _ = e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			_, _ = e.Done(run, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"r"}`)})
			e.DrainEndedHeadless(run, time.Second)

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Units) != 2 || math.Abs(rep.Units[0].CostUSD-0.20) > 1e-9 || math.Abs(rep.Units[1].CostUSD-0.08) > 1e-9 || !rep.Total.CostReported || math.Abs(rep.Total.CostUSD-0.28) > 1e-9 {
				t.Fatalf("useSinceLast=%v: unexpected Claude usage units=%+v total=%+v", useSinceLast, rep.Units, rep.Total)
			}
		}
	})
}

func writeJSONFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

type failJournal struct {
	wf.Journal
	mu   sync.Mutex
	down bool
	err  error
}

func (j *failJournal) Append(r wf.JournalRecord) error {
	j.mu.Lock()
	down := j.down
	err := j.err
	j.mu.Unlock()
	if down {
		return err
	}
	return j.Journal.Append(r)
}

func TestForkFromInterruptedSpawnPreservesBaselineOnRecovery(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	d := wf.New("ff-interrupted")
	scout := wf.NewAgent[ffScout, ffOut](d)
	rev := wf.NewAgent[ffReview, ffOut](d)
	done := wf.NewTerminal[ffDone](d, wf.Success)
	stop := wf.NewTerminal[ffStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	scout.Then(scout.To(rev, "next"))

	rev.Spec(wf.PromptText("rev"), wf.Retry[ffReview](wf.Const(2), rev.To(stop, "x")))
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
	rev.Then(rev.To(done, "done"))

	state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
	errJournalDown := errors.New("journal append interrupted after process start")
	fj := &failJournal{Journal: wf.FileJournal(state), err: errJournalDown}
	proc := newFFProc()
	proc.onStart = func(idx, _ int, _ []string, out string) {
		switch idx {
		case 1:
			// Scout: 1000 input + 100 output = 1100 total tokens.
			_ = os.WriteFile(out, []byte(codexTurnStream("t-scout-crash", 1000, 0, 100)), 0o600)
		case 2:
			// Forked Review child starts and writes cumulative 2250 input (1000 cached => 1250 uncached) + 150 output = 1400 cumulative TotalTokens (delta = 300),
			// then the journal fails before the PID-bearing HeadlessStartedData commits!
			_ = os.WriteFile(out, []byte(codexTurnStream("t-rev-crashed", 2250, 1000, 150)), 0o600)
			fj.mu.Lock()
			fj.down = true
			fj.mu.Unlock()
		}
	}

	e := wf.NewEngine(fj, wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-crash-fork",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "claude",
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	wf.SkipForkSessionVerify(e)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "c1"}
	env := []string{"PATH=" + bin}

	ins, err := e.HandOutAs(run, 1, co)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); !errors.Is(err, errJournalDown) {
		t.Fatalf("SpawnWith err = %v, want %v", err, errJournalDown)
	}

	// Restore journal: the detached child survived the interrupted SpawnWith (only Pid==0 reservation is in journal)
	// and submits Done; harvested usage must subtract Scout's 1100 baseline -> 300 delta (1400 total, not 2500).
	fj.mu.Lock()
	fj.down = false
	fj.mu.Unlock()
	if _, err := e.Done(run, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"done"}`)}); err != nil {
		t.Fatal(err)
	}
	e.DrainEndedHeadless(run, time.Second)

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Units) != 2 || rep.Units[0].TotalTokens != 1100 || rep.Units[1].TotalTokens != 300 || rep.Total.TotalTokens != 1400 {
		t.Fatalf("interrupted forked child double-counted inherited tokens: units=%+v total=%+v", rep.Units, rep.Total)
	}
}

func TestOlderCodexWithoutForkSubcommandFallsBackToFreshExec(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	makeOlderCodexBin := func(t *testing.T) string {
		t.Helper()
		bin := t.TempDir()
		const oldCodex = "#!/bin/sh\nif [ \"$1\" = \"exec\" ] && [ \"$2\" = \"fork\" ]; then\n  echo \"error: unrecognized subcommand 'fork'\" >&2\n  exit 2\nfi\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(oldCodex), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return bin
	}

	t.Run("shared_template_falls_back_to_fresh_inline_without_seeding_or_pausing", func(t *testing.T) {
		assets := t.TempDir()
		const tmpl = "SHARED-RULES-BLOCK\nWorker item {{item}}.\n"
		if err := os.WriteFile(filepath.Join(assets, "work.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New("old-cx-item")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(wf.PromptTemplate("{assets}/work.tmpl.md", wf.Label("item", wf.ChildInput())), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("codex")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })

		d := wf.New("old-cx-shared")
		fan := wf.NewMap[ffMap](d, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
		d.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeOlderCodexBin(t)
		proc := newFFProc()
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-old-shared",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c1"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     3,
			Out:         &out,
		}
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("drv.Step = %v, %v (older Codex without fork must not pause drive)", st, err)
		}
		if proc.starts != 3 || strings.Contains(out.String(), "seeded ") {
			t.Fatalf("expected 3 fresh starts and 0 seeds, got starts=%d out=%s", proc.starts, out.String())
		}
		for i := 0; i < 3; i++ {
			if slices.Contains(proc.argvs[i], "fork") {
				t.Fatalf("child %d must not use codex exec fork on older CLI: %q", i, proc.argvs[i])
			}
			if !strings.Contains(proc.stdins[i], "SHARED-RULES-BLOCK") || !strings.Contains(proc.stdins[i], "Worker item ") {
				t.Fatalf("child %d must receive whole prompt inline:\n%s", i, proc.stdins[i])
			}
		}
	})

	t.Run("fork_from_falls_back_to_fresh_exec_and_forked_false", func(t *testing.T) {
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED-ONLY{{else}}FRESH-FALLBACK{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New("old-cx-forkfrom")
		scout := wf.NewAgent[ffScout, ffOut](d)
		rev := wf.NewAgent[ffReview, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(rev, "next"))
		rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
		rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
		rev.Then(rev.To(done, "done"))
		d.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeOlderCodexBin(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			_ = os.WriteFile(out, []byte(codexTurnStream("t-old-"+jsonNumber(int64(idx)), 100, 0, 10)), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-old-ff",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c1"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     1,
			Out:         &bytes.Buffer{},
		}
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("Scout Step = %v, %v", st, err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("Review Step = %v, %v", st, err)
		}
		if slices.Contains(proc.argvs[1], "fork") || !strings.Contains(proc.stdins[1], "FRESH-FALLBACK") || strings.Contains(proc.stdins[1], "FORKED-ONLY") {
			t.Fatalf("older Codex ForkFrom did not fall back cleanly: argv=%q stdin=%s", proc.argvs[1], proc.stdins[1])
		}
	})
}

type (
	ffWave1 struct{}
	ffWave2 struct{}
	ffWave3 struct{}
)

func claudeTwoTurnSeedStream(session, model string, t1Write, t2Read int64) string {
	return `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n" +
		`{"type":"system","subtype":"init","session_id":"` + session + `","permissionMode":"dontAsk","model":"` + model + `"}` + "\n" +
		`{"type":"assistant","message":{"id":"s1","model":"` + model + `","usage":{"input_tokens":50,"cache_creation_input_tokens":` + jsonNumber(t1Write) + `,"cache_read_input_tokens":0,"output_tokens":5},"content":[{"type":"text","text":"READY"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"READY","usage":{"input_tokens":50,"cache_creation_input_tokens":` + jsonNumber(t1Write) + `,"cache_read_input_tokens":0,"output_tokens":5},"model_usage_since_last_result":{"` + model + `":{"costUSD":0.02}}}` + "\n" +
		`{"type":"system","subtype":"init","session_id":"` + session + `","permissionMode":"dontAsk","model":"` + model + `"}` + "\n" +
		`{"type":"assistant","message":{"id":"s2","model":"` + model + `","usage":{"input_tokens":50,"cache_creation_input_tokens":0,"cache_read_input_tokens":` + jsonNumber(t2Read) + `,"output_tokens":5},"content":[{"type":"text","text":"READY"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"READY","usage":{"input_tokens":50,"cache_creation_input_tokens":0,"cache_read_input_tokens":` + jsonNumber(t2Read) + `,"output_tokens":5},"model_usage_since_last_result":{"` + model + `":{"costUSD":0.01}}}` + "\n"
}

func claudeOneTurnBridgeStream(session, model string, inTok, cacheWrite, cacheRead int64) string {
	return `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n" +
		`{"type":"system","subtype":"init","session_id":"` + session + `","permissionMode":"dontAsk","model":"` + model + `"}` + "\n" +
		`{"type":"assistant","message":{"id":"b1","model":"` + model + `","usage":{"input_tokens":` + jsonNumber(inTok) + `,"cache_creation_input_tokens":` + jsonNumber(cacheWrite) + `,"cache_read_input_tokens":` + jsonNumber(cacheRead) + `,"output_tokens":5},"content":[{"type":"text","text":"READY"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"READY","usage":{"input_tokens":` + jsonNumber(inTok) + `,"cache_creation_input_tokens":` + jsonNumber(cacheWrite) + `,"cache_read_input_tokens":` + jsonNumber(cacheRead) + `,"output_tokens":5},"model_usage_since_last_result":{"` + model + `":{"costUSD":0.02}}}` + "\n"
}

func claudeAgentTurnStream(session, model string, inTok, cacheWrite, cacheRead, outTok int64) string {
	return `{"type":"system","subtype":"init","session_id":"` + session + `","model":"` + model + `"}` + "\n" +
		`{"type":"assistant","message":{"id":"a1","model":"` + model + `","usage":{"input_tokens":` + jsonNumber(inTok) + `,"cache_creation_input_tokens":` + jsonNumber(cacheWrite) + `,"cache_read_input_tokens":` + jsonNumber(cacheRead) + `,"output_tokens":` + jsonNumber(outTok) + `},"content":[{"type":"text","text":"done"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"done","usage":{"input_tokens":` + jsonNumber(inTok) + `,"cache_creation_input_tokens":` + jsonNumber(cacheWrite) + `,"cache_read_input_tokens":` + jsonNumber(cacheRead) + `,"output_tokens":` + jsonNumber(outTok) + `},"model_usage_since_last_result":{"` + model + `":{"costUSD":0.03}}}` + "\n"
}

func TestForkCacheParityAndAutoFallback(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	t.Run("same_model_fork_hit_keeps_forking_enabled_in_wave_2", func(t *testing.T) {
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED-DELTA{{else}}FRESH-FULL{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New("parity-hit")
		scout := wf.NewAgent[ffScout, ffOut](d)
		w1 := wf.NewAgent[ffWave1, ffOut](d)
		w2 := wf.NewAgent[ffWave2, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(w1, "w1"))
		w1.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffWave1](wf.Const(1), w1.To(stop, "x")))
		w1.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
		w1.Then(w1.To(w2, "w2"))
		w2.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffWave2](wf.Const(1), w2.To(stop, "x")))
		w2.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
		w2.Then(w2.To(done, "done"))
		d.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				// Scout: 8000 context (input=8000, cached=0).
				_ = os.WriteFile(out, []byte(codexTurnStream("t-scout", 8000, 0, 100)), 0o600)
			case 2, 3:
				// Children fork Scout with turn-1 delta cacheRead = 4500 >= 4000 (8000/2) -> hit!
				_ = os.WriteFile(out, []byte(codexTurnStream("t-w"+jsonNumber(int64(idx)), 13000, 4500, 200)), 0o600)
			}
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-hit",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c1"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		for _, unitName := range []string{"ffScout#1", "ffWave1#1", "ffWave2#1"} {
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, unitName, wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		e.DrainEndedHeadless(run, time.Second)
		if !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[2], "fork") ||
			!strings.Contains(proc.stdins[2], "FORKED-DELTA") {
			t.Fatalf("wave 2 should remain forked after wave 1 parity hit: argv2=%q stdin2=%s", proc.argvs[2], proc.stdins[2])
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.ForkCacheWarnings) != 0 {
			t.Fatalf("ForkCacheWarnings = %+v, want empty", rep.ForkCacheWarnings)
		}
		rendered := wf.RenderUsage(rep)
		if !strings.Contains(rendered, "Fork cache parity: 2/2 hit on turn 1\n") || strings.Contains(rendered, "Warning:") {
			t.Fatalf("unexpected RenderUsage output:\n%s", rendered)
		}
	})

	t.Run("codex_post_subtraction_miss_rollover_guard_warning_only_keeps_forking_and_usage_since", func(t *testing.T) {
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED-ONLY{{else}}FRESH-FALLBACK{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New("cx-fb-item")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
		rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
		cd.Assets(assets)

		d := wf.New("cx-forkfrom-fallback")
		scout := wf.NewAgent[ffScout, ffOut](d)
		w1 := wf.NewMap[ffWave1](d, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		w2 := wf.NewAgent[ffWave2, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(w1, "w1"))
		w1.Dispatch(wf.ForkFrom(scout))
		w1.Join(wf.AllSettled(), w1.To(w2, "w2"), w1.To(stop, "stop"))
		w2.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffWave2](wf.Const(1), w2.To(stop, "x")))
		w2.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
		w2.Then(w2.To(done, "done"))
		d.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				// Single-call Scout turn (no tool items, LastTurnAggregated=false):
				// input_tokens=9000, cached=4000 -> uncached in=5000, cached=4000 -> LastTurnContextTokens=9000!
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-scout", 9000, 4000, 100)), 0o600)
			case 2:
				// Wave 1 item "a": partially rolled-back cumulative sample (uncached in=10000 > baseline 5000,
				// but cached=100 < baseline 4000) -> clamped totals preserved, ForkCacheUnchecked!
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-w1-a", 10100, 100, 50)), 0o600)
			case 3:
				// Wave 1 item "b" (single-call): cumulative input=18200, cached=4200 -> post-subtraction turn-1 in=9000, cacheRead=200 (< 4500) -> confirmed ForkCacheMiss!
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-w1-b", 18200, 4200, 200)), 0o600)
			case 4:
				// Wave 1 item "c" (multi-call turn with command_execution): aggregate turn-1 usage cannot confirm hit/miss -> ForkCacheUnchecked!
				stream := `{"type":"thread.started","thread_id":"cx-w1-c"}` + "\n" +
					`{"type":"turn.started"}` + "\n" +
					`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"ls"}}` + "\n" +
					`{"type":"turn.completed","usage":{"input_tokens":35000,"cached_input_tokens":28000,"output_tokens":90}}` + "\n"
				_ = os.WriteFile(out, []byte(stream), 0o600)
			case 5:
				// Wave 2 STILL forks Scout after Wave 1's ForkCacheMiss (miss is warning-only)!
				// Scout context=9000 (output=100); Wave 2 cumulative input=18000, cached=9000, output=180 -> delta cacheRead=5000 >= 4500 -> hit!
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-w2", 18000, 9000, 180)), 0o600)
			}
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-cx-fb",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c1"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     4,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}

		// Wave 1 forks Scout.
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[2], "fork") || !slices.Contains(proc.argvs[3], "fork") {
			t.Fatalf("wave 1 expected codex exec fork: %q / %q / %q", proc.argvs[1], proc.argvs[2], proc.argvs[3])
		}
		if _, err := e.Done(run, "ffWave1/a/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffWave1/c/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		// After partial-rollover child "a" and multi-call aggregate child "c", no fork cache warnings exist.
		e.DrainEndedHeadless(run, time.Second)
		stAfterAC, err := e.Status(run)
		if err != nil || len(stAfterAC.ForkCacheWarnings) != 0 {
			t.Fatalf("partial-rollover or multi-call aggregate child must not record fork cache warnings: %+v (%v)", stAfterAC.ForkCacheWarnings, err)
		}

		// Finish single-call child "b" (confirmed miss).
		if _, err := e.Done(run, "ffWave1/b/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}

		// Wave 2: ForkCacheMiss is warning-only, so Wave 2 STILL forks Scout with FORKED=true!
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(proc.argvs[4], "fork") || !slices.Contains(proc.argvs[4], "cx-scout") ||
			!strings.Contains(proc.stdins[4], "FORKED-ONLY") || strings.Contains(proc.stdins[4], "FRESH-FALLBACK") {
			t.Fatalf("wave 2 must remain forked with FORKED=true after wave 1 miss: argv=%q stdin=%s", proc.argvs[4], proc.stdins[4])
		}
		recsBeforeW2Done, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		seqBeforeW2Done := recsBeforeW2Done[len(recsBeforeW2Done)-1].Seq

		if _, err := e.Done(run, "ffWave2#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, time.Second)

		repFull, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(repFull.ForkCacheWarnings) != 1 || repFull.ForkCacheWarnings[0].Unit != "ffWave1/b/ffReview#1" || repFull.ForkCacheWarnings[0].ParentContext != 9000 {
			t.Fatalf("repFull.ForkCacheWarnings = %+v", repFull.ForkCacheWarnings)
		}
		var statusA, statusB, statusC, statusW2 wf.ForkCacheStatus
		for _, u := range repFull.Units {
			switch u.UnitName {
			case "ffWave1/a/ffReview#1":
				statusA = u.ForkCacheStatus
			case "ffWave1/b/ffReview#1":
				statusB = u.ForkCacheStatus
			case "ffWave1/c/ffReview#1":
				statusC = u.ForkCacheStatus
			case "ffWave2#1":
				statusW2 = u.ForkCacheStatus
			}
		}
		if statusA != wf.ForkCacheUnchecked || statusB != wf.ForkCacheMiss || statusC != wf.ForkCacheUnchecked || statusW2 != wf.ForkCacheHit {
			t.Fatalf("unit fork statuses = (a=%q, b=%q, c=%q, w2=%q), want (\"\", \"miss\", \"\", \"hit\")", statusA, statusB, statusC, statusW2)
		}

		// UsageSince after Wave 1 settled excludes Wave 1's ForkCacheWarnings entry.
		repSince, err := e.UsageSince(run, seqBeforeW2Done)
		if err != nil {
			t.Fatal(err)
		}
		if len(repSince.ForkCacheWarnings) != 0 {
			t.Fatalf("UsageSince(seqBeforeW2Done).ForkCacheWarnings = %+v, want empty", repSince.ForkCacheWarnings)
		}
	})

	t.Run("codex_aggregated_parent_leaves_parity_unchecked_and_recovers_exact_single_call_child_baseline", func(t *testing.T) {
		d := wf.New("cx-agg-parent")
		scout := wf.NewAgent[ffScout, ffOut](d)
		w1 := wf.NewAgent[ffWave1, ffOut](d)
		w2 := wf.NewAgent[ffWave2, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(w1, "w1"))
		w1.Spec(wf.PromptText("w1"), wf.Retry[ffWave1](wf.Const(1), w1.To(stop, "x")))
		w1.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
		w1.Then(w1.To(w2, "w2"))
		w2.Spec(wf.PromptText("w2"), wf.Retry[ffWave2](wf.Const(1), w2.To(stop, "x")))
		w2.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(w1))
		w2.Then(w2.To(done, "done"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				// Multi-call Scout with command_execution: input=39000, cached=30000 -> uncached in=9000 (LastTurnAggregated=true).
				stream := `{"type":"thread.started","thread_id":"cx-agg-s"}` + "\n" +
					`{"type":"turn.started"}` + "\n" +
					`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"ls"}}` + "\n" +
					`{"type":"turn.completed","usage":{"input_tokens":39000,"cached_input_tokens":30000,"output_tokens":100}}` + "\n"
				_ = os.WriteFile(out, []byte(stream), 0o600)
			case 2:
				// Single-call Wave 1 forked from aggregated Scout: even with 0 new cached tokens
				// (input=45000, cached=30000 -> single-call context = 45000 - 39000 = 6000),
				// parity stays unchecked because Scout's context was an aggregate estimate.
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-agg-w1", 45000, 30000, 180)), 0o600)
			case 3:
				// Single-call Wave 2 forked from single-call Wave 1 (exact context=6000):
				// cumulative input=51000, cached=35800 -> post-subtraction cacheRead=5800 (>= 3000) -> confirmed ForkCacheHit!
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-agg-w2", 51000, 35800, 240)), 0o600)
			}
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-cx-agg-par",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c1"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		for _, unitName := range []string{"ffScout#1", "ffWave1#1", "ffWave2#1"} {
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, unitName, wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		e.DrainEndedHeadless(run, time.Second)
		if !slices.Contains(proc.argvs[2], "fork") {
			t.Fatalf("wave 2 expected codex exec fork (aggregated Scout must not disable forking): %q", proc.argvs[2])
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.ForkCacheWarnings) != 0 {
			t.Fatalf("ForkCacheWarnings = %+v, want empty", rep.ForkCacheWarnings)
		}
		var stW1, stW2 wf.ForkCacheStatus
		var ctxW2 int64
		for _, u := range rep.Units {
			switch u.UnitName {
			case "ffWave1#1":
				stW1 = u.ForkCacheStatus
			case "ffWave2#1":
				stW2, ctxW2 = u.ForkCacheStatus, u.ForkParentContext
			}
		}
		if stW1 != wf.ForkCacheUnchecked || stW2 != wf.ForkCacheHit || ctxW2 != 6000 {
			t.Fatalf("statuses = (w1=%q, w2=%q ctx=%d), want (\"\", \"hit\", 6000)", stW1, stW2, ctxW2)
		}
	})

	t.Run("cross_model_bridge_and_direct_cross_model_unchecked_while_bridge_child_miss_disables_child_model", func(t *testing.T) {
		mkChild := func(name string) *wf.Def {
			cd := wf.New(name)
			rev := wf.NewAgent[ffReview, ffOut](cd)
			cok := wf.NewTerminal[ffDone](cd, wf.Success)
			cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
			cd.OnFailure(wf.Blocked, cstop)
			cd.OnFailure(wf.Unavailable, cstop)
			rev.Spec(wf.PromptText("rev"), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
			rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("claude")))
			rev.Then(rev.To(cok, "ok"))
			wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
			wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
			return cd
		}
		cdDirect := mkChild("xm-direct-item")
		cdBridged := mkChild("xm-bridged-item")

		d := wf.New("xm-parity")
		scout := wf.NewAgent[ffScout, ffOut](d)
		// Wave 1: 2 items (< ForkMin=3) -> direct cross-model fork (ForkCrossModel=true -> unchecked!).
		w1 := wf.NewMap[ffWave1](d, wf.FromValues("x", "y"), func(s string) string { return s }, wf.Typed[string, ffOut](cdDirect))
		// Wave 2: 3 items (>= ForkMin=3) -> 1-turn Sonnet bridge (unchecked!), then 3 Sonnet children fork bridge (evaluated -> miss!).
		w2 := wf.NewMap[ffWave2](d, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cdBridged))
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		scout.Then(scout.To(w1, "w1"))
		w1.Dispatch(wf.ForkFrom(scout))
		w1.Join(wf.AllSettled(), w1.To(w2, "w2"), w1.To(stop, "stop"))
		w2.Dispatch(wf.ForkFrom(scout))
		w2.Join(wf.AllSettled(), w2.To(done, "done"), w2.To(stop, "stop"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, argv []string, out string) {
			if idx == 1 {
				// Opus Scout: 8000 context.
				_ = os.WriteFile(out, []byte(claudeAgentTurnStream("s-opus", "claude-opus-4-6", 200, 7800, 0, 50)), 0o600)
				return
			}
			if slices.Contains(argv, "--input-format") {
				// 1-turn Sonnet bridge forking Opus Scout: 0 cacheRead, 8100 cacheWrite -> bridge context = 8150!
				_ = os.WriteFile(out, []byte(claudeOneTurnBridgeStream("s-bridge", "claude-sonnet-4-6", 50, 8100, 0)), 0o600)
				return
			}
			// Sonnet children (both direct cross-model in Wave 1 and bridge-forked in Wave 2) report 0 cacheRead!
			_ = os.WriteFile(out, []byte(claudeAgentTurnStream("s-ch-"+jsonNumber(int64(idx)), "claude-sonnet-4-6", 8200, 0, 0, 40)), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-xm-par",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "c-xm"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}

		// Wave 1: direct cross-model forks (0 cacheRead) must NOT disable Sonnet forking!
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"x", "y"} {
			if _, err := e.Done(run, "ffWave1/"+k+"/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		e.DrainEndedHeadless(run, time.Second)
		stW1, err := e.Status(run)
		if err != nil || len(stW1.ForkCacheWarnings) != 0 {
			t.Fatalf("direct cross-model fork must not record fork cache warnings: %+v (%v)", stW1.ForkCacheWarnings, err)
		}

		// Wave 2: runs 1-turn Sonnet bridge (0 cacheRead -> unchecked!) and 3 Sonnet children forking bridge (0 cacheRead -> miss!).
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		// Total starts: 1 (Scout) + 2 (Wave 1) + 1 (Sonnet bridge) + 3 (Wave 2 children) = 7!
		if proc.starts != 7 {
			t.Fatalf("starts = %d, want 7 (bridge + 3 forked children)", proc.starts)
		}
		for _, k := range []string{"a", "b", "c"} {
			if _, err := e.Done(run, "ffWave2/"+k+"/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		e.DrainEndedHeadless(run, time.Second)

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.ForkCacheWarnings) != 3 || rep.ForkCacheWarnings[0].ParentContext != 8150 {
			t.Fatalf("rep.ForkCacheWarnings = %+v, want 3 Sonnet misses against bridge ParentContext=8150", rep.ForkCacheWarnings)
		}
		for _, u := range rep.Units {
			switch {
			case strings.HasPrefix(u.UnitName, "ffWave1/") || strings.HasPrefix(u.UnitName, "seed:"):
				if u.ForkCacheStatus != wf.ForkCacheUnchecked {
					t.Fatalf("%s ForkCacheStatus = %q, want empty (unchecked)", u.UnitName, u.ForkCacheStatus)
				}
			case strings.HasPrefix(u.UnitName, "ffWave2/"):
				if u.ForkCacheStatus != wf.ForkCacheMiss || u.ForkParentContext != 8150 {
					t.Fatalf("%s = (%q, %d), want (\"miss\", 8150)", u.UnitName, u.ForkCacheStatus, u.ForkParentContext)
				}
			}
		}
	})
}

func TestForkFromSessionExistsVerification(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	writeClaudeSession := func(t *testing.T, claudeDir, sessionID string) {
		t.Helper()
		dir := filepath.Join(claudeDir, "projects", "-ws")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sessionID+".jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCodexRollout := func(t *testing.T, codexDir, sessionID string) {
		t.Helper()
		dir := filepath.Join(codexDir, "sessions", "2026", "12", "19")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "rollout-2026-12-19T10-00-00-"+sessionID+".jsonl"), []byte(`{"type":"session_meta"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	countForkMissingDegraded := func(t *testing.T, state string, run wf.RunID) []wf.DegradedData {
		t.Helper()
		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		var out []wf.DegradedData
		for _, r := range recs {
			if r.Kind != wf.JournalDegraded {
				continue
			}
			var dg wf.DegradedData
			if err := json.Unmarshal(r.Data, &dg); err == nil && dg.Kind == wf.DegradedForkSessionMissing {
				out = append(out, dg)
			}
		}
		return out
	}

	buildPairDef := func(t *testing.T, name, childHarness string, scoutTier, revTier wf.Tier) *wf.Def {
		t.Helper()
		assets := t.TempDir()
		const tmpl = `{{#if FORKED}}FORKED-DELTA-CONTEXT{{else}}FULL-STANDALONE-CONTEXT{{/if}}` + "\n"
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assets, "scout.tmpl.md"), []byte("Scout.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New(name)
		scout := wf.NewAgent[ffScout, ffOut](d)
		rev := wf.NewAgent[ffReview, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptTemplate("{assets}/scout.tmpl.md"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(scoutTier), wf.OnFamily(wf.FamilyNamed(childHarness)))
		scout.Then(scout.To(rev, "next"))
		rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
		rev.Dispatch(wf.ModelTier(revTier), wf.OnFamily(wf.FamilyNamed(childHarness)), wf.ForkFrom(scout))
		rev.Then(rev.To(done, "ok"))
		d.Assets(assets)
		return d
	}

	t.Run("claude_missing_and_present_parent_session_and_warm_keys", func(t *testing.T) {
		for _, present := range []bool{false, true} {
			name := "missing"
			if present {
				name = "present"
			}
			t.Run(name, func(t *testing.T) {
				d := buildPairDef(t, "ff-sess-cl-"+name, "claude", wf.TierTop, wf.TierTop)
				state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
				claudeDir, homeDir := t.TempDir(), t.TempDir()
				proc := newFFProc()
				proc.onStart = func(_, _ int, _ []string, out string) {
					_ = os.WriteFile(out, []byte(drTurnEnded), 0o600)
				}
				e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{d},
					RunID:           wf.RunID("r-cl-" + name),
					StateRoot:       state,
					Workspace:       ws,
					Harness:         "codex",
					HeadlessProcess: proc,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
				}).(*wf.Engine)
				run, err := e.Run(d, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				co := wf.Coordinator{Harness: "codex", Session: "c-cl"}
				environ := []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=" + claudeDir, "HOME=" + homeDir}
				ins1, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins1) != 1 {
					t.Fatalf("HandOut scout = %+v, %v", ins1, err)
				}
				srScout, err := e.SpawnWith(run, ins1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
				if err != nil {
					t.Fatal(err)
				}
				if present {
					writeClaudeSession(t, claudeDir, srScout.Session)
				}
				if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
					t.Fatal(err)
				}
				ins2, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins2) != 1 {
					t.Fatalf("HandOut rev = %+v, %v", ins2, err)
				}
				warmIDs := wf.PreviewWarmForkIDs(e, run, []string{ins2[0].Claim}, co, environ, wf.SpawnOptions{SingleShot: true})
				srRev, err := e.SpawnWith(run, ins2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
				if err != nil {
					t.Fatal(err)
				}
				dgs := countForkMissingDegraded(t, state, run)
				if !present {
					if len(warmIDs) != 0 {
						t.Fatalf("PreviewWarmForkIDs = %+v, want empty when parent session missing", warmIDs)
					}
					if srRev.ForkOf != "" {
						t.Fatalf("srRev.ForkOf = %q, want empty", srRev.ForkOf)
					}
					if slices.Contains(proc.argvs[1], "--resume") || slices.Contains(proc.argvs[1], "--fork-session") {
						t.Fatalf("missing parent session must omit --resume/--fork-session: %q", proc.argvs[1])
					}
					if !strings.Contains(proc.stdins[1], "FULL-STANDALONE-CONTEXT") || strings.Contains(proc.stdins[1], "FORKED-DELTA-CONTEXT") {
						t.Fatalf("missing parent session must render FORKED=false:\n%s", proc.stdins[1])
					}
					if len(dgs) != 1 || dgs[0].Action != "launched fresh (FORKED=false)" || !strings.Contains(dgs[0].Cause, srScout.Session) {
						t.Fatalf("DegradedForkSessionMissing = %+v, want 1 record naming %s", dgs, srScout.Session)
					}
				} else {
					if warmIDs[ins2[0].Claim] != srScout.Session {
						t.Fatalf("PreviewWarmForkIDs = %+v, want %s", warmIDs, srScout.Session)
					}
					if srRev.ForkOf != srScout.Session {
						t.Fatalf("srRev.ForkOf = %q, want %q", srRev.ForkOf, srScout.Session)
					}
					if argAfter(proc.argvs[1], "--resume") != srScout.Session || !slices.Contains(proc.argvs[1], "--fork-session") {
						t.Fatalf("present parent session argv = %q, want --resume %s --fork-session", proc.argvs[1], srScout.Session)
					}
					if !strings.Contains(proc.stdins[1], "FORKED-DELTA-CONTEXT") || strings.Contains(proc.stdins[1], "FULL-STANDALONE-CONTEXT") {
						t.Fatalf("present parent session must render FORKED=true:\n%s", proc.stdins[1])
					}
					if len(dgs) != 0 {
						t.Fatalf("unexpected DegradedForkSessionMissing = %+v", dgs)
					}
				}
			})
		}
	})

	t.Run("codex_missing_parent_rollout_skips_bridge_and_falls_back_fresh", func(t *testing.T) {
		assets := t.TempDir()
		const childTmpl = `{{#if FORKED}}FORKED-DELTA-CONTEXT{{else}}FULL-STANDALONE-CONTEXT{{/if}}` + "\n"
		if err := os.WriteFile(filepath.Join(assets, "child.tmpl.md"), []byte(childTmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assets, "scout.tmpl.md"), []byte("Scout.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New("cx-miss-item")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(wf.PromptTemplate("{assets}/child.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("codex")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
		cd.Assets(assets)

		def := wf.New("ff-cx-missing")
		scout := wf.NewAgent[ffScout, ffOut](def)
		fan := wf.NewMap[ffMap](def, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		done := wf.NewTerminal[ffDone](def, wf.Success)
		stop := wf.NewTerminal[ffStop](def, wf.Stopped)
		def.OnFailure(wf.Blocked, stop)
		def.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptTemplate("{assets}/scout.tmpl.md"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(fan, "fan"))
		fan.Dispatch(wf.ForkFrom(scout))
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
		def.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		codexDir, homeDir := t.TempDir(), t.TempDir()
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			tid := "cx-scout-missing"
			if idx > 1 {
				tid = "cx-child-" + jsonNumber(int64(idx))
			}
			_ = os.WriteFile(out, []byte(codexTurnStream(tid, 200, 0, 20)), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-cx-miss",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c-cx"},
			Environ:     []string{"PATH=" + bin, "CODEX_HOME=" + codexDir, "HOME=" + homeDir},
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		// Do NOT write rollout for cx-scout-missing -> SeedShared skips bridge (starts == 1 + 3 = 4, not 5),
		// and all 3 children launch fresh without fork/--ephemeral and with FORKED=false.
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if proc.starts != 4 {
			t.Fatalf("starts = %d, want 4 (1 scout + 3 fresh children, 0 bridge)", proc.starts)
		}
		for i := 1; i < 4; i++ {
			if slices.Contains(proc.argvs[i], "fork") || slices.Contains(proc.argvs[i], "--ephemeral") {
				t.Fatalf("child %d argv must not fork or pass --ephemeral: %q", i, proc.argvs[i])
			}
			if !strings.Contains(proc.stdins[i], "FULL-STANDALONE-CONTEXT") || strings.Contains(proc.stdins[i], "FORKED-DELTA-CONTEXT") {
				t.Fatalf("child %d stdin must render FORKED=false:\n%s", i, proc.stdins[i])
			}
		}
		dgs := countForkMissingDegraded(t, state, run)
		if len(dgs) != 3 {
			t.Fatalf("DegradedForkSessionMissing count = %d, want 3: %+v", len(dgs), dgs)
		}
	})

	t.Run("cross_model_missing_bridge_falls_back_to_existing_upstream", func(t *testing.T) {
		assets := t.TempDir()
		const childTmpl = `{{#if FORKED}}FORKED-DELTA-CONTEXT{{else}}FULL-STANDALONE-CONTEXT{{/if}}` + "\n"
		if err := os.WriteFile(filepath.Join(assets, "child.tmpl.md"), []byte(childTmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assets, "scout.tmpl.md"), []byte("Scout.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New("cx-br-item")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(wf.PromptTemplate("{assets}/child.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("codex")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
		cd.Assets(assets)

		def := wf.New("ff-cx-bridge-miss")
		scout := wf.NewAgent[ffScout, ffOut](def)
		fan := wf.NewMap[ffMap](def, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		done := wf.NewTerminal[ffDone](def, wf.Success)
		stop := wf.NewTerminal[ffStop](def, wf.Stopped)
		def.OnFailure(wf.Blocked, stop)
		def.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptTemplate("{assets}/scout.tmpl.md"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Then(scout.To(fan, "fan"))
		fan.Dispatch(wf.ForkFrom(scout))
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
		def.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		codexDir, homeDir := t.TempDir(), t.TempDir()
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				writeCodexRollout(t, codexDir, "cx-scout-present")
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-scout-present", 200, 0, 20)), 0o600)
			case 2:
				// Bridge succeeds on stdout stream, but its rollout file is NOT written to disk.
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-bridge-missing", 210, 0, 10)), 0o600)
			default:
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-child-"+jsonNumber(int64(idx)), 220, 0, 20)), 0o600)
			}
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-br-miss",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "claude", Session: "c-br"}
		environ := []string{"PATH=" + bin, "CODEX_HOME=" + codexDir, "HOME=" + homeDir}
		ins1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOut scout = %+v, %v", ins1, err)
		}
		if _, err := e.SpawnWith(run, ins1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		fanIns, err := e.HandOutAs(run, 3, co)
		if err != nil || len(fanIns) != 3 {
			t.Fatalf("HandOut fan = %+v, %v", fanIns, err)
		}
		claims := []string{fanIns[0].Claim, fanIns[1].Claim, fanIns[2].Claim}
		seeds, err := e.SeedShared(run, claims, 3, co, environ)
		if err != nil || len(seeds) != 1 || seeds[0] != "cx-bridge-missing" {
			t.Fatalf("SeedShared = (%v, %v), want [cx-bridge-missing]", seeds, err)
		}
		// Bridge rollout is missing while upstream exists -> previewWarmKeys falls back to warmFork of upstream,
		// and SpawnWith falls back to direct cross-model fork of cx-scout-present with ForkCrossModel=true and FORKED=true.
		warmIDs := wf.PreviewWarmForkIDs(e, run, claims, co, environ, wf.SpawnOptions{SingleShot: true, Seeds: seeds})
		if warmIDs[claims[0]] != "cx-scout-present" {
			t.Fatalf("PreviewWarmForkIDs on missing bridge = %+v, want cx-scout-present", warmIDs)
		}
		sr0, err := e.SpawnWith(run, claims[0], co, environ, wf.SpawnOptions{SingleShot: true, Seeds: seeds})
		if err != nil {
			t.Fatal(err)
		}
		if sr0.ForkOf != "cx-scout-present" || sr0.Seed != "" {
			t.Fatalf("sr0 = %+v, want ForkOf=cx-scout-present Seed=\"\"", sr0)
		}
		if !slices.Contains(proc.argvs[2], "fork") || !slices.Contains(proc.argvs[2], "cx-scout-present") {
			t.Fatalf("child 0 argv = %q, want direct fork of cx-scout-present", proc.argvs[2])
		}
		if !strings.Contains(proc.stdins[2], "FORKED-DELTA-CONTEXT") {
			t.Fatalf("child 0 stdin missing FORKED-DELTA-CONTEXT:\n%s", proc.stdins[2])
		}
		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		sawCrossModel := false
		for _, r := range recs {
			if r.Kind != wf.JournalHeadlessStarted {
				continue
			}
			var hs wf.HeadlessStartedData
			if json.Unmarshal(r.Data, &hs) == nil && hs.Claim == claims[0] && hs.Pid != 0 && hs.ForkCrossModel {
				sawCrossModel = true
			}
		}
		if !sawCrossModel {
			t.Fatal("expected ForkCrossModel=true on fallback to direct upstream fork")
		}
		dgs := countForkMissingDegraded(t, state, run)
		if len(dgs) != 1 || dgs[0].Action != "fell back to direct fork of upstream session" {
			t.Fatalf("DegradedForkSessionMissing = %+v, want 'fell back to direct fork of upstream session'", dgs)
		}

		// Now remove the upstream rollout too: claims[1] has neither bridge nor upstream on disk -> fresh fallback (FORKED=false).
		if err := os.RemoveAll(filepath.Join(codexDir, "sessions")); err != nil {
			t.Fatal(err)
		}
		if warmIDs2 := wf.PreviewWarmForkIDs(e, run, claims[1:2], co, environ, wf.SpawnOptions{SingleShot: true, Seeds: seeds}); len(warmIDs2) != 0 {
			t.Fatalf("PreviewWarmForkIDs when both bridge and upstream missing = %+v, want empty", warmIDs2)
		}
		sr1, err := e.SpawnWith(run, claims[1], co, environ, wf.SpawnOptions{SingleShot: true, Seeds: seeds})
		if err != nil {
			t.Fatal(err)
		}
		if sr1.ForkOf != "" || sr1.Seed != "" || slices.Contains(proc.argvs[3], "fork") {
			t.Fatalf("child 1 must launch fresh when both bridge and upstream missing: sr1=%+v argv=%q", sr1, proc.argvs[3])
		}
		if !strings.Contains(proc.stdins[3], "FULL-STANDALONE-CONTEXT") || strings.Contains(proc.stdins[3], "FORKED-DELTA-CONTEXT") {
			t.Fatalf("child 1 stdin must render FORKED=false:\n%s", proc.stdins[3])
		}
		dgs2 := countForkMissingDegraded(t, state, run)
		if len(dgs2) != 2 || dgs2[1].Action != "launched fresh (FORKED=false)" || !strings.Contains(dgs2[1].Cause, "and upstream session cx-scout-present not found on disk") {
			t.Fatalf("DegradedForkSessionMissing after both missing = %+v", dgs2)
		}
	})

	t.Run("retry_fork_missing_previous_attempt_session_falls_back_fresh", func(t *testing.T) {
		assets := t.TempDir()
		const tmpl = `{{#if FORKED}}FORKED-RETRY{{else}}FRESH-RETRY{{/if}}` + "\n"
		if err := os.WriteFile(filepath.Join(assets, "work.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New("ff-retry-miss")
		w := wf.NewAgent[ffScout, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		w.Spec(
			wf.PromptTemplate("{assets}/work.tmpl.md", wf.Forked()),
			wf.Retry[ffScout](wf.Const(2), w.To(stop, "x")),
			wf.Checkf("nonempty", func(o ffOut, _ wf.Ctx) error {
				if o.Summary == "" {
					return errors.New("empty summary")
				}
				return nil
			}),
		)
		w.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("codex")))
		w.Then(w.To(done, "ok"))
		d.Assets(assets)

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		codexDir, homeDir := t.TempDir(), t.TempDir()
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			_ = os.WriteFile(out, []byte(codexTurnStream("cx-attempt-"+jsonNumber(int64(idx)), 200, 0, 20)), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-retry-miss",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "claude", Session: "c-ret"}
		environ := []string{"PATH=" + bin, "CODEX_HOME=" + codexDir, "HOME=" + homeDir}
		ins1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOut 1 = %+v, %v", ins1, err)
		}
		if _, err := e.SpawnWith(run, ins1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		// Spend attempt 1 via submitted validation refusal, leaving cx-attempt-1 rollout absent on disk.
		res, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":""}`)})
		if err != nil || res.Class != wf.Refused {
			t.Fatalf("attempt 1 Done = %+v, %v, want Refused", res, err)
		}
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOut 2 = %+v, %v", ins2, err)
		}
		if warmIDs := wf.PreviewWarmForkIDs(e, run, []string{ins2[0].Claim}, co, environ, wf.SpawnOptions{SingleShot: true}); len(warmIDs) != 0 {
			t.Fatalf("PreviewWarmForkIDs for missing retry parent = %+v, want empty", warmIDs)
		}
		sr2, err := e.SpawnWith(run, ins2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if sr2.ForkOf != "" || slices.Contains(proc.argvs[1], "fork") {
			t.Fatalf("attempt 2 must launch fresh when retry parent rollout missing: ForkOf=%q argv=%q", sr2.ForkOf, proc.argvs[1])
		}
		if !strings.Contains(proc.stdins[1], "FRESH-RETRY") || strings.Contains(proc.stdins[1], "FORKED-RETRY") {
			t.Fatalf("attempt 2 stdin must render FORKED=false:\n%s", proc.stdins[1])
		}
		dgs := countForkMissingDegraded(t, state, run)
		if len(dgs) != 1 || dgs[0].Action != "launched fresh (FORKED=false)" || !strings.Contains(dgs[0].Cause, "retry parent") {
			t.Fatalf("DegradedForkSessionMissing = %+v, want 1 retry parent record", dgs)
		}
	})
}

type customHostAdapterProc struct {
	nextPid int
	argvs   [][]string
	stdins  []string
}

func (p *customHostAdapterProc) Start(argv, _ []string, _, stdin, stdout, _, _ string) (int, uint64, error) {
	raw, _ := os.ReadFile(stdin)
	if err := os.MkdirAll(filepath.Dir(stdout), 0o755); err != nil {
		return 0, 0, err
	}
	p.nextPid++
	pid := 9100 + p.nextPid
	p.argvs = append(p.argvs, slices.Clone(argv))
	p.stdins = append(p.stdins, string(raw))
	_ = os.WriteFile(stdout, []byte(codexTurnStream("custom-thread-"+jsonNumber(int64(p.nextPid)), 200, 0, 20)), 0o600)
	return pid, uint64(pid), nil
}

func (p *customHostAdapterProc) State(wf.HeadlessStartedData) wf.HeadlessState {
	return wf.HeadlessExited
}

func (p *customHostAdapterProc) Stop(wf.HeadlessStartedData) error { return nil }
func (p *customHostAdapterProc) Sandboxed() string                 { return "" }

func TestCustomInjectedHeadlessProcessVerifiesSessionExistsByDefault(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED-CUSTOM{{else}}FRESH-CUSTOM{{/if}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := wf.New("ff-custom-proc")
	scout := wf.NewAgent[ffScout, ffOut](d)
	rev := wf.NewAgent[ffReview, ffOut](d)
	done := wf.NewTerminal[ffDone](d, wf.Success)
	stop := wf.NewTerminal[ffStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	scout.Then(scout.To(rev, "next"))
	rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(stop, "x")))
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
	rev.Then(rev.To(done, "ok"))
	d.Assets(assets)

	state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
	codexDir, homeDir := t.TempDir(), t.TempDir()
	customProc := &customHostAdapterProc{}
	// Plain EngineOptions{HeadlessProcess: customProc} with zero test seams must still enforce SessionExists!
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-custom-proc",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "claude",
		HeadlessProcess: customProc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "c-cust"}
	environ := []string{"PATH=" + bin, "CODEX_HOME=" + codexDir, "HOME=" + homeDir}
	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOut scout = %+v, %v", ins1, err)
	}
	if _, err := e.SpawnWith(run, ins1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOut rev = %+v, %v", ins2, err)
	}
	// Rollout for custom-thread-1 is absent on disk -> PreviewWarmForkIDs is empty and SpawnWith falls back to FORKED=false with DegradedForkSessionMissing.
	if warm := wf.PreviewWarmForkIDs(e, run, []string{ins2[0].Claim}, co, environ, wf.SpawnOptions{SingleShot: true}); len(warm) != 0 {
		t.Fatalf("PreviewWarmForkIDs with missing session on custom HeadlessProcess = %+v, want empty", warm)
	}
	sr2, err := e.SpawnWith(run, ins2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	if sr2.ForkOf != "" || slices.Contains(customProc.argvs[1], "fork") {
		t.Fatalf("custom HeadlessProcess unexpectedly bypassed SessionExists: ForkOf=%q argv=%q", sr2.ForkOf, customProc.argvs[1])
	}
	if !strings.Contains(customProc.stdins[1], "FRESH-CUSTOM") || strings.Contains(customProc.stdins[1], "FORKED-CUSTOM") {
		t.Fatalf("custom HeadlessProcess stdin did not fall back to FORKED=false:\n%s", customProc.stdins[1])
	}
	st, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	sawMissing := false
	for _, dg := range st.Degraded {
		if dg.Kind == wf.DegradedForkSessionMissing && strings.Contains(dg.Cause, "custom-thread-1") {
			sawMissing = true
		}
	}
	if !sawMissing {
		t.Fatalf("expected DegradedForkSessionMissing in Status.Degraded, got %+v", st.Degraded)
	}
}

func writeSyntheticCodexRollout(t *testing.T, codexHome, threadID, model string, base [3]int64, calls [][3]int64) string {
	t.Helper()
	dir := filepath.Join(codexHome, "sessions", "2026", "12", "20")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	if model != "" {
		lines = append(lines, `{"type":"turn_context","payload":{"model":"`+model+`"}}`)
	}
	lines = append(lines, `{"type":"event_msg","payload":{"type":"token_count","info":null}}`)
	totIn, totCached, totOut := base[0], base[1], base[2]
	for _, c := range calls {
		in, cached, out := c[0], c[1], c[2]
		totIn += in
		totCached += cached
		totOut += out
		ev := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":` + jsonNumber(totIn) +
			`,"cached_input_tokens":` + jsonNumber(totCached) +
			`,"output_tokens":` + jsonNumber(totOut) +
			`,"total_tokens":` + jsonNumber(totIn+totOut) +
			`},"last_token_usage":{"input_tokens":` + jsonNumber(in) +
			`,"cached_input_tokens":` + jsonNumber(cached) +
			`,"output_tokens":` + jsonNumber(out) +
			`,"total_tokens":` + jsonNumber(in+out) + `}}}}`
		lines = append(lines, ev)
	}
	path := filepath.Join(dir, "rollout-2026-12-20T04-00-00-"+threadID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func codexMultiCallToolStream(threadID string, input, cached, output int64) string {
	return `{"type":"thread.started","thread_id":"` + threadID + `"}` + "\n" +
		`{"type":"turn.started"}` + "\n" +
		`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"git status"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":` + jsonNumber(input) + `,"cached_input_tokens":` + jsonNumber(cached) + `,"output_tokens":` + jsonNumber(output) + `}}` + "\n"
}

func TestCodexMultiCallRolloutEnrichmentForkParity(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED-ROLLOUT-CHILD{{else}}FRESH-ROLLOUT-CHILD{{/if}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cd := wf.New("cx-rollout-item")
	rev := wf.NewAgent[ffReview, ffOut](cd)
	cok := wf.NewTerminal[ffDone](cd, wf.Success)
	cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
	cd.OnFailure(wf.Blocked, cstop)
	cd.OnFailure(wf.Unavailable, cstop)
	rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffReview](wf.Const(1), rev.To(cstop, "x")))
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	rev.Then(rev.To(cok, "ok"))
	wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
	wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
	cd.Assets(assets)

	d := wf.New("cx-multi-call-rollout-parity")
	scout := wf.NewAgent[ffScout, ffOut](d)
	w1 := wf.NewMap[ffWave1](d, wf.FromValues("hit", "miss", "norollout"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
	w2 := wf.NewAgent[ffWave2, ffOut](d)
	done := wf.NewTerminal[ffDone](d, wf.Success)
	stop := wf.NewTerminal[ffStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	scout.Spec(wf.PromptText("multi-call scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	scout.Then(scout.To(w1, "w1"))
	w1.Dispatch(wf.ForkFrom(scout))
	w1.Join(wf.AllSettled(), w1.To(w2, "w2"), w1.To(stop, "stop"))
	w2.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[ffWave2](wf.Const(1), w2.To(stop, "x")))
	w2.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
	w2.Then(w2.To(done, "done"))
	d.Assets(assets)

	state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
	childCodexHome := t.TempDir()
	// Set an unrelated operator CODEX_HOME in the reader process to confirm enrichment
	// uses the child launch's recorded hs.Home rather than the operator's env.
	operatorCodexHome := t.TempDir()
	t.Setenv("CODEX_HOME", operatorCodexHome)

	proc := newFFProc()
	var w2Pid int
	proc.onStart = func(idx, pid int, argv []string, out string) {
		switch {
		case idx == 1:
			// Multi-call Scout with command_execution: 2 rollout calls, final call context = 30913.
			// Cumulative stdout: input=54913, cached=36000 (uncached=18913), output=420.
			writeSyntheticCodexRollout(t, childCodexHome, "tid-mc-scout", "gpt-6.2-astra", [3]int64{}, [][3]int64{
				{24000, 12000, 200},
				{30913, 24000, 220},
			})
			_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-mc-scout", 54913, 36000, 420)), 0o600)
		case idx >= 2 && idx <= 4:
			proc.mu.Lock()
			stdin := proc.stdins[idx-1]
			proc.mu.Unlock()
			parentBase := [3]int64{54913, 36000, 420}
			switch {
			case strings.Contains(stdin, "ffWave1/hit/"):
				// Multi-call forked Reviewer "hit": Call 1 input=35909, cached=30720 (uncached=5189, cacheRead=30720 >= 15456.5 -> hit!),
				// Call 2 drops cached from 30720 to 20000 (drop of 10720 > 5000 -> 1 drop!).
				writeSyntheticCodexRollout(t, childCodexHome, "tid-mc-hit", "gpt-6.2-astra", parentBase, [][3]int64{
					{35909, 30720, 150},
					{26000, 20000, 180},
				})
				_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-mc-hit", 54913+61909, 36000+50720, 420+330)), 0o600)
			case strings.Contains(stdin, "ffWave1/miss/"):
				// Multi-call forked Reviewer "miss": Call 1 input=35909, cached=1000 (< 15456.5 -> miss!), Call 2 normal.
				writeSyntheticCodexRollout(t, childCodexHome, "tid-mc-miss", "gpt-6.2-astra", parentBase, [][3]int64{
					{35909, 1000, 140},
					{38000, 35000, 160},
				})
				_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-mc-miss", 54913+73909, 36000+36000, 420+300)), 0o600)
			default:
				// Multi-call forked Reviewer "norollout": write a lagging rollout (only Call 1 flushed with 100 cached,
				// while stdout completed 40000 input / 20000 cached >= 15456.5) -> lagging rollout must be ignored so
				// parity falls back to ForkCacheUnchecked rather than a false miss from Call 1's partial rollout!
				writeSyntheticCodexRollout(t, childCodexHome, "tid-mc-norollout", "gpt-6.2-astra", parentBase, [][3]int64{
					{15000, 100, 40},
				})
				_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-mc-norollout", 54913+40000, 36000+20000, 420+100)), 0o600)
			}
		case idx == 5:
			// Wave 2 multi-call child: rollout also contains an extra future call (with a huge 32k cache drop!)
			// beyond completed stdout (54913+73000, 36000+62500, 420+260) -> must bound to Call 2 (0 drops),
			// and keep running across Done to verify pre-drain == post-drain Usage()!
			writeSyntheticCodexRollout(t, childCodexHome, "tid-mc-w2", "gpt-6.2-astra", [3]int64{54913, 36000, 420}, [][3]int64{
				{34000, 29000, 120},
				{39000, 33500, 140},
				{45000, 1000, 90},
			})
			_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-mc-w2", 54913+73000, 36000+62500, 420+260)), 0o600)
			proc.mu.Lock()
			w2Pid = pid
			proc.states[pid] = wf.HeadlessRunning
			proc.mu.Unlock()
		}
		_ = argv
	}

	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-cx-mc-rollout",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "claude",
		Headless:        &wf.HeadlessConfig{PersistLeafForks: true},
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	drv := &wf.RunDriver{
		Run:         run,
		Coordinator: wf.Coordinator{Harness: "claude", Session: "c-mc"},
		Environ:     []string{"PATH=" + bin, "CODEX_HOME=" + childCodexHome},
		SingleShot:  true,
		ForkMin:     4,
		Out:         &bytes.Buffer{},
	}

	// 1. Scout runs and completes.
	if _, err := drv.Step(e); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}

	// 2. Wave 1 forks Scout (SessionExists passes against tid-mc-scout's real synthetic rollout in childCodexHome!).
	if _, err := drv.Step(e); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if !slices.Contains(proc.argvs[i], "fork") || !slices.Contains(proc.argvs[i], "tid-mc-scout") || slices.Contains(proc.argvs[i], "--ephemeral") {
			t.Fatalf("wave 1 child %d argv = %q, want fork tid-mc-scout without --ephemeral", i, proc.argvs[i])
		}
	}
	for _, item := range []string{"hit", "miss", "norollout"} {
		if _, err := e.Done(run, "ffWave1/"+item+"/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	e.DrainEndedHeadless(run, time.Second)

	// 3. Wave 2 runs AFTER Wave 1's ForkCacheMiss and MUST STILL FORK tid-mc-scout!
	if _, err := drv.Step(e); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(proc.argvs[4], "fork") || !slices.Contains(proc.argvs[4], "tid-mc-scout") ||
		!strings.Contains(proc.stdins[4], "FORKED-ROLLOUT-CHILD") {
		t.Fatalf("wave 2 did not remain forked after wave 1 miss: argv=%q stdin=%s", proc.argvs[4], proc.stdins[4])
	}
	if _, err := e.Done(run, "ffWave2#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	// Mark Wave 2 exited AFTER Done (before DrainEndedHeadless) to compare pre-drain vs post-drain Usage().
	proc.mu.Lock()
	proc.states[w2Pid] = wf.HeadlessExited
	proc.mu.Unlock()

	repPreDrain, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	e.DrainEndedHeadless(run, time.Second)
	repPostDrain, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if wf.RenderUsage(repPreDrain) != wf.RenderUsage(repPostDrain) || !slices.Equal(repPreDrain.ForkCacheWarnings, repPostDrain.ForkCacheWarnings) {
		t.Fatalf("pre-drain vs post-drain mismatch:\npre:  %+v\npost: %+v", repPreDrain, repPostDrain)
	}

	byUnit := map[string]wf.UnitUsageRow{}
	for _, u := range repPostDrain.Units {
		byUnit[u.UnitName] = u
	}
	hitRow := byUnit["ffWave1/hit/ffReview#1"]
	if hitRow.ForkCacheStatus != wf.ForkCacheHit || hitRow.ForkParentContext != 30913 ||
		hitRow.FirstTurnInputTokens != 5189 || hitRow.FirstTurnCacheReadTokens != 30720 ||
		hitRow.CacheDropCount != 1 || hitRow.CacheDropLostTokens != 10720 {
		t.Fatalf("hitRow = %+v", hitRow)
	}
	missRow := byUnit["ffWave1/miss/ffReview#1"]
	if missRow.ForkCacheStatus != wf.ForkCacheMiss || missRow.ForkParentContext != 30913 ||
		missRow.FirstTurnInputTokens != 34909 || missRow.FirstTurnCacheReadTokens != 1000 {
		t.Fatalf("missRow = %+v", missRow)
	}
	noRolloutRow := byUnit["ffWave1/norollout/ffReview#1"]
	if noRolloutRow.ForkCacheStatus != wf.ForkCacheUnchecked || noRolloutRow.ForkParentContext != 0 {
		t.Fatalf("noRolloutRow = %+v, want ForkCacheUnchecked fallback", noRolloutRow)
	}
	w2Row := byUnit["ffWave2#1"]
	if w2Row.ForkCacheStatus != wf.ForkCacheHit || w2Row.ForkParentContext != 30913 ||
		w2Row.FirstTurnCacheReadTokens != 29000 || w2Row.CacheDropCount != 0 {
		t.Fatalf("w2Row = %+v", w2Row)
	}

	if len(repPostDrain.ForkCacheWarnings) != 1 || repPostDrain.ForkCacheWarnings[0].Unit != "ffWave1/miss/ffReview#1" ||
		repPostDrain.ForkCacheWarnings[0].FirstTurnCacheRead != 1000 || repPostDrain.ForkCacheWarnings[0].ParentContext != 30913 {
		t.Fatalf("repPostDrain.ForkCacheWarnings = %+v", repPostDrain.ForkCacheWarnings)
	}
	st, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.ForkCacheWarnings, repPostDrain.ForkCacheWarnings) {
		t.Fatalf("Status.ForkCacheWarnings = %+v, want %+v", st.ForkCacheWarnings, repPostDrain.ForkCacheWarnings)
	}
	renderedUsage := wf.RenderUsage(repPostDrain)
	if !strings.Contains(renderedUsage, "Fork cache parity: 2/3 hit on turn 1\n") ||
		!strings.Contains(renderedUsage, "Warning: fork cache miss on ffWave1/miss/ffReview#1 (codex") ||
		strings.Contains(renderedUsage, "disabled further forking") {
		t.Fatalf("unexpected RenderUsage:\n%s", renderedUsage)
	}
	renderedStatus := wf.RenderStatus(st)
	if !strings.Contains(renderedStatus, "Warning: fork cache miss on ffWave1/miss/ffReview#1 (codex") ||
		strings.Contains(renderedStatus, "disabled further forking") {
		t.Fatalf("unexpected RenderStatus:\n%s", renderedStatus)
	}

	// Default ephemeral leaf forks (PersistLeafForks=false):
	// - pass --ephemeral, skip rollout enrichment (even if a rollout file exists), and
	// - still prove ForkCacheMiss via the upper-bound check when cumulative delta FirstTurnCacheReadTokens*2 < parentCtx,
	//   while leaving cumulative delta FirstTurnCacheReadTokens*2 >= parentCtx as ForkCacheUnchecked.
	t.Run("default_ephemeral_leaves_skip_enrichment_and_detect_upper_bound_miss", func(t *testing.T) {
		epDef := wf.New("cx-ephem-upper-bound")
		epScout := wf.NewAgent[ffScout, ffOut](epDef)
		epMap := wf.NewMap[ffWave1](epDef, wf.FromValues("miss", "high"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		epDone := wf.NewTerminal[ffDone](epDef, wf.Success)
		epStop := wf.NewTerminal[ffStop](epDef, wf.Stopped)
		epDef.OnFailure(wf.Blocked, epStop)
		epDef.OnFailure(wf.Unavailable, epStop)
		epScout.Spec(wf.PromptText("multi-call scout"), wf.Retry[ffScout](wf.Const(1), epScout.To(epStop, "x")))
		epScout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
		epScout.Then(epScout.To(epMap, "w1"))
		epMap.Dispatch(wf.ForkFrom(epScout))
		epMap.Join(wf.AllSettled(), epMap.To(epDone, "done"), epMap.To(epStop, "stop"))
		epDef.Assets(assets)

		epState, epWs := t.TempDir(), t.TempDir()
		epHome := t.TempDir()
		epProc := newFFProc()
		epProc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				writeSyntheticCodexRollout(t, epHome, "tid-ep-scout", "gpt-6.2-astra", [3]int64{}, [][3]int64{
					{24000, 12000, 200},
					{30913, 24000, 220},
				})
				_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-ep-scout", 54913, 36000, 420)), 0o600)
			default:
				epProc.mu.Lock()
				stdin := epProc.stdins[idx-1]
				epProc.mu.Unlock()
				if strings.Contains(stdin, "ffWave1/miss/") {
					// Multi-call ephemeral leaf with total delta cacheRead = 500 (< 30913/2) -> upper-bound ForkCacheMiss!
					_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-ep-miss", 54913+40000, 36000+500, 420+100)), 0o600)
				} else {
					// Multi-call ephemeral leaf with total delta cacheRead = 30720 (>= 30913/2).
					// Write a synthetic rollout on disk too: because hs.Ephemeral is true, readEnrichedHeadlessStream
					// MUST skip rollout enrichment, leaving status as ForkCacheUnchecked rather than ForkCacheHit!
					writeSyntheticCodexRollout(t, epHome, "tid-ep-high", "gpt-6.2-astra", [3]int64{54913, 36000, 420}, [][3]int64{
						{35909, 30720, 150},
						{26000, 20000, 180},
					})
					_ = os.WriteFile(out, []byte(codexMultiCallToolStream("tid-ep-high", 54913+61909, 36000+50720, 420+330)), 0o600)
				}
			}
		}
		epEng := wf.NewEngine(wf.FileJournal(epState), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{epDef},
			RunID:           "r-cx-ephem-ub",
			StateRoot:       epState,
			Workspace:       epWs,
			Harness:         "claude",
			HeadlessProcess: epProc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(epState, "runs", string(r)) },
		}).(*wf.Engine)
		epRun, err := epEng.Run(epDef, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		epDrv := &wf.RunDriver{
			Run:         epRun,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c-ep"},
			Environ:     []string{"PATH=" + bin, "CODEX_HOME=" + epHome},
			SingleShot:  true,
			ForkMin:     4,
			Out:         &bytes.Buffer{},
		}
		if _, err := epDrv.Step(epEng); err != nil {
			t.Fatal(err)
		}
		if _, err := epEng.Done(epRun, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := epDrv.Step(epEng); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2; i++ {
			if !slices.Contains(epProc.argvs[i], "--ephemeral") {
				t.Fatalf("ephemeral leaf %d argv missing --ephemeral: %q", i, epProc.argvs[i])
			}
		}
		for _, item := range []string{"miss", "high"} {
			if _, err := epEng.Done(epRun, "ffWave1/"+item+"/ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		epEng.DrainEndedHeadless(epRun, time.Second)
		epRep, err := epEng.Usage(epRun)
		if err != nil {
			t.Fatal(err)
		}
		epByUnit := map[string]wf.UnitUsageRow{}
		for _, u := range epRep.Units {
			epByUnit[u.UnitName] = u
		}
		if u := epByUnit["ffWave1/miss/ffReview#1"]; u.ForkCacheStatus != wf.ForkCacheMiss || u.ForkParentContext != 30913 {
			t.Fatalf("ephemeral upper-bound miss row = %+v, want (miss, 30913)", u)
		}
		if u := epByUnit["ffWave1/high/ffReview#1"]; u.ForkCacheStatus != wf.ForkCacheUnchecked || u.CacheDropCount != 0 {
			t.Fatalf("ephemeral high row should skip rollout enrichment and remain unchecked: %+v", u)
		}
	})
}

func TestRetryableCodexForkFromLeafLaunchesEphemeralAndReforksUpstreamOnRetry(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	for _, tc := range []struct {
		name         string
		attempt1Body string
	}{
		{
			name:         "with_session_id",
			attempt1Body: codexTurnStream("t-judge-att1-ephemeral", 4500, 3800, 100),
		},
		{
			name:         "empty_session_id_in_stream",
			attempt1Body: codexTurnStream("", 4500, 3800, 100),
		},
		{
			name:         "empty_stdout_stream",
			attempt1Body: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assets := t.TempDir()
			const judgeTmpl = "{{#if FORKED}}FORKED-FROM-SCOUT{{else}}COLD-STANDALONE{{/if}}\n\n{{@contract}}\n\n{{@submission}}\n"
			if err := os.WriteFile(filepath.Join(assets, "judge.tmpl.md"), []byte(judgeTmpl), 0o600); err != nil {
				t.Fatal(err)
			}

			d := wf.New("ff-ephemeral-retry-leaf")
			d.Assets(assets)
			scout := wf.NewAgent[ffScout, ffOut](d)
			judge := wf.NewAgent[ffReview, ffOut](d)
			done := wf.NewTerminal[ffDone](d, wf.Success)
			stop := wf.NewTerminal[ffStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)

			scout.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyNamed("codex")))
			scout.Spec(wf.PromptText("explore workspace"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
			scout.Then(scout.To(judge, "to-judge"))

			// judge is a retryable ForkFrom leaf (Attempts(2) with a verifier check).
			judge.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
			judge.Spec(
				wf.PromptTemplate("{assets}/judge.tmpl.md", wf.Forked()),
				wf.Attempts(2, judge.To(stop, "exhausted")),
				wf.Checkf("require-verdict", func(out ffOut, _ wf.Ctx) error {
					if out.Summary != "approved" {
						return errors.New("verdict must be approved")
					}
					return nil
				}),
			)
			judge.Then(judge.To(done, "ok"))

			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			codexDir, homeDir := t.TempDir(), t.TempDir()
			proc := newFFProc()
			proc.onStart = func(idx, _ int, _ []string, out string) {
				switch idx {
				case 1:
					// Scout is a ForkFrom target (Ephemeral=false), so Codex persists its rollout on disk.
					writeSyntheticCodexRollout(t, codexDir, "t-scout-parent", "gpt-6.2-astra", [3]int64{}, [][3]int64{{4000, 0, 200}})
					_ = os.WriteFile(out, []byte(codexTurnStream("t-scout-parent", 4000, 0, 200)), 0o600)
				case 2:
					// Attempt 1 of judge is ephemeral: intentionally write NO rollout file to codexDir!
					_ = os.WriteFile(out, []byte(tc.attempt1Body), 0o600)
				case 3:
					// Attempt 2 of judge also runs ephemerally against t-scout-parent (baseline 4200 -> delta 400).
					_ = os.WriteFile(out, []byte(codexTurnStream("t-judge-att2-ephemeral", 4500, 3900, 100)), 0o600)
				}
			}

			// Do NOT call wf.SkipForkSessionVerify(e): exercise real disk rollout checks in $CODEX_HOME/sessions!
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           "r-ephem-retry-leaf",
				StateRoot:       state,
				Workspace:       ws,
				Harness:         "claude",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)

			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := wf.Coordinator{Harness: "claude", Session: "coord-erl"}
			environ := []string{"PATH=" + bin, "CODEX_HOME=" + codexDir, "HOME=" + homeDir}

			// 1. Run and settle Scout (non-ephemeral ForkFrom target).
			insScout, err := e.HandOutAs(run, 1, co)
			if err != nil || len(insScout) != 1 {
				t.Fatalf("HandOut scout = %+v, %v", insScout, err)
			}
			if _, err := e.SpawnWith(run, insScout[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(proc.argvs[0], "--ephemeral") {
				t.Fatalf("Scout (ForkFrom target) must not pass --ephemeral: %q", proc.argvs[0])
			}
			if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"explored"}`)}); err != nil {
				t.Fatal(err)
			}

			// 2. Attempt 1 of retryable ForkFrom leaf: MUST launch WITH Ephemeral=true and --ephemeral!
			insJ1, err := e.HandOutAs(run, 1, co)
			if err != nil || len(insJ1) != 1 {
				t.Fatalf("HandOut judge#1 = %+v, %v", insJ1, err)
			}
			sr1, err := e.SpawnWith(run, insJ1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatal(err)
			}
			if sr1.ForkOf != "t-scout-parent" {
				t.Fatalf("judge#1 ForkOf = %q, want t-scout-parent", sr1.ForkOf)
			}
			if !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[1], "t-scout-parent") || !slices.Contains(proc.argvs[1], "--ephemeral") || !slices.Contains(proc.argvs[1], "model_reasoning_effort=high") {
				t.Fatalf("judge#1 argv = %q, want fork t-scout-parent at high WITH --ephemeral", proc.argvs[1])
			}
			if !strings.Contains(proc.stdins[1], "FORKED-FROM-SCOUT") || strings.Contains(proc.stdins[1], "COLD-STANDALONE") {
				t.Fatalf("judge#1 stdin did not render FORKED=true:\n%s", proc.stdins[1])
			}

			// Submit output that fails wf.Checkf -> Refused, advancing to Attempt 2 (escalated high -> xhigh).
			res1, err := e.Done(run, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"draft"}`)})
			if err != nil || res1.Class != wf.Refused {
				t.Fatalf("judge#1 Done = %+v, %v, want Refused", res1, err)
			}

			// 3. Attempt 2: Attempt 1 had Ephemeral=true (no rollout on disk, even if no session ID was emitted),
			// so both PreviewWarmForkIDs and SpawnWith must cleanly fall back to upstream t-scout-parent with
			// Ephemeral=true and ZERO DegradedForkSessionMissing!
			insJ2, err := e.HandOutAs(run, 1, co)
			if err != nil || len(insJ2) != 1 {
				t.Fatalf("HandOut judge#2 = %+v, %v", insJ2, err)
			}
			warmIDs := wf.PreviewWarmForkIDs(e, run, []string{insJ2[0].Claim}, co, environ, wf.SpawnOptions{SingleShot: true})
			if warmIDs[insJ2[0].Claim] != "t-scout-parent" {
				t.Fatalf("judge#2 PreviewWarmForkIDs = %+v, want t-scout-parent", warmIDs)
			}
			sr2, err := e.SpawnWith(run, insJ2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatal(err)
			}
			if sr2.ForkOf != "t-scout-parent" {
				t.Fatalf("judge#2 ForkOf = %q, want t-scout-parent", sr2.ForkOf)
			}
			if !slices.Contains(proc.argvs[2], "fork") || !slices.Contains(proc.argvs[2], "t-scout-parent") || slices.Contains(proc.argvs[2], "t-judge-att1-ephemeral") || !slices.Contains(proc.argvs[2], "--ephemeral") || !slices.Contains(proc.argvs[2], "model_reasoning_effort=xhigh") {
				t.Fatalf("judge#2 argv = %q, want fork t-scout-parent at xhigh WITH --ephemeral", proc.argvs[2])
			}
			if !strings.Contains(proc.stdins[2], "FORKED-FROM-SCOUT") || !strings.Contains(proc.stdins[2], "Your predecessor's output was refused") || strings.Contains(proc.stdins[2], "resumes a forked copy of your prior session") {
				t.Fatalf("judge#2 stdin unexpected:\n%s", proc.stdins[2])
			}

			if _, err := e.Done(run, "ffReview#2", wf.Submission{Output: json.RawMessage(`{"summary":"approved"}`)}); err != nil {
				t.Fatal(err)
			}
			e.DrainEndedHeadless(run, time.Second)

			st, err := e.Status(run)
			if err != nil || st.Phase != wf.RunEnded || st.Outcome != wf.Success {
				t.Fatalf("final status = %+v, %v", st, err)
			}
			if len(st.Degraded) != 0 {
				t.Fatalf("expected zero Degraded records (no DegradedForkSessionMissing), got %+v", st.Degraded)
			}

			recs, err := wf.ReadJournal(state, run)
			if err != nil {
				t.Fatal(err)
			}
			ephemByUnit := map[string]int{}
			for _, r := range recs {
				if r.Kind == wf.JournalDegraded {
					t.Fatalf("unexpected JournalDegraded record: %s", r.Data)
				}
				if r.Kind != wf.JournalHeadlessStarted {
					continue
				}
				var hs wf.HeadlessStartedData
				if err := json.Unmarshal(r.Data, &hs); err != nil {
					t.Fatal(err)
				}
				switch hs.Name {
				case "ffScout#1":
					if hs.Ephemeral {
						t.Fatalf("ffScout#1 unexpectedly recorded Ephemeral=true: %+v", hs)
					}
				case "ffReview#1", "ffReview#2":
					if !hs.Ephemeral || hs.ForkOf != "t-scout-parent" {
						t.Fatalf("%s HeadlessStartedData = %+v, want Ephemeral=true ForkOf=t-scout-parent", hs.Name, hs)
					}
					ephemByUnit[hs.Name]++
				}
			}
			if ephemByUnit["ffReview#1"] != 2 || ephemByUnit["ffReview#2"] != 2 {
				t.Fatalf("expected pending+started Ephemeral=true records for both attempts, got %+v", ephemByUnit)
			}

			rep, err := wf.Replay(recs, d, filepath.Join(state, "runs", string(run)))
			if err != nil || rep.Stop.Kind != "ended" || len(rep.Differences) != 0 {
				t.Fatalf("Replay = %s, err = %v", rep, err)
			}
		})
	}

	t.Run("historical_claude_ephemeral_true_persisted_attempt1_still_retry_forks_prior_attempt", func(t *testing.T) {
		assets := t.TempDir()
		const judgeTmpl = "{{#if FORKED}}FORKED-FROM-CLAUDE{{else}}COLD-CLAUDE{{/if}}\n\n{{@contract}}\n\n{{@submission}}\n"
		if err := os.WriteFile(filepath.Join(assets, "judge.tmpl.md"), []byte(judgeTmpl), 0o600); err != nil {
			t.Fatal(err)
		}

		d := wf.New("ff-hist-cl-ephem-retry")
		d.Assets(assets)
		scout := wf.NewAgent[ffScout, ffOut](d)
		judge := wf.NewAgent[ffReview, ffOut](d)
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		scout.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyNamed("claude")))
		scout.Spec(wf.PromptText("claude scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Then(scout.To(judge, "to-judge"))

		judge.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyNamed("claude")), wf.ForkFrom(scout))
		judge.Spec(
			wf.PromptTemplate("{assets}/judge.tmpl.md", wf.Forked()),
			wf.Attempts(2, judge.To(stop, "exhausted")),
			wf.Checkf("require-verdict", func(out ffOut, _ wf.Ctx) error {
				if out.Summary != "approved" {
					return errors.New("verdict must be approved")
				}
				return nil
			}),
		)
		judge.Then(judge.To(done, "ok"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		claudeDir, homeDir := t.TempDir(), t.TempDir()
		writeClaude := func(sessionID string) {
			projSlug := strings.ReplaceAll(ws, string(filepath.Separator), "-")
			dir := filepath.Join(claudeDir, "projects", projSlug)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, sessionID+".jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		proc := newFFProc()
		proc.onStart = func(_ int, _ int, argv []string, out string) {
			sid := argAfter(argv, "--session-id")
			writeClaude(sid)
			_ = os.WriteFile(out, []byte(claudeAgentTurnStream(sid, "claude-opus-4-6", 500, 0, 0, 50)), 0o600)
		}

		mkEng := func() *wf.Engine {
			return wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           "r-hist-cl-retry",
				StateRoot:       state,
				Workspace:       ws,
				Harness:         "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
		}

		e1 := mkEng()
		run, err := e1.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "coord-cl-hist"}
		environ := []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=" + claudeDir, "HOME=" + homeDir}

		insScout, err := e1.HandOutAs(run, 1, co)
		if err != nil || len(insScout) != 1 {
			t.Fatalf("HandOut scout = %+v, %v", insScout, err)
		}
		srScout, err := e1.SpawnWith(run, insScout[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e1.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"explored"}`)}); err != nil {
			t.Fatal(err)
		}

		insJ1, err := e1.HandOutAs(run, 1, co)
		if err != nil || len(insJ1) != 1 {
			t.Fatalf("HandOut judge#1 = %+v, %v", insJ1, err)
		}
		sr1, err := e1.SpawnWith(run, insJ1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if sr1.ForkOf != srScout.Session {
			t.Fatalf("judge#1 ForkOf = %q, want %q", sr1.ForkOf, srScout.Session)
		}

		// Patch ffReview#1's JournalHeadlessStarted rows in run.db with Ephemeral: true
		// (simulating a historical pre-v0.30 Claude journal where Ephemeral=true was recorded
		// even though Claude -p always persisted its session file on disk).
		dbPath := filepath.Join(state, "runs", string(run), "run.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query(`SELECT seq, data FROM events WHERE kind = ?`, int(wf.JournalHeadlessStarted))
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		type patch struct {
			seq  int64
			data []byte
		}
		var patches []patch
		for rows.Next() {
			var seq int64
			var raw string
			if err := rows.Scan(&seq, &raw); err != nil {
				rows.Close()
				db.Close()
				t.Fatal(err)
			}
			var hs wf.HeadlessStartedData
			if err := json.Unmarshal([]byte(raw), &hs); err != nil {
				rows.Close()
				db.Close()
				t.Fatal(err)
			}
			if hs.Name != "ffReview#1" {
				continue
			}
			hs.Ephemeral = true
			patched, err := json.Marshal(hs)
			if err != nil {
				rows.Close()
				db.Close()
				t.Fatal(err)
			}
			patches = append(patches, patch{seq: seq, data: patched})
		}
		rows.Close()
		if len(patches) == 0 {
			db.Close()
			t.Fatal("found no ffReview#1 JournalHeadlessStarted rows to patch")
		}
		for _, p := range patches {
			if _, err := db.Exec(`UPDATE events SET data = ? WHERE seq = ?`, string(p.data), p.seq); err != nil {
				db.Close()
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = 0 WHERE id = 1; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()

		// Reopen fresh Engine so endedUnits folds the historical Ephemeral=true record, then refuse Attempt 1.
		e2 := mkEng()
		res1, err := e2.Done(run, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"draft"}`)})
		if err != nil || res1.Class != wf.Refused {
			t.Fatalf("judge#1 Done = %+v, %v, want Refused", res1, err)
		}

		insJ2, err := e2.HandOutAs(run, 1, co)
		if err != nil || len(insJ2) != 1 {
			t.Fatalf("HandOut judge#2 = %+v, %v", insJ2, err)
		}
		// Because Claude's EphemeralLeafForks and EphemeralUnresumable are both false, Attempt 2 MUST
		// retry-fork Attempt 1's persisted Claude session (sr1.Session), NOT skip back to srScout.Session!
		warmIDs := wf.PreviewWarmForkIDs(e2, run, []string{insJ2[0].Claim}, co, environ, wf.SpawnOptions{SingleShot: true})
		if warmIDs[insJ2[0].Claim] != sr1.Session {
			t.Fatalf("historical Claude PreviewWarmForkIDs = %+v, want retry-fork of %s", warmIDs, sr1.Session)
		}
		sr2, err := e2.SpawnWith(run, insJ2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if sr2.ForkOf != sr1.Session {
			t.Fatalf("historical Claude judge#2 ForkOf = %q, want retry-fork of %q (not scout %q)", sr2.ForkOf, sr1.Session, srScout.Session)
		}
		if argAfter(proc.argvs[2], "--resume") != sr1.Session || !slices.Contains(proc.argvs[2], "--fork-session") {
			t.Fatalf("historical Claude judge#2 argv = %q, want --resume %s --fork-session", proc.argvs[2], sr1.Session)
		}
		if !strings.Contains(proc.stdins[2], "FORKED-FROM-CLAUDE") || !strings.Contains(proc.stdins[2], "This turn resumes a forked copy of your prior session") {
			t.Fatalf("historical Claude judge#2 stdin missing continuation preamble:\n%s", proc.stdins[2])
		}
	})
}

type noCrossModelForker struct {
	hn.Forker
}

func (f noCrossModelForker) Meta() hn.ForkMeta {
	m := f.Forker.Meta()
	m.CrossModel = false
	return m
}

func TestForkFromLabelRoutingMismatchFallbacks(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	buildLabeledForkPair := func(t *testing.T, name string, retryAttempts int, rejectDraft bool) *wf.Def {
		t.Helper()
		assets := t.TempDir()
		const revTmpl = `{{#if FORKED}}FORKED-REVIEW{{else}}FRESH-REVIEW{{/if}}` + "\n"
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte(revTmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assets, "scout.tmpl.md"), []byte("Scout prompt.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New(name)
		d.Assets(assets)
		scout := wf.NewAgent[ffScout, ffOut](d).Labels("scout")
		rev := wf.NewAgent[ffReview, ffOut](d).Labels("review")
		done := wf.NewTerminal[ffDone](d, wf.Success)
		stop := wf.NewTerminal[ffStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		scout.Spec(wf.PromptTemplate("{assets}/scout.tmpl.md"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop))
		scout.Then(scout.To(rev, "to-rev"))

		var checks []wf.Check[ffOut]
		if rejectDraft {
			checks = append(checks, wf.Checkf[ffOut]("not-draft", func(o ffOut, _ wf.Ctx) error {
				if o.Summary == "draft" {
					return errors.New("draft refused")
				}
				return nil
			}))
		}
		rev.Spec(
			wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()),
			wf.Retry[ffReview](wf.Const(retryAttempts), rev.To(stop, "x")),
			checks...,
		)
		rev.Dispatch(wf.ModelTier(wf.TierTop), wf.ForkFrom(scout))
		rev.Then(rev.To(done, "done"))
		return d
	}

	forkSkippedRecords := func(t *testing.T, state string, run wf.RunID) []wf.DegradedData {
		t.Helper()
		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		var out []wf.DegradedData
		for _, r := range recs {
			if r.Kind != wf.JournalDegraded {
				continue
			}
			var dg wf.DegradedData
			if err := json.Unmarshal(r.Data, &dg); err == nil && dg.Kind == wf.DegradedForkSkipped {
				out = append(out, dg)
			}
		}
		return out
	}

	t.Run("cross_harness_upstream_claude_to_codex_and_agy_launches_fresh", func(t *testing.T) {
		for _, targetH := range []string{"codex", "agy"} {
			t.Run("claude_to_"+targetH, func(t *testing.T) {
				def := buildLabeledForkPair(t, "ff-lr-xh-"+targetH, 1, false)
				state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
				if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\necho 'agy 1.6.0'\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				_, rules, err := wf.ParseModelMapSpec("@review.harness=" + targetH)
				if err != nil {
					t.Fatal(err)
				}
				proc := newFFProc()
				proc.onStart = func(idx int, _ int, argv []string, out string) {
					if idx == 1 {
						sid := argAfter(argv, "--session-id")
						_ = os.WriteFile(out, []byte(claudeAgentTurnStream(sid, "claude-opus-4-6", 300, 0, 0, 30)), 0o600)
					} else if targetH == "codex" {
						_ = os.WriteFile(out, []byte(codexTurnStream("cx-rev-1", 300, 0, 30)), 0o600)
					}
				}

				e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{def},
					RunID:           wf.RunID("r-xh-" + targetH),
					StateRoot:       state,
					Workspace:       ws,
					Headless:        &wf.HeadlessConfig{All: "claude"},
					LabelRules:      rules,
					HeadlessProcess: proc,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
				}).(*wf.Engine)
				wf.SkipForkSessionVerify(e)

				run, err := e.Run(def, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				co := wf.Coordinator{Harness: "claude", Session: "co-xh"}
				environ := []string{"PATH=" + bin, "CODEX_HOME=" + t.TempDir()}

				ins1, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins1) != 1 {
					t.Fatalf("scout HandOutAs = %+v, %v", ins1, err)
				}
				if _, err := e.SpawnWith(run, ins1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"scout-ok"}`)}); err != nil {
					t.Fatal(err)
				}

				ins2, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins2) != 1 {
					t.Fatalf("review HandOutAs = %+v, %v", ins2, err)
				}
				if warm := wf.PreviewWarmForkIDs(e, run, []string{ins2[0].Claim}, co, environ, wf.SpawnOptions{SingleShot: true}); len(warm) != 0 {
					t.Fatalf("cross-harness PreviewWarmForkIDs = %+v, want empty", warm)
				}
				if seeds, err := e.SeedShared(run, []string{ins2[0].Claim}, 1, co, environ); err != nil || len(seeds) != 0 {
					t.Fatalf("cross-harness SeedShared = %v, %v, want no bridge seeds", seeds, err)
				}
				sr2, err := e.SpawnWith(run, ins2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
				if err != nil {
					t.Fatal(err)
				}
				if sr2.Harness != targetH || sr2.ForkOf != "" {
					t.Fatalf("review SpawnResult = %+v, want harness=%s ForkOf=\"\"", sr2, targetH)
				}
				if slices.Contains(proc.argvs[1], "fork") || slices.Contains(proc.argvs[1], "--fork-session") {
					t.Fatalf("cross-harness child argv unexpectedly passed fork flags: %q", proc.argvs[1])
				}
				if !strings.Contains(proc.stdins[1], "FRESH-REVIEW") || strings.Contains(proc.stdins[1], "FORKED-REVIEW") {
					t.Fatalf("cross-harness child stdin did not render FORKED=false:\n%s", proc.stdins[1])
				}
				dgs := forkSkippedRecords(t, state, run)
				if len(dgs) != 1 || !strings.Contains(dgs[0].Cause, "ran on claude") || !strings.Contains(dgs[0].Cause, "child targets "+targetH) {
					t.Fatalf("DegradedForkSkipped = %+v, want 1 record naming claude -> %s", dgs, targetH)
				}
			})
		}
	})

	t.Run("same_harness_cross_model_via_label_rules_forks_when_supported_and_skips_when_not", func(t *testing.T) {
		for _, crossModelSupported := range []bool{true, false} {
			mode := "cross_model_supported"
			if !crossModelSupported {
				mode = "cross_model_unsupported"
			}
			t.Run(mode, func(t *testing.T) {
				if !crossModelSupported {
					baseFk := hn.HeadlessFor("claude").Fork()
					defer wf.SetForkerOverride("claude", noCrossModelForker{baseFk})()
				}
				def := buildLabeledForkPair(t, "ff-lr-xm-"+mode, 1, false)
				state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
				_, rules, err := wf.ParseModelMapSpec("@scout=opus,@review=sonnet")
				if err != nil {
					t.Fatal(err)
				}
				proc := newFFProc()
				proc.onStart = func(_ int, _ int, argv []string, out string) {
					sid := argAfter(argv, "--session-id")
					_ = os.WriteFile(out, []byte(claudeAgentTurnStream(sid, "claude-opus-4-6", 300, 0, 0, 30)), 0o600)
				}

				e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{def},
					RunID:           wf.RunID("r-xm-" + mode),
					StateRoot:       state,
					Workspace:       ws,
					Headless:        &wf.HeadlessConfig{All: "claude"},
					LabelRules:      rules,
					HeadlessProcess: proc,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
				}).(*wf.Engine)
				wf.SkipForkSessionVerify(e)

				run, err := e.Run(def, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				co := wf.Coordinator{Harness: "claude", Session: "co-xm"}
				environ := []string{"PATH=" + bin}

				ins1, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins1) != 1 {
					t.Fatal(err)
				}
				sr1, err := e.SpawnWith(run, ins1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
					t.Fatal(err)
				}

				ins2, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins2) != 1 {
					t.Fatal(err)
				}
				sr2, err := e.SpawnWith(run, ins2[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true})
				if err != nil {
					t.Fatal(err)
				}
				dgs := forkSkippedRecords(t, state, run)
				if crossModelSupported {
					if sr2.ForkOf != sr1.Session || !slices.Contains(proc.argvs[1], "--fork-session") {
						t.Fatalf("expected cross-model fork of %s, got ForkOf=%q argv=%q", sr1.Session, sr2.ForkOf, proc.argvs[1])
					}
					if !strings.Contains(proc.stdins[1], "FORKED-REVIEW") {
						t.Fatalf("expected FORKED=true stdin:\n%s", proc.stdins[1])
					}
					if len(dgs) != 0 {
						t.Fatalf("unexpected DegradedForkSkipped = %+v", dgs)
					}
				} else {
					if sr2.ForkOf != "" || slices.Contains(proc.argvs[1], "--fork-session") {
						t.Fatalf("expected fresh launch without cross-model support, got ForkOf=%q argv=%q", sr2.ForkOf, proc.argvs[1])
					}
					if !strings.Contains(proc.stdins[1], "FRESH-REVIEW") {
						t.Fatalf("expected FORKED=false stdin:\n%s", proc.stdins[1])
					}
					if len(dgs) != 1 || !strings.Contains(dgs[0].Cause, "without cross-model fork support") {
						t.Fatalf("expected DegradedForkSkipped naming cross-model incompatibility, got %+v", dgs)
					}
				}
			})
		}
	})

	t.Run("retry_after_resume_harness_switch_skips_prior_attempt_fork", func(t *testing.T) {
		def := buildLabeledForkPair(t, "ff-lr-retry-xh", 2, true)
		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx int, _ int, argv []string, out string) {
			if idx <= 2 {
				sid := argAfter(argv, "--session-id")
				_ = os.WriteFile(out, []byte(claudeAgentTurnStream(sid, "claude-opus-4-6", 300, 0, 0, 30)), 0o600)
			} else {
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-retry-2", 300, 0, 30)), 0o600)
			}
		}

		mkEngine := func(boundaryRules []wf.LabelRule) *wf.Engine {
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:               []*wf.Def{def},
				RunID:              "r-retry-xh",
				StateRoot:          state,
				Workspace:          ws,
				Headless:           &wf.HeadlessConfig{All: "claude"},
				BoundaryLabelRules: boundaryRules,
				HeadlessProcess:    proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			return e
		}

		e := mkEngine(nil)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "claude", Session: "co-r1"}
		environ := []string{"PATH=" + bin, "CODEX_HOME=" + t.TempDir()}

		// Scout + Review#1 both run on claude; Review#1 is forked from Scout and then refused ("draft").
		insS, err := e.HandOutAs(run, 1, co)
		if err != nil || len(insS) != 1 {
			t.Fatal(err)
		}
		if _, err := e.SpawnWith(run, insS[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}

		insR1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(insR1) != 1 {
			t.Fatal(err)
		}
		if sr1, err := e.SpawnWith(run, insR1[0].Claim, co, environ, wf.SpawnOptions{SingleShot: true}); err != nil || sr1.ForkOf == "" {
			t.Fatalf("Review#1 SpawnWith = %+v, %v, want forked on claude", sr1, err)
		}
		if res, err := e.Done(run, "ffReview#1", wf.Submission{Output: json.RawMessage(`{"summary":"draft"}`)}); err != nil || res.Class != wf.Refused {
			t.Fatalf("Review#1 Done = %+v, %v, want Refused", res, err)
		}

		// Stop and resume routing @review onto codex.
		if err := e.Stop(run, "switch-review-harness"); err != nil {
			t.Fatal(err)
		}
		_, resumeRules, err := wf.ParseModelMapSpec("@review.harness=codex")
		if err != nil {
			t.Fatal(err)
		}
		if err := mkEngine(resumeRules).Resume(run); err != nil {
			t.Fatalf("Resume with @review.harness=codex: %v", err)
		}

		insR2, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "co-r2"})
		if err != nil || len(insR2) != 1 {
			t.Fatalf("Review#2 HandOutAs = %+v, %v", insR2, err)
		}
		sr2, err := e.SpawnWith(run, insR2[0].Claim, wf.Coordinator{Harness: "claude", Session: "co-r2"}, environ, wf.SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if sr2.Harness != "codex" || sr2.ForkOf != "" || slices.Contains(proc.argvs[2], "fork") {
			t.Fatalf("Review#2 SpawnWith = %+v argv=%q, want fresh codex launch", sr2, proc.argvs[2])
		}
		if !strings.Contains(proc.stdins[2], "FRESH-REVIEW") || strings.Contains(proc.stdins[2], "FORKED-REVIEW") {
			t.Fatalf("Review#2 stdin did not render FORKED=false:\n%s", proc.stdins[2])
		}
		dgs := forkSkippedRecords(t, state, run)
		if len(dgs) != 1 || !strings.Contains(dgs[0].Cause, "retry parent ffReview#1 ran on claude, child targets codex") {
			t.Fatalf("DegradedForkSkipped = %+v, want retry parent claude -> codex record", dgs)
		}
	})
}

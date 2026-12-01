package wf_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	ddItem     struct{ ID string }
	ddAsk      struct{}
	ddDone     struct{}
	ddMerge    struct{}
	ddSub      struct{}
	ddChildAsk struct{}
	ddChildEnd struct{}
	ddEnd      struct{}
	ddOut      struct{ OK bool }
)

func TestChildWFDoneDefersComputeAndExternalEffectsToNext(t *testing.T) {
	child := wf.New("dd-child")
	a := wf.NewAgent[ddAsk, ddOut](child)
	cDone := wf.NewTerminal[ddDone](child, wf.Success)
	child.OnFailure(wf.Blocked, cDone)
	a.Spec(wf.PromptText("work {{item}}", wf.ChildInput()), wf.Retry[ddAsk](wf.Const(1), a.To(cDone, "give up")))
	toCDone := a.To(cDone, "done").With(wf.ExternalEffect{
		Adapter: "test", Op: "worktree_remove", Args: map[string]any{"id": "{id}"}, Key: wf.KeyOf("rm", "{id}"),
	})
	a.Route(func(ddOut, wf.Ctx) wf.Edge[ddAsk] { return toCDone }, toCDone)
	wf.Yield(cDone, func(wf.Ctx) ddOut { return ddOut{OK: true} })

	d := wf.New("dd-parent")
	m := wf.NewMap[chFan, ddItem, string, ddOut](d, wf.FromValues(ddItem{"one"}), func(i ddItem) string { return i.ID }, wf.Typed[ddItem, ddOut](child))
	computeRuns := 0
	merge := wf.NewCompute[ddMerge, bool](d, func(ctx wf.Ctx) (bool, error) {
		computeRuns++
		return true, nil
	})
	end := wf.NewTerminal[ddEnd](d, wf.Success)
	d.OnFailure(wf.Blocked, end)
	merge.Retry(wf.Retry[ddMerge](wf.Const(1), merge.To(end, "merge failed")))
	toEnd := merge.To(end, "merged").With(wf.ExternalEffect{
		Adapter: "test", Op: "merge", Args: map[string]any{"branch": "one"}, Key: wf.KeyOf("merge", "one"),
	})
	merge.Route(func(bool, wf.Ctx) wf.Edge[ddMerge] { return toEnd }, toEnd)
	m.Parallel(1).Join(wf.AllSettled(), m.To(merge, "all done"), m.To(end, "partial"))

	w := newFakeRuntime()
	reg := wf.NewAdapters()
	if err := reg.Register(w); err != nil {
		t.Fatal(err)
	}
	cfg := wf.MainConfig{Binary: "super", Adapters: reg, Defs: []wf.Registration{{Def: d}}}
	state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()
	call := func(args ...string) (int, string, string) {
		t.Helper()
		var out, er bytes.Buffer
		code := fixtureCLI(cfg, append(args, "--state-dir", state), &out, &er)
		return code, out.String(), er.String()
	}
	must := func(args ...string) string {
		t.Helper()
		code, out, er := call(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, er)
		}
		return out
	}

	must("run", d.Name(), "--workspace", ws, "--run-id", "dd1")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(must("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next: %+v (%v)", ins, err)
	}
	tok := claimToken(t, ins[0])
	must("wf", "prompt", "--claim", tok, "--json")
	writeAllocated(t, ins[0].Output, `{"OK":true}`)
	must("wf", "done", "--claim", tok)

	if computeRuns != 0 {
		t.Fatalf("wf done ran Compute %d times, want 0 (deferred to wf next)", computeRuns)
	}
	if len(w.applied) != 0 {
		t.Fatalf("wf done applied %d external effects (%+v), want 0 (deferred to wf next)", len(w.applied), w.applied)
	}

	code, out, er := call("wf", "next", "1", "--json")
	if code != exitEndedCode {
		t.Fatalf("wf next after wf done: exit %d, want %d: %s%s", code, exitEndedCode, out, er)
	}
	if computeRuns != 1 {
		t.Fatalf("wf next ran Compute %d times, want 1", computeRuns)
	}
	if len(w.applied) != 2 || w.applied[0].Op != "worktree_remove" || w.applied[1].Op != "merge" {
		t.Fatalf("wf next applied %+v, want [worktree_remove, merge]", w.applied)
	}
}

func TestChildWFDoneDefersWorldSnapshotsToNext(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "data"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := wf.New("dd-snap")
	a := wf.NewAgent[ddAsk, ddOut](d)
	end := wf.NewTerminal[ddEnd](d, wf.Success)
	d.OnFailure(wf.Blocked, end)
	a.Spec(wf.PromptText("work"), wf.Retry[ddAsk](wf.Const(1), a.To(end, "give up")))
	toEnd := a.To(end, "done")
	a.Route(func(ddOut, wf.Ctx) wf.Edge[ddAsk] { return toEnd }, toEnd)

	rt := &snapshotRuntime{}
	reg := wf.NewAdapters()
	if err := reg.Register(rt); err != nil {
		t.Fatal(err)
	}
	cfg := wf.MainConfig{Binary: "super", Adapters: reg, Defs: []wf.Registration{{Def: d}}}
	state := filepath.Join(t.TempDir(), "state")
	call := func(args ...string) (int, string, string) {
		t.Helper()
		var out, er bytes.Buffer
		code := fixtureCLI(cfg, append(args, "--state-dir", state), &out, &er)
		return code, out.String(), er.String()
	}
	must := func(args ...string) string {
		t.Helper()
		code, out, er := call(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, er)
		}
		return out
	}

	must("run", d.Name(), "--workspace", ws, "--snapshots", "--run-id", "dd-snap-1")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(must("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next: %+v (%v)", ins, err)
	}
	tok := claimToken(t, ins[0])
	must("wf", "prompt", "--claim", tok, "--json")
	capturesBeforeDone := rt.captures
	writeAllocated(t, ins[0].Output, `{"OK":true}`)
	must("wf", "done", "--claim", tok)

	if rt.captures != capturesBeforeDone {
		t.Fatalf("wf done took %d world snapshots (total %d, was %d); want deferred to wf next", rt.captures-capturesBeforeDone, rt.captures, capturesBeforeDone)
	}
	if j := must("wf", "journal"); !strings.Contains(j, `"accepted"`) {
		t.Fatalf("wf done did not record accepted:\n%s", j)
	}

	code, out, er := call("wf", "next", "1", "--json")
	if code != exitEndedCode {
		t.Fatalf("wf next after wf done: exit %d, want %d: %s%s", code, exitEndedCode, out, er)
	}
	if rt.captures <= capturesBeforeDone {
		t.Fatalf("wf next did not take deferred world snapshot: captures=%d (was %d)", rt.captures, capturesBeforeDone)
	}
}

type countingObsRuntime struct {
	*scriptedRuntime
	reads map[string]int
}

func (r *countingObsRuntime) Read(ws string, d wf.ObservationDesc) (json.RawMessage, error) {
	r.reads[d.Adapter+"."+d.Op]++
	return r.scriptedRuntime.Read(ws, d)
}

func TestChildWFDoneDefersObservedSubAndReadySiblings(t *testing.T) {
	t.Run("observed-sub", func(t *testing.T) {
		subChild := wf.New("dd-sub-child")
		ca := wf.NewAgent[ddChildAsk, ddOut](subChild)
		ce := wf.NewTerminal[ddChildEnd](subChild, wf.Success)
		subChild.OnFailure(wf.Blocked, ce)
		ca.Spec(wf.PromptText("sub work {{item}}", wf.ChildInput()), wf.Retry[ddChildAsk](wf.Const(1), ca.To(ce, "give up")))
		caDone := ca.To(ce, "done")
		ca.Route(func(ddOut, wf.Ctx) wf.Edge[ddChildAsk] { return caDone }, caDone)
		wf.Yield(ce, func(wf.Ctx) ddOut { return ddOut{OK: true} })

		d := wf.New("dd-obs-sub")
		a := wf.NewAgent[ddAsk, ddOut](d)
		subObs := wf.Observe[string]("test", "sub_obs", map[string]any{"k": "v"})
		sub := wf.NewSub[ddSub, string, ddOut](d, wf.Typed[string, ddOut](subChild), func(ctx wf.Ctx) string {
			v, _ := wf.Observed(ctx, subObs)
			return v
		})
		sub.Observes(subObs)
		end := wf.NewTerminal[ddEnd](d, wf.Success)
		d.OnFailure(wf.Blocked, end)
		sub.Retry(wf.Retry[ddSub](wf.Const(1), sub.To(end, "sub unavailable")))
		toSub := a.To(sub, "enter sub")
		a.Spec(wf.PromptText("prep"), wf.Retry[ddAsk](wf.Const(1), a.To(end, "give up")))
		a.Route(func(ddOut, wf.Ctx) wf.Edge[ddAsk] { return toSub }, toSub)
		sub.Exits(wf.OnExit[ddChildEnd](sub.To(end, "sub done")))

		base := newFakeRuntime()
		base.set("test", "sub_obs", map[string]any{"k": "v"}, "observed-input")
		rt := &countingObsRuntime{scriptedRuntime: base, reads: map[string]int{}}
		reg := wf.NewAdapters()
		if err := reg.Register(rt); err != nil {
			t.Fatal(err)
		}
		cfg := wf.MainConfig{Binary: "super", Adapters: reg, Defs: []wf.Registration{{Def: d}}}
		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()
		call := func(args ...string) string {
			t.Helper()
			var out, er bytes.Buffer
			if code := fixtureCLI(cfg, append(args, "--state-dir", state), &out, &er); code != 0 {
				t.Fatalf("%v: exit %d: %s", args, code, &er)
			}
			return out.String()
		}

		call("run", d.Name(), "--workspace", ws, "--run-id", "dd-sub-1")
		var ins []wf.Instruction
		if err := json.Unmarshal([]byte(call("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
			t.Fatalf("next: %+v (%v)", ins, err)
		}
		tok := claimToken(t, ins[0])
		call("wf", "prompt", "--claim", tok, "--json")
		writeAllocated(t, ins[0].Output, `{"OK":true}`)
		call("wf", "done", "--claim", tok)

		if rt.reads["test.sub_obs"] != 0 {
			t.Fatalf("wf done read Sub observation test.sub_obs %d times, want 0 (deferred to wf next)", rt.reads["test.sub_obs"])
		}

		var subIns []wf.Instruction
		if err := json.Unmarshal([]byte(call("wf", "next", "1", "--json")), &subIns); err != nil || len(subIns) != 1 {
			t.Fatalf("next after Sub: %+v (%v)", subIns, err)
		}
		if rt.reads["test.sub_obs"] != 1 {
			t.Fatalf("wf next read Sub observation test.sub_obs %d times, want 1", rt.reads["test.sub_obs"])
		}
		if !strings.Contains(subIns[0].State, "ddChildAsk") {
			t.Fatalf("expected child of Sub, got %+v", subIns[0])
		}
	})

	t.Run("ready-sibling", func(t *testing.T) {
		child := wf.New("dd-sib-child")
		a := wf.NewAgent[ddAsk, ddOut](child)
		computeRuns := 0
		comp := wf.NewCompute[ddMerge, bool](child, func(wf.Ctx) (bool, error) {
			computeRuns++
			return true, nil
		})
		ce := wf.NewTerminal[ddDone](child, wf.Success)
		child.OnFailure(wf.Blocked, ce)
		a.Spec(wf.PromptText("work {{item}}", wf.ChildInput()), wf.Retry[ddAsk](wf.Const(1), a.To(ce, "give up")))
		toComp := a.To(comp, "to compute")
		a.Route(func(ddOut, wf.Ctx) wf.Edge[ddAsk] { return toComp }, toComp)
		comp.Retry(wf.Retry[ddMerge](wf.Const(1), comp.To(ce, "comp failed")))
		compDone := comp.To(ce, "done").With(wf.ExternalEffect{
			Adapter: "test", Op: "sib_effect", Args: map[string]any{"id": "{id}"}, Key: wf.KeyOf("sib", "{id}"),
		})
		comp.Route(func(bool, wf.Ctx) wf.Edge[ddMerge] { return compDone }, compDone)
		wf.Yield(ce, func(wf.Ctx) ddOut { return ddOut{OK: true} })

		d := wf.New("dd-sib-parent")
		m := wf.NewMap[chFan, ddItem, string, ddOut](d, wf.FromValues(ddItem{"one"}, ddItem{"two"}), func(i ddItem) string { return i.ID }, wf.Typed[ddItem, ddOut](child))
		end := wf.NewTerminal[ddEnd](d, wf.Success)
		d.OnFailure(wf.Blocked, end)
		m.Parallel(2).Join(wf.AllSettled(), m.To(end, "all done"), m.To(end, "partial"))

		w := newFakeRuntime()
		reg := wf.NewAdapters()
		if err := reg.Register(w); err != nil {
			t.Fatal(err)
		}
		cfg := wf.MainConfig{Binary: "super", Adapters: reg, Defs: []wf.Registration{{Def: d}}}
		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()
		call := func(args ...string) (int, string, string) {
			t.Helper()
			var out, er bytes.Buffer
			code := fixtureCLI(cfg, append(args, "--state-dir", state), &out, &er)
			return code, out.String(), er.String()
		}
		must := func(args ...string) string {
			t.Helper()
			code, out, er := call(args...)
			if code != 0 {
				t.Fatalf("%v: exit %d: %s", args, code, er)
			}
			return out
		}

		must("run", d.Name(), "--workspace", ws, "--run-id", "dd-sib-1")
		var ins []wf.Instruction
		if err := json.Unmarshal([]byte(must("wf", "next", "2", "--json")), &ins); err != nil || len(ins) != 2 {
			t.Fatalf("next 2: %+v (%v)", ins, err)
		}
		tok0, tok1 := claimToken(t, ins[0]), claimToken(t, ins[1])
		must("wf", "prompt", "--claim", tok0, "--json")
		must("wf", "prompt", "--claim", tok1, "--json")

		// Sibling 0 finishes its Agent step and transitions to ready Compute (deferred).
		writeAllocated(t, ins[0].Output, `{"OK":true}`)
		must("wf", "done", "--claim", tok0)
		if computeRuns != 0 || len(w.applied) != 0 {
			t.Fatalf("first wf done ran compute=%d effects=%d, want 0", computeRuns, len(w.applied))
		}

		// Sibling 1 runs wf done: must not advance the ready sibling 0 either.
		writeAllocated(t, ins[1].Output, `{"OK":true}`)
		must("wf", "done", "--claim", tok1)
		if computeRuns != 0 || len(w.applied) != 0 {
			t.Fatalf("second wf done advanced ready sibling: compute=%d effects=%d, want 0", computeRuns, len(w.applied))
		}

		code, out, er := call("wf", "next", "1", "--json")
		if code != exitEndedCode {
			t.Fatalf("wf next after both dones: exit %d, want %d: %s%s", code, exitEndedCode, out, er)
		}
		if computeRuns != 2 || len(w.applied) != 2 {
			t.Fatalf("wf next ran compute=%d effects=%d, want 2/2", computeRuns, len(w.applied))
		}
	})
}

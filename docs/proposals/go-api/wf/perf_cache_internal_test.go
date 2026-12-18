package wf

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/internal/foldcheck"
)

type (
	pcStep struct{}
	pcDone struct{}
)

func TestTemplateCacheHitsAndInvalidatesOnChange(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "entry.tmpl.md")
	inc := filepath.Join(root, "inc.tmpl.md")
	if err := os.WriteFile(entry, []byte("Header\n\n{{> inc}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inc, []byte("Version one.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New("template-cache").Assets(root)
	a := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	a.Spec(PromptTemplate("{assets}/entry.tmpl.md"), Retry(Const(1), a.To(done, "done")))
	d.freeze()

	var parses atomic.Int64
	prevParse := onTemplateParseHook
	onTemplateParseHook = func(name string) {
		if name == "entry.tmpl.md" {
			parses.Add(1)
		}
	}
	t.Cleanup(func() { onTemplateParseHook = prevParse })

	// First load populates the cache.
	t1, err := loadTemplateAt(a.n, root)
	if err != nil {
		t.Fatal(err)
	}
	if parses.Load() != 1 {
		t.Fatalf("after first load: parses = %d, want 1", parses.Load())
	}

	// Repeated loadTemplateAt and cycle.checkedTemplate hit the cache with 0 reparses.
	c := &cycle{e: &Engine{}, st: &runState{def: d, hash: d.Hash(), started: &RunStartedData{}}}
	in := &instance{def: d}
	for range 4 {
		t2, err := loadTemplateAt(a.n, root)
		if err != nil {
			t.Fatal(err)
		}
		if t2 != t1 {
			t.Fatal("expected cached *checkedTemplate pointer on hit")
		}
		t3, err := c.checkedTemplate(in, a.n)
		if err != nil {
			t.Fatalf("checkedTemplate: %v", err)
		}
		if t3 != t1 {
			t.Fatal("expected checkedTemplate to reuse cached *checkedTemplate")
		}
	}
	if parses.Load() != 1 {
		t.Fatalf("after cached loads: parses = %d, want 1", parses.Load())
	}

	// Modifying an included file invalidates immediately.
	if err := os.WriteFile(inc, []byte("Version two (edited).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t4, err := loadTemplateAt(a.n, root)
	if err != nil {
		t.Fatal(err)
	}
	if t4 == t1 || t4.sources["inc.tmpl.md"] != "Version two (edited).\n" {
		t.Fatalf("cache did not invalidate on include change: got %q", t4.sources["inc.tmpl.md"])
	}
	if parses.Load() != 2 {
		t.Fatalf("after include edit: parses = %d, want 2", parses.Load())
	}
	if _, err := c.checkedTemplate(in, a.n); !errors.Is(err, ErrDefChanged) {
		t.Fatalf("checkedTemplate after edit = %v, want ErrDefChanged", err)
	}

	// Same-size edit with updated mtime invalidates immediately.
	future := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(inc, []byte("Version TWO (edited).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(inc, future, future); err != nil {
		t.Fatal(err)
	}
	t5, err := loadTemplateAt(a.n, root)
	if err != nil {
		t.Fatal(err)
	}
	if t5.sources["inc.tmpl.md"] != "Version TWO (edited).\n" {
		t.Fatalf("cache did not invalidate on same-size mtime change: got %q", t5.sources["inc.tmpl.md"])
	}
}

func TestDefinitionHashCachesTemplateAndAssetDigests(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "work.tmpl.md")
	inc := filepath.Join(root, "shared.tmpl.md")
	rules := filepath.Join(root, "rules.md")
	if err := os.WriteFile(entry, []byte("Work\n\n{{> shared}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inc, []byte("Shared v1.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rules, []byte("Rule v1.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New("hash-cache").Assets(root)
	a := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	a.Spec(PromptTemplate("{assets}/work.tmpl.md", Bound("RULES", "{assets}/rules.md")), Retry(Const(1), a.To(done, "done")))
	d.freeze()

	var parses, assetReads atomic.Int64
	prevParse, prevRead := onTemplateParseHook, onAssetReadHook
	onTemplateParseHook = func(name string) {
		if name == "work.tmpl.md" {
			parses.Add(1)
		}
	}
	onAssetReadHook = func(r, rel string) {
		if filepath.Clean(r) == filepath.Clean(root) && rel == "rules.md" {
			assetReads.Add(1)
		}
	}
	t.Cleanup(func() {
		onTemplateParseHook = prevParse
		onAssetReadHook = prevRead
	})

	h1 := d.Hash()
	if parses.Load() != 1 || assetReads.Load() != 1 {
		t.Fatalf("cold hash: parses=%d assetReads=%d, want 1 and 1", parses.Load(), assetReads.Load())
	}
	for range 5 {
		if got := d.Hash(); got != h1 {
			t.Fatalf("cached hash %s != %s", got, h1)
		}
		if got := definitionHashAssets(d, assetRoots(d, "")); got != h1 {
			t.Fatalf("cached definitionHashAssets %s != %s", got, h1)
		}
	}
	if parses.Load() != 1 || assetReads.Load() != 1 {
		t.Fatalf("warm hashes re-read disk: parses=%d assetReads=%d, want 1 and 1", parses.Load(), assetReads.Load())
	}

	// Editing the template include updates the hash immediately.
	if err := os.WriteFile(inc, []byte("Shared v2 (longer).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h2 := d.Hash()
	if h2 == h1 {
		t.Fatal("d.Hash() did not change after template include edit")
	}
	if want := hashView(Inspect(d)); h2 != want {
		t.Fatalf("hash after template edit = %s, Inspect hash = %s", h2, want)
	}

	// Editing the non-template asset updates the hash immediately.
	if err := os.WriteFile(rules, []byte("Rule v2 (longer).\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h3 := d.Hash()
	if h3 == h2 {
		t.Fatal("d.Hash() did not change after asset file edit")
	}
	if want := hashView(Inspect(d)); h3 != want {
		t.Fatalf("hash after asset edit = %s, Inspect hash = %s", h3, want)
	}
}

func TestFetchPromptOmitSharedRendersOnce(t *testing.T) {
	root := t.TempDir()
	tmpl := "{{#shared}}\nSHARED RULES BLOCK\n{{/shared}}\n\nTask body for {{topic}}.\n"
	if err := os.WriteFile(filepath.Join(root, "task.tmpl.md"), []byte(tmpl), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New("omit-shared-once").Assets(root)
	d.Param("topic")
	a := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	a.Spec(
		PromptTemplate("{assets}/task.tmpl.md", Label("topic", Bound("topic", "{topic}"))),
		Retry(Const(1), a.To(done, "done")),
	)
	toDone := a.To(done, "finish")
	a.Route(func(string, Ctx) Edge[pcStep] { return toDone }, toDone)

	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:      []*Def{d},
		Workspace: t.TempDir(),
	}).(*Engine)
	run, err := e.Run(d, map[string]string{"topic": "alpha"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e.HandOut(run, 1)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOut: %+v %v", ins, err)
	}

	// Warm cache: fetchPrompt(omitShared=true) and fetchPrompt(omitShared=false)
	// should both perform 0 template reparses, and omitShared=true should omit
	// the #shared block while preserving the full prompt's hashes.
	var parses atomic.Int64
	prevParse := onTemplateParseHook
	onTemplateParseHook = func(name string) {
		if name == "task.tmpl.md" {
			parses.Add(1)
		}
	}
	t.Cleanup(func() { onTemplateParseHook = prevParse })

	var omitted PromptFetch
	if err := e.withRun(run, func(c *cycle) error {
		var err error
		omitted, err = c.fetchPrompt(ins[0].Name, ins[0].Claim, harness.Caller{}, false, true, false)
		return err
	}); err != nil {
		t.Fatalf("fetchPrompt(omitShared=true): %v", err)
	}
	if strings.Contains(omitted.Prompt, "SHARED RULES BLOCK") {
		t.Fatalf("omitShared=true prompt still contained shared block:\n%s", omitted.Prompt)
	}
	if !strings.Contains(omitted.Prompt, "Task body for `alpha`.") {
		t.Fatalf("omitShared=true prompt missing task body:\n%s", omitted.Prompt)
	}
	if parses.Load() != 0 {
		t.Fatalf("warm fetchPrompt(omitShared=true) parsed template %d times, want 0", parses.Load())
	}

	var full PromptFetch
	if err := e.withRun(run, func(c *cycle) error {
		var err error
		full, err = c.fetchPrompt(ins[0].Name, ins[0].Claim, harness.Caller{}, false, false, false)
		return err
	}); err != nil {
		t.Fatalf("fetchPrompt(omitShared=false): %v", err)
	}
	if !strings.Contains(full.Prompt, "SHARED RULES BLOCK") {
		t.Fatalf("omitShared=false prompt missing shared block:\n%s", full.Prompt)
	}
	if omitted.PromptHash != full.PromptHash {
		t.Fatalf("PromptHash mismatch: omitShared=%s full=%s", omitted.PromptHash, full.PromptHash)
	}
	if omitted.PromptShapeHash != full.PromptShapeHash {
		t.Fatalf("PromptShapeHash mismatch: omitShared=%s full=%s", omitted.PromptShapeHash, full.PromptShapeHash)
	}
	if parses.Load() != 0 {
		t.Fatalf("warm fetchPrompt(omitShared=false) parsed template %d times, want 0", parses.Load())
	}
}

func TestMemJournalIncrementalFoldEquivalenceAndLinearCost(t *testing.T) {
	t.Cleanup(foldcheck.Pause())
	d := New("mem-incr")
	step := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	step.Spec(PromptText("step"), Retry[pcStep](Const(1), step.To(done, "stop")))
	loop := step.To(step, "again")
	finish := step.To(done, "finish")
	const rounds = 25
	step.Route(func(out string, _ Ctx) Edge[pcStep] {
		if out == "stop" {
			return finish
		}
		return loop
	}, loop, finish)

	j := MemJournal().(*memJournal)
	e := NewEngine(j, NewAdapters(), EngineOptions{
		Defs:      []*Def{d},
		Workspace: t.TempDir(),
	}).(*Engine)

	var foldedTotal atomic.Int64
	prevHook := foldHistoryHook
	foldHistoryHook = func(recs int) {
		foldedTotal.Add(int64(recs))
	}
	t.Cleanup(func() { foldHistoryHook = prevHook })

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rounds {
		ins, err := e.Next(run, "")
		if err != nil || len(ins) != 1 {
			t.Fatalf("round %d Next: %+v %v", i, ins, err)
		}
		payload := json.RawMessage(`"next"`)
		if i == rounds-1 {
			payload = json.RawMessage(`"stop"`)
		}
		if _, err := e.Submit(run, Submission{Token: ins[0].Token, Output: payload}); err != nil {
			t.Fatalf("round %d Submit: %v", i, err)
		}
	}

	allRecs, err := j.ReadUnlocked(run)
	if err != nil {
		t.Fatal(err)
	}
	nRecs := int64(len(allRecs))
	// With O(N^2) refolding across ~50 verbs over ~150+ records, foldedTotal would
	// be several thousand. With incremental caching it is bounded by a small constant
	// multiple of nRecs (in fact <= nRecs).
	if got := foldedTotal.Load(); got > nRecs*2 {
		t.Fatalf("folded %d historical records across %d total records (looks O(N^2))", got, nRecs)
	}

	// Verify cached state matches a fresh full fold byte-for-byte.
	st, _, cachedSeq, tail, hit, err := j.loadCachedState(run, d, d.Hash(), allRecs[0], PathRoots{}, false)
	if err != nil || !hit {
		t.Fatalf("loadCachedState: hit=%v err=%v", hit, err)
	}
	for _, r := range tail {
		if err := st.apply(r); err != nil {
			t.Fatal(err)
		}
	}
	full, err := foldRun(allRecs, d)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(st, full) {
		t.Fatalf("cached fold (cachedSeq=%d, tail=%d) differs from full fold:\ncache %s\nfull  %s",
			cachedSeq, len(tail), st.digest(), full.digest())
	}

	// Mutating the returned runState must not corrupt the cached state.
	st.ended = false
	st.insts[""].Cur = "CORRUPTED"
	st2, _, _, tail2, hit2, err := j.loadCachedState(run, d, d.Hash(), allRecs[0], PathRoots{}, false)
	if err != nil || !hit2 {
		t.Fatalf("second loadCachedState: hit=%v err=%v", hit2, err)
	}
	for _, r := range tail2 {
		if err := st2.apply(r); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(st2, full) {
		t.Fatal("caller mutation leaked into MemJournal cached state")
	}

	// Different defHash misses the cache cleanly.
	if _, _, _, _, hit, err := j.loadCachedState(run, d, "sha256:0000000000000000", allRecs[0], PathRoots{}, false); err != nil || hit {
		t.Fatalf("loadCachedState with mismatched defHash: hit=%v err=%v, want false nil", hit, err)
	}

	// Concurrent reads while appending new records stay race-free and consistent.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _, _, _, _, _ = j.loadCachedState(run, d, d.Hash(), allRecs[0], PathRoots{}, false)
				}
			}
		}()
	}
	unlock, err := j.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := j.Append(JournalRecord{Kind: JournalNote, Run: run, At: time.Now(), Data: json.RawMessage(`{"text":"note"}`)}); err != nil {
			unlock()
			t.Fatal(err)
		}
	}
	unlock()
	close(stop)
	wg.Wait()

	// Truncating records invalidates the cached state cleanly.
	j.mu.Lock()
	j.runs[run].recs = j.runs[run].recs[:1]
	j.mu.Unlock()
	if _, _, _, _, hit, err := j.loadCachedState(run, d, d.Hash(), allRecs[0], PathRoots{}, false); err != nil || hit {
		t.Fatalf("loadCachedState after truncate: hit=%v err=%v, want false nil", hit, err)
	}
}

func BenchmarkDefHashTemplateCached(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "work.tmpl.md"), []byte("Work\n\n{{> shared}}\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared.tmpl.md"), []byte("Shared body.\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	d := New("bench-hash").Assets(root)
	a := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	a.Spec(PromptTemplate("{assets}/work.tmpl.md"), Retry(Const(1), a.To(done, "done")))
	d.freeze()
	_ = d.Hash()

	b.ResetTimer()
	for b.Loop() {
		_ = d.Hash()
	}
}

func BenchmarkCheckedTemplateCached(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "work.tmpl.md"), []byte("Work\n\n{{> shared}}\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared.tmpl.md"), []byte("Shared body.\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	d := New("bench-checked").Assets(root)
	a := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	a.Spec(PromptTemplate("{assets}/work.tmpl.md"), Retry(Const(1), a.To(done, "done")))
	d.freeze()
	c := &cycle{e: &Engine{}, st: &runState{def: d, hash: d.Hash(), started: &RunStartedData{}}}
	in := &instance{def: d}
	if _, err := c.checkedTemplate(in, a.n); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for b.Loop() {
		if _, err := c.checkedTemplate(in, a.n); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemJournalIncrementalFold(b *testing.B) {
	b.Cleanup(foldcheck.Pause())
	d := New("bench-mem-fold")
	step := NewAgent[pcStep, string](d)
	done := NewTerminal[pcDone](d, Success)
	step.Spec(PromptText("step"), Retry[pcStep](Const(1), step.To(done, "stop")))
	loop := step.To(step, "again")
	finish := step.To(done, "finish")
	step.Route(func(out string, _ Ctx) Edge[pcStep] {
		if out == "stop" {
			return finish
		}
		return loop
	}, loop, finish)

	b.ResetTimer()
	for b.Loop() {
		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			Workspace: b.TempDir(),
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			b.Fatal(err)
		}
		for i := range 20 {
			ins, err := e.Next(run, "")
			if err != nil || len(ins) != 1 {
				b.Fatalf("Next: %v", err)
			}
			payload := json.RawMessage(`"next"`)
			if i == 19 {
				payload = json.RawMessage(`"stop"`)
			}
			if _, err := e.Submit(run, Submission{Token: ins[0].Token, Output: payload}); err != nil {
				b.Fatalf("Submit: %v", err)
			}
		}
	}
}

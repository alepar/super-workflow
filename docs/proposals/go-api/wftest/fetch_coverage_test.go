package wftest_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type (
	fcReview struct{}
	fcTally  struct{}
	fcFull   struct{}
	fcShort  struct{}
	fcOut    struct{ OK bool }
)

// coverageDef is a review agent whose prompt takes several pages. Its route reads the attempt it decides; a
// compute after it reads the settled record into *seen.
func coverageDef(name string, seen *[]coverageRead) (*wf.Def, *wf.Agent[fcReview, fcOut]) {
	d := wf.New(name)
	review := wf.NewAgent[fcReview, fcOut](d).ReadsFetchCoverage()
	full := wf.NewTerminal[fcFull](d, wf.Success)
	short := wf.NewTerminal[fcShort](d, wf.Success)
	tally := wf.NewCompute[fcTally](d, func(c wf.Ctx) (bool, error) {
		f, ok := wf.FetchCoverageOf(c, review)
		*seen = append(*seen, coverageRead{f, ok})
		return ok && f.Prompt.Complete(), nil
	})
	toTally := review.To(tally, "tally")
	review.Spec(wf.PromptText("Review {{spec}} with {{notes}}.",
		wf.Bound("spec", strings.Repeat("spec constraint. ", 300)),
		wf.Bound("notes", strings.Repeat("background note. ", 300)),
	), wf.Retry(wf.Const(3), toTally).OnClass(wf.Blocked, review.To(short, "blocked")))
	review.Route(func(_ fcOut, c wf.Ctx) wf.Edge[fcReview] {
		f, ok := wf.FetchCoverageOf(c, review)
		routed = append(routed, coverageRead{f, ok})
		return toTally
	}, toTally)
	toFull, toShort := tally.To(full, "full"), tally.To(short, "short")
	tally.Route(func(ok bool, _ wf.Ctx) wf.Edge[fcTally] {
		if ok {
			return toFull
		}
		return toShort
	}, toFull, toShort)
	return d, review
}

// routed is what review's own route read, the attempt it decided.
var routed []coverageRead

type coverageRead struct {
	f  wf.FetchCoverage
	ok bool
}

func lastRead(t *testing.T, seen []coverageRead) coverageRead {
	t.Helper()
	if len(seen) == 0 {
		t.Fatal("the compute never read coverage")
	}
	return seen[len(seen)-1]
}

// By default the paged subagent fetches the feed to its end, as a child
// repeating its prompt command does.
func TestFetchCoverageFeedServedToItsEnd(t *testing.T) {
	var seen []coverageRead
	routed = nil
	d, _ := coverageDef("coverage-default", &seen)
	tr := wftest.New(d, wftest.Cap(1), wftest.PagedPrompts(), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	if tr.Terminal() != "fcFull" {
		t.Fatalf("terminal %q, want fcFull", tr.Terminal())
	}
	got := lastRead(t, seen)
	if !got.ok {
		t.Fatal("a paged run's coverage reads as unknown")
	}
	if !got.f.Prompt.Complete() || got.f.Prompt.Pages < 3 {
		t.Errorf("prompt %+v, want a feed of several pages served to its end", got.f.Prompt)
	}
	if !strings.HasPrefix(got.f.Unit, "fcReview") {
		t.Errorf("unit %q, want the review unit", got.f.Unit)
	}
	if len(routed) == 0 || !routed[len(routed)-1].ok || routed[len(routed)-1].f.Unit != got.f.Unit || !routed[len(routed)-1].f.Prompt.Complete() {
		t.Errorf("route read %+v, want the attempt it decided", routed)
	}
}

// A page read twice counts once, and a done with the feed unfinished is
// accepted: the definition's route sends the short coverage where it likes.
func TestFetchCoverageRefetchCountsOnce(t *testing.T) {
	var seen []coverageRead
	d, _ := coverageDef("coverage-refetch", &seen)
	tr := wftest.New(d, wftest.Cap(1), wftest.PagedPrompts(), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}).Fetching(2, 2, 1),
	)
	if tr.Terminal() != "fcShort" {
		t.Fatalf("terminal %q, want fcShort", tr.Terminal())
	}
	if got := lastRead(t, seen); got.f.Prompt.Fetched != 2 || got.f.Prompt.Complete() {
		t.Errorf("prompt %+v, want two pages counted once each and the feed short", got.f.Prompt)
	}
}

// A retried attempt starts its own count: the record is the accepted
// attempt's, not the failed one's.
func TestFetchCoverageRetriedAttempt(t *testing.T) {
	var seen []coverageRead
	d, review := coverageDef("coverage-retry", &seen)
	tr := wftest.New(d, wftest.Cap(1), wftest.PagedPrompts(), wftest.WithTB(t)).Run(
		wftest.Fail(review, wf.FailTransient, "flaked"),
		wftest.SubmitAt("fcReview", fcOut{OK: true}).Fetching(),
	)
	if tr.Terminal() != "fcShort" {
		t.Fatalf("terminal %q, want fcShort", tr.Terminal())
	}
	got := lastRead(t, seen)
	if got.f.Prompt.Fetched != 1 {
		t.Errorf("prompt %+v, want only the retried attempt's first page", got.f.Prompt)
	}
	if !strings.HasSuffix(got.f.Unit, "#2") {
		t.Errorf("unit %q, want the second attempt's", got.f.Unit)
	}
}

// A run without paged delivery reads as unknown, never as zero.
func TestFetchCoverageUnpagedIsUnknown(t *testing.T) {
	var seen []coverageRead
	d, _ := coverageDef("coverage-unpaged", &seen)
	tr := wftest.New(d, wftest.Cap(1), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	if tr.Terminal() != "fcShort" {
		t.Fatalf("terminal %q, want fcShort", tr.Terminal())
	}
	if got := lastRead(t, seen); got.ok || got.f.Prompt.Pages != 0 {
		t.Errorf("unpaged read = %+v, want unknown", got)
	}
}

// A read of a state that did not declare ReadsFetchCoverage blocks the step.
func TestFetchCoverageUndeclaredReadBlocks(t *testing.T) {
	d := wf.New("coverage-undeclared")
	review := wf.NewAgent[fcReview, fcOut](d)
	end := wf.NewTerminal[fcFull](d, wf.Success)
	tally := wf.NewCompute[fcTally](d, func(c wf.Ctx) (bool, error) {
		_, ok := wf.FetchCoverageOf(c, review)
		return ok, nil
	})
	toTally := review.To(tally, "tally")
	review.Spec(wf.PromptText("Review."), wf.Retry(wf.Const(1), toTally))
	review.Then(toTally)
	tally.Then(tally.To(end, "done"))
	rec := &recordingTB{TB: t}
	tr := wftest.New(d, wftest.Cap(1), wftest.PagedPrompts(), wftest.WithTB(rec)).Run(
		wftest.Submit(review, fcOut{OK: true}),
	)
	if tr.Terminal() != "" {
		t.Fatalf("terminal %q, want the run blocked", tr.Terminal())
	}
	found := false
	for _, r := range tr.Journal() {
		found = found || strings.Contains(string(r.Data), "does not declare ReadsFetchCoverage")
	}
	if !found {
		t.Errorf("no journaled cause names the missing declaration")
	}
}

// Lint notes a definition that reads fetch coverage; it is not an error.
func TestFetchCoverageLintNote(t *testing.T) {
	var seen []coverageRead
	d, _ := coverageDef("coverage-lint", &seen)
	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint = %v, want none", ps)
	}
	var coverage []wf.Problem
	for _, p := range d.Notes() {
		if p.Rule == wf.RuleFetchCoverage {
			coverage = append(coverage, p)
		}
	}
	if len(coverage) != 1 || coverage[0].Severity != wf.SeverityNote || !strings.Contains(coverage[0].Msg, "fetched, never read") {
		t.Fatalf("fetch coverage notes = %v, want one", coverage)
	}
}

// Fetching without PagedPrompts is a script error, and so is PagedPrompts
// without Cap.
func TestFetchingNeedsPagedPrompts(t *testing.T) {
	var seen []coverageRead
	d, _ := coverageDef("coverage-misuse", &seen)
	rec := &recordingTB{TB: t}
	wftest.New(d, wftest.Cap(1), wftest.WithTB(rec)).Run(wftest.SubmitAt("fcReview", fcOut{}).Fetching())
	rec2 := &recordingTB{TB: t}
	wftest.New(d, wftest.PagedPrompts(), wftest.WithTB(rec2)).Run(wftest.SubmitAt("fcReview", fcOut{}))
	if len(rec.msgs) != 1 || !strings.Contains(rec.msgs[0], "Fetching needs PagedPrompts") {
		t.Errorf("Fetching without PagedPrompts: %q", rec.msgs)
	}
	if len(rec2.msgs) != 1 || !strings.Contains(rec2.msgs[0], "PagedPrompts needs Cap") {
		t.Errorf("PagedPrompts without Cap: %q", rec2.msgs)
	}
}

// A fuzzed, and so a checked, paged Sim fetches each feed to its end as a
// child does, through the engine code the CLI serves pages with.
func TestFuzzFollowsThePagedFeed(t *testing.T) {
	var seen []coverageRead
	d, _ := coverageDef("coverage-fuzz", &seen)
	got := wftest.Fuzz(func() *wftest.Sim { return wftest.New(d, wftest.Cap(1), wftest.PagedPrompts()) },
		wftest.FuzzConfig{MaxSteps: 20, FailPercent: -1, SchemaPercent: -1})
	if got.Status.Terminal != "fcFull" {
		t.Fatalf("fuzz ended at %q (%s), want fcFull: the feed served to its end\n%s", got.Status.Terminal, got.Status.Phase, got)
	}
	if read := lastRead(t, seen); !read.ok || !read.f.Prompt.Complete() || read.f.Prompt.Pages < 3 {
		t.Fatalf("coverage %+v, want a feed of several pages served to its end", read)
	}
}

func firstPromptPacket(t *testing.T, tr *wftest.Trace) *wf.PromptPacket {
	t.Helper()
	for _, r := range tr.Journal() {
		if r.Kind != wf.JournalPromptFetched {
			continue
		}
		var d wf.PromptFetchedData
		if err := json.Unmarshal(r.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Packet != nil {
			return d.Packet
		}
	}
	t.Fatal("no prompt packet recorded in journal")
	return nil
}

// PagedPromptsIn selects the fetcher envelope for Sim: 5 KB bound values
// spill to files at 3 KiB and stay inline at 6 KiB and larger envelopes,
// changing spill behavior and page counts.
func TestPagedPromptsInEnvelopeSizes(t *testing.T) {
	var seen3 []coverageRead
	d3, _ := coverageDef("coverage-3k", &seen3)
	tr3 := wftest.New(d3, wftest.Cap(1), wftest.PagedPrompts(), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	if tr3.Terminal() != "fcFull" {
		t.Fatalf("3 KiB terminal %q, want fcFull", tr3.Terminal())
	}
	pkt3 := firstPromptPacket(t, tr3)
	if len(pkt3.Files) != 2 {
		t.Fatalf("3 KiB spilled %d files, want 2", len(pkt3.Files))
	}

	env6 := harness.PromptEnvelope{Bytes: 6 << 10, Lines: 150, Columns: 100}
	var seen6 []coverageRead
	d6, _ := coverageDef("coverage-6k", &seen6)
	tr6 := wftest.New(d6, wftest.Cap(1), wftest.PagedPromptsIn(env6), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	if tr6.Terminal() != "fcFull" {
		t.Fatalf("6 KiB terminal %q, want fcFull", tr6.Terminal())
	}
	pkt6 := firstPromptPacket(t, tr6)
	if len(pkt6.Files) != 0 {
		t.Fatalf("6 KiB spilled %d files, want 0 (bound values stay inline)", len(pkt6.Files))
	}
	for i, page := range pkt6.Pages {
		if len(page) > env6.Bytes || strings.Count(page, "\n") > env6.Lines {
			t.Errorf("6 KiB page %d exceeds envelope: %d bytes, %d lines", i+1, len(page), strings.Count(page, "\n"))
		}
	}
	got3, got6 := lastRead(t, seen3), lastRead(t, seen6)
	if !got6.ok || !got6.f.Prompt.Complete() {
		t.Fatalf("6 KiB coverage = %+v, want complete", got6)
	}

	// Larger envelope also fits both inline values into a single page.
	env16 := harness.PromptEnvelope{Bytes: 16 << 10, Lines: 300, Columns: 100}
	var seen16 []coverageRead
	d16, _ := coverageDef("coverage-16k", &seen16)
	tr16 := wftest.New(d16, wftest.Cap(1), wftest.PagedPromptsIn(env16), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	if tr16.Terminal() != "fcFull" {
		t.Fatalf("16 KiB terminal %q, want fcFull", tr16.Terminal())
	}
	pkt16 := firstPromptPacket(t, tr16)
	if len(pkt16.Files) != 0 {
		t.Fatalf("16 KiB spilled %d files, want 0", len(pkt16.Files))
	}
	got16 := lastRead(t, seen16)
	if !got16.ok || !got16.f.Prompt.Complete() || got16.f.Prompt.Pages >= got3.f.Prompt.Pages {
		t.Fatalf("16 KiB coverage = %+v, want complete with fewer pages than 3 KiB (%d)", got16, got3.f.Prompt.Pages)
	}

	// With three 5 KB bound values, 3 KiB spills all three while 6 KiB keeps
	// them inline across a different page count.
	triDef := func(name string) *wf.Def {
		d := wf.New(name)
		r := wf.NewAgent[fcReview, fcOut](d)
		done := wf.NewTerminal[fcFull](d, wf.Success)
		toDone := r.To(done, "done")
		r.Spec(wf.PromptText("Review {{a}}, {{b}}, and {{c}}.",
			wf.Bound("a", strings.Repeat("alpha constraint. ", 290)),
			wf.Bound("b", strings.Repeat("bravo constraint. ", 290)),
			wf.Bound("c", strings.Repeat("delta constraint. ", 290)),
		), wf.Retry(wf.Const(1), toDone))
		r.Then(toDone)
		return d
	}
	trTri3 := wftest.New(triDef("tri-3k"), wftest.Cap(1), wftest.PagedPrompts(), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	trTri6 := wftest.New(triDef("tri-6k"), wftest.Cap(1), wftest.PagedPromptsIn(env6), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}),
	)
	pktTri3, pktTri6 := firstPromptPacket(t, trTri3), firstPromptPacket(t, trTri6)
	if len(pktTri3.Files) != 3 || len(pktTri6.Files) != 0 {
		t.Fatalf("tri spilled files: 3 KiB=%d (want 3), 6 KiB=%d (want 0)", len(pktTri3.Files), len(pktTri6.Files))
	}
	if len(pktTri3.Pages) == len(pktTri6.Pages) {
		t.Fatalf("3 KiB and 6 KiB produced identical page counts (%d), want different page counts", len(pktTri3.Pages))
	}

	// Explicit Fetching(2) with PagedPromptsIn passes the configured envelope.
	trFetch := wftest.New(triDef("tri-fetch-6k"), wftest.Cap(1), wftest.PagedPromptsIn(env6), wftest.WithTB(t)).Run(
		wftest.SubmitAt("fcReview", fcOut{OK: true}).Fetching(2),
	)
	if pktFetch := firstPromptPacket(t, trFetch); len(pktFetch.Files) != 0 {
		t.Fatalf("Fetching with 6 KiB spilled %d files, want 0", len(pktFetch.Files))
	}

	// Fuzz with PagedPromptsIn passes the configured envelope instead of 3 KiB.
	var seenFuzz []coverageRead
	dFuzz, _ := coverageDef("coverage-fuzz-16k", &seenFuzz)
	fuzzGot := wftest.Fuzz(func() *wftest.Sim { return wftest.New(dFuzz, wftest.Cap(1), wftest.PagedPromptsIn(env16)) },
		wftest.FuzzConfig{MaxSteps: 20, FailPercent: -1, SchemaPercent: -1})
	if fuzzGot.Status.Terminal != "fcFull" {
		t.Fatalf("fuzz ended at %q (%s), want fcFull\n%s", fuzzGot.Status.Terminal, fuzzGot.Status.Phase, fuzzGot)
	}
	if read := lastRead(t, seenFuzz); !read.ok || !read.f.Prompt.Complete() || read.f.Prompt.Pages >= got3.f.Prompt.Pages {
		t.Fatalf("fuzz 16 KiB coverage = %+v, want complete with fewer pages than 3 KiB (%d)", read, got3.f.Prompt.Pages)
	}
}

package wftest

import (
	"fmt"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// PagedPrompts starts the Sim's run with paged prompt delivery, as
// --paged-prompts or a Registration with PagedPrompts does. It needs Cap: the
// paged coordinator fetches each unit's first prompt page when it starts the
// unit. Before a Submit or Fail its subagent fetches the rest of the feed the
// way a child does, repeating the fetch until the last page, unless the step
// says otherwise with Fetching.
func PagedPrompts() Option { return Option{func(s *Sim) { s.paged = true }} }

// PagedPromptsIn starts the Sim's run with paged prompt delivery using env as
// the fetcher's prompt envelope, as a child with that harness envelope sees.
// A zero env uses the engine's 3 KiB default envelope. Like PagedPrompts, it
// needs Cap.
func PagedPromptsIn(env harness.PromptEnvelope) Option {
	return Option{func(s *Sim) {
		s.paged = true
		s.envelope = env
	}}
}

// Fetching scripts exactly which pages the subagent reads again before this
// Submit or Fail, in a Sim with PagedPrompts, in place of the rest of the
// feed. The first page is always fetched: the coordinator fetches it when it
// starts the unit. No pages leaves it at that; a page listed twice is served
// twice, which coverage counts once.
func (s Step) Fetching(pages ...int) Step {
	s.fetches = append([]int{}, pages...)
	s.fetchSet = true
	return s
}

// feedToEnd fetches the rest of a unit's feed as its child does: the same
// request until the page that ends it.
func feedToEnd(e *wf.Engine, run wf.RunID, name string, env harness.PromptEnvelope) error {
	for {
		p, err := e.PromptPage(run, name, "", harness.Caller{}, wf.PromptPageRequest{Envelope: env})
		if err != nil || p.Page >= p.Pages {
			return err
		}
	}
}

// fetchPages plays the subagent's page fetches before st's Done or Failed.
func (c *coordinator) fetchPages(i int, st Step, name string) bool {
	if !c.r.s.paged {
		return true
	}
	e := c.r.e.(*wf.Engine)
	fetch := func(page int) (wf.PromptPage, bool) {
		var p wf.PromptPage
		ok := c.call(fmt.Sprintf("script step %d (%s): fetch %s page %d", i+1, st.desc, name, page), func() (err error) {
			p, err = e.PromptPage(c.r.id, name, "", harness.Caller{}, wf.PromptPageRequest{Envelope: c.r.s.envelope, Page: page})
			return err
		})
		return p, ok
	}
	if st.fetchSet {
		for _, page := range st.fetches {
			if _, ok := fetch(page); !ok {
				return false
			}
		}
		return true
	}
	return c.call(fmt.Sprintf("script step %d (%s): fetch the feed of %s", i+1, st.desc, name), func() error {
		return feedToEnd(e, c.r.id, name, c.r.s.envelope)
	})
}

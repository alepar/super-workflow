package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

// PromptPageRequest asks for one page of a unit's prompt feed. Page 0 is the
// next page: the engine holds the cursor, and after the last page it serves
// the last page again. A Page of 1 or more moves the cursor there, to read a
// page again.
type PromptPageRequest struct {
	Envelope harness.PromptEnvelope
	Page     int
}

// PromptPage is one served page: Page of Pages.
type PromptPage struct {
	Delivered   string
	Page, Pages int
}

// promptFeed marks a packet in the flat feed shape. A packet without it was
// recorded by an engine that paged with a manifest and reference pages.
const promptFeed = 1

// PromptPacket is a unit's whole prompt cut into pages, immutable once the
// first fetch binds it to a unit and child. Original inputs are retained
// separately from their readable presentation.
type PromptPacket struct {
	Feed                        int `json:",omitempty"`
	Run                         RunID
	Unit                        string
	Attempt                     int
	Child                       string
	PromptHash, PromptShapeHash string
	Digest                      string
	// Pages are the pages as delivered, each with its framing.
	Pages     []string
	Originals map[string]string
	// Files are the values the pages name by path instead of carrying, in
	// the order they were written.
	Files []PromptDataFile `json:",omitempty"`
	// CommandPrefix recognizes the executable as printed when the packet was built.
	CommandPrefix string `json:",omitempty"`
}

// PromptDataFile is one value a prompt names by path: a data block or a fenced
// block that fits no page. Path is minted from the unit, its attempt and a
// sequence number.
type PromptDataFile struct {
	Path   RunPath
	Bytes  int
	Digest string
}

// feedOf is u's flat feed, or nil: a packet in the earlier paged shape is
// not served again, and the next fetch builds the feed.
func feedOf(u *unit) *PromptPacket {
	if u == nil || u.Packet == nil || u.Packet.Feed != promptFeed {
		return nil
	}
	return u.Packet
}

func (e *Engine) pagedPrompts(run RunID) (bool, error) {
	// The choice is made at the run's start and never changes: its first
	// record says it, with no fold.
	if s, ok := e.j.(stateStore); ok && s.isSQLiteRun(run) {
		first, err := s.firstEvent(run, false)
		if err != nil {
			return false, err
		}
		var started RunStartedData
		if err := json.Unmarshal(first.Data, &started); err != nil {
			return false, fmt.Errorf("%w: run_started: %v", ErrCorruptJournal, err)
		}
		return started.PagedPrompts, nil
	}
	var started RunStartedData
	var decodeErr error
	err := e.withRecords(run, func(recs []JournalRecord) { decodeErr = json.Unmarshal(recs[0].Data, &started) })
	if err == nil && decodeErr != nil {
		err = fmt.Errorf("%w: run_started: %v", ErrCorruptJournal, decodeErr)
	}
	return started.PagedPrompts, err
}

// PromptPage serves one page of the unit's prompt feed (PromptPageRequest).
func (e *Engine) PromptPage(run RunID, name, claim string, who harness.Caller, req PromptPageRequest) (PromptPage, error) {
	return e.deliverPage(run, name, claim, who, req, nil)
}

// deliverPage writes through deliver before recording the page. A failed
// output or flush leaves the cursor where it was, so the same command gets
// the same page; a crash after output serves that page once more.
func (e *Engine) deliverPage(run RunID, name, claim string, who harness.Caller, req PromptPageRequest, deliver func(string) error) (PromptPage, error) {
	if err := e.ChildVerbCheck(run, "prompt", name, claim, who); err != nil {
		return PromptPage{}, e.childClaimError(run, "prompt", err)
	}
	var result PromptPage
	err := e.withRun(run, func(c *cycle) error {
		var err error
		result, err = c.fetchPage(name, claim, who, req, deliver)
		return err
	})
	return result, e.childClaimError(run, "prompt", err)
}

// fetchPage is deliverPage inside this cycle: the prompt verb calls it for
// a child, the spawn verb for the child it is about to start (single-shot
// delivery, one page in an envelope nothing overflows).
func (c *cycle) fetchPage(name, claim string, who harness.Caller, req PromptPageRequest, deliver func(string) error) (PromptPage, error) {
	var result PromptPage
	err := func() error {
		if !c.st.started.PagedPrompts {
			return fmt.Errorf("%w: paged prompt delivery is not enabled for this run", ErrRejected)
		}
		in, u, resolved, err := c.fetchable(name, claim, who)
		if err != nil {
			return err
		}
		name = resolved
		packet := feedOf(u)
		fresh := packet == nil
		if fresh {
			packet, err = c.buildPromptPacket(in, u, claim, who, req.Envelope)
			if err != nil {
				return c.refuseUnbuilt(in, u, name, who, err)
			}
		}
		page := req.Page
		switch {
		case page < 0 || page > len(packet.Pages):
			return fmt.Errorf("%w: page must be between 1 and %d", ErrRejected, len(packet.Pages))
		case page == 0 && fresh:
			page = 1
		case page == 0:
			page = min(u.Cursor+1, len(packet.Pages))
		}
		if req.Envelope.Bytes > 0 && !pageFits(packet.Pages[page-1], req.Envelope) {
			return fmt.Errorf("%w: immutable page exceeds the current harness envelope; report this delivery failure", ErrRejected)
		}
		result = PromptPage{Delivered: packet.Pages[page-1], Page: page, Pages: len(packet.Pages)}
		if deliver != nil {
			if err = deliver(result.Delivered); err != nil {
				return err
			}
		}
		// The page the cursor is on, served again, moves nothing. A fetch
		// that carries the unit's first claim token is still recorded: the
		// record is what binds the token to the unit.
		binds := u.Bound == "" && claim != ""
		if !fresh && page == u.Cursor && !binds {
			return nil
		}
		startedFirst := u.State.claimed()
		if u.State == UnitHanded {
			d := AttemptStartedData{Name: name, Harness: who.Harness, Session: who.Session, Agent: who.Agent, Root: who.Root, Env: who.FromEnv}
			if lease := c.mapLeaseOf(in); lease > 0 {
				d.Expires = c.now().Add(lease)
			}
			if err = c.emit(in, JournalAttemptStarted, 0, d); err != nil {
				return err
			}
		}
		if startedFirst && u.Bound == "" && claim != "" && u.Claim != nil && who.FromEnv {
			// Claimed by a started before its child's first fetch: the child's
			// own environment fills what the started left empty.
			add := MetadataAttachedData{Name: name, State: u.State.String(), Resolved: true, Env: true}
			if u.Claim.Agent == "" {
				add.Agent = who.Agent
			}
			if u.Claim.Root == "" {
				add.Root = who.Root
			}
			if u.Claim.Harness == "" {
				add.Harness = who.Harness
			}
			if u.Claim.Session == "" {
				add.Session = who.Session
			}
			if err := c.emit(in, JournalMetadataAttached, 0, add); err != nil {
				return err
			}
		}
		d := PromptFetchedData{Name: name, Caller: callerClaim(who), PacketDigest: packet.Digest, Page: page, PromptHash: packet.PromptHash, PromptShapeHash: packet.PromptShapeHash}
		if fresh {
			d.Packet = packet
		}
		if binds {
			d.Claim = claim
		}
		return c.emit(in, JournalPromptFetched, 0, d)
	}()
	return result, err
}

// feedFrame is the framing every page of a feed ends with: the command that
// gets the next page and the command that fails the unit. Its size does not
// depend on the prompt.
type feedFrame struct{ prompt, failed string }

// footer is the framing of page of pages. The child repeats one command and
// the engine holds the cursor, so the numbers are information only. The
// re-read form is the one addition to a printed command the engine asks for.
func (f feedFrame) footer(page, pages int) string {
	const reread = "If a page was lost or cut off, get page N again with: <the repeat command above> --page N."
	if page < pages {
		return fmt.Sprintf("\n[Page %d of %d] Your task text continues. Run this same command again for the next page, and repeat it until a page says the text is complete:\n%s\n%s If you cannot go on, run:\n%s\n",
			page, pages, f.prompt, reread, f.failed)
	}
	return fmt.Sprintf("\n[Page %d of %d] Your task text is complete. Do the work and finish as it says. The repeat command that got this page:\n%s\n%s If you cannot do the work, run:\n%s\n",
		page, pages, f.prompt, reread, f.failed)
}

// room is what a page body may hold in env beside the framing. A frame that
// leaves less than one full line of text is a PromptOverflowError.
func (f feedFrame) room(env harness.PromptEnvelope) (harness.PromptEnvelope, error) {
	if env.Bytes <= 0 || env.Lines <= 0 || env.Columns < 8 {
		return env, fmt.Errorf("invalid prompt envelope")
	}
	const most = 999999 // the widest page numbers a footer is sized for
	size, lines := 0, 0
	for _, footer := range []string{f.footer(most, most+1), f.footer(most, most)} {
		size, lines = max(size, len(footer)), max(lines, strings.Count(footer, "\n"))
	}
	room := harness.PromptEnvelope{Bytes: env.Bytes - size, Lines: env.Lines - lines, Columns: env.Columns}
	// One full line of any text: a rune of two columns takes up to four bytes.
	if short := (harness.PromptEnvelope{Bytes: max(0, 2*env.Columns-room.Bytes), Lines: max(0, 1-room.Lines)}); short != (harness.PromptEnvelope{}) {
		return room, &PromptOverflowError{Page: 1, Framing: size, Envelope: env, Overflow: short}
	}
	return room, nil
}

// feedStartCheck is the PromptOverflowError a paged run's units would meet
// in the default envelope whatever their prompts hold: its page framing, or
// one of the finishing commands every prompt carries whole, cannot fit a
// page. The run's start journals it as a warning and goes on: a child's own
// envelope may be larger, and the refusal at a unit's first fetch is the
// guard.
func (e *Engine) feedStartCheck(run RunID, workspace string) error {
	const claim = "0000000000000000" // as long as a minted claim token
	line := func(verb string, args ...string) string {
		return e.workspaceCommand(workspace, e.opts.VerbLine(run, verb, append([]string{"--claim", claim}, args...)...))
	}
	env := harness.PromptEnvelopeFor("", nil)
	room, err := feedFrame{prompt: line("prompt"), failed: line("failed", "--reason", "<text>")}.room(env)
	if err != nil {
		return err
	}
	longest := max(len(line("validate", "--output", "<file>")), len(line("failed", "--class", "blocked", "--reason", "<cause>")))
	if over := len("  \n") + longest - room.Bytes; over > 0 {
		return &PromptOverflowError{Page: 1, Framing: env.Bytes - room.Bytes, Block: longest, BlockLine: "a finishing command", Envelope: env, Overflow: harness.PromptEnvelope{Bytes: over}}
	}
	return nil
}

func (c *cycle) buildPromptPacket(in *instance, u *unit, claim string, who harness.Caller, envelope harness.PromptEnvelope) (_ *PromptPacket, err error) {
	env := envelope
	if env.Bytes == 0 {
		env = harness.PromptEnvelopeFor(who.Harness, nil)
	}
	framing := 0
	defer func() {
		if overflow := (*PromptOverflowError)(nil); errors.As(err, &overflow) {
			overflow.Unit, overflow.Envelope = u.Name, env
			if overflow.Framing == 0 {
				overflow.Framing = framing
			}
		}
	}()
	n := in.node()
	p, ok := n.kind.(prompter)
	if !ok {
		return nil, fmt.Errorf("state has no prompt")
	}
	output, err := c.outputPath(u.Name)
	if err != nil {
		return nil, err
	}
	args := []string{u.Name}
	if claim != "" {
		args = []string{"--claim", claim}
	}
	frame := feedFrame{prompt: c.verbLine("prompt", args...), failed: c.verbLine("failed", append(append([]string{}, args...), "--reason", "<text>")...)}
	room, err := frame.room(env)
	if err != nil {
		return nil, err
	}
	framing = env.Bytes - room.Bytes
	fileSubmit := output != "" && c.useFileSubmission(in, u, claim)
	canonicalArgs := append([]string{}, args...)
	if output == "" {
		canonicalArgs = append(canonicalArgs, "--output", "<file>")
	} else {
		canonicalArgs = append(canonicalArgs, "--stdin")
	}
	canonicalSubmit := c.verbLine("done", canonicalArgs...)
	deliveredSubmit := canonicalSubmit
	if fileSubmit {
		deliveredSubmit = c.verbLine("done", args...)
	}
	submit := promptSubmit{
		canonical: canonicalSubmit,
		delivered: deliveredSubmit,
		file:      fileSubmit,
	}

	commandPrefix := c.e.pagedCommandPrefix()
	packet := &PromptPacket{
		Feed: promptFeed, Run: c.run, Unit: u.Name, Attempt: in.Attempt, Child: who.Agent, CommandPrefix: commandPrefix,
	}
	if packet.Child == "" && u.Claim != nil {
		packet.Child = u.Claim.Agent
	}
	split := feedSplit{commandPrefix: commandPrefix, wholeLines: map[string]bool{}, spill: c.promptSpill(u, in.Attempt, packet)}
	if agent, isAgent := n.kind.(*agentKind); !isAgent || agent.prompt.template == nil {
		// A bound value that fits one page is carried in the prompt; a larger
		// one is a file, and the prompt carries the line that names it.
		c.promptPresentation = func(_, value string) (string, error) {
			rendered := readableInput(value)
			if split.spill == nil {
				return rendered, nil
			}
			if pages, err := splitFeed([]string{rendered}, room, feedSplit{commandPrefix: commandPrefix}); err == nil && len(pages) == 1 {
				return rendered, nil
			}
			line, err := split.spill(feedBlock{Payload: value})
			split.wholeLines[line] = true
			return line, err
		}
		defer func() { c.promptPresentation = nil }()
	} else {
		fences, err := templateContractFences(n)
		if err != nil {
			return nil, err
		}
		split.contractFences = fences
	}
	fullText, deliveredText, inputs, err := p.renderPrompt(c, in, n, submit, fetchTemplateTarget(in, u, claim), c.fetchModelClass(in, u, claim), forkNone)
	if err != nil {
		return nil, err
	}
	packet.Originals = inputs
	// What the engine writes after the rendered prompt is read apart from
	// it, so nothing a value holds can take it into a block.
	canonicalRules, canonicalFinish := c.childRules(u.Name, output, claim, true), c.finishLine(u.Name, output, claim, true)+"\n"
	// The hashes cover the document, not how it was cut into pages.
	whole := fullText + "\n\n" + canonicalRules + "\n\n" + canonicalFinish
	semantic, _ := json.Marshal(struct {
		Text   string
		Inputs map[string]string
	}{whole, inputs})
	packet.PromptHash = "sha256:" + hashBytes(semantic)
	inputBytes, _ := json.Marshal(inputs)
	packet.PromptShapeHash = "sha256:" + hashBytes([]byte(c.promptShapeHash(in, whole)+c.promptShapeHash(in, string(inputBytes))))
	rules, finish := canonicalRules, canonicalFinish
	if fileSubmit {
		rules, finish = c.childRules(u.Name, output, claim, false), c.finishLine(u.Name, output, claim, false)+"\n"
	}
	bodies, err := splitFeed([]string{deliveredText, rules}, room, split)
	if err != nil {
		return nil, err
	}
	// The finishing commands close the last page, as written: its own page
	// when the last body has no room for them.
	if last := bodies[len(bodies)-1] + "\n" + finish; pageFits(last, room) {
		bodies[len(bodies)-1] = last
	} else if pageFits(finish, room) {
		bodies = append(bodies, finish)
	} else {
		return nil, &PromptOverflowError{Page: len(bodies) + 1, Block: len(finish), BlockLine: pieceStart(finish)}
	}
	for i, body := range bodies {
		page := body + frame.footer(i+1, len(bodies))
		if !pageFits(page, env) {
			return nil, &PromptOverflowError{Page: i + 1, Overflow: pageExcess(page, env)}
		}
		packet.Pages = append(packet.Pages, page)
	}
	raw, err := json.Marshal(packet)
	if err != nil {
		return nil, err
	}
	packet.Digest = "sha256:" + hashBytes(raw)
	return packet, nil
}

// promptFilesDir holds, under the run's directory, the values prompts name
// by path. It is in the state directory, never in a workspace: a file left
// in a task's worktree would keep the worktree from being removed.
const promptFilesDir = "prompt-files"

// promptSpill writes a data value that fits no page to a file of the run and
// returns the line the page carries in its place; nil when the engine has
// no run directory. The file's name is minted: the unit, the attempt and
// the block's number in the packet. The packet records it, and the packet is
// built once per attempt, so a later fetch, a re-read and a resumed run all
// serve the same path and bytes. A build that is repeated because its first
// page was never recorded writes the same names again.
func (c *cycle) promptSpill(u *unit, attempt int, packet *PromptPacket) func(feedBlock) (string, error) {
	runDir := c.resultDir()
	if runDir == "" {
		return nil
	}
	return func(b feedBlock) (string, error) {
		ext := ".txt"
		if b.Info == "json" {
			ext = ".json"
		}
		rel, err := runPathUnder(promptFilesDir, slugName(u.Name), "attempt-"+itoa(attempt), fmt.Sprintf("%03d%s", len(packet.Files)+1, ext))
		if err != nil {
			return "", err
		}
		root, err := filepath.Abs(runDir)
		if err != nil {
			return "", err
		}
		file, err := confinedRunPath(root, rel)
		if err != nil {
			return "", err
		}
		path, err := form.Parse[form.AbsPath](filepath.ToSlash(file))
		if err != nil {
			return "", err
		}
		if fi, err := os.Stat(file); err != nil || fi.Size() != int64(len(b.Payload)) {
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(file+".tmp", []byte(b.Payload), 0o644); err != nil {
				return "", err
			}
			if err := os.Rename(file+".tmp", file); err != nil {
				return "", err
			}
		}
		packet.Files = append(packet.Files, PromptDataFile{Path: rel, Bytes: len(b.Payload), Digest: "sha256:" + hashBytes([]byte(b.Payload))})
		if b.Instruction {
			return prompttmpl.FormatContractFile(path), nil
		}
		return prompttmpl.FormatDataFile(path), nil
	}
}

// PromptOverflowError is a paged prompt the engine cannot deliver within its
// fetcher's envelope: the framing every page carries leaves no room for a
// line of text, or a piece that must stay whole fits no page (a command
// line, a code span, a fenced block the author wrote, a data block when the
// engine has no run directory). Nothing a re-offer changes makes it fit.
type PromptOverflowError struct {
	Unit string // "" for the warning a run's start journals
	Page int
	// Framing is the bytes of framing every page carries.
	Framing int
	// Block is the bytes of the piece that fits no page, and BlockLine the
	// start of its first line; zero when the framing alone overflows.
	Block     int
	BlockLine string
	Envelope  harness.PromptEnvelope
	// Overflow is by how much the smallest page exceeds Envelope in each of
	// its bounds; zero where it fits or is not known.
	Overflow harness.PromptEnvelope
}

func (e *PromptOverflowError) Error() string {
	what := fmt.Sprintf("every page carries %d bytes of framing", e.Framing)
	if e.Block > 0 {
		what += fmt.Sprintf(", and page %d has a piece of %d bytes that must stay whole (a command line, a code span or a fenced block), starting %q", e.Page, e.Block, e.BlockLine)
	}
	who := "the run"
	if e.Unit != "" {
		who = "unit " + e.Unit
	}
	return fmt.Sprintf("prompt envelope cannot fit a page: %s: %s; the envelope is %d bytes, %d lines, %d columns; the page is over by %d bytes, %d lines",
		who, what, e.Envelope.Bytes, e.Envelope.Lines, e.Envelope.Columns, e.Overflow.Bytes, e.Overflow.Lines)
}

// pageExcess is by how much page exceeds env's bytes and lines. Columns
// bound how prose wraps, not a page: a piece that stays whole may be wider.
func pageExcess(page string, env harness.PromptEnvelope) harness.PromptEnvelope {
	return harness.PromptEnvelope{Bytes: max(0, len(page)-env.Bytes), Lines: max(0, strings.Count(page, "\n")-env.Lines)}
}

func pageFits(page string, env harness.PromptEnvelope) bool {
	return pageExcess(page, env) == harness.PromptEnvelope{}
}

func readableInput(value string) string {
	var out bytes.Buffer
	if json.Indent(&out, []byte(value), "", "  ") == nil {
		return out.String()
	}
	return value
}

// readableLines is text's lines, a CRLF read as one line break.
func readableLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

// A command stays on one line, even if it is wider than the page's prose.
// An unchained CLI command starts with the exact shell-quoted executable.
func isCommandLine(line, commandPrefix string) bool {
	l := strings.TrimLeft(line, " ")
	return strings.HasPrefix(l, "cd ") && strings.Contains(l, " && ") ||
		strings.HasPrefix(l, "workflow ") ||
		commandPrefix != "" && strings.HasPrefix(l, commandPrefix)
}

func (e *Engine) pagedCommandPrefix() string {
	if bin := e.opts.caller.Executable; bin != "" {
		return sink.Quote(bin) + " "
	}
	return ""
}

// promptPage is the only model-facing transport for an opted-in run.
func (c *cli) promptPage(e *Engine, verb string, run RunID, name string, f *flags) int {
	e.opts.operatorChild = c.operatorChild
	f.args = []string{name}
	if err := e.prepareChild(run, verb, f); err != nil {
		return c.fromError(verb, err)
	}
	name = f.args[0]
	if f.json {
		return c.failf(exitUsage, "paged prompt delivery uses plain text; omit --json and run the same command again for each page")
	}
	if f.page < 0 {
		return c.failf(exitUsage, "page must be at least 1")
	}
	h := envHarness(c.env)
	who := harness.For(h).Caller(c.env)
	_, err := e.deliverPage(run, name, f.claim, who, PromptPageRequest{Page: f.page, Envelope: harness.PromptEnvelopeFor(h, c.env)}, func(text string) error {
		if n, err := io.WriteString(c.stdout, text); err != nil {
			return err
		} else if n != len(text) {
			return io.ErrShortWrite
		}
		if w, ok := c.stdout.(interface{ Flush() error }); ok {
			return w.Flush()
		}
		return nil
	})
	if err != nil {
		return c.fromError(verb, err)
	}
	return exitOK
}

// promptCoverage says how much of u's feed was served. It records service,
// never model-visible receipt.
func promptCoverage(u *unit) string {
	p := feedOf(u)
	if p == nil {
		return ""
	}
	return fmt.Sprintf("%d of %d prompt pages fetched", len(u.Served), len(p.Pages))
}

// PromptDeliveryStatus records service coverage, never model-visible receipt.
type PromptDeliveryStatus struct{ Unit, Digest, Coverage string }

func (c *cycle) promptDeliveryStatus() []PromptDeliveryStatus {
	units := map[string]*unit{}
	var order []string
	for _, rec := range c.queryEventsByKinds(JournalPromptFetched) {
		if rec.Kind != JournalPromptFetched {
			continue
		}
		var d PromptFetchedData
		if json.Unmarshal(rec.Data, &d) != nil || d.Page == 0 {
			continue
		}
		if d.Packet != nil && d.Packet.Feed == promptFeed {
			if units[d.Name] == nil {
				order = append(order, d.Name)
			}
			units[d.Name] = &unit{Packet: d.Packet, Served: map[int]bool{}}
		}
		if u := units[d.Name]; u != nil && u.Packet.Digest == d.PacketDigest {
			u.Served[d.Page] = true
		}
	}
	var out []PromptDeliveryStatus
	for _, name := range order {
		u := units[name]
		out = append(out, PromptDeliveryStatus{Unit: name, Digest: u.Packet.Digest, Coverage: promptCoverage(u)})
	}
	return out
}

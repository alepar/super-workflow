# Workflow recovery, contracts, and verification

Engine paths are relative to the module used to build the workflow. In a framework
checkout that is `docs/proposals/go-api`.

## Bind each reachable path

At a join or re-entry, trace the happy path, each early exit, a failed producer, and
each retry or repair route. Use named typed inputs and explicit artifacts. Add a
scripted assertion for each incoming path that can reach the consumer. On an
existing journal, test adoption at the changed boundary, then drive the fixture
through the consumer and verify the bound value or the intended stop before it.
The binding checks in `wf/adopt_bindings.go` distinguish a lost producer, a
missing field, and a failure edge that supplies no output. Drive opaque callbacks
with boundary inputs to establish the actual producer order.

Use an explicitly templated field for a binding and keep agent-produced values
literal. For example, the shell effect API in `shell/shell.go` accepts
`InTemplate(wf.Template("{workdir}"))` when the effect directory has a declared
`workdir` binding. Use `wf.PathTemplate("{records}/review-{round}.json")`
as the whole command or effect path argument to retain its recorded root.
Use `shell.Run(...).WithStdin("{body}")` for a command that reads free text or
JSON from stdin. Exercise the bound path and payload in a script or test.

Declare the root of shipped prompts and scripts with `d.Assets("assets")` and address them
through `{assets}`. Children inherit the root unless they declare their own. Use
`--assets` to supply an explicit root at run time and `wftest.WithAssets` for
simulations. Keep inputs and generated files in their run or workspace paths.
Prefer `wf.PromptTemplate("{assets}/step.tmpl.md", inputs...)` for non-trivial prompts so
`wf prompt check` and `wf prompt render` validate placeholders, `wf.BoundPath` /
`wf.BoundCommit` / `wf.BoundBranch` / `wf.ShellBound`, and contracts offline.
Template placement rules by kind:
- `UntrustedText` and `{{@json name}}` must occupy a top-level standalone line outside
  code, headings, lists and quotes (rendered as a labeled fenced data block).
- `Label` (`wf.Label`, `prompt:"label"`) belongs in ordinary prose or a list item (not
  fences, headings, inline code or links); it renders as an inline code span.
- `ShellWord` and `ShellWords` (`wf.ShellBound`, `wf.ShellWords`) belong only at bare
  argument positions inside a POSIX shell code fence.
- `AuthorText` works in prose, headings, lists or non-shell fences (never shell fences).
- `Enum` and `Commit` (`wf.BoundCommit`) work in prose, non-shell fences, or inline code
  spans (such as `` `{{mode}}` `` or `` `git show {{commit}}` ``): the renderer wraps them
  in backticks in prose and emits them bare inside inline code or non-shell fences.
- `Path`, `Branch`, `ID` and `Flag` work in prose or non-shell fences, not inside backticks
  or shell fences — write `{{path}}` bare in prose and let the renderer choose safe
  code-span delimiters.
- `Record`, `List` and `JSON` cannot be interpolated directly; select a field, loop with
  `{{#each}}`, or render with `{{@json name}}`.
- Engine slots (`{{@contract}}`, `{{@submission}}`, `{{@artifacts}}`, `{{@inputs}}`) and
  includes (`{{> file}}`) must occupy top-level standalone lines outside code.
A new run prefers a skills tree installed in the workspace over the global default when
that tree holds every declared asset; pass `--assets` to pick one.

## Compose Sub, Map, and SpawnGraph

- **Fixed lifecycle (`Sub`):** Declare `wf.Typed[I, R]`, read `I` with `wf.InputOf`, and
  `wf.Yield` an `R` at each child terminal. Supply the input at `wf.NewSub` and map
  child terminals through `sub.Exits(wf.OnExit[...](edge), ...)`. Read the typed result
  with `wf.ChildResult`. Test the exits that continue and the exits that stop.
- **Flat homogeneous fan-out (`Map`):** Choose a stable key for each item within an
  entry. A loop back to the `Map` starts a new entry; the same key in the next round
  starts a fresh child, and `wf.Joined` exposes the results after that entry joins.
  Persist a summary or declared ledger when a later round needs previous results, and
  include the round in caller-managed paths that keep multiple rounds' files.
- **Bounded dynamic sub-DAG (`SpawnGraph`):** Use `wf.NewSpawnGraph[S](d, builder)` when
  items have runtime dependency edges (`EdgeSpec{After, Node}`), heterogeneous child
  templates (`.Template(name, child)` / `.Templates(map[string]*wf.Def{...})` where each
  child calls `wf.Typed[I, R]`), or conditional incremental expansion (`.OnNodeSettled`):
  - Always set `.Bounds(wf.GraphBounds{MaxNodes, MaxDepth, MaxExpandRounds})` with
    positive `MaxNodes` and `MaxDepth` (and non-negative `MaxExpandRounds`).
  - Keep `OnNodeSettled(func(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error))`
    pure and graph-only: it receives only the graph snapshot (nodes, edges, `Meta`,
    `RemainingNodeBudget`) and the settled node. It runs before newly unblocked
    pending nodes spawn. Keep it free of I/O so recovery can rerun an uncommitted
    callback and reuse committed deltas.
  - Pending nodes whose upstream failed, dropped, or was cancelled are automatically
    marked `Dropped` (`GraphNodeDropped` with `BlockedBy`), and `OnSiblingFailure`
    (`ContinueSiblings` or `CancelSiblings`) controls active siblings.
  - Each `wf.NodeSpec` names one registered `Template` with a matching `Input`, plus
    optional per-node `Tier`, `Family`, `Model`, `Effort`, and `Writes` overrides (literal
    `Model` clears inherited/template `Tier` and tier-default effort while still honoring
    `--model-map`, and `Effort` overrides template effort and attempt-1 `StartEffort` while
    remaining eligible to escalate upward on verifier-driven retries).
  - `SpawnGraph.Join` supports `AllSettled()` and `AllOK()`. Read the joined
    `wf.GraphResult` (`Completed`, `Failed`, `Dropped`, `SourceError`, `ByID`) in a
    downstream `Compute` via `wf.GraphJoined(c, g)` and decode typed node outputs with
    `wf.DecodeNodeResult[R](node)`. See `examples/spawngraph/def.go`.
- **Per-visit concurrency (`SpawnGraph`):** Set `Parallel` on the returned `wf.GraphSpec` when
  the right limit depends on the visit (the size of the plan, a parameter). The engine
  records it for resume and replay, and the definition hash does not change. Zero or less
  keeps the limit the builder declared.
- **Join semantics (`Map` and `SpawnGraph`):** `AllSettled` waits for children to settle,
  then takes the `partial` edge on a source failure or sibling cancellation (under
  `Map`, also if any child failed). `AllOK` requires every item/node to succeed for `met`.
  A source read failure takes `partial` and sets `SourceError`. An empty input meets the
  join. Route `partial` to a collector that distinguishes source errors from child outcomes.
- **Loop and partial bounds:** Use `wf.MaxVisits(wf.Const(3), state.To(exhausted, "round cap"))`
  for a loop's entry cap (counts visits within the definition instance). Put a round cap on
  the parent loop and per-item retries in the child, routing exhaustion to a state that
  uses collected evidence or records why the run stopped. Compose counter-based caps with
  `wf.Const(3).Plus(wf.Count(counter))`. `PartialWhen` runs before `Yield`; for a `Sub`,
  read readiness with `wf.ChildOutcome`, and for `Map`/`SpawnGraph` carry readiness in the
  yielded child result.

## Typed contracts, state, and single assessment

- **Single source of truth for contracts:** Add `description:"..."` tags on every agent
  result struct field and `Enum.Describe(value, text)` on declared enums so rendered JSON
  Schema / compact contracts and prompts stay aligned. Use `form.Of[G]` for identifiers
  and structured tokens (`form.Mint`, `form.RepoPath`, `form.CommitID`, `form.BranchName`)
  and `sink` renderers instead of string concatenation, `Split`/`Cut`, regexes, or ad-hoc
  scratch JSON files.
- **Large contracts and paged prompts:** A typed template's `## Output Contract` fence
  that fits no page of a paged run is written to a run file and replaced by a line naming
  it, so a large output type no longer fails with `PromptOverflowError`. A fenced block you
  wrote yourself that fits no page is still refused; lint (`author-fence`) reports it.
- **Single immutable `RunAssessment` pipeline:** Compute readiness, status summaries,
  final report fields, and terminal outcome in one pure `Compute` step from typed facts
  (`wf.OutputOf`, `wf.Joined`, `wf.GraphJoined`, declared `Observes`). Downstream gates,
  report renderers, and terminals consume that immutable assessment value—never mutate a
  persisted assessment, patch rendered prose on disk, or re-parse reports in shell scripts.
- **Where data lives:** Use typed results for verdicts, counts, small summaries, and
  references used to route or join. Use `wf.NewArtifact` for bulky producer-owned files
  (passing `wf.Ref[T]` across `Sub`/`Map`/`SpawnGraph` boundaries) and `wf.NewRepoArtifact`
  for declared repository deliverables. Keep live mid-run state in the engine's SQLite
  `run.db` (which also materializes queryable `usage_units` and `usage_by_label` token and
  reported cost tables for `wf usage` and SQL inspection), not in external trackers (`bd`,
  GitHub, Jira); reserve external tracker adapters (`bd`) for workflow edges (reading launch
  parameters or optional end-of-run marking such as `herdr-graph`).
- **Write coordination:** Declare `Map` static writes with `Writes`, per-item writes with
  `ItemWrites`, and `SpawnGraph` per-node writes on `NodeSpec.Writes`. When steps or edge
  effects share a resource, create a lock with `d.Lock` and attach `wf.Hold` to the
  participating states (holding an edge effect's lock on its target state). See the merge
  lock in `examples/feature/def.go`.

## Clean Go builders and seams

- Default to concrete structs and generic value types; accept an interface only at a real
  decoupling seam (adapters, harnesses, storage backends, or a strategy with multiple
  implementations). Keep interfaces small and capability-complete.
- Never switch on adapter or harness names (`"bd"`, `"git"`, `"shell"`, `"claude"`,
  `"codex"`, `"pi"`, `"agy"`) in workflow or engine core logic; express differences via
  adapter capabilities or harness metadata.
- Pass explicit typed config/builder structs to reusable subgraph helpers (for example,
  carrying an optional `*wf.Budget` for `MaxVisits`), never package-global `sync.Map`s or
  large bags of closures.

## Agent recovery contract

Every agent state offers coordinator recovery (`wf.InstructionRecovery`: `restart` up to
`wf.RecoveryRestarts`, or `give-up`) by default before taking an exhausted, stalled,
lost-cap, or class-routed (`OnClass`, `Def.OnFailure`, `Def.OnFailureAs`) failure edge.

Call `.GraphRecovery()` on `wf.RetryPolicy[S]` only when the workflow graph itself owns
recovery and must take failure edges immediately without a coordinator offer. `Def.Lint()`
enforces `wf.RuleAgentRecovery` (`"agent-recovery"`) on `.GraphRecovery()` (and deprecated
`.NoRecovery()`): every reachable failure edge of that agent state (including unoverridden
`Def.OnFailure` / `Def.OnFailureAs` defaults) must target a distinct non-terminal
recovery/fallback state that can still reach a delivered terminal (`wf.Success` or
`wf.Partial`), or a child stop whose hosting parent `Sub`, `Map`, or `SpawnGraph` handles
it without dooming the run (such as a `Sub` `OnExit` into parent recovery, a `Map`
`AllSettled` or `AllOK` `partial` route into a collector, or a `SpawnGraph` `AllSettled` +
`ContinueSiblings` `met` route). Jumping directly to `wf.Success`/`wf.Partial`, targeting
the agent itself, or routing into a stop-only subgraph fails `Def.Lint()`.

## Test failure, repair, and verification

Prefer immediate inline repair over late stop-gates: put `wf.Check`/`wf.Checkf` on an
agent's submission when the evidence exists at submit time, or use `wf.Reject` /
`wf.RejectOf` / `SendBack` (with bounded returns and a fallback) for late judgments. Keep
unfixable environment/tool errors (`wf.Unavailable`) separate from completed negative
results, and give every agent a `Blocked` route for unmet preconditions (`failed --class
blocked`). Inspect `wf lint` for `late-refusal` notes.

Use `examples/resumable/def.go` for observation-backed `DoneWhen` and `Uncertain`,
`examples/unavailable/def.go` and `examples/checkrepair/def.go` for outcomes and bounded
repair, `examples/sendback/def.go` for explicit `SendBack`, and `examples/spawngraph/def.go`
for `SpawnGraph` incremental expansion and partial assessment with
`wftest.SubmitNode` and `wftest.FailNode`. See the engine's
`wftest/spawn_graph_test.go` for drop propagation. When editing an existing
definition, compare renders and `Def.Hash()`
before adopting a live journal.

| Check | What to inspect |
| --- | --- |
| Lint and graph render | Run `d.Lint()` (including `RuleAgentRecovery` / `"agent-recovery"` on `.GraphRecovery()` states and `RuleLabel` / `"label-format"` validating `[a-z0-9][a-z0-9_-]*` on `.Labels(...)` across root and child definitions), `d.LintExec()` for executable arguments, and `d.LintSound()` for stops, refusal loops, and cycle bounds. `examples/tour/def_test.go` and `examples/spawngraph/def_test.go` also run `LintChecks` and `LintReachability`. Inspect with `go run ./cmd/workflow graph <def>` (which renders `labels=[...]` on labeled states). |
| Journal relocation | `wftest.Check` runs `wf.CheckJournalRelocation`. Supply realistic roots and bound paths, fix any reported journal field, and re-run the consumer. |
| Structure and hash | Compare baseline and candidate renders and hashes before adopting a live journal. |
| Scripted paths and `SpawnGraph` | Drive representative results, adapter faults, and node outcomes (`wftest.SubmitAt`, `wftest.SubmitNode`, `wftest.FailNode`) into the real graph; assert route, terminal, dropped nodes, required evidence, and side effects. |
| Paged delivery | Give the simulation `wftest.Cap(n)` and `wftest.PagedPrompts()` for the 3 KiB default, or use `wftest.PagedPromptsIn(env)` with a harness's own `harness.PromptEnvelope`. |
| Headless single-shot | Give the simulation `wftest.Cap(n)` and `wftest.WithHeadless(coordinatorHarness, wftest.NewFakeHeadless())` (or `nil`) to test cross-harness single-shot spawns and inspect `tr.HeadlessLaunches()` without starting external CLIs. Use `wf prompt list` and `wf prompt render` to inspect declared templates and previews. |
| Model class and harness simulation | Pass `wftest.WithModelClass(harness.ModelClassCompact)` (or `WithHarness("claude")` + `WithModelMap(...)` / `WithLabelRules(...)` / `WithModelMapSpec(...)`) in wave play or `Cap(n)` to test `wf.ModelClass()` prompt branches, tier resolution, and ordered `@<label>` routing deterministically without host environment dependence. |
| Capability hints, labels & per-role policies | Confirm every state that changes the workspace declares `wf.Writable()` (read-only states omit it), attach distinct `.Labels(...)` to logical step groups (separating roles such as critic vs fixer so `profiles.toml` `@<label>` rules, `role_sandbox`, `role_builtin_tools`, `role_no_skills`/`role_disable_skills`, and `role_mcp_config`/`role_no_mcp` can target each independently), expose tunable workflow knobs via `d.Param(...)` and `wf.Options[T]`, declare `wf.Network()`, `wf.Shell()`, or `wf.Browser()` on roles that require them, scope MCP servers, built-in tools, skills, minimum MCP tool counts, and tool permissions per role with `wf.NoMCP()`, `wf.MCPConfig(path)`, `wf.BuiltinTools(...)` (keeping `"Bash"` on headless Claude steps that submit via `wf done`/`wf failed`), `wf.NoSkills()`, `wf.DisableSkills(...)`, `wf.AllowedTools(...)`, `wf.DisallowedTools(...)`, `wf.RequireMCPTools(server, minCount)`, or `SpawnGraph` `NodeSpec.Tools` (tagging pure reasoning, synthesis, and judge roles `wf.NoMCP()` / `wf.NoSkills()` so they neither pay unneeded schema token overhead nor depend on external MCP server health), add `wf.NotesFile(name)` on long-running steps that should preserve incremental scratch notes across lost-attempt retries, and keep prompt-prefix tool/skill settings aligned across siblings sharing a `ForkFrom` prefix (forked and resumed headless launches verify observed MCP server and tool parity against their parent/prior session where supported, falling back to a fresh session on fork drift). In downstream CLI test suites, isolate `XDG_CONFIG_HOME` in `TestMain` (or pass `--no-profile`) so a developer's `~/.config/super-workflow/profiles.toml` never alters deterministic test runs. |
| Live eval | Verify that a real harness and model produce usable results, recover within bounds, and leave expected receipts; attribute failures to task, workflow, engine, or setup from the journal. |

Use `wftest.Check(factory, cfg)` with a fresh simulator and world per call. Start with
`examples/tour/checker/checker.go` for valid/progress outputs, and `examples/feature/checker/checker.go`
for `FuzzEffectSequence` and gate answers. Keep continuing runs on their baseline pin and
inspect the first changed edge, binding, or effect before adopting or rewinding.

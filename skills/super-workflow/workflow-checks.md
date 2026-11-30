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
  - `SpawnGraph.Join` supports `AllSettled()` and `AllOK()`. Read the joined
    `wf.GraphResult` (`Completed`, `Failed`, `Dropped`, `SourceError`, `ByID`) in a
    downstream `Compute` via `wf.GraphJoined(c, g)` and decode typed node outputs with
    `wf.DecodeNodeResult[R](node)`. See `examples/spawngraph/def.go`.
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
- **Single immutable `RunAssessment` pipeline:** Compute readiness, status summaries,
  final report fields, and terminal outcome in one pure `Compute` step from typed facts
  (`wf.OutputOf`, `wf.Joined`, `wf.GraphJoined`, declared `Observes`). Downstream gates,
  report renderers, and terminals consume that immutable assessment value—never mutate a
  persisted assessment, patch rendered prose on disk, or re-parse reports in shell scripts.
- **Where data lives:** Use typed results for verdicts, counts, small summaries, and
  references used to route or join. Use `wf.NewArtifact` for bulky producer-owned files
  (passing `wf.Ref[T]` across `Sub`/`Map`/`SpawnGraph` boundaries) and `wf.NewRepoArtifact`
  for declared repository deliverables. Keep live mid-run state in the engine's SQLite
  `run.db`, not in external trackers (`bd`, GitHub, Jira); reserve external tracker
  adapters (`bd`) for workflow edges (reading launch parameters or optional end-of-run
  marking such as `herdr-graph`).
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
| Lint and graph render | Run `d.Lint()`, `d.LintExec()` for executable arguments, and `d.LintSound()` for stops, refusal loops, and cycle bounds. `examples/tour/def_test.go` and `examples/spawngraph/def_test.go` also run `LintChecks` and `LintReachability`. Inspect with `go run ./cmd/workflow graph <def>`. |
| Journal relocation | `wftest.Check` runs `wf.CheckJournalRelocation`. Supply realistic roots and bound paths, fix any reported journal field, and re-run the consumer. |
| Structure and hash | Compare baseline and candidate renders and hashes before adopting a live journal. |
| Scripted paths and `SpawnGraph` | Drive representative results, adapter faults, and node outcomes (`wftest.SubmitAt`, `wftest.SubmitNode`, `wftest.FailNode`) into the real graph; assert route, terminal, dropped nodes, required evidence, and side effects. |
| Live eval | Verify that a real harness and model produce usable results, recover within bounds, and leave expected receipts; attribute failures to task, workflow, engine, or setup from the journal. |

Use `wftest.Check(factory, cfg)` with a fresh simulator and world per call. Start with
`examples/tour/checker/checker.go` for valid/progress outputs, and `examples/feature/checker/checker.go`
for `FuzzEffectSequence` and gate answers. Keep continuing runs on their baseline pin and
inspect the first changed edge, binding, or effect before adopting or rewinding.

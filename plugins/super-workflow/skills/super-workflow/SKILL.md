---
name: super-workflow
description: Use when writing or changing a Go super-workflow definition, adding a phase, diagnosing a workflow route or binding, reviewing the tests for a definition, or driving or resuming a super-workflow run.
---

# Author a super-workflow

Design workflows around **10–15 coarse, goal-driven stages** with real agent autonomy
instead of micro-choreographed handoffs. State the goal and what done looks like in
prompts; reserve hard rules for machine contracts (typed JSON outputs, printed engine
verbs), user-reserved decisions, or external side effects.

1. Resolve the engine module using **Build a one-off** below. Read its `README.md`,
   `examples/tour/def.go`, `examples/spawngraph/def.go`, and `examples/tour/sim_test.go`.
   Use the same engine revision for the API reference, build, and verification.
2. Put judgment in agents, execution in commands, decisions from typed values and declared
   `Observes` in computes, and reserved human choices in gates. Keep live mid-run state in
   the engine's SQLite `run.db`—never in external trackers (`bd`, GitHub, Jira). External
   trackers belong only at workflow edges (reading launch context into parameters or
   optional end-of-run/artifact marking such as `herdr-graph`).
3. Validate agent submissions inline (`wf.Check`) when the data exists then, and route
   late rejections (`wf.Reject`, `SendBack`, bounded `MaxVisits`) or unmet preconditions
   (`failed --class blocked`) to bounded repair or advisory continuation rather than late
   stop-gates after sunk work.
4. Derive readiness, status lines, final report, and terminal outcome from **one pure
   immutable `Compute` assessment** over typed facts (`OutputOf`, `Joined`, `GraphJoined`,
   `Observes`). Never patch rendered prose on disk or re-parse reports in scripts.
5. Run `Lint`, `LintExec`, `LintSound`, and `wftest` scripts/checks on realistic fixtures,
   corroborating agent test claims with execution receipts:

   ```sh
   go test ./examples/tour ./examples/spawngraph -count=1
   ```

## Choose the right composition primitive

| Workload | Primitive | Why |
| --- | --- | --- |
| Fixed compile-time stages or sub-lifecycle | `NewAgent` / `NewCommand` / `NewCompute` / `NewSub` | Explicit typed inputs, `wf.Yield` exits, and parent `Exits(...)` mapping. |
| Flat homogeneous fan-out | `wf.Map` (`wf.NewMap`) | Same typed child template N times with independent items and no inter-item edges. |
| Bounded dynamic sub-DAG | `wf.SpawnGraph` (`wf.NewSpawnGraph`) | Allowlisted `.Template`/`.Templates`, `GraphBounds` (`MaxNodes`, `MaxDepth`, `MaxExpandRounds`), pure `.OnNodeSettled` incremental DAG expansion, upstream-failure drop propagation, and `AllSettled`/`AllOK` joins (`wf.GraphJoined`) without global wave barriers or scratch JSON files. |

## Extend one phase at a time

Use states only for work with its own input or outcome, a recovery boundary, a separately
checked effect, parallel workers, or a reserved human decision. Keep closely related
judgments in one state. Use concrete structs, small capability-complete interfaces only at
real seams, and explicit typed builder structs for reusable subgraphs (never package-global
maps or adapter/harness name switches).

Use Go structs/enums (`description:"..."`, `Enum.Describe`), `wf.PromptTemplate`, and
`form.Of[G]`/`sink` typed values as the single source of truth—zero prose-parsing or ad-hoc
scratch JSON state files. Trace every input to a producer on every reachable path,
including retries, re-entry, and failed producers.

| Need | Current API |
| --- | --- |
| Plain unconditional edge | `step.ThenTo(next, "receipt verified")` |
| Unconditional edge with a write | `step.Then(step.To(next, "receipt recorded").With(effect))` |
| Exhaustive enum verdict | `wf.RouteValue` for the whole output; `RouteCases(wf.Cases(...))` with a selector for a field. |
| Inline or bounded repair | `wf.Checkf` on submission when evidence exists then; `wf.Reject` / `wf.RejectOf` or `SendBack(target, label, reasons, max, fallback)` for late judgments. Separate `wf.Unavailable` faults from completed negative results. |
| Bounded recovery & preconditions | `wf.Attempts(n, exhausted)` (includes initial attempt), `wf.Retry`, `wf.RetryRoute(max, fn, candidates...)` for dynamic exhaustion routing, `wf.MaxVisits` for re-entry, and `OnFailures(..., wf.Blocked, wf.Unavailable, wf.Uncertain)` so agents can report `failed --class blocked`. Agent faults (exhaustion, stall, lost cap, and class routes such as `wf.Blocked` or `wf.Unavailable`) offer coordinator recovery by default before taking the failure edge; call `.GraphRecovery()` on the retry policy only when the graph itself handles recovery (`Def.Lint()` rule `agent-recovery` / `wf.RuleAgentRecovery` verifies every reachable failure edge routes to a distinct non-terminal recovery/fallback state that can reach a delivered outcome, or to a parent-handled child stop; `.NoRecovery()` is deprecated and enforces the same rule). Transient aborts (`failed --class transient`) are classed `wf.Aborted`, distinct from check/precondition refusals (`wf.Refused`), so `OnClass(wf.Refused, ...)` and `OnClass(wf.Aborted, ...)` / `OnClassBackoff(wf.Aborted, ...)` route independently. |
| Verifier-driven retry escalation & retry-forking | On submitted validation refusals (`wf.Check`/`wf.Checkf`) and `SendBack`/`wf.Reject` returns (never on `Aborted`, lost leases, `Stale`, `Unavailable`, or `Blocked` faults), the engine automatically steps effort up the target harness's effort ladder and forks the prior cleanly-settled single-shot headless session where supported (`wf.Forked()` evaluates `true`). On `RetryPolicy[S]`: `.StartEffort("low")` opts a test/oracle-verified worker into low-start escalation; `.Escalate(wf.EscalationStep{Tier, Effort}, ...)` declares an explicit tier/effort ladder (clamping at the last rung); `.NoEscalate()` pins effort; `.NoForkRetry()` forces a fresh session on retry. Size `.NoProgressAfter(n)` at or above the desired ladder length (or omit it on short ladders). Never lower attempt-1 effort on unchecked scouts, reviewers, or judges, or on steps whose `wf.Check` only validates JSON shape. |
| Bounded dynamic sub-DAG | `wf.NewSpawnGraph[S](d, fn)` with `.Templates(...)`, `.Bounds(wf.GraphBounds{...})`, optional `.OnNodeSettled(...)`, `.Join(wf.AllSettled(), met, partial)`, per-node `NodeSpec` overrides (`Tier`, `Family`, `Model`, `Effort`, `Tools`, `Writes`), read via `wf.GraphJoined(c, g)` + `wf.DecodeNodeResult`. |
| Per-role capability hints | Add `wf.Writable()`, `wf.Network()`, `wf.Shell()`, or `wf.Browser()` to the agent state's `Dispatch(...)` (`wf.Writable()` also requests a writable headless launch). Read-only steps omit `wf.Writable()`. |
| Per-role MCP, tool & skill policies | Add `wf.NoMCP()`, `wf.MCPConfig(path)` (clean forward-slash workspace-relative or absolute path), `wf.BuiltinTools(names...)` (bare built-in tool names such as `"Bash"`, `"Read"`, `"Grep"`, or sole `"default"` to restore harness defaults on merge or sole `"none"` for none; passed verbatim on Claude `--tools` — include `"Bash"` so headless children can run `wf done`/`wf failed`), `wf.NoSkills()` (blanket disable of slash commands/skills via `--disable-slash-commands` on Claude/AGY, clearing inherited `DisabledSkillPaths`), `wf.DisableSkills(paths...)` (per-path `SKILL.md` exclusion via `-c skills.config=[...]` on Codex; clean workspace-relative or absolute), `wf.AllowedTools(rules...)`, `wf.DisallowedTools(rules...)`, or repeatable `wf.RequireMCPTools(server, minCount)` (`minCount > 0`) to `Agent.Dispatch(...)`, or set `Tools: &wf.ToolPolicy{NoMCP, MCPConfig, BuiltinTools, NoSkills, DisabledSkillPaths, AllowedTools, DisallowedTools, MinMCPTools}` on a `SpawnGraph` `NodeSpec`. Tag pure reasoning, synthesis, or judge states with `wf.NoMCP()` (and `wf.NoSkills()` where appropriate) so they load zero MCP servers (clearing any inherited `MCPConfig` and `MinMCPTools` unless the layer also sets `MCPConfig`). Harnesses that lack an option or init tool-count visibility continue with the supported subset and record a deduplicated capability warning (on Codex, `MCPConfig`, MCP-scoped `mcp__<server>__<tool>` rules, `NoMCP` per-server `enabled=false`, `DisableSkills` per-path `skills.config`, and `RequireMCPTools` `required=true` translate natively while `BuiltinTools`, `NoSkills`, built-in tool permission rules, and exec tool-count checks degrade gracefully). `Def.Lint()` (`wf.RuleDispatchHint`) rejects duplicate options or repeated `RequireMCPTools` server names, dirty or option-shaped (`-`...) paths/server names/tool rules, invalid built-in tool names or mixed `"default"`/`"none"` sentinels, `NoSkills()` + `DisableSkills(...)` on the same layer, non-positive `minCount`, `NoMCP()` + `RequireMCPTools(...)` without `MCPConfig`, empty lists, and literal allow/deny overlap; `Map.Dispatch` and `SpawnGraph.Dispatch` reject static tool/skill options (declare them on child `Agent` states or `NodeSpec.Tools`). |
| Visit-scoped scratch notes across retries | Add `wf.NotesFile(name)` (clean forward-slash relative filename/path) to `Agent.Dispatch(...)` to allocate a deterministic visit-scoped scratch path under `<RunDir>/scratch/notes/...` (inside `StateDir`, writable even in read-only sandboxes). The path persists across retries of the same visit, stays distinct across states/instances/`SendBack` revisits, is never recorded in `SubmittedData.Artifacts` or checked on `done`, and is surfaced in the prompt and retry preamble (alongside any allocated artifact paths on lost-attempt retries). Rejected on `Map.Dispatch` and `SpawnGraph.Dispatch`. |
| Optional path parameter | `d.Param("spec").OptionalPath(wf.WorkspaceRelative)` (or `wf.RunRelative`): absent or empty stays unset, non-empty validates/normalizes like `Path(base)`, and `PromptTemplate` binds it as an optional `Path`. |
| Prior command, retry refusal, or child calibration | `wf.CommandOutputOf(c, cmd)` reads a prior `Command`'s `RunResult`; `wf.LastRefusal()` exposes prior attempt refusal reasons to retry prompts; `wf.ExampleChildResult(sub, val)` supplies a `Sub` child result override in calibration checks. |
| Per-visit `SpawnGraph` concurrency | Set `wf.GraphSpec.Parallel` in the builder's returned spec. It does not change the definition hash; zero or less uses the builder's limit. |
| Zero-copy trajectory forking from an upstream agent | `wf.ForkFrom(upstream)` on `Agent.Dispatch(...)`, `Map.Dispatch(...)`, or `SpawnGraph.Dispatch(...)` so single-shot headless children fork `upstream`'s session trajectory — including on retries after kills, crashes, timeouts, transient aborts, or `Unavailable` backoffs (falling back to a fresh session when unavailable, mismatched, or after `LostCauseForkMCPMismatch`; on verifier-driven retries and `SendBack`/`wf.Reject` returns, retry-forking a persisted prior settled session takes precedence, while ephemeral leaves re-fork `upstream`); pair with `wf.Forked()` (`FORKED` flag in `PromptTemplate` for `{{#if FORKED}}...{{else}}...{{/if}}`) to omit redundant context when forked while keeping a complete fallback prompt. |
| Per-model-class prompt guidance | Pass `wf.ModelClass()` to `PromptTemplate` / `PromptTemplateFor` (binds `MODEL_CLASS` as an Enum: `compact`, `standard`, `frontier`, `unknown`) and branch with `{{#if MODEL_CLASS is compact}}...{{/if}}`. Both `wf.ModelClass()` and `wf.Forked()` are control inputs that never leak into `## Inputs` or fail `UnusedInput` in sections of `PromptTemplateFor` that do not reference them; test deterministically in `wftest` with `wftest.WithModelClass(...)`, `wftest.WithHarness(...)`, `wftest.WithModelMap(...)`, `wftest.WithLabelRules(...)`, or `wftest.WithModelMapSpec(...)`. |
| Delivered result with work outstanding | `PartialWhen` on a success terminal; a child ending `Partial` settles `Accepted`. Read readiness at parent via `wf.ChildOutcome` or yielded fields. |
| Usage attribution & label routing by phase or role | Call `.Labels(labels ...string)` on `Agent`, `Sub`, `Map`, `SpawnGraph`, or `Def` (`[a-z0-9][a-z0-9_-]*`; multiple calls accumulate). Tag every logical phase or step group (`design`, `roast-design`, `code`, `roast-code`, `critique`, `polish`, `verify`) and keep distinct responsibilities that operators may route to different model families, harnesses, MCP configs, or sandboxes (such as critic vs fixer) under distinct labels. Units inherit the sorted deduplicated union of their own, their `Def`'s, and every ancestor spawner/definition's labels; the driving coordinator session is labeled `"coordinator"`. Labels drive grouped usage totals (`wf usage`) and per-role operator overrides in `profiles.toml` / CLI flags (`@<label>=<model>`, `@<label>.effort=<effort>`, `@<label>.harness=<harness>`, `role_no_mcp`, `role_mcp_config`, `role_sandbox`, `role_builtin_tools`, `role_no_skills`, `role_disable_skills`, `role_allow_tool`, `role_disallow_tool`, `role_min_mcp_tools`; inspected via `workflow models <def> [--json]`). |
| Workflow settings & TOML run profiles (`profiles.toml`) | Expose user-tunable workflow settings (depth modes, round limits, feature toggles, structured knobs) via standard `d.Param(...)` and `wf.Options[T]` (`Registration.DefaultOptions`) rather than ad-hoc config files or custom env vars. Both participate automatically in `profiles.toml` (`[profiles.<name>.params]`, `[profiles.<name>.options]`, and `[profiles.<name>.workflows.<def>]`, with CLI `--param` and `--options` overriding profile defaults; user-first lookup `--profile-file` > `${XDG_CONFIG_HOME:-~/.config}/super-workflow/profiles.toml` > `<workspace>/.super-workflow/profiles.toml` or `wf.MainConfig.RepoProfilePath`; inspected via `workflow profiles [--json]`). |
| Discovering & validating supported harness models | `--model-map` validates mapped tier, `all`, `<harness>.<tier>`, and `@<label>` models immediately at `run` and `resume` (failing fast with exit 2 `refused:` and a `fix:` hint when a model is unsupported by the target harness's live catalog or validator). Run `workflow models <def> [--json]` to inspect a definition's tiers, `@<label>` targets, and per-harness model discovery commands: **Antigravity (`agy`)** `agy models` (column 2 display names such as `Gemini Neon (High)` plus `inherit, flash_lite, flash, pro` for interactive `invoke_subagent`; column 1 canonical slugs plus `inherit` for `--headless agy`), **Codex (`codex`)** `jq -r '.models[].slug' "${CODEX_HOME:-$HOME/.codex}/models_cache.json"`, **Claude (`claude`)** aliases (`opus`, `sonnet`, `haiku`, `opusplan`, `default`) or full `claude-*` model IDs, **pi (`pi`)** `pi --list-models`. |

Read [Workflow recovery, contracts, and verification](workflow-checks.md) for `SpawnGraph`
composition, typed contracts, single immutable assessment design, write coordination, and
verification checks.

### Tag logical step groups and expose settings for profiles

Design definitions so operators can route model families, harnesses, MCP policies, sandboxes,
and workflow knobs declaratively in `profiles.toml` without editing Go source:

- **Tag every logical group of agent steps with `.Labels(...)`:** Attach meaningful,
  composable labels to every phase, subgraph, or role (`design`, `roast-design`, `code`,
  `roast-code`, `critique`, `polish`, `verify`). Keep distinct responsibilities that users
  may route to different model families, efforts, harnesses, MCP servers, or sandboxes—such
  as a read-only critic (`roast-code`, `critique`) versus a workspace-mutating fixer
  (`code`, `polish`)—under distinct labels rather than collapsing an entire loop under one
  shared tag. That lets one `profiles.toml` map `@design.harness=agy`,
  `@roast-design.harness=claude`, `@roast-code.harness=codex`, `role_no_mcp`,
  `role_mcp_config`, and `role_sandbox` (`--headless-role-sandbox <role>=<mode>`) cleanly per
  role, and makes `workflow models <def>` and `workflow usage <run>` self-explanatory.
- **Put workflow settings in `d.Param(...)` and `wf.Options[T]`:** Expose user-tunable
  workflow settings (depth presets, review/repair round caps, feature flags, structured
  thresholds) through `d.Param(...)` and typed `wf.Options[T]` (`Registration.DefaultOptions`)
  instead of custom config files or environment variables. Engine `profiles.toml` resolution
  automatically feeds `[profiles.<name>.params]`, `[profiles.<name>.options]`, and
  per-definition `[profiles.<name>.workflows.<def>]` overrides into `d.Param` and
  `wf.Options[T]` with strict field validation and CLI `--param` / `--options` precedence.
  Named binaries can customize the repository fallback path via
  `wf.MainConfig.RepoProfilePath` (default `.super-workflow/profiles.toml`).

## Design for token and KV-cache efficiency

Input re-reads and cache rewrites dominate multi-agent workflow cost, and turn count drives
most of the variance. Design around **zero-copy tokens**: never ask an agent to re-emit
content it just read, and offload mechanical work to `Command`/`Compute`.

- **Zero-copy trajectory forking (`wf.ForkFrom` + `wf.Forked()`):** When a `Map` or
  `SpawnGraph` fan-out needs shared context (files, diffs, specs) in KV cache, run
  one terse, read-only explorer agent that opens only the shared inputs and submits a
  minimal done output (never summarizing what it read). Attach `wf.ForkFrom(explorer)` on
  the downstream `Agent`, `Map`, or `SpawnGraph` so headless siblings fork that trajectory
  (with an automatic 1-turn target-model bridge fork when model or effort changes across
  `>= DefaultForkMin` siblings on Claude/Codex, and a clean fresh fallback elsewhere). Pair
  with `wf.Forked()` (`{{#if FORKED}}...{{else}}...{{/if}}`) so forked children skip
  redundant reads while fresh fallbacks remain self-contained. When downstream reviewers or
  auditors must cite line numbers (or specific metadata), have the explorer read in that
  format (e.g. `nl -ba`) so forked siblings do not re-read cached files just to get line
  numbers.
- **Prefix-rent crossover, bridge tax, and writable-fork limits:** Every forked child pays
  `0.1x` cache-read rent on the inherited prefix on *every* turn: fork broad-context waves
  (e.g. codebase scouts) and compact spec-only waves, while letting localized multi-turn
  workers (e.g. per-finding verifiers touching 1–2 files over 10+ turns) start fresh rather
  than carrying a large unrelated explorer tail. Changing effort (e.g. `high -> medium`) can
  invalidate KV cache past the static system+tools prefix just like a model switch, so the
  automatic 1-turn bridge pays `1x` tail prefill upfront before amortizing over `N`
  children—match explorer and child effort where possible, or keep the explorer tail compact
  before cross-effort/cross-model fan-outs. Because some harnesses disallow forking into
  writable sandboxes (falling back to fresh launches), do not place a pre-explorer before
  writable worker waves unless the target harness supports writable forks, or the explorer
  is pure unamortized overhead.

- **Turn-count reduction (KV-cache rent):** Even warm sessions pay `0.1x` cache-read rent
  on the entire accumulated context on every turn. Minimize round-trips by offloading
  deterministic prep (diff hunks, changed-file/symbol/test inventories, targeted file slices,
  report assembly) to `wf.NewCompute` / `wf.NewCommand` before agents start, and telling
  agents in prompt guidance to batch independent read-only shell checks (e.g. multiple
  `nl -ba` / `rg` calls) into one command rather than one file per turn. The engine's
  `done --stdin` command handles writing the allocated output file, validating, and settling
  in one turn automatically.

| Use this | Avoid this |
| --- | --- |
| Batching independent read/search calls into one shell command and offloading deterministic prep (diff hunks, file slices, test inventories, report assembly) to `wf.NewCommand` / `wf.NewCompute` | One-file-per-turn read loops (`nl -ba` / `rg` across 10 separate turns) or making an agent assemble deterministic inputs |
| `wf.ForkFrom` + `wf.Forked()` on broad-context waves (scouts) or compact spec waves, reading in the format downstream consumers cite (e.g. `nl -ba` when reviewers cite line numbers) | Forking a large explorer tail into localized 10+-turn workers (`0.1x`/turn prefix rent), reading raw files that downstream reviewers re-read for line numbers, or requiring a fork hit for correctness |
| Matching explorer and child effort/model where possible (or keeping the explorer tail compact before a cross-effort/cross-model bridge), and checking writable-fork support before writable waves | Changing effort (`high -> medium`) after a large explorer without accounting for `1x` bridge prefill, or adding a pre-explorer before writable `wf.Writable()` waves on harnesses that fall back to fresh launches |
| `Command` and `Compute` for deterministic work (tests, rebases, key dedupe, joins, report tables), routing to an `Agent` only on failure | Using an `Agent` to count rows, transcribe logs, restate inputs, or rebuild tables |
| Typed minimal outputs (IDs, verdicts, artifact/commit refs) and one shared copy of large inputs | Duplicating goals/diffs across nested fields or asking a model to copy or re-emit content it read |
| Bounded command output that spills large logs (>20K tokens) to a file with a short preview and path | Unbounded stdout in tool output, silent middle-truncation, or mid-step history edits |
| Splitting long work at step boundaries with typed artifact handoffs | Single mega-units that trigger mid-session compaction (rewrites prefix and drops detail) |
| Fixed model, effort, tools, and cwd across a session or forked wave; `wf.NoMCP()`, `wf.NoSkills()`, and `wf.BuiltinTools(...)` (keeping `"Bash"` for `wf done`/`failed`) on pure reasoning/judge states that need minimal prompt surface | Changing tools, model, or effort mid-session, loading unneeded MCP/built-in tool schemas or skills on every role, or mixing prompt-prefix tool/skill policies (`NoMCP`/`MCPConfig`/`BuiltinTools`/`NoSkills`/`DisableSkills`/`DisallowedTools`) across siblings in one `ForkFrom` wave |
| Low effort/tier first (`.StartEffort("low")` or `.Escalate(...)`) on steps backed by a real execution/test oracle (`wf.Check` or test `SendBack`); keep scouts, reviewers, and judges at full effort | Lowering effort on unchecked defect search (scouts/reviewers/judges) or schema-only `wf.Check`s, or picking tiers by token price instead of cost per verified success |
| 2–3 diverse review lenses, follow-up rounds scoped to changed files, and deterministic stop after a dry round | 9–10 default reviewers, re-reviewing unchanged artifacts, or adding an LLM judge just to decide when to stop |
| Plain tools, free reasoning, and small typed JSON outputs; monitor cache writes and uncached tokens via `wf usage` | Output-compression wrappers, compact JSON substitutes, or trusting a high cache hit rate without checking uncached rewrites |

To audit an existing run's telemetry and transcripts for structural savings, use
`super-workflow-optimize`, then verify candidates with `super-workflow-eval`.

## Build a one-off

In a framework checkout, the module is `docs/proposals/go-api`. For an installed Claude Code
plugin, use `${CLAUDE_PLUGIN_ROOT}/skills/super-workflow/verify-release.py`. In Codex, use
`verify-release.py` beside the installed `SKILL.md` from the skill path reported by the
harness. Run it with `python3`. It reports the verified release version, payload SHA-256
digest, and absolute engine module path. Use its `--snapshot <new-absolute-directory>` for
a retained or asset-backed run outside the installer cache, and point both the build and
any runtime assets at that snapshot.

Choose a writable run directory outside the user's repository unless they ask to use it,
and confirm the authoring session, orchestrator, and workers can access it. Put your
source in a `src` subdirectory and keep the binary, state, and Go cache alongside it. Read
the engine's **Your own runner** section for a minimal `wf.MainWith` registration. Set
`engine_module` and `engine_version` to the verified module path and release version (for a
framework checkout, use the absolute checkout module path and `v0.0.0`):

```sh
export GOWORK=off GOTOOLCHAIN=local
export GOCACHE="$(cd .. && pwd)/go-cache"
mkdir -p "$GOCACHE"
go version
go mod init example.com/one-off
go mod edit -go=1.26
go mod edit -require="github.com/alepar/super-workflow/docs/proposals/go-api@$engine_version"
go mod edit -replace="github.com/alepar/super-workflow/docs/proposals/go-api=$engine_module"
GOFLAGS= go mod tidy
GOFLAGS=-mod=readonly GOPROXY=off go build -o ../workflow .
```

Use a Go toolchain that satisfies the bundled `go.mod` (Go 1.26+).
`go mod tidy` records the engine's dependencies, including SQLite and `BurntSushi/toml`, in the new
module. It may download modules when the cache is cold. The build then uses
the cached modules offline.

## Drive the run

Hand the binary, release version and payload digest, and absolute workspace and state paths
to a separate orchestrating session (a graph with an agent step needs native subagents and
delegation authorization), or run unattended headless children via `workflow drive <run>` when
`--headless <harness>` (or `[profiles.<name>.headless] harness = "<harness>"` in
`profiles.toml`) is configured (built-in non-seed headless children run unsandboxed by
default; pass `--headless-sandbox <mode>` or `--headless-role-sandbox <role>=<mode>` to
confine specific roles such as `critique=read-only`). Inspect active user/repo profiles with
`workflow profiles [--json]`, and start with `workflow run <definition> --run-id <id> --workspace
<abs> --state-dir <abs>` (adding `--profile <name>` or `--no-profile` when overriding the
default profile) for an unkeyed definition, adding any declared parameters. Keep
stdout's run ID and stderr's bootstrap, including the exact re-entry command.

- Call the printed `next` command unchanged; wait on the same tool invocation if it blocks.
  On a spawn offer, start one native worker with the provided brief; the worker runs its
  printed `prompt`, `validate`, `done`, or `failed` commands. Continue `next` as directed.
- Settle coordinator-owned effects only when the workflow provides authority and evidence.
  Relay reserved gates and person-owned effects to the person and use their decision.
- To replace a coordinator session, hand the successor the same run ID, printed `next`
  command, workspace, and state. An operator stop needs the engine's printed
  `resume --operator --reason` command and an operator decision before work continues.
- When the run ends, verify its status, delivered artifacts, and the grouped-by-label usage
  summary (or inspect live or completed runs anytime with `workflow usage <run> [--json]` /
  `wf usage [--run-id <id>] [--json]`). Keep the full run by default; only delete a run
  directory after the user approves cleanup and delivered outputs are copied and verified
  outside it.

For the driving protocol and recovery commands, read `COORDINATOR.md` beside the engine
module's `README.md`. For a rebuild, reuse the original verified snapshot or restore the
exact release identity and point the Go replacement at its new absolute location first.

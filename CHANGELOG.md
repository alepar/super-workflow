# Changelog

## v0.38.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.38.0`. GitHub installs use `plugin-v0.38.0`.

### What changed

- Missing or unreadable workflow assets report the failing path and how to restore access. SQLite fold caches use the run's recorded asset roots, including roots changed by adoption.
- Native child transcript lookup uses claim tokens and recorded hand-out context. Antigravity lookup handles leading hook steps, and usage reports can recover transcript metadata and token counts for settled runs. SQLite fold caches upgrade automatically to version 13.
- Coordinator instructions call for draining truncated offers immediately and polling as soon as any child finishes.

## v0.37.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.37.0`. GitHub installs use `plugin-v0.37.0`.

### What changed

- Added per-node, per-role, CLI, and `profiles.toml` controls for built-in tools (`wf.BuiltinTools`, `--headless-builtin-tools`, `builtin_tools`) and skills (`wf.NoSkills`, `wf.DisableSkills`, `--headless-no-skills`, `--headless-disable-skill`, `no_skills`, `disable_skills`), with unified prompt-prefix bridge seed identity (`ToolSig`) and Codex bridge `enabled_tools` parity.
- Retries of `wf.ForkFrom` states after kills, crashes, timeouts, transient aborts, or `Unavailable` backoffs now re-fork the upstream session (and reuse verified journaled bridge seeds across restarted `drive` processes unless `--seed-fork=false` opts out), reserving fresh fallback for `LostCauseForkMCPMismatch` and missing/incompatible sessions.
- Added opt-in visit-scoped scratch notes (`wf.NotesFile`) under `StateDir` (persisting across retries and surfaced in prompts and lost-attempt preambles alongside allocated artifacts), and allowed Codex bridge seeds to honor explicit `--headless-sandbox inherit` / `--headless-role-sandbox <role>=inherit` while keeping all other modes clamped to `read-only`.
- Added clean post-accept and terminal-failed early settlement (`<status>.settled`, `HeadlessCapabilities.EarlySettle`) for non-fork-target, non-return-target headless children on Claude (`PostToolUse` hook via `SUPER_WF_SETTLE_FILE`) and Codex `app-server` (intentional `turn/interrupt` -> clean `turn.completed`), eliminating closing-turn context re-reads while preserving final usage.
- Added pure journal-folded attempt disposition and launch provenance (`outcome`, `submissionRefusals`, `launchCause`) on `wf.UnitUsageRow` and SQLite `usage_units`, backfilled retroactively when opening existing `run.db` caches (`sqliteCacheVersion` upgraded to 12).

## v0.36.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.36.0`. GitHub installs use `plugin-v0.36.0`.

### What changed

- TOML run profiles configure model routing, parameters, typed options and headless settings. User profiles take precedence over workspace profiles, workflow sections override profile defaults, and explicit CLI values take precedence. `workflow profiles [--json]` shows the profile catalog.
- Headless children default to running with sandbox restrictions off on supported harnesses. Use `--headless-sandbox` and `--headless-role-sandbox` to set confinement. Bridge seeds retain their restricted launch policy.
- Sessionless headless drive checks the target harnesses at segment binding. Integration coverage exercises Antigravity, Claude and Codex in the same profile-driven run.
- The authoring skill documents labels and settings that workflow authors can expose to profiles.

## v0.35.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.35.0`. GitHub installs use `plugin-v0.35.0`.

### What changed

- Repeatable `--model-map` flags accept ordered `@<label>` model, effort and harness rules for `run`, `resume`, `dev rewind` and `dev fanout`. Forks fall back to fresh launches with a diagnostic when routing makes the upstream session incompatible.
- Interactive Antigravity children accept model display names. Mapped models are checked against the target harness's available catalog, with structural checks offline and discovery instructions on refusal.
- `workflow models <def> [--json]` lists the definition's tiers, agent labels and model discovery commands. Bootstrap, status and usage show the active label rules.
- SQLite fold caches upgrade automatically to version 11.

## v0.34.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.34.0`. GitHub installs use `plugin-v0.34.0`.

### What changed

- Codex leaf forks preserve prompt-cache routing by default even when the state has retries or returns available.
- A retry after an ephemeral launch re-forks the declared upstream session where compatible, including when prior session telemetry is missing. Without an upstream session it starts fresh. Retry feedback and fork-aware prompt rendering identify the correct context.
- Persistent fork targets and opt-in persisted leaf forks retain prior-attempt retry-forking. Historical Claude sessions remain eligible for reuse.

## v0.33.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.33.0`. GitHub installs use `plugin-v0.33.0`.

### What changed

- Codex headless children use a per-child app-server driver when available, with an exec fallback. Operators can select the transport through `SUPER_WF_CODEX_TRANSPORT`.
- The driver observes MCP startup and tool inventories before starting a model turn, checks required tools and fork/resume parity synchronously, and rejects interactive server requests.
- App-server notifications provide exact per-call cache telemetry for ephemeral forks and partial usage for interrupted turns. Thread and turn identifiers scope accounting to the active launch.
- Headless adapters implement the driver contract for protocol-driven launch plans.

## v0.32.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.32.0`. GitHub installs use `plugin-v0.32.0`.

### What changed

- Harness adapters implement unified, compile-time-complete contracts with declared capabilities and structured launch degradation diagnostics. Custom adapters must migrate to the new registration and launch interfaces.
- Codex launch plans translate MCP configuration and MCP-specific tool rules to native overrides, disable configured servers individually, and support skill exclusions. Environment and HTTP header values are passed through environment indirection, with sensitive MCP transport overrides redacted from journaled launch arguments.
- Workflow authors and operators can require minimum MCP tool counts. Supported harnesses compare observed startup server and tool inventories across forks and resumes, with recovery when parity fails.
- SQLite fold caches upgrade automatically to version 10.

## v0.31.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.31.0`. GitHub installs use `plugin-v0.31.0`.

### What changed

- Codex leaf forks default to ephemeral launches to inherit the parent's prompt-cache routing key. Fork targets and retry-forkable sessions remain persistent. Use `--headless-persist-leaf-forks` for persisted leaf rollouts and in-place recovery.
- Fork-cache parity warnings detect misses when aggregate child cache reads establish an upper bound below the required threshold. Persistent sessions retain per-call rollout enrichment.
- Added an opt-in live fan-out cache smoke test and offline launch-policy regression coverage.

## v0.30.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.30.0`. GitHub installs use `plugin-v0.30.0`.

### What changed

- Headless Codex forks persist their session rollouts and can resume in place. Historical ephemeral launches retain their original recovery restrictions.
- Codex rollout token-count events provide per-call cache telemetry through the matching completed stdout boundary, including accurate first-call and final-context usage for multi-call turns. Missing or inconsistent rollout data preserves the stdout fallback.
- Fork-cache parity misses report warnings in usage and status while subsequent forks remain available. SQLite fold caches upgrade automatically to version 9.

## v0.29.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.29.0`. GitHub installs use `plugin-v0.29.0`.

### What changed

- Usage telemetry records session IDs, effort, attempt numbers, bounded launch arguments and Claude's 5-minute and 1-hour cache-write token counts. SQLite fold caches upgrade automatically to version 8.
- Model-class and fork controls are omitted from generated input sections. Graph nodes can override model and effort, and wftest supports harness, model-map and model-class options.
- Claude headless launches check MCP initialization health. Tool policies support MCP configuration and allowed or disallowed tools at global, dispatch, graph-node and role levels, with validation before launch and fork compatibility checks.
- Recovery offers can resume an existing headless session in place on Claude, Codex and AGY. Usage accounting preserves prior work, including cache-write splits, across resumed launches.

## v0.28.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.28.0`. GitHub installs use `plugin-v0.28.0`.

### What changed

- Fixable `done --stdin` validation refusals are journaled while the attempt remains open. An unfixed refusal carried through an actual loss spends a retry and provides feedback to the next attempt. Refetch and replay preserve predecessor feedback.
- Claude and Codex headless forks check that the parent or bridge session exists in the child session store before delivering inherited-context prompts. Missing sessions fall back to an available upstream fork or a fresh launch.
- SQLite fold caches upgrade automatically to version 7 for the separate open-refusal state.

## v0.27.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.27.0`. GitHub installs use `plugin-v0.27.0`.

### What changed

- Recovery give-up halts on unrouted faults and rejects invalid class overrides before journaling. Declared recovery routes and retry exhaustion remain distinct.
- Model classification uses a reconciled concrete model catalog and harness-specific aliases. Bare `--model-map` entries apply to the default headless harness with qualified override precedence.
- Bridge seed verification tolerates ordinary wrapper output while rejecting malformed structured events and tool calls. Failed verification reports a diagnostic.

## v0.26.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.26.0`. GitHub installs use `plugin-v0.26.0`.

### What changed

- Settled headless children can flush final usage before run-end draining stops remaining processes. Forced mid-turn stops preserve available usage as partial.
- Usage reports distinguish unknown and partial usage from known zero usage. SQLite usage tables upgrade automatically to schema v6.
- `wf stop` requests termination of live headless children and requeues stopped attempts without spending retries or the loss cap. Existing approval holds and crash-recovery offers are preserved, and native children can finish.

## v0.25.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.25.0`. GitHub installs use `plugin-v0.25.0`.

### What changed

- Non-writable Claude headless children receive file-based output submission with single-line `validate` and `done` commands, compatible with their read-only permission mode. Other children retain stdin submission.
- Headless children receive a temporary directory under the run state root, allowing shell heredocs in restricted sandboxes. Symlinked temporary directories are refused.
- Canonical prompt hashes preserve replay and delivery compatibility across submission modes.

## v0.24.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.24.0`. GitHub installs use `plugin-v0.24.0`.

### What changed

- Added the packaged `super-workflow-optimize` skill for auditing completed run spend and transcripts, identifying structural efficiency opportunities, and ranking hypotheses for matched-fork A/B verification.
- The audit uses deduplicated usage totals, consistent rewind slices, per-unit transcript lineage, and explicit missing-telemetry reporting.
- The README lists all three shipped skills, and the authoring and eval skills link to the optimization workflow.

## v0.23.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.23.0`. GitHub installs use `plugin-v0.23.0`.

### What changed

- Child unit commands resolve asset roots from the run journal and omit redundant `--assets` and `--workspace` flags. Commands for relocated runs retain the required workspace flag.
- A mismatched explicit `--assets` on `prompt`, `validate`, `done` or `failed` returns a fixable exit 5, leaving the attempt open. Coordinator calls retain the adoption requirement.

## v0.22.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.22.0`. GitHub installs use `plugin-v0.22.0`.

### What changed

- `wf done --stdin` accepts a claimed agent's JSON result, writes its allocated output, validates it and settles it in one command. Fixable validation refusals leave the attempt open.
- Validation, observation records and settlement use one run lock. Late quorum votes retain the existing settlement and usage behavior.
- Agent submission instructions now prefer stdin delivery, reducing separate result-writing and validation turns. File-based `done` and `validate` remain available.

## v0.21.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.21.0`. GitHub installs use `plugin-v0.21.0`.

### What changed

- Removed static shared-prompt splitting and seeding. Prompt templates now use ordinary inline content and `wf.ForkFrom` with `wf.Forked()` for inherited context.
- Direct trajectory forks, cross-model and cross-effort bridges, fork wave warm-up and retry-forking remain supported.
- Updated the authoring skill and coordinator documentation for the simplified prompt delivery path.

### Upgrading

- Remove `{{#shared}}` and `{{/shared}}` markers from templates, keeping their content. Remove `--system-file`, `--split`, the `{system}` custom-launch placeholder, and references to the removed shared-prompt Go APIs. The `--seed-fork` and `--fork-min` options now control bridge sessions.
- Continue active runs or replay old definitions that use shared-prompt syntax with v0.20.0 or the engine version that created them. Migrate templates before upgrading those definitions to v0.21.0.

## v0.20.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.20.0`. GitHub installs use `plugin-v0.20.0`.

### What changed

- Codex headless forks now support writable agents, including upstream trajectory reuse and verifier-driven retry forks. The writable fork launches in the workspace with the state directory added to its accessible paths. Existing session compatibility and cache fallback checks still apply.

## v0.19.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.19.0`. GitHub installs use `plugin-v0.19.0`.

### What changed

- Verifier-driven retry and SendBack/Reject returns can escalate reasoning effort while retaining the declared dispatch on the initial attempt. Authors can choose a lower starting effort or explicit tier and effort ladder.
- Compatible headless retry launches can fork their prior settled session, with fresh-session fallback and cumulative usage accounting.
- The workflow authoring skill covers retry escalation, shared-context cache costs, cross-model prefill, writable-fork limits and efficient evidence gathering.

### Upgrading

- Use `run --escalate-retries=false` or `run --fork-retries=false` to disable either default retry behavior. States can opt out independently.
- The SQLite fold cache is rebuilt automatically for the new retry accounting fields.

## v0.18.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.18.0`. GitHub installs use `plugin-v0.18.0`.

### What changed

- Headless usage records include first-turn input and cache tokens and flag comparable mid-session cache drops above 5,000 tokens. The usage report includes per-unit metrics and warnings.
- Same-model forks are checked against the parent context when comparable telemetry is available. A confirmed miss disables additional seeding and forking for the affected harness, executable and model in the run, using the existing full-prompt fallback.
- Codex multi-call aggregates and invalid cumulative samples are excluded from parity decisions when evidence is insufficient.

### Upgrading

- The SQLite fold cache schema is rebuilt automatically to store the new usage fields.

## v0.17.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.17.0`. GitHub installs use `plugin-v0.17.0`.

### What changed

- `wf drive` warms shared-prompt and direct trajectory-fork groups by starting a first child and releasing its matching siblings on the first streamed response, child exit, or the configured time cap.
- Claude headless children emit partial response events. Codex and Antigravity streams also provide response-start signals.
- Completed seeds and bridges skip the warm-up hold. The driver tracks the warm child across interrupted steps.

### Upgrading

- `--stagger` now sets a maximum warm-up wait, defaults to five seconds, and accepts zero to disable waiting.

## v0.16.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.16.0`. GitHub installs use `plugin-v0.16.0`.

### What changed

- `RetryPolicy.GraphRecovery()` declares that the workflow graph handles agent failures without a coordinator recovery offer.
- The `agent-recovery` lint requires reachable failure routes to lead through a distinct recovery or fallback state capable of delivering an outcome, or a child stop handled by its parent. Composite join rules account for the eligible failure continuations.
- `NoRecovery()` remains a deprecated compatibility alias with the same definition hash and inspection behavior.

### Upgrading

- Existing `NoRecovery()` declarations are subject to the new lint. Use `GraphRecovery()` with an explicit recovery or fallback state, or retain default coordinator recovery.

## v0.15.1

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.15.1`. GitHub installs use `plugin-v0.15.1`.

### What changed

- Git snapshot restore succeeds when the captured branch matches the new repository's default branch. The fix covers bundle and object-store checkpoints, checked-out branches, detached HEAD, and preservation of staged and unstaged changes.

## v0.15.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.15.0`. GitHub installs use `plugin-v0.15.0`.

### What changed

- The authoring skill includes guidance on token and KV-cache efficiency. It covers shared prompt prefixes, trajectory forks, deterministic command and compute work, bounded tool output, and review fan-out.
- The efficiency patterns draw on the completed workflow token analysis and cross-model fork experiments.

## v0.14.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.14.0`. GitHub installs use `plugin-v0.14.0`.

### What changed

- Codex headless launches can copy a shared-prompt seed using `codex exec fork`. The engine checks for CLI support and starts fresh children when the command is unavailable.
- `wf.ForkFrom(upstream)` lets agents, maps, and spawn graphs reuse an exited upstream agent's conversation on a compatible headless harness. For cross-model fan-outs, a one-turn bridge can warm the target model's prompt cache before siblings fork from it.
- `wf.Forked()` exposes a prompt flag for children with inherited upstream context. Prompt authors can omit repeated context while retaining a complete prompt for fresh sessions.
- Usage accounting subtracts inherited cumulative tokens or costs from forked launches and preserves the baseline across an interrupted spawn.

### Upgrading

- Use v0.14.0 or later to drive and replay runs recording trajectory forks. The SQLite fold cache is rebuilt using the new schema. Adding `ForkFrom` or `Forked` can change the workflow definition hash, so verify adoption before switching a held run to a changed workflow.

## v0.13.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.13.0`. GitHub installs use `plugin-v0.13.0`.

### What changed

- Antigravity CLI (`agy`) can run headless workflow children with `wf drive`. The adapter supports canonical headless model IDs, reasoning effort, stream token reports, and subscription-login checks.
- The built-in launch uses Default mode for read-mostly children and Auto for writable children. It honors the headless sandbox option and passes tool rules through AGY settings. The driver treats a turn reporting denied actions as an error.
- The engine checks the CLI version before login and again before spawning a child.

### Upgrading

- Install Antigravity CLI 1.6.0 or later to use the built-in headless adapter. Earlier releases had a concurrent conversation recovery defect.
- Headless AGY model overrides use canonical CLI model IDs or `inherit`. Interactive subagent aliases remain available for interactive dispatch.

## v0.12.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.12.0`. GitHub installs use `plugin-v0.12.0`.

### What changed

- The plugin includes the `super-workflow-eval` skill for checkpoint-based A/B tests. It shows how to fork a baseline and candidate from the same checkpoint, drive both to the same stop boundary, and compare outputs and usage from that slice.
- The skill separates cases used for iteration from held-out cases used to validate a candidate. It covers parameter and model overrides, shape changes, and full-run acceptance checks.

## v0.11.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.11.0`. GitHub installs use `plugin-v0.11.0`.

### What changed

- `wf dev checkpoints` lists recorded world snapshots and identifies checkpoints that could not be restored. On snapshot runs, `wf dev rewind --to before:<state>` selects a checkpoint before the named state. If the state was visited more than once, the command reports the candidate sequence numbers.
- `wf dev rewind` accepts a new breakpoint set with `--halt-before` and repeatable parameter overrides with `--param`. `--to unchanged --dry-run --json` reports the proposed cut without creating a fork.
- `wf outputs` lists accepted state outputs, artifacts from accepted submissions, and settled child yields in journal order. Use `--since-seq` or `--since-rewind` to scope the report. The same flags on `wf usage` report usage for the slice without updating the full-run usage tables.

### Upgrading

- Use v0.11.0 or later to drive or continue forks created with breakpoint or parameter overrides. Their `rewound` records store the overrides and path bases.

## v0.10.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.10.0`. GitHub installs use `plugin-v0.10.0`.

### What changed

- Workflows can attach usage labels to definitions, agents, sub-workflows, maps, and spawn graphs. Agents inherit enclosing labels, and totals count each attempt once even when it has several labels.
- `wf usage --run-id <id>` reports tokens and provider-reported USD costs by label. Add `--json` for per-attempt records. Terminal `next` and `drive` show the summary when usage is available.
- Coordinator accounting subtracts the session baseline. When the baseline is unavailable, the report marks the result partial and excludes the unattributable history. The engine uses provider-reported prices and identifies usage with missing cost data.
- SQLite runs materialize usage in `usage_units` and `usage_by_label`. The engine can rebuild those tables from the run journal.

### Upgrading

- Use v0.10.0 or later to drive and replay runs that record usage snapshots. New usage columns and tables are added to older SQLite runs when needed.
- Adding labels changes the workflow definition hash. Check adoption before changing the definition of a held run.

## v0.9.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.9.0`. GitHub installs use `plugin-v0.9.0`.

### What changed

- `wf.ModelClass()` binds `MODEL_CLASS` to `compact`, `standard`, `frontier`, or `unknown`. Typed prompts can branch with `{{#if MODEL_CLASS is compact}}` or `{{#match MODEL_CLASS}}`.
- The engine records the class for opted-in prompts at issue and handout, so re-fetching and replay use the original classification. Harness adapters can provide the optional `harness.ModelClassifier` capability.
- `wf prompt render --harness <name> --model <id>` previews a class-dependent prompt using the same harness classification as the live renderer. An unresolved class takes the `unknown` case.

### Upgrading

- Use v0.9.0 or later to resume or replay workflows that bind `wf.ModelClass()`. Their instruction and handout records can include `ModelClass`.

## v0.8.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.8.0`. GitHub installs use `plugin-v0.8.0`.

### What changed

- Agent failures with a declared class route can now offer bounded coordinator recovery before taking that route. The coordinator can restart the unit or give up and take the failure route. In a SpawnGraph, dependent units wait while recovery is open.
- Give-up can select a different class with `--class`. The engine checks that it can plan the selected route before recording the answer. Blocked routes retain the cause for `{blockedCause}`.
- Agent rules describe sandbox escalation for GitAuthority operations on a read-only `.git` directory without suggesting a Git command-line flag.

### Upgrading

- Use `RetryPolicy.NoRecovery()` on an agent state whose class route must run immediately. Coordinators driving the new default need to answer recovery offers.
- Use v0.8.0 or later to resume runs that use the new class-route recovery behavior. Their `retried` records can include `ClassRoute` and `BlockedCause`. Existing exhaustion-stop records retain their previous interpretation.

## v0.7.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.7.0`. GitHub installs use `plugin-v0.7.0`.

### What changed

- Headless status preserves settled child stream and process details, reports usage, and makes pauses and recovery offers available as typed data. Transient aborts have a distinct `Aborted` class, and provider limits are classified separately.
- `--halt-before-launch` lets a run pause before agent launch. Breakpoint paths distinguish reused child definitions. Headless dispatch supports additional tool, MCP, and named sandbox or profile controls where the harness supports them.
- The built-in Codex adapter can check subscription login and accepts sandbox and profile configuration. Shell commands can use a caller-supplied wrapper, and the sandbox probe covers macOS.
- Shared prompt cacheability is independent of the run. `wf prompt render --split` exposes shared and run-specific parts, and `wftest` can simulate headless children.
- Template loads and definition digests are cached, and the in-memory journal folds new events incrementally. Authoring adds optional path parameters and capability dispatch hints. Lint and graph reachability checks cover executable commands, assets, fetch coverage, and `ContinueSiblings` paths.

### Upgrading

- Use v0.7.0 or later for runs using the new launch options. Update consumers that switch on failure classes or read headless status before adopting the new output.
- Keep existing replay pins for comparisons. The workspace snapshotter still requires captured links to resolve inside the captured workspace. An escaping link can make a capture unavailable.

## v0.6.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.6.0`. GitHub installs use the plugin tag
`plugin-v0.6.0`. This release adds a headless workflow driver, shared prompt
delivery and Claude seed-and-fork, and refreshes the workflow authoring guide.

### What changed

- `wf spawn --single-shot` claims the unit and sends the whole prompt to its headless child on stdin. Recovery waits for the supervisor to confirm that the process group is gone. The host supervisor supports single-shot mode on Linux and macOS.
- Claude headless stdout logs now contain one JSON event per line.
- `wf.Writable()` selects a writable launch for a headless step. Headless recovery offers can show the CLI's reported end, last tool call, and last message.
- `wf run --subscription-only` scrubs known billing overrides and requires the child's CLI to report a subscription login before launch. It currently supports the built-in Claude launch. Codex and custom launch commands are refused when the flag is set.
- `wf run --headless <harness>` makes every agent unit a headless child. `wf drive` starts those children, answers delegated gates, and pauses when a person needs to decide. It restarts a child that failed to submit only when the child's CLI reported a normal turn end. `wf tail` shows the child's last tool call, message, and reported end.
- `wf spawn` refuses to start a child after the run stops or ends.
- Typed prompts can mark shared instructions with `{{#shared}}`. Compatible single-shot launches deliver them through a system-prompt file and keep run-supplied text and JSON in separate data files. Prompt hashes still cover the whole logical prompt for replay. `wf drive --stagger` controls the wait after starting the first child with a shared prompt in a batch.
- When at least three compatible Claude children share prompt instructions, `wf drive` can start two short turns in a seed session and fork the children from it. The driver tries seed-and-fork, shared system-file delivery, and whole-prompt stdin before falling back to child fetch. Set `--seed-fork=false`, `--system-file=false`, or `--single-shot=false` to disable each approach independently.
- `wf run --child-handle-env NAME` gives each headless child a fresh handle through a caller-chosen environment variable. The journal and `wf status --json` show the handle. Workflow integrations can resolve it to their tool's identifier.
- The authoring skill covers shared prompt parts, writable dispatch, per-visit graph concurrency, paged contracts, and simulation options.

### Upgrading

- Drive runs that used `--single-shot` with an engine that understands its launch records. A single-shot launch records `headless_started` before the child has a PID and again after the supervisor starts it. Update any tools that read Claude headless stdout as a single JSON object.
- Use an engine that understands `--headless` to continue a run started with that option. Older engines ignore the setting and resolve agent families as before.
- Update journal consumers before reading runs that use seed-and-fork. The journal records seed reservations and results as `headless_seeded` events, and forked `headless_started` events name the seed session.

## v0.5.2

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.5.2`. GitHub installs use the plugin tag
`plugin-v0.5.2`. This release adds detached commands on macOS, improves
paged prompt delivery, and records per-visit graph concurrency.

### What changed

- The detached command runner supports macOS through native process groups and kernel process start times. Linux keeps its existing systemd and process-group selection.
- Oversized typed-template `## Output Contract` fences (`ContractJSON` and `ContractTypes`) now spill to run files (`Follow the output contract in this file: <path>`) when they exceed a page, instead of failing with `PromptOverflowError`, and `wftest.PagedPromptsIn(env)` lets simulations and fuzz runs test paged delivery under an explicit `harness.PromptEnvelope`.
- Named workflow binaries now defer post-submission external effects, observations, and snapshots from `wf done` to coordinator `wf next`. A child can submit its result from a smaller sandbox without running the coordinator’s Git operations.
- New runs prefer an installed workspace skills tree over a global default when it satisfies all declared assets. Child commands include the run’s recorded asset root when the run uses a single root.
- `wf.GraphSpec.Parallel` can set a SpawnGraph visit’s concurrency limit at admission without changing the definition hash. The engine records the limit for resume and replay. A zero or negative value uses the builder’s limit.
- Child claims with no session or agent identity on either side no longer emit a mismatch when the harness and root agree. The claim token still binds the unit.

### Upgrading

- Keep the coordinator driving `wf next` after each submission. A successful `wf done` confirms the submission, and the coordinator runs any deferred work.
- Pass `--assets <root>` at startup to select a particular tree. Resumes continue to use the recorded assets.
- Use an engine that supports `GraphSpec.Parallel` to drive runs that record a per-visit limit. Older engines ignore that journal field and use the static builder limit.

## v0.5.1

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.5.1`. GitHub installs use the plugin tag
`plugin-v0.5.1`. This release updates the authoring skill and adds a runnable
`wf.SpawnGraph` example.

### What changed

- **Authoring skill overhaul, `SpawnGraph` docs, and `examples/spawngraph` (sw-tr6z.11).** Overhauled `skills/super-workflow/SKILL.md` and `skills/super-workflow/workflow-checks.md` around coarse goal-driven stages, `Static`/`Map`/`SpawnGraph` primitive selection, immediate inline repair, typed contracts, single immutable `RunAssessment` pipelines, and edge-only external trackers; documented `wf.SpawnGraph` in `docs/proposals/go-api/README.md` and added the runnable `examples/spawngraph` judge-panel example.

## v0.5.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.5.0`. GitHub installs use the plugin tag
`plugin-v0.5.0`. This release adds `wf.SpawnGraph`, removes mid-run Beads
snapshot coupling, improves recovery for Beads writes, and restores pi
model tier defaults. See the upgrade notes for journal and checkpoint compatibility.

### What changed

- **Composite inspection and pi model tiers (sw-tr6z.1).** The engine's definition walkers can inspect all templates in a composite state. Tier defaults now come from registered harness adapters, including pi's declared model tiers.
- **Bounded runtime sub-DAGs with `wf.SpawnGraph` (sw-tr6z.5).** Definitions can declare `wf.NewSpawnGraph` states over allowlisted typed child templates with `GraphBounds` (`MaxNodes`, `MaxDepth`, `MaxExpandRounds`), pure `OnNodeSettled` incremental DAG expansion, upstream-failure drop propagation, `AllSettled`/`AllOK` joins (`wf.GraphJoined`), and `wftest.SubmitNode`/`wftest.FailNode` simulation steps.
- **Beads write recovery (sw-bm1b).** If a Beads write reports a transient lock or timeout, the engine checks whether a keyed effect already took effect before retrying it. When the check confirms completion, it records the issue result so later states can use it. Transient failures during read-only calls still use the unavailable classification.
- **Remove mid-run `.beads` engine coupling (sw-tr6z.6).** Removed `bd`'s embedded-Dolt world snapshotter (`bd/snapshot.go`, `bd/config.go`) and stopped `wf` from auto-requiring a `"bd"` snapshot adapter when `.beads` exists in the workspace; `git` primary-tree snapshots now preserve tracked `.beads` files like linked worktrees while leaving untracked `.beads` runtime state out. Removed the `bd --sandbox` `PATH` shim (`wf/sandbox_shim.go`), `EffectContext.SandboxBin`, and `--sandbox-bin` in `shell`; `bd/runtime.go` continues to enforce `EffectContext.Sandboxed` directly via `--sandbox` and stripped environment. Removed `wf/tracker_rules.go`, dropped the tracker-items clause from `wf.RulesForAnyAgent`, `wf.RulesForSpawnBrief`, and `wf.RulesForThisRun`, and removed `writesTracker` `bd` special-casing in `wf/lint_sound.go`. `docs/proposals/go-api/bd` CRUD, metadata, dependency, and `Check` operations remain intact for edge and `herdr-graph` marking.

### Upgrading

- **`wf.SpawnGraph` journal records (`sw-tr6z.5`).** Runs that enter a `wf.NewSpawnGraph` state emit two new journal record kinds — `graph_expanded` (`wf.JournalGraphExpanded` / `wf.GraphExpandedData`) and `graph_node_dropped` (`wf.JournalGraphNodeDropped` / `wf.GraphNodeDroppedData`) — and may populate optional `Tier` and `Family` fields on `wf.ChildSpawnedData`. Reading, replaying, or rewinding a run that uses `SpawnGraph` requires an engine/reader built from this release or later (older readers reject unknown `JournalKind` values with `ErrCorruptJournal`); runs without `SpawnGraph` states emit no new record kinds and remain unaffected.
- **Old checkpoints carrying a `"bd"` adapter snapshot (sw-tr6z.6).** Because `bd.Runtime` no longer implements `wf.WorldSnapshotter`, `ForkSnapshot` and `RewindInto` refuse legacy checkpoints whose `WorldSnapshotData.Adapters` records a `"bd"` entry with `wf.ErrUnavailable` (`snapshot adapter "bd" unavailable`). Use the prior engine release (`v0.4.33`) to rewind or fork those checkpoints, and keep the current `superpowers-wf` pin for definitions that mutate the tracker mid-run.
- **`EffectContext.SandboxBin` and `wf.WriteSandboxShim` removed (sw-tr6z.6).** Callers referencing `EffectContext.SandboxBin`, `wf.WriteSandboxShim`, `wf.SandboxStorageOverride`, `wf.SandboxEnv`, `wf.SandboxArgv0`, or `wf.ErrNoSandboxShim` should remove them: `bd/runtime.go` enforces `EffectContext.Sandboxed` directly via `--sandbox` (keeping only `PATH` and `HOME`) without a `PATH` shim.
- **Tracker guidance constants (sw-tr6z.6).** `wf.RulesForAnyAgent`, `wf.RulesForSpawnBrief`, and `wf.RulesForThisRun` no longer carry the tracker-items clause; definitions that still drive `bd` mid-run should put any tracker policy in their own prompt text.

## v0.4.33

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.33`. GitHub installs use the plugin tag
`plugin-v0.4.33`. New runs keep their journal in a per-run SQLite database
(`run.db`) with a disposable cache of the folded state; existing
`journal.jsonl` runs keep working. The engine module now depends on the
pure-Go `modernc.org/sqlite` (no CGO). `bd.DepAddBatch` wires several
blockers in one call. Read Upgrading.

### What changed

- **Per-run SQLite store (`run.db`) with disposable materialized state cache (sw-pmvy).** New runs created by `FileJournal` now store their append-only event log, indexed lookup columns, and a disposable materialized fold cache (`store_meta` + per-instance `instances` table) in `<dir>/runs/<run-id>/run.db` using embedded pure-Go SQLite (`modernc.org/sqlite`, WAL mode, `synchronous=FULL`, zero CGO). Writer serialization remains on `<dir>/runs/<run-id>/lock` and `lock.gate`, while WAL gives lock-free snapshot reads and atomic multi-instance cache updates. On steady-state `status`, `next`, `prompt`, `heartbeat`, `validate`, `done`, and `may-end-turn` calls, the engine loads only the cached state plus any tail events beyond `cached_seq` and updates only dirty instance rows, replacing $O(N)$ full-journal reads and folds with $O(\Delta)$. Hot lookups (effect deduplication, liveness stats, unit history, prompt fetch hash, artifact paths, and recorded provenance) query SQLite indexes directly instead of scanning all records. Bumping the cache schema version or changing the definition or path roots automatically discards and rebuilds the cache from `events`; opening a `run.db` with a higher `format_version` refuses with `NewerFormat`. Legacy `<dir>/runs/<run-id>/journal.jsonl` runs remain readable and appendable in place.
- **`bd.DepAddBatch` wires multiple blocking dependencies in one bulk `bd` call (sw-50q).** `bd.DepAddBatch(key, dependent, blockers)` adds all missing `blocks` edges in a single `bd dep add --file - --no-cycle-check` invocation (which still runs one whole-graph cycle check before commit) and appends all missing reason lines in at most one `bd update --description` call, instead of four `bd` invocations per edge. `Check` reads `dependent` once and reports `EffectDone` only when every blocker and non-empty reason line is present.
- **`wf.Tool.Stdin`.** `wf.Tool` gains an optional `Stdin []byte` field so adapter CLI calls can pipe structured payloads to subprocesses without temporary files.

### Upgrading

- **External tools that read `<run dir>/journal.jsonl` directly (sw-pmvy).** New runs write `<run dir>/run.db` (plus SQLite WAL sidecars `run.db-wal` / `run.db-shm` while open) rather than `journal.jsonl`. Go callers should read runs through `wf.ReadJournal` / `wf.ReadJournalWithRoots` (which handle both `run.db` and legacy `journal.jsonl` transparently); scripts and CLI consumers should use the `journal <run>` subcommand to stream JSONL records. Existing `journal.jsonl` runs continue working unchanged without migration.
- **New pure-Go module dependency.** `docs/proposals/go-api/go.mod` now depends on `modernc.org/sqlite` (pure Go, no CGO, cross-compiles to `darwin/arm64` and `linux/amd64` with `CGO_ENABLED=0`). Workflow repositories importing the engine module should run `go mod tidy` on upgrade.

## v0.4.32

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.32`. GitHub installs use the plugin tag
`plugin-v0.4.32`. This release runs edge effects and inline commands outside
the run lock, under a per-intent lock, and adds a deterministic test of the
work each verb does under the lock. Read Upgrading.

### What changed

- **Edge effects and inline `DetachNone` commands run outside the per-run lock (sw-sojf).** Previously, `Apply` for every external edge effect and every `DetachNone` `Command` state ran while the caller held the run's exclusive `flock`, blocking concurrent `prompt`, `validate`, `heartbeat`, `next` and unrelated `done` calls for the duration of the external command. The engine now records `effect_intent`, acquires a per-intent exclusive `flock` on `<run dir>/effects/<seq>.lock`, releases the per-run lock for `Apply`, and re-acquires the run lock to record `effect_result`. While an intent lock is held by a live process, other callers driving the same intent wait on it rather than running crash recovery, `settle` refuses to resolve a live intent, `status` reports the intent as in flight, and a concurrent world snapshot reports unavailable. If the owning process dies, the OS releases the intent lock and normal crash recovery runs on the next call.

### Upgrading

- **Adapters can no longer assume the per-run lock is held during `Apply` (sw-sojf).** Because the run lock is released around edge-effect and `DetachNone` command `Apply` calls, unrelated instances in the same run can advance or run their own effects concurrently while an `Apply` is in flight. A third-party adapter or tool that mutates shared per-run or external state and relied on the engine's run lock for mutual exclusion must synchronize that resource itself.
- **Transient `effects/<seq>.lock` files in the run directory.** The engine creates `<run dir>/effects/<seq>.lock` while an effect or inline command is in flight and removes it when the intent settles. Tools that inspect, diff, or archive a run directory should treat `effects/` as transient lock state alongside `lock`, not durable journal history.

## v0.4.31

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.31`. GitHub installs use the plugin tag
`plugin-v0.4.31`. This release lets rendered result schemas state lower
bounds. No definition hash or journal shape changes for a definition that
uses no new tag.

### What changed

- Result schema exports and rendered contracts support `minlen` on strings
  and string-array items and `minimum` on numeric fields. Numeric bounds
  retain their JSON precision. Use a submission check to enforce lower
  bounds on live agent results.

## v0.4.30

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.30`. GitHub installs use the plugin tag
`plugin-v0.4.30`. This release gives an `OnFailureAs` route's target the
failure's cause, adds typed commit and branch bindings for templates, builds
every child process's environment in one place (headless children, `gh`,
`bd` and others now drop git's repository selectors), gives `next` one typed
status, adds an advisory late-refusal lint note, and documents what a key
promises on each recovery path. The journal gains one optional field. Read
Upgrading.

### What changed

- **What a key promises is stated in one place (sw-cqnr).** The engine guide
  has a new section, "What a key promises, and what recovery does", under
  "Your own adapter and exactly-once effects". It says what a key, the
  Idempotent mark and `NonIdempotent` each promise, how each journaled outcome
  reads (landed, may have landed, never ran), and what the engine does next
  for an edge effect and for a Command after a clean result, a failed,
  unavailable, uncertain or refused one, a timeout and a crash with an open
  intent. The rule was spread over several releases' notes; the guide's
  earlier paragraphs now point at the section. No behaviour changes.
- **The in-tree adapters' outcomes are pinned by a test (sw-cqnr).**
  `TestAdapterResultClasses` makes each of `bd`, `gh`, `git`, `shell` and
  `fsx` answer an `Apply` in each way it can, and asserts the outcome the
  engine journals and whether the call that writes was started. It records
  one known gap without changing it: the `bd` adapter classes a failed write
  whose message names a lock or a timeout as `unavailable`, which the engine
  applies again with no check. `bd.create` is the op that can file a
  duplicate that way; the other `bd` writes read the bead first and write
  only what differs.
- **`next` has one typed status, and its turn instruction is rendered from
  it (sw-1s91).** A `next` result now has exactly one status from a closed
  set (`wf.NextStatuses`: `ended`, `stopped`, `held`, `person`, `settle`,
  `choose`, `recheck`, `blocked`, `stalled`, `recovery`, `offers`, `freed`,
  `wait`, `idle`), read with `NextResult.Status()`. Each status has one row
  in one table (`wf/next_status.go`): whether it asks the coordinator to go
  on or to report and end (`NextStatus.Turn()`), the sentence `next` prints
  for it, and whether the "continue driving" reminder follows. The `next`
  renderer, the bootstrap's turn rule, the Stop hook's continuation line,
  the handoff receipt line and the prompts of the stopped, waiting and wait
  instructions all take their sentences from that file, and a test refuses a
  second copy elsewhere in the package. `may-end-turn` allows a turn end on
  the run's own state only for a status whose row says end. The text `next`
  prints is unchanged, byte for byte.
- **`next --json` carries the status.** Each element of the array has a new
  `status` field, the status of the whole hand-out, the same on every
  element; an empty array is `idle`. The field is additive.
- **Lint notes a late refusal that only ends the run (sw-xtwp).** `lint`
  prints a `late-refusal` note for a command state that runs after an agent
  state, decides between next states, and sends one of its results into a
  stopped or stalled terminal with no path back to an agent it is downstream
  of: no `SendBack` edge and no loop through a repairing agent. The agent's
  turn has ended, a command cannot raise `wf.Reject`, and so the refusal can
  only stop the run. A compute is noted for its exhausted, stalled and routed
  edges only where the definition set `Returns(wf.Const(0))`. The note names
  the state, the nearest upstream agents and the edges. It is advisory: `Lint`
  and `LintServed` are unchanged, and no definition fails on it. It appears in
  `Def.Notes()` and in `lint` output after `ok`.
- **Typed bound revisions in prompt templates (sw-9x6q).** `wf.BoundCommit`
  and `wf.BoundBranch` validate scope values as full Git object IDs and branch
  names. Use bare template placeholders in prose and let the renderer write
  the code spans. `wf prompt check` now validates literal typed bound values,
  including `wf.BoundPath`. Bounds with scope placeholders are validated when
  the agent unit is issued.
- **An `OnFailureAs` route gives its target the cause (sw-478p).** A failure
  that took a state's Blocked route through `OnFailureAs(wf.Uncertain,
  wf.Blocked)` reached its target without the reasons as `{blockedCause}` /
  `wf.BlockedCause`, which v0.4.29 set only for the Blocked class. A
  workflow that tells a failed write from an agent's report by the cause read
  an Uncertain write as neither. The refusal now records the class whose route
  it took (`RefusedData.RoutedAs`), and a failure routed as Blocked sets the
  target's cause as a Blocked one does.
- **One table of dropped names, one function (sw-8fdr).** The new
  `childenv` package holds every inherited name a child does not get and
  `childenv.For(kind, environ)`, which builds a child's environment for a
  kind of child. The git adapter and the shell adapter each kept a list of
  their own, with different contents; both are gone. What they drop is
  unchanged: a workflow command (`childenv.Command`) runs without the twelve
  selectors `shell.Run` dropped, and the git adapter's calls
  (`childenv.RepoGit`, and `childenv.RepoProbe` for the writable probe)
  without the names they dropped. `GIT_CONFIG_*` still reaches a shell
  command, and `GIT_NAMESPACE` still reaches the git adapter's git.
- **The remaining process starts drop the selectors.** A headless agent
  child and its preflight checks, `gh`, `bd` outside a sandbox, a `dev
  manufacture` world action and its fixture copy, and `systemctl` now run as
  `childenv.Command`: without `GIT_DIR`, `GIT_WORK_TREE`,
  `GIT_IMPLICIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_OBJECT_DIRECTORY`,
  `GIT_ALTERNATE_OBJECT_DIRECTORIES`, `GIT_COMMON_DIR`, `GIT_NAMESPACE`,
  `GIT_PREFIX`, `GIT_GRAFT_FILE`, `GIT_SHALLOW_FILE` and
  `GIT_REPLACE_REF_BASE`. They used to inherit all of them, so an engine
  started from a git hook handed its agent children the hook's repository.
  Identity, credential, transport and config variables still pass.
- **`wf.Tool.Child`.** `wf.RunTool` builds every tool's environment with
  `childenv.For(Tool.Child, os.Environ())`, then applies `UnsetEnv` and
  `Env` as before. The zero value is `childenv.Command`.
- **The engine started again keeps everything.** The detached runner, its
  double fork and its `systemd-run` unit are `childenv.Engine`: nothing is
  dropped, and the runner builds its command's environment itself, as
  before.
- **A gate on process starts.** `TestChildEnvGate` fails when non-test
  engine code builds a process (`exec.Command`, `exec.CommandContext`, an
  `exec.Cmd` literal, `os.StartProcess`, `syscall.Exec`, `syscall.ForkExec`,
  `syscall.StartProcess`) in a declaration that does not call
  `childenv.For` once per start. Its exception list is empty.

### Upgrading

- **New journal field.** `RefusedData.RoutedAs` (an outcome class, omitted
  when zero) on a `refused` record whose route came from `OnFailureAs`. A
  journal written by v0.4.29 has none, so on replay its alias routes carry no
  `{blockedCause}`, as they did.
- **A headless child, a `--headless-cmd` launch, a world action or a `gh` or
  `bd` call that relied on an inherited `GIT_DIR`** (or another of the twelve
  names above) now acts on the repository of the directory it runs in. Name
  the other repository in the command's own argv, for example `git -C <dir>`
  or `git --git-dir=<dir>`. A selector line in the state-dir env file is
  dropped for these children too, as it already was for shell commands and
  the git adapter.
- **A workflow's own adapter that calls `wf.RunTool`** gets
  `childenv.Command`'s environment unless it sets `Tool.Child`. Set
  `Child: childenv.Engine` for a tool that must inherit everything, or pass
  the one variable it needs in `Tool.Env`.
- **`next --json` gains `status` (sw-1s91).** A program that decodes `next
  --json` strictly, refusing unknown fields, must accept `status`. The
  exported constants `NextNothing`, `NextFreed` and `NextMore` keep their
  names and values.

## v0.4.29

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.29`. GitHub installs use the plugin tag
`plugin-v0.4.29`. This release lets a definition send one failure class
through each state's route for another (`Def.OnFailureAs`), and lets
`wftest`'s fuzzer draw values from an enum described with `Enum.Describe`.
A definition that uses neither is unchanged, hash included.

### What changed

- **`Def.OnFailureAs(class, as)` (sw-478p).** A definition can send a failure
  class to each state's own route for another class, not to one shared target
  as `OnFailure` does. `OnFailureAs(wf.Uncertain, wf.Blocked)` gives every
  state with no `Uncertain` route of its own an `Uncertain` edge to its
  `Blocked` route's target, with that route's effects, labelled `uncertain as
  blocked: <the Blocked route's label>`. The route may be the state's own or
  the definition's `OnFailure(wf.Blocked, ...)` default. A keyed effect that
  crashes past the v0.4.28 bound then goes where the state sends a blocked
  one, instead of waiting for manual verification. States that route
  `Uncertain` themselves keep their route; a state with no `Blocked` route
  gets none.
- **The fuzzer draws a described enum (sw-7tuq).** `Enum.Describe` adds
  `anyOf` const branches beside `enum`, and wftest refused any `anyOf`, so a
  workflow that described an enum and fuzzed it failed with `unsupported schema
  keyword "anyOf"`. The sampler now accepts exactly that shape: each branch a
  `const` with an optional `description`, one per enum value in order. It draws
  from those values. Any other `anyOf` stays unsupported.

### Upgrading

- **Opt-in, per definition.** A definition that does not call `OnFailureAs`
  is unchanged and keeps its hash. One that does gains an edge on each state
  it applies to, so its hash moves: declare a `Migration` for held runs.
- **Misuse is a build problem.** `OnFailureAs` with `Accepted` on either side,
  with the same class twice, or after the definition was used is reported by
  `Lint` as a `RuleBuild` problem. A later call for the same class replaces
  the earlier one.

## v0.4.28

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.28`. GitHub installs use the plugin tag
`plugin-v0.4.28`.

Crash recovery no longer re-applies an effect without limit. Three recovery
paths still did after v0.4.25: a keyed command whose Check answers not done,
a detached command stepped down to run in-process, and a keyed edge effect.
The journal gains one field and more `effect_intent` records. Read Upgrading.

### What changed

- **Crashed applies are bounded on every recovery path (sw-m6da).** An effect
  whose apply stops its coordinator every time used to be applied again on
  each recovery, under the same seq and with nothing journaled, in three
  cases: a keyed command whose Check answers not done (the shell runtime
  answers not done for every keyed command, so this was every `.Key(...)`
  command, and an `.Idempotent()` one after its free re-run); a detached
  idempotent command stepped down to run in-process; and a keyed edge effect
  whose Check answers not done. Now every apply inside the coordinator after
  an effect's first is journaled first as a fresh `effect_intent` whose
  `Rerun` names the open one with `Inline` set, and no apply repeats a seq.
- **One free re-run, then Uncertain.** The new `Rerun.Crashed` counts the
  applies of the chain that ended with the coordinator stopped. An open
  intent with `Crashed` 0 (or no `Rerun`) is applied once more: an
  idempotent command with no Check, a keyed command or edge effect when its
  Check answers not done. An open intent with `Crashed` 1 is not applied
  again: Check is asked once more, done settles it, and anything else is
  Uncertain. The bound is an engine constant, not an option.
- **A stepped-down re-run is no longer applied under its own seq.** Once the
  dead launch's process group has ended it journals an Inline intent with
  `Crashed` 0 and applies that, so an open stepped-down intent always means
  "still waiting". It gets one free re-run like any other in-process apply.
- **The count belongs to one chain.** An `effect_result`, a settlement, a
  failed attempt or a new visit starts a new one, and a crash chain spends no
  Retry attempt. The re-issue after a not-applied settlement starts fresh.
  The detached ladder (dead launches stepping down a mode) is unchanged.
- **`wftest.Check` covers the bound.** The sustained `effect-uncertain` run
  now covers every keyed command and every keyed edge effect (it covered
  inline idempotent commands only), through the new
  `StateView.KeyedEffectKinds`. A detached command under an effect runner is
  still left out and still reported as `fixture-gap` when targeted.

### Upgrading

- **New journal field.** `EffectRerun.Crashed` (an integer, omitted when
  zero) on the `Rerun` of an `effect_intent`. No record kind is added.
- **More `effect_intent` records, and effect ids move.** A recovery re-apply
  of a keyed command or keyed edge effect now appends an `effect_intent`
  (`Rerun: {Of, Reason, Inline: true, Crashed: 1}`) where it used to reuse
  the open one; an edge effect's keeps the open intent's `Index`. A re-run
  stepped down to `none` appends two: its own waiting intent, then the
  Inline one (`Crashed` omitted) it is applied under. The `effect_result`,
  the `effects/<seq>.*` files and the manual verification name the newest
  seq.
- **What a workflow sees at the bound.** The state's `OnClass(Uncertain)`
  route (its own or the definition default), with no attempt spent; a state
  with neither waits for manual verification until `settle`. A keyed shell
  command used to re-run until it got through, so a state that relied on
  that now needs a route or a person. In the superpowers-wf workflow: status
  snapshots, scope usage and coverage-precheck continue; scope-grade-workspace,
  sweep-intent, roast-write-findings and roast-write-report re-check; the
  suite step at four sites is not-measured (tracked there as sw-y1sf).
- **A route back to the same state is the workflow's loop.** Each visit is a
  new chain with its own free re-run, so an Uncertain route that returns to
  the state it left repeats for as long as the command keeps stopping its
  coordinator. `wftest.Check` reports it as `loops-unbounded` at that state
  unless a visit cap or another route ends it, and it now looks at every
  keyed command and keyed edge effect.
- **Held runs.** No hand migration. A run held with an open Inline re-run
  written by v0.4.25 to v0.4.27 has no `Crashed`: it reads 0 and gets one
  more free re-run. An open stepped-down re-run is applied once more, under
  a fresh Inline intent with `Crashed` 0. An open keyed command or edge
  effect intent with no `Rerun` is applied once more when its Check answers
  not done. A run that is looping today stops within two recoveries (a
  looping stepped-down re-run within three: the journal cannot tell it from
  one still waiting, so its new Inline intent keeps the free re-run) and
  then takes its Uncertain route or waits for a settlement. `settle` takes
  the newest seq, so an operator holding an older seq is refused; take the
  id from the current manual verification. An older engine ignores `Crashed`
  and would re-apply such an intent, so do not downgrade a run that has one.

## v0.4.27

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.27`. GitHub installs use the plugin tag
`plugin-v0.4.27`.

Paged prompts become one flat feed. The page-one manifest, reference pages,
the `read` verb and per-page codes are gone; the child repeats one command.
The journal's prompt packet changes shape and public API is removed. Read
Upgrading.

### What changed

- **A paged prompt is one flat feed (sw-lo47).** The engine renders the whole
  prompt (inputs in place, then the finishing rules and commands) and cuts it
  into pages. The child runs its `prompt` command again for each page; the
  engine holds the cursor, and the last page says the text is complete. A
  request after the end prints the last page again.
- **Page framing is constant.** Every page ends with the command to repeat and
  the unit's `failed` command. Page one used to carry a contract with one
  command line per reference input and four more, so whether it fit depended
  on the number of inputs and the length of every path. Fit now depends on
  those two commands alone.
- **Pages end at the largest boundary that fits.** A page ends before a
  heading, else at a blank line, a line break, a sentence end or between
  words, searched in the back half of the page. Prose wraps between words.
  Only a prose word that alone exceeds a page is cut inside. A command line,
  a code span, a single-quoted shell word and a fenced block are never
  wrapped or cut.
- **A data value that fits no page is a file.** A labelled data block (an
  untrusted template value or `@json`) and a text prompt's bound value that
  fit no page are written raw under the run's directory, at
  `prompt-files/<unit>/attempt-<n>/<nnn>.txt` (`.json` for `@json`), and the
  page names the file by its absolute path on one line. The name is minted,
  the packet records the file, and a re-read or a resumed run serves the same
  path and bytes. A data block is no longer cut across pages with its fence
  repeated on each. Nothing else goes to a file.
- **An author's fenced block that fits no page is refused, and noted ahead.**
  The refusal is a `wf.PromptOverflowError` that names the block, settled
  `blocked` at the unit's first fetch. Lint has a new note, `author-fence`,
  for a closed fenced block larger than a page in inline prompt text or a
  typed template's sources, and `wf prompt check` prints it for a template
  with file and line (diagnostic code `fence-too-large`). The note fails
  neither.
- **A value cannot fence the finishing commands.** What the engine writes
  after the rendered prompt is read apart from it, a fence that is never
  closed is not a block, and the finishing commands close the last page as
  lines of their own.
- **Re-reading a page.** `prompt --page N` serves page N again and moves the
  cursor there. It replaces fetching pages in any order. Every page prints
  the form as `<the repeat command above> --page N`; the page flag is the one
  addition to a printed command the engine asks for.
- **Coverage is recorded, and `done` is accepted.** The engine records how
  far each attempt's feed was served. `validate` and `done` do not look at
  it, as before.
- **A paged run warns about its framing when it starts.** A run whose page
  framing or finishing commands cannot fit a page of the 3 KiB fallback
  envelope journals one `degraded` record, kind `paged framing`, and goes
  on. The refusal at a unit's first fetch stays the guard, for that run and
  for a prompt holding a piece that must stay whole and fits no page.
- **`wftest` fetches the feed as a child does.** Before a `Submit` or `Fail`
  in a `PagedPrompts()` simulation the subagent repeats the fetch until the
  last page, through the engine code the CLI uses. `wftest.Fuzz` and
  `wftest.Check` now run a `PagedPrompts()` simulation paged and do the
  same; they used to ignore the option.

### Upgrading

- **The `read` verb is removed**, with `prompt --code` and `read`'s `--ref`,
  `--page` and `--code`. `prompt --page N` remains and now moves the feed's
  cursor; without it `prompt` serves the next page, not page one.
- **Journal: the prompt packet changes shape.** In `prompt_fetched`, `Packet`
  gains `Feed` (1 for a flat feed) and `Files` (the files its pages name:
  run-relative path, bytes, digest), and loses `Codes` and `References`. The
  record loses `Reference`. `Page` is now written on every fetch that moves
  the cursor, including a page already served, and the cursor is the `Page`
  of the unit's latest record. A run's directory gains `prompt-files/` and no
  longer gets `prompt-inputs/`.
- **A run held under the earlier shape resumes.** The fold accepts an earlier
  packet and counts none of its pages. The unit's next `prompt` builds a flat
  feed and serves page one; the unit keeps its claim and attempt. A child
  that was in the middle of the earlier pages holds continuation commands
  that no longer parse (`--code`, `read`): they exit 2, and the plain
  `prompt` command of its brief starts the feed. A unit that had fetched
  everything and only has `validate` or `done` left is unaffected. Status
  shows no coverage for a unit whose packet is of the earlier shape.
- **`wf.Reference` is deprecated and does nothing.** It returns its input
  unchanged and ignores `required`: the value is carried in the prompt, or
  in a file when it fits no page. Pass the input itself. A typed template
  refuses an input wrapped in it, as since v0.4.26.
- **Go API removed:** `PromptPageRequest.Code` and `.Reference`,
  `PromptPage.NextCode`, `PromptPacket.Codes` and `.References`,
  `PromptReference`, `PromptFetchedData.Reference`,
  `PromptOverflowError.Reference`, `FetchCoverage.References` and
  `ReferenceCoverage`. `FetchCoverage.RequiredComplete` is deprecated; read
  `Prompt.Complete`. `PromptPageRequest.Page` 0 now means the next page.
  `PromptOverflowError` gains `Block` and `BlockLine`. New: the degraded
  kind `DegradedPagedFraming`, the lint rule `RuleAuthorFence` and the
  template diagnostic code `prompttmpl.FenceTooLarge`.
- **`wftest`:** `Fetching` takes page numbers (`Fetching(2, 2)`), and
  `wftest.Pages` and `wftest.Fetch` are removed.
- **Status text:** a unit's coverage reads "N of M prompt pages fetched"
  (it was "required pages fetched").
- **An engine with no `RunDir` refuses large fenced values it used to
  page.** It has nowhere to write a file, so a data block, or a bound value
  the prompt fences, that fits no page is a `PromptOverflowError` settled
  `blocked`. Remedy: set `EngineOptions.RunDir` so the value goes to a file,
  or make the value smaller than a page. The CLI and `wftest` always have a
  run directory. A large bound value that stands in a sentence is still
  carried in the feed as text.
- **A large fenced block in a prompt blocks a paged unit.** The earlier
  pager cut it at line breaks. Shorten the block, or put its content in a
  file and give the path. `lint` and `wf prompt check` note such blocks.
- **A definition that routes on `FetchCoverageOf`** reads one page set, the
  feed. A value that moved to a file is not counted: the engine does not see
  the child read it.

## v0.4.26

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.26`. GitHub installs use the plugin tag
`plugin-v0.4.26`. This release pins a typed prompt's model variant to the
offer a child claimed (sw-e5xn slice 2b). Typed instruction and hand-out
records gain optional target facts; definitions without typed templates are
unaffected. Read Upgrading.

### What changed

- Typed prompt templates can select the resolved child model family with
  `#match @model` and capability class with `#match @class`. The variant
  follows the offer's claim on fetch and replay. An inherited or unknown
  model uses the template's default arms.

### Upgrading

- The engine records optional `TemplateTarget` facts on typed
  `instruction_issued` records and each `handed_out` record's `Spawn`. Journal
  consumers should keep these facts with the offer's claim token. A present
  target with empty selectors pins the default. An older offer without a
  target falls back to its recorded issue target, or the default when the
  issue has no facts. An already recorded prompt packet keeps its bytes.
  The runtime facts do not change the definition hash. When eligible offers
  have different targets, a first fetch must specify `--claim`.
- `wf.Reference` is a permanent check error in typed prompt templates.
  Put large inputs in files and pass their paths.

## v0.4.25

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.25`. GitHub installs use the plugin tag
`plugin-v0.4.25`. This release closes two engine loops that never ended: an
idempotent command whose apply stops its coordinator, and a unit whose prompt
the engine refuses to build before any child claims it. The journal gains one
field and records refused first fetches. Read Upgrading.

### What changed

- **Crash re-runs of idempotent commands are bounded (sw-le3n).** Recovery
  used to re-run an open `.Key(...).Idempotent()` command intent under the
  same seq with nothing journaled, so a command that stopped its coordinator
  on every apply looped forever. Recovery now re-runs it once, free, as a
  fresh `effect_intent`; if that re-run is found open in turn, the Key's
  Check decides: done settles it, not done re-applies, unknown is Uncertain
  (the state's `OnClass(Uncertain)` route, else manual verification).
  `wftest.Check` no longer reports `loops-unbounded` for such a command.
- **Loop findings name the open effect's state.** A `wftest` liveness or
  `loops-unbounded` finding whose journal ends in an open `effect_intent`
  is filed at the state that owns the intent, not at the last instruction's
  state or the definition's name.
- **Uncertain applies to every command.** The inspection no longer marks the
  Uncertain class inapplicable for an idempotent command, so coverage asks
  for its route like any other command's. `wftest.Check` adds a sustained
  `effect-uncertain` coverage run for each inline idempotent command, which
  reaches that route through the second recovery's Check.
- **An engine refusal before the claim is an outcome (sw-da2h).** A unit
  whose prompt the engine refuses to build at its first fetch was handed
  out without end: the failed fetch journaled nothing, `failed` needs a
  claimed unit, and nothing expires before the claim. Two refusals now
  settle the attempt, because any child would get the same one: a paged
  page that cannot fit the fetching child's envelope, and a definition
  error found while building the prompt. The fetch claims the unit for the
  fetching child and fails the attempt `blocked` with the refusal as its
  reason, skipping any backoff schedule, so the state's Blocked route (or
  the recovery offer) decides. A render that journals its own failure
  (an off-candidates prompt selector, for one) was already settled; the
  fetch now drives the run past it at once. The child gets
  `wf.PromptRefusedError`; through the CLI it exits 5, is told the attempt
  is spent and ends its task.
- **Transient faults are not refusals.** An I/O error while building the
  prompt (a result directory that cannot be created, a prompt file that
  cannot be written) records nothing, as before: the unit stays handed and
  is offered again. An absent child is still offered again without end.
- **Typed page overflow.** A paged prompt that cannot fit its envelope is
  refused with `wf.PromptOverflowError`: unit, reference (if any), page,
  framing bytes, envelope and overflow per bound.
- **No fit check at hand-out.** The envelope belongs to the fetching child:
  the CLI derives it from the child's own harness and environment, which
  `next` cannot see, and a headless child may run another harness. A check
  in `next` would either guess and wrongly settle a unit its child could
  fetch, or use the largest envelope and catch little. Settling at the
  first fetch caps the cost of an unfit prompt at one child spawn.

### Upgrading

- **New journal field.** The crash re-run's `effect_intent` carries
  `Rerun: {Of: <open intent seq>, Reason, Inline: true}` (`Pid` and `Pgid`
  are zero). `Inline` is new and omitted when false; no record kind is
  added. Events show it as `re-run of effect <seq>`, and `status` does not
  list it as a dead detached launch.
- **Held runs.** A run held with an open idempotent command intent written
  by an earlier engine has no `Rerun` on that intent, so the first recovery
  after the upgrade takes the one free re-run and journals the new intent;
  only if that re-run is also found open does the Check decide. A re-run of
  a dead detached launch (`Rerun` without `Inline`) recovers as before.
  An older engine reading the new record ignores `Inline` and treats the
  intent as a dead-launch re-run, so do not downgrade a run that has one.
- **Journal shape (refused first fetch).** No new record kinds or fields. A
  first fetch refused for page overflow now appends `attempt_started` (the
  fetching child's claim, with no lease), then `refused` of class `blocked`
  whose reason is the overflow's text, then whatever the Blocked route takes
  (a definition error found there appends the `refused` halt instead).
  Before, it appended nothing. Such a `refused` never follows a
  `backoff_scheduled`.
- **Held runs (overflowing prompts).** A run already looping on an
  overflowing unit settles the next time a child fetches it with this
  binary: the unit leaves the hand-out loop and takes its Blocked route.
  Other runs are unchanged.

## v0.4.24

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.24`. GitHub installs use the plugin tag
`plugin-v0.4.24`. This release fixes two gaps in typed prompt templates and
documents a v0.4.23 change to issued inputs. Definitions that do not use
typed templates keep their hash and journal bytes.

### What changed

- **Typed paths in templates (sw-k9vn).** `wf.BoundPath(name, template)`
  binds a scope-substituted path as a typed path, so a template renders it
  as an escaped code span and a path holding a backtick no longer fails
  placement. Write `{{report}}` without backticks around it.
- **The typed Submission keeps its worktree warning (sw-9slu).** A result
  file left in a worktree stops its removal; v0.4.23's typed Submission
  omitted that sentence.

### Upgrading

- Since v0.4.23, typed prompts omit absent optional keys from `Inputs` in
  issued instructions and prompt-fetch responses. Check key presence to
  distinguish an absent input from a present input with an empty value.
  Legacy prompts retain their existing `Inputs` behavior.

## v0.4.23

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.23`. GitHub installs use the plugin tag
`plugin-v0.4.23`. This release wires typed prompt templates into agent
states. Definitions that do not use them keep their hash and journal bytes.

### What changed

- **Agent states can take a typed prompt template (sw-e5xn, slice 2a).**
  `wf.PromptTemplate(path, inputs...)`, with `.Section(name)`, and
  `wf.PromptTemplateFor(selector, file, sections, inputs...)` declare a
  `.tmpl.md` prompt under the assets root. The template's include graph is
  part of the definition's asset hash and replays from the captured bytes.
  Inputs reach the template typed, with presence kept apart from empty, false
  and null; nothing is guessed by case or position.
- **Slots and contracts.** `{{@inputs}}`, `{{@artifacts}}`, `{{@contract}}`
  and `{{@submission}}` are filled by the engine; a slot the template leaves
  out is appended in that order. The contract is printed once, as JSON
  Schema or as compact types, and carries field meanings from a
  `description:"..."` struct tag and value meanings from `Enum.Describe`.
  A result field with no description is a lint warning.
- **`wf prompt check`, `list` and `render`** inspect templates without a run.
  An offline render reports `{{@submission}}` and `{{@artifacts}}` as
  unresolved unless it is given a preview context; it never prints a command
  that was not issued.
- **Paged delivery keeps data blocks intact.** A long data block split across
  pages repeats its labelled fence on each page.

### Upgrading

- Template inputs cannot yet be delivered by reference, and `#match` on
  `@model` or `@class` is refused at check; both arrive with the per-offer
  model record in a later release.

## v0.4.22

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.22`. GitHub installs use the plugin tag
`plugin-v0.4.22`. This release adds a standalone prompt template package. No
definition hash or journal shape changes, and nothing in the engine uses it
yet.

### What changed

- **Typed prompt templates (sw-e5xn, slice 1).** The new `prompttmpl` package
  parses a set of `.tmpl.md` sources with one `{{ }}` syntax, checks an entry
  file or section against a typed input schema without needing values, and
  renders typed inputs into text and typed slot parts. It supports includes
  and named sections, `#if` with an explicit `present` guard for optional
  inputs, `#match` on enums and on the target model family and class (with a
  required `#otherwise`), and `#each` over typed lists. Each value is escaped
  by its kind and position: typed scalars as code spans, shell words only in
  shell fences, untrusted text only as a standalone data block, and a one-line
  `label` kind for model-written titles. Control flow cannot change Markdown
  fence state. Check errors use a fixed set of diagnostic codes. The engine
  does not call it yet; wiring it into agent states comes in a later release.

## v0.4.21

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.21`. GitHub installs use the plugin tag
`plugin-v0.4.21`. This release adds a library export of agent result
schemas. No definition hash or journal shape changes.

### What changed

- **Agent result schemas can be exported (sw-kxdv).**
  `wf.AgentOutputSchemas(def)` returns the declared JSON result schema of
  every agent state in a definition and its children, sorted by full state
  path, with the same enums and field rules as the schema the agent's prompt
  carries. It reads no prompt assets and runs no steps.
  `wf.OutputSchemaFor[T](def)` renders the same schema for a typed result
  that is not an agent state, using the definition's registered enums. A
  workflow can write these to files for a reader outside Go or check them
  for freshness.

## v0.4.20

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.20`. GitHub installs use the plugin tag
`plugin-v0.4.20`. This release lets a `bd` issue carry its metadata from
creation, checked by Check, and adds the Upgrading note v0.4.18 missed: a key
part that binds text holding '/' now spells it escaped. No definition hash or
journal shape changes. Read Upgrading.

### What changed

- **A bead carries its metadata from creation (sw-abl).** `bd.Issue` has a
  `Metadata` field, a JSON object. `bd.Create` writes it with the bead
  (`bd create --metadata`), in the same keyed step, so a client no longer
  needs a keyed shell create of its own to file a bead with structured data.
  Every read that returns beads (`ListByLabel`, `Show`, the ready reads)
  returns it. Check finds the bead by key and title as before, and a bead
  there whose metadata lacks a field the effect gives, or holds it with
  another value, is uncertain: never done, never filed again.

### Upgrading

- **`bd.Issue.Metadata` is new** and omitted when empty, so an effect or a
  journaled issue without metadata encodes as before, and a definition that
  does not set it keeps its hash: a struct field tagged `render:"omitzero"`
  is left out of an argument's rendering while it is zero. Metadata that is not a
  JSON object is refused by Create before bd runs.

- **Effect keys, a gap in v0.4.18's note.** A key part that binds text
  holding `/`, such as `bd.IssueKey("blocker", "{id}/{run}")`, is now spelled
  with `%2F` in that part (`bd/blocker/<id>%2F<run>`), so a client that looks
  beads, commits or issues up by the old key text misses the ones made since
  the upgrade. The engine's own done lookup matches both spellings
  (`LegacyKey`, `ExternalEffect.KeyIDs`). To keep the old spelling, give each
  piece its own part: `wf.KeyOf("bd", "blocker", "{id}", "{run}")`.

## v0.4.19

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.19`. GitHub installs use the plugin tag
`plugin-v0.4.19`. This release gives paths and revisions one type per form
and has the git adapter check bound values before git reads them (sw-tagk),
and stops reading instance ids, unit names and run ids back from text: a
fork's successors form their own chain, and a foreign run at a chain id is
refused (sw-5l5n). Journal shapes and definition hashes are unchanged. Read
Upgrading.

### What changed

- **Paths and revisions have one type per form (sw-tagk, parsing slice
  4a).**
  - *Paths.* `form.RepoPath` is a clean path relative to a repository's top
    level; `*`, `[`, `#`, spaces and a leading `:` are part of the name.
    `form.AbsPath` is a clean absolute path. `form.RepoPathOf(root, p)` and
    `form.Join(root, p)` convert between them with the root given, so the
    two are never compared. `form.RepoGlob` is a git glob.
  - *Revisions.* `form.CommitID` is a full object name (git's own regex for
    it is gone), `form.Rev` one revision (no leading `-` or `.`, no `..`, no
    `:`), `form.BranchName` a branch name as `git check-ref-format --branch`
    accepts it, and `form.ParseRevRange` reads `a..b` and `a...b`
    (`Symmetric`).
  - *The git adapter checks bound values.* When an effect or read runs, a
    worktree branch must be a `BranchName`, so `main~1` no longer passes the
    existence check and makes a detached worktree; a base, ref or merge
    commit must be a `Rev`, so a value starting with `-` or a range is
    refused; a task merge's commit is a `CommitID`, as before. `reset --hard`
    and `worktree add` pass `--end-of-options`.
  - *Snapshot restore reads names literally.* A declared file named
    `:notes.md` was read as `notes.md` from the top level; `ls-tree` now runs
    with `--literal-pathspecs`.
  - *`git.DiffNames`* lists the files that differ between two full commit
    names as `[]form.Of[form.RepoPath]`, read with `-z`, so a name with a
    space or a non-ASCII byte arrives as git has it. It takes only commit
    names: a review resolves its range once into a recorded pair and diffs
    those. `git.Literal`, `git.Glob`, `git.ExcludeLiteral` and
    `git.ExcludeGlob` make pathspecs anchored at the top level, so they mean
    the same from any directory.
- **Instance ids, unit names and run ids are no longer read back out of
  their text (sw-5l5n, parsing slice 3b).**
  - *Unit paths come from what instances recorded.* A unit name's path is
    built from each instance's spawning state, entry, key and generation,
    not parsed out of its id. Every existing spelling is kept, except a Map
    child of a generic state: `G[X][k]` is now `G[X]/k`, not `G/X][k`. An
    instance id from before the current constructors (`kid-1`) keeps its
    own segment.
  - *The lost-predecessor prompt line names both units whole* ("this is
    unit `<name>`; the attempt before it, unit `<name>`, was lost while
    running…"), so a Map key holding `#` no longer garbles it.
  - *`run --continue` checks the key the continued run's recorded params
    give*, not a suffix read off its id: the resume line status prints for
    an ended rewind fork is no longer refused. A fork continues its own
    chain (`<fork>.2`, `<fork>.3`, with the fork as predecessor), never its
    source's.
  - *A chain refuses a run that is not its member.* A run at a chain's next
    id whose run_started records another predecessor (an explicit
    `--run-id x.2`) is neither resumed nor succeeded; the refusal names the
    recorded and the expected predecessor. A run recorded before
    `Predecessor` existed stays a member.
  - *`wf.ParseRunID`* is the one way a run id given as text enters: flags
    (`--run-id`, `--continue`, `--previous-run`), the run argument, the
    run-id file and run directories. A `form` grammar `run-id` puts
    `validRunID` through the corpus test.

### Upgrading

- **Bound git values are checked.** A definition that binds a value that is
  not one revision into `WorktreeAdd`/`WorktreeAddOrRecut` (branch, base),
  `RevParse`, `ResolveCommit`, `IsAncestor`, `MergeBase` or `Merge` now gets
  a typed refusal when the step runs, where git used to read the value as an
  option, a range or a revision: a branch such as `main~1` or `main@{1}`, a
  base starting with `-`, a range in `RevParse`, `HEAD:file`. A value git
  resolved to one commit before is still accepted.
- Journaled effect and observation arguments are unchanged strings, so
  effect keys and recorded shapes do not move, and a held run resumes as it
  was.
- The new grammars register under `repo-path`, `repo-glob`, `abs-path`,
  `commit-id`, `rev`, `branch-name` and `rev-range`. superpowers-wf's own
  `superauto.repo-path` and `superauto.commit-id` do not collide; it adopts
  these at the next pin bump.
- `run --continue <fork>` now starts `<fork>.2` from the fork's records;
  it used to be refused.
- A key chain that meets a foreign run at one of its ids now refuses
  instead of attaching or succeeding it.
- Generic-state Map children get unit names `G[X]/k/…`; units already
  handed out keep the names they were given.
- An invalid run id in `--continue`, `--previous-run` or the state dir's
  `run-id` file is a usage error where it used to pass through.
- No journal, run_started or definition hash change.

## v0.4.18

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.18`. GitHub installs use the plugin tag
`plugin-v0.4.18`. This release types the engine's identifiers instead of
recovering them from text: effect keys escape their parts (a key spelled
before the upgrade is still found, so nothing re-applies), the claim and the
binary travel as fields, the git and gh checks no longer accept a forged
marker, and one shell lexer (`sink.Split`) replaces the ad hoc ones. The
lock-yield tests no longer race the host. Read Upgrading.

### What changed

- **The lock-yield tests no longer race the host (sw-dwh5).** Two test
  timing faults, no engine change. A `next` here ran with no harness, so the
  suite's 1 s cap on its own wait also bounded its lock waits, and it waited
  behind a 1 s chain step: on a loaded host it ran out and exited busy (9) or
  partial (6). These tests now give `next` a 30 s cap. And the tests' wait for
  the done to hold the lock looked at the lock record, which names done
  before done has accepted its result, so a call could get in before the
  chain began; they now wait for the chain's first effect intent in the
  journal.
- **Engine identifiers are typed, not recovered from text (sw-8h7f, parsing
  slice 3).**
  - *Effect keys escape their parts.* `KeyOf("fix", "a/b")` and
    `KeyOf("fix", "a", "b")` were one key, so the second effect read as
    done and was skipped. A key of two or more parts (`KeyOf`, `KeyWith`, a
    shell command's key) now binds each part and escapes its `/` (`%2F`) and
    `%` (`%25`) before the join. A key of one part, and any part with
    neither character, is spelled as before, and so is the key a
    definition shows: no definition hash changes.
  - *Claim and binary are fields.* `Instruction.Claim` (`claim` in
    `next --json`) carries an agent unit's claim token, and
    `EngineOptions.Binary` (default `workflow`; the CLI sets the running
    binary) is the binary a headless Claude child may run. Neither is read
    off the brief any more, where a workspace such as `/home/u/x --claim y`
    or `/w/a && b` gave the wrong claim or binary.
  - *A harness log names the brief's first claim.* pi, agy and Hermes
    children are bound by the first `--claim` their brief names, the one
    its command runs. A later mention in the work text (a task about stale
    claims) no longer stops the child resolving.
  - *Path template fragments are the template's own.* A `PathTemplate`'s
    fragment starts at the template's first `#` before binding, so a bound
    value such as `issue#12.md` stays in the path.
  - *git and gh find an effect by what it wrote, not by a quoted marker.* A
    keyed `git.Commit` is done when a commit's whole message is the one the
    effect writes; a commit message that only quotes an `Effect-Key:` line
    is not it. A keyed `gh.IssueCreate` matches an issue that holds its
    marker *and* was created by the gh identity the effect runs as
    (`gh api user`; recorded at Apply as `Issue.Author`): a marker in anyone
    else's issue is no match. Marker, author and title: done. Marker and
    author under another title: uncertain (Check answers unknown; Apply
    creates nothing and returns the new `wf.ErrUncertain`, journaled
    `uncertain` like a timeout), so the workflow routes it. The marker search
    lists up to 1000 issues, and a search that fills the limit without the
    issue is an error, not "absent".
  - *One shell lexer.* `sink.Split` and `sink.SplitCommands` read literal
    shell words, the inverse of `sink.Argv.Line`. They replace the engine's
    spawn-line splitter and the harness's reader of model-written commands,
    where a backslash-newline continuation was kept as a literal newline.

### Upgrading

- **Effect keys.** A held run keeps finding its effects: a bound key whose
  escaped spelling differs from the earlier one journals both (`LegacyKey`),
  the engine matches an earlier result under either, and git, gh and bd
  look for both in the world (`ExternalEffect.KeyIDs`). A runtime of your
  own that finds completions by key should look for each of `KeyIDs()`.
  Accepted: the legacy match also matches the one collision escaping ends
  (`"a/b"`+`"c"` against `"a"`+`"b/c"`), and only for results made before
  the upgrade.
- **git commit Check** now also requires the message to match. A keyed
  commit effect whose bound message differs from the earlier commit under
  the same key is no longer done; commits written by earlier versions keep
  their form and are found.
- **gh issue Check** now also requires the issue's author to be the gh
  identity the effect runs as, and a keyed create first asks gh for that
  identity (`gh api user`). An issue an earlier run created under another
  identity is not found. A body edited after creation is still found; a
  changed title is uncertain, not a new create.
- **`wf.ErrUncertain`** is new: an adapter's Apply returns it when the world
  is neither done nor not done for the effect. The engine journals it
  `uncertain`, like a timed-out call.
- **`EngineOptions.HeadlessCheck`** now receives the spawn line with the
  stand-in claim `0000000000000000` in place of the slot `<claim>`, so the
  check can read the line's words.
- **`next --json`** gains `claim` on agent units. Callers that read the
  claim from `brief` should read `claim`.
- superpowers-wf needs no code change at the next pin bump. Its branch keys
  (`finish-merge`, `finish-push`, `finish-pr` over `{branch}`) and
  `KeyOf("design", "dep", "{work.title}", "{blocker.title}")` get escaped
  spellings for values holding `/`, and held runs match them by the legacy
  spelling.

## v0.4.17

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.17`. GitHub installs use the plugin tag
`plugin-v0.4.17`. This release makes `wftest`'s fuzz sampler shrink nested
arrays to its expansion budget instead of failing, so a legal schema with
deep lists can be fuzzed. No engine API, journal format, hash or lock change.

### What changed

- **The fuzz sampler shrinks nested arrays to its budget (sw-iq08).** Agent
  output schemas carry no `maxItems`. The sampler draws up to 16 items per
  array, so a legal schema with several nested lists (operations of items
  whose sizes carry five lists) overran its 4096-node budget and failed the
  run with "sample exceeds total expansion bound". Past its `minItems`, an
  array now draws its items from half the budget left and drops an item that
  would overrun that share. A legal schema never fails for size, later fields
  keep budget, and the same variant still draws the same sample. The budget
  is unchanged, and an array's `minItems` is never cut, so a schema whose
  minimums alone exceed the budget is still refused.

## v0.4.16

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.16`. GitHub installs use the plugin tag
`plugin-v0.4.16`. This release lets `wftest`'s fuzz sampler accept the
`examples` annotation that `form.Of` fields emit, so a definition whose agent
outputs carry `form` types can be fuzzed. No engine API, journal format, hash
or lock change.

### What changed

- **The fuzz sampler accepts the `examples` annotation (sw-da9f).** The
  output schema states each `form.Of` field's grammar sample under
  `examples`, and `wftest`'s schema sampler refused that keyword, so every
  fuzz run failed once an agent output carried a `form.Of` value. The sampler
  now ignores the annotation and draws from the field's other keywords.

## v0.4.15

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.15`. GitHub installs use the plugin tag
`plugin-v0.4.15`. This release adds a kill-recovery phase to `wftest.Check`:
it kills the coordinator and children at every agent state and checks the run
recovers with the supported verbs. `CheckConfig.Kills` bounds it. No engine
API, journal format, hash or lock change.

### What changed

- **`wftest.Check` kills the coordinator and children at every agent
  state (sw-0hqx).** A new kill-recovery phase sets `FuzzConfig.Kill` to
  each `wftest.FuzzKillKinds` entry at each agent state. The kinds are:
  - the coordinator dies after hand-out, after `started`, while running or
    after `done`, and a new session reports it died;
  - the child dies holding its claim;
  - the harness refuses the spawn;
  - the coordinator ends its turn with the child silent for two hours, and
    the next turn answers the stall.

  The run must still reach success or a human gate, with no retry spent on
  the killed unit and losses only of the kind's expected cause (findings
  `kill-retry-spent`, `kill-lost-cause`, `kill-stall-unreported`). States
  that only repair routes reach are reached through the earlier `Check` run
  that issued them. `CheckReport` gains `KillSeeds` and `UnreachedKills`, and
  the report prints `kill-recovery runs: N`. `CheckConfig.Kills` bounds the
  phase:
  - zero runs it within `MaxRuns`;
  - a negative value leaves it out;
  - a positive value gives it a run budget of its own.

  The sweep is breadth first. Each pass gives every state one kind, rotating
  the kinds, so a budget that ends the sweep early has still reached every
  state. A suite whose every-edit gate cannot afford the phase leaves it out
  there and runs it with its own budget in a separate target.
- **The run-budget phase also stops a fan-out midway.** With
  `CheckConfig.Budget` set, `Check` adds a cut right after each fan-out's
  first child is let out.
- **`validate-wrote` allows a lease renewal.** A child's `validate` after
  its coordinator vouched for it journals a heartbeat by the child (by
  design). The fuzz property no longer reports that record.

### Upgrading

- `Check` makes more runs: one to a few per agent state and kill kind.
  Under a small `MaxRuns` the phase runs last and is mostly refused, and the
  refusals show as `not explored (budget): kill ...` coverage problems. Set
  `Kills` to -1 there, or to its own budget. A
  definition with repair-only agent states that no `Check` run reaches now
  gets a `fixture gap: kill not reached: <state>` coverage problem. Supply
  the progress fixture that reaches the state. A real finding in a kill run
  is a recovery defect in the definition or the engine.
- The fuzz driver's coordinator session is still `fuzz-session`. A kill
  that replaces the session names the next one `fuzz-session-2`, so
  recorded journals of runs without a kill are unchanged. No engine API,
  journal format, hash or lock change.

## v0.4.14

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.14`. GitHub installs use the plugin tag
`plugin-v0.4.14`. This release adds the `form` package (text with a format,
made only through its parser), its corpus test helper, schema rendering for
`form` fields, and a parsing allowlist gate for the engine module. No existing
behavior, prompt or hash changes.

### What changed

- **Package `form`: text with a format has one parser (sw-x7e1).** `form.Of[G]`
  is a string that only `form.Parse[G]` makes: an opaque struct, so a
  conversion cannot bypass the grammar. `MarshalText` and `UnmarshalText`
  validate, so decoding an agent result validates its `Of` fields. Grammars
  register themselves, and `Parse` panics for one that is not registered.
  The minted-id kind (`CheckMinted`, `MintedPattern`, `Mint`) and the
  vocabulary kind (`CheckWord`) are included; canonical values and composite
  ids come with their first users. `formtest.CorpusTest` runs every
  registered grammar against the hostile corpus: accepted values read back
  unchanged, the rest are refused.
- **The output schema shows a `form.Of` field's grammar.** It renders as a
  string with the grammar's pattern or values and an example, not `{}`.
  `StateView.OutputExample` returns a filled example of an agent's result;
  it is not added to prompts.
- **Parsing allowlist gate.** `TestParsingAllowlist` lists every split,
  cut, prefix test, index search, regular expression and `Sscan` in the
  module outside `form` and `sink`, plus conversions into `wf.RunID`,
  `wf.RunPath` and `bd.Status` outside their defining files. Each permitted
  site is a line of `parsing-allowlist.txt` with a reason; the counts must
  match exactly, so the list only shrinks by reviewed edits. Seeded with
  820 sites under 651 lines, 170 of them not yet classified.
- Seven breaking inputs from the parsing audit are reproduced as skipped
  tests carrying sw-8h7f, for that slice to unskip.

### Upgrading

- No behaviour, journal format, hash or lock change: no existing type
  renders or decodes differently, and prompts are unchanged.
- A change to engine code that adds a parsing call or a conversion into
  `RunID`, `RunPath` or `bd.Status` now fails `TestParsingAllowlist` until
  the allowlist has a line for it with a reason; one that removes a site
  must lower or delete the line.
- New API: package `form` (`Grammar`, `Patterned`, `Enumerated`, `Minted`,
  `Of`, `Parse`, `MustParse`, `Register`, `Grammars`, `Mint`, `CheckMinted`,
  `MintedPattern`, `CheckWord`, `Schema`, `Error`), package `form/formtest`,
  and `wf.StateView.OutputExample`.

## v0.4.13

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.13`. GitHub installs use the plugin tag
`plugin-v0.4.13`. This release journals an observed value over 64 KiB by its
hash and keeps the bytes once in the run's `observed/` directory. The journal
shape change is additive; an older binary cannot resume a journal that holds
such a record. Read Upgrading.

### What changed

- **A large observation is journaled by hash (sw-ta9r).** An observed
  record whose value is longer than `wf.ObservedInline` (64 KiB) now holds
  `Blob` (the value's SHA-256 and size) and no `Value`. The bytes are written
  once to `<run dir>/observed/<sha256>`; identical reads share one file. The
  engine loads the value by hash and checks it wherever it reads one back:
  `wf.Observed` in a check or compute, a prompt input and its staleness
  baseline, a Map source, recorded check contexts and harvest. Digests are
  over the same bytes as before, so no token or hash changes. A replay feeds
  the read from the source run's blob, and stops at that read naming the
  blob when it is absent or damaged. A rewind's fork and a snapshot fork
  carry the blobs their journals name; a snapshot fork whose source lost one
  is refused with `wf.ErrObservedBlob`. Command states are unchanged: their
  streams were already cut to a 64 KiB tail with the full text in `Output`.

### Upgrading

- The journal format change is additive (`ObservedData.Blob`, optional).
  Journals written before it read as before, with no migration. A run whose
  journal holds a blob needs this engine or later: an older binary sees an
  empty value. Keep a run's `observed/` directory with its journal when
  moving or archiving a run directory; replay needs it.
- `ObservedData` gains `Blob`. Code that decodes observed records itself
  (outside the engine) gets the value by reading
  `wf.ObservedBlobPath(runDir, Blob.SHA256)` when `Value` is empty.
- No API removal, hash or lock change.

## v0.4.12

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.12`. GitHub installs use the plugin tag
`plugin-v0.4.12`. This release caps a CLI process's heap softly: 1 GiB, raised
to four times the journal it reads, unless GOMEMLIMIT is set. On a 217 MB
journal a child verb peaks at about 1.2 GB instead of 3.5-4.3 GB. No API,
journal format, hash or lock change.

### What changed

- **A CLI call caps its heap softly (sw-0kdy).** `TuneGCForCLI`, which
  `MainWith` calls, keeps the collector at GOGC 400 and now also sets a
  soft memory limit of 1 GiB. Each journal the call reads raises the limit
  to 4 times the file's bytes when that is more, so a long journal never
  keeps the collector running. On a 217 MB journal a child verb's peak RSS
  falls from 3.5-4.3 GB to about 1.2 GB for about 4% more CPU; a small
  journal's calls are unchanged.

### Upgrading

- No API, journal format, hash or lock change. A `GOMEMLIMIT` in the
  environment is kept, and then no journal read moves the limit; a `GOGC`
  in the environment is kept as before. A binary whose main calls `CLI`
  without `TuneGCForCLI` is unaffected. A process that already set a lower
  limit keeps it.

## v0.4.11

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.11`. GitHub installs use the plugin tag
`plugin-v0.4.11`. This release folds the journal before taking the run lock
and folds only the records appended since under it, so concurrent verbs on a
large journal no longer queue for minutes. No API, journal format, hash or
lock-semantics change.

### What changed

- **A verb folds the journal before it takes the run lock (sw-989).** Each
  lock acquisition used to read and fold the whole journal under the lock.
  On a 217 MB journal that held the lock for 1 to 2 s per acquisition, and
  a verb takes it 2 to 8 times, so concurrent children queued for minutes.
  A verb now folds the records committed so far with no lock. Under the
  lock it folds only the records appended since, onto that fold, after
  checking that the records it built on are still the journal's prefix. A
  rewritten or shortened journal, or a changed definition, is folded whole
  under the lock as before. The process's journal read cache is now shared
  by every journal value on the same file, so a verb that builds more than
  one engine (`next`, `heartbeat`) no longer parses the whole file again for
  each.

### Upgrading

- No API, journal format, definition hash or run hash change, and the lock
  semantics are unchanged: the state a verb acts on under the lock is still
  the fold of exactly the records it read under the lock. A verb now spends
  the fold's CPU before it waits for the lock, so a call that waits holds a
  fold it may extend. Journals that wrap a `wf.Journal` can pass a lock-free
  read through by implementing `ReadUnlocked(wf.RunID)
  ([]wf.JournalRecord, error)`; the engine only folds and compares the
  records it returns, which may share their payloads with the journal's
  cache. Without it, the wrapper is folded under the lock as before.
  `wftest.CrashJournal` passes it through.

## v0.4.10

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.10`. GitHub installs use the plugin tag
`plugin-v0.4.10`. This release makes Codex offers explain "agent thread
limit reached", keeps the bound a lock wait prints, and names a lock holder
that never appends. No definition or run hash changes. Read Upgrading.

### What changed

- **Codex offers say what "agent thread limit reached" means (sw-zwao).**
  Codex refuses `spawn_agent` with that text only while the session's
  running children fill its thread cap. It evicts finished children by
  itself and has no tool to close one. A child's Codex turn can run on after
  its `done` frees the unit's place in the engine, so `next` can offer
  before Codex has room. Each Codex offer of native spawns, including a
  re-offer, now prints one line under its header: do not end the turn on
  that refusal, run `next` again, and the unit comes back marked not started
  yet. The line is guidance; the engine does not read the refusal. A new
  optional adapter interface, `harness.SpawnNote`, carries it, and offer
  sizing counts it. Other harnesses print nothing new.
- **A lock wait keeps the bound it prints, and names a quiet holder
  (sw-ex2v).** Where the harness reads no tool limit (Codex) and no
  `--timeout` is given, `next` now waits for the run lock within its own
  default wait instead of up to 2 minutes per acquisition, so the bound its
  progress line prints is one the call keeps. Every acquisition that waits
  5 s prints its own line, which now says it is the most this call waits for
  the lock. For `next`, the line adds that the wait is not a stop: do not
  interrupt it, and past that bound run status, then next again. Each
  acquisition now writes its holder record when it takes the lock, not at
  its first append, so a call that holds the lock without appending is
  named to its waiters. A lease that appends nothing puts the lock file back
  as it found it on release.

### Upgrading

- No API break. A Codex coordinator's `next` output gains one line per
  offer, so an offer near the output limit may carry one unit fewer. Tools
  that match Codex offer text exactly see the new line after the header.
- No API break. On Codex, a `next` under a busy lock now answers "nothing
  yet" after about 100 s instead of waiting up to 2 minutes per lock.
  Tools that read the lock file during a hold now see the current holder's
  record, also for a call that has not appended. The record is gone again
  once that call lets go.

## v0.4.9

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.9`. GitHub installs use the plugin tag
`plugin-v0.4.9`. This release adds `wf dev heartbeat died`, an operator form
that releases a gone child's claim as an orphan without spending a retry, and
teaches `wf.Reject` as the default for a late judgement in the guide and the
authoring skill. No existing behavior changes.

### What changed

- **Docs: `wf.Reject` is the default for a late judgement (sw-ev2g).** The
  engine guide and the authoring skill now teach Reject for a compute or
  check that finds an upstream agent's output wrong. Faults the agent cannot
  fix, such as a failed read or a missing tool, keep a plain error or
  `wf.Unavailable`. A check on the submission is still preferred when the
  data exists then. No API or behavior change.
- **`wf dev heartbeat died` releases a gone child's claim from a plain shell
  (sw-d964).** A claimed unit whose child is gone stays running when no
  coordinator is left to answer its stall. A stop that drains, or a run
  waiting to resume, then keeps it until someone answers. Plain `heartbeat` is
  a coordinator verb and is refused outside the harness that drives the run.
  The new operator form `wf dev heartbeat died <name>` or
  `wf dev heartbeat died --session <id>` works from a shell with no agent
  harness markers, like the other `dev` forms. It loses the claim as an
  orphan: it spends no retry, never counts toward the lost cap, and is
  offered again to the next coordinator. The operator attests that the child
  is gone. `dev heartbeat active` is refused, and so is the form from an
  agent harness.

### Upgrading

- No change for existing callers. Operator tooling that used
  `dev failed --class transient` to clear the claims of a gone coordinator
  can use `dev heartbeat died --session <id>` instead, which spends no retry.

## v0.4.8

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.8`. GitHub installs use the plugin tag
`plugin-v0.4.8`. This release makes `run --options` overlay the run's options
instead of replacing them: fields a file leaves out keep the registration's
defaults (or the predecessor's or journaled values). Read Upgrading.

### What changed

- **`--options` overlays the run's options instead of replacing them
  (sw-a5s6).** `run --options file` (and a manufacture script's `options`)
  is decoded over the options the run would otherwise use: the
  registration's `DefaultOptions` for a fresh run, the predecessor's options
  for a successor, and the journaled options for a resume. A field the file
  leaves out keeps that value; a field it gives wins, `false` and `""`
  included. Undeclared fields are still refused. `run` prints the effective
  options on stderr as `run <id> options: <json>`.

### Upgrading

- A partial `--options` file that relied on the zero value for the fields it
  left out now gets the registration's defaults (or the predecessor's or
  journaled values) for them. Name those fields explicitly to keep the old
  values. A resume with a partial file that agrees with the journaled
  options now attaches instead of being refused as different options. A
  definition with no `DefaultOptions` behaves as before on a fresh run.

## v0.4.7

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.7`. GitHub installs use the plugin tag
`plugin-v0.4.7`. This release makes send-back automatic: a compute or check
that returns `wf.Reject(...)` sends the work back to the agent whose output it
read, once by default, with the reasons and the prior output attached by the
engine, then fails over as before. Nothing changes for a definition that does
not raise `wf.Reject`. Lint `send-back-unread` is removed. Read Upgrading.

### What changed

- **Automatic returns: a compute or check that rejects an upstream output
  sends the work back to its producer (sw-5blp).** A compute body or a check
  returns `wf.Reject(reasons...)` in place of a plain error. With no edge
  declared, the engine returns the work to the one agent whose output that
  call read through its Ctx (`OutputOf`, an artifact read). It does so at
  most once per rejecting state and producer in an instance; `d.Returns(budget)`
  changes the bound and `wf.Const(0)` switches it off. Then the state fails
  exactly as the plain error would have. A call that read no agent output,
  or several, returns nothing: it fails as before, with a `reject
  unattributed` note in `status`, and `wf.RejectOf(producer, reasons...)`
  names the producer. A check's Reject accepts the checked submission and
  returns the work upstream. A compute's Reject spends none of the compute's
  attempts. An explicit `SendBack` edge to the same producer takes
  precedence, with its bound and fallback. The producer's `MaxVisits` still
  wins on arrival.
- **A returned unit no longer needs a prompt binding.** Every returned visit,
  automatic or explicit, opens with "Your earlier output was returned by
  <state> (round r of n): <reasons>. Your prior output and files follow for
  revision." A prompt that does not bind `wf.Returned()` gets the returned
  document as a `returned` input, delivered like any input and paged when
  long. Lint rule `send-back-unread` is removed: the reasons always reach the
  producer.
- Journal plans mark an automatic return's step `Auto` (no declared edge,
  `Index` -1); `wf.Return`, status and `wftest.Trace.Returns` carry `Auto`.
  `dead-ends` notes the bound. The README has a recipe for making an
  existing workflow self-repairing.

### Upgrading

- Nothing changes for a definition that raises no `wf.Reject`: hashes, runs
  and journals are as before. `d.Returns` enters the hash only when set.
- To make a workflow self-repairing, replace `fmt.Errorf` with `wf.Reject` at
  each content check in a compute or check. Keep plain errors for
  operational failures.
- A definition that lists `send-back-unread` in its lint expectations drops
  it; a producer that does not bind `wf.Returned()` now passes lint.
- A returned producer's instruction gains the one-line return note above,
  including under an explicit `SendBack`.

## v0.4.6

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.6`. GitHub installs use the plugin tag
`plugin-v0.4.6`. This release adds three features: a step can send work back
to its producer with reasons, a bounded number of times, and then takes a
required fallback (`SendBack`); `workflow dead-ends` lists every route that
can end a run; and `workflow dev rewind --to unchanged` forks a run at the
longest prefix the new definition leaves unchanged. All three are additive.

### What changed

- **`dead-ends <definition>` lists every route that ends a run (sw-nqak).**
  A definition can end a run on paths its author did not mean as stops: one
  failing grader of five takes a panel's partial edge, or a verdict that
  reads like an approval shares its edge with stop. The new verb, and its
  library form `Def.DeadEnds`, list each route into a `Stopped` or `Stalled`
  terminal: the deciding state and edge, any states that only pass the run
  on (a cleanup command), the trigger that selects the edge (a case value, a
  gate answer, a retry or visit cap spent, a failure class, a timeout, a
  route-around, a Map join or a Sub exit), and whether one answer alone can
  take it (`yes`, `no` or `unknown` when a closure or the item count
  decides). A Sub exit or a Map partial edge lists the child's routes that
  produce it. `--variant name=JSON` (repeatable) names run options values:
  each route then lists the variants its `When` guards hold under, and each
  policy-answerable gate answer the variants whose policy gives it. It is a
  static listing over `Inspect`; `--json` prints the routes.

- **Send work back to the agent that produced it (sw-3op4).** A judging
  agent, compute or command declares `SendBack(producer, label, reasons,
  budget, fallback)`, an edge it routes like any other. Taking it journals
  the reasons the workflow's `reasons` function reads from the judge's
  result in the routing decision's plan, and enters the producer for a fresh
  unit. That unit's prompt binds `wf.Returned()`: the sender, the round of
  the budget, the reasons, the producer's prior output and, for each
  allocated artifact, the prior file and this visit's path, where the engine
  has copied it so the producer edits its own work in place. The block is
  empty on any other visit and travels through the same prompt delivery as
  any input, paged when the run pages. The returns over the edge are counted
  per instance from the journal: once the budget is spent, choosing the
  edge takes the fallback instead, and the producer's own `MaxVisits` still
  applies on arrival. `wf.ReturnedOf` reads the return; `status` shows it on
  the instance; `wftest.Trace.Returns` lists the returns a run took; the
  `dead-ends` report lists the fallback. New lint rules: `send-back-target`
  (the producer is an upstream agent of the definition, not the sender, and
  the edge is taken from a route or case), `send-back-fallback` (the
  fallback is not itself a send-back, and a fallback into a stop carries
  `Ends(reason)`) and `send-back-unread` (the producer's prompt binds
  `wf.Returned()`). A send-back edge bounds its own cycle for
  `cycle-no-measure`. New example: `examples/sendback`.

- **`dev rewind --to unchanged` forks a run at the longest prefix the
  current definition leaves unchanged (sw-0x90).** Run creation and every
  migration now record each state's identity (`StateIDs`): short hashes of
  its shape, prompt (with the content of the assets it reads), checks, edges
  and whole declared view, including the definition-level values it reads.
  The verb finds the first journal record that runs a state whose identity
  changed or that no longer exists, and cuts before it. A snapshot run is
  restored from the latest checkpoint before that record; any other run is
  forked by its journal. The kept prefix is adopted onto the current
  definition in memory first. A refused cut steps back to an earlier arrival
  or checkpoint, up to three times, and the report lists each refusal. The
  report names the first change and the identity parts that changed (shape,
  prompt, checks, edges), the records kept, and the effects applied after the
  cut. Closure bodies (routes, checks, computes) are not part of a state's
  identity, so `--changed <def>/<state>[,...]` names the states a
  code-only fix changed, and the cut lands before the first run of any of
  them. With nothing changed and nothing named, the verb refuses. If the
  binary's source differs from the run's build stamp, it says the change is
  in code it cannot see and asks for `--changed` or `--to <seq>`. Otherwise
  it reports nothing to rewind. `Engine.RewindUnchanged` is the library form.

### Upgrading

- Nothing to change. `dead-ends` is a new verb and `Def.DeadEnds` a new
  read; `SendBack`, `wf.Returned` and `wf.ReturnedOf` are new API, and the
  journal's `EdgeStep` gains the optional `SendBack` and `SendBackSpent`
  fields. Existing definitions, their hashes and journals behave as before.
- A back-edge with `MaxVisits` that returns a draft for revision can become
  a `SendBack`: the reasons then reach the producer as data and the bound
  and fallback are checked by lint. It is a definition change (a new hash),
  so a run in flight keeps its definition.
- `run_started` and `migrated` records gain the optional `StateIDs` field.
  Older engines ignore it. Journals written before it cannot use
  `--to unchanged`; pick a checkpoint with `--to <seq>` as before. A fix
  landing for a running workflow should name the states whose code it
  changed, so an operator can pass them to `--changed`.

## v0.4.5

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.5`. GitHub installs use the plugin tag
`plugin-v0.4.5`. This patch release fixes two behaviours: roots reached
through a symbolic link (macOS `/tmp` and `/var`) now checkpoint and fork,
and a `MaxVisits` budget is read after the arriving transition's counter
updates. Printed paths become real paths, and some visit caps allow one more
visit. Read Upgrading before you move to it.

### What changed

- **Roots reached through a symbolic link now checkpoint and fork
  (sw-vi0h).** The engine refuses to write through a symbolic link inside a
  run's roots, and before this change it also refused a link above them. On
  macOS `/tmp` and `/var` lead into `/private`, so a workspace, state
  directory or fork destination under either one could not be checkpointed
  (`symlink workspace`, `symlink path ancestor`, `openat ...: not a
  directory`), and a `--snapshots` run could not fork or rewind. The engine
  now resolves the roots it is handed (workspace, state root, run directory,
  and the `fork`, `fanout` and `manufacture` destinations) to their real
  paths once, when it receives them. A link inside a root is still refused.
  A fork destination reached through a link into the source world is now
  refused as `fork destination overlaps source world` rather than as a
  symlink ancestor.
- **The engine's own tests pass under macOS's temp directory (sw-vi0h).**
  Test isolation resolves `TMPDIR` to its real path, and two prompt-size
  tests no longer depend on how long the temp directory's path is.
- **A `MaxVisits` budget is read after the arriving transition's counter
  updates (sw-h8ge).** The engine checked a target state's visit budget
  against the counters as they stood before the edge into it was taken, so
  the edge's own `Inc` did not count. A budget such as `2 + fixes` therefore
  refused the very visit that the `fixes.Inc()` on the arriving edge was
  meant to allow. The budget is now read over the counters the target will
  see: the edge's `Inc`s apply, after the scope resets they cause (`ScopedTo`),
  in the same order the transition applies them. When a spent budget
  redirects through an over edge, the next target's budget also counts the
  over edge's `Inc`s. A budget of constants only, or one whose counters the
  arriving edge does not touch, behaves as before.

### Upgrading

- Paths the engine prints and records (the workspace in `cd` lines, a fork's
  workspace and state directory) are now real paths. On macOS a workspace
  under `/tmp` prints as `/private/tmp/...`. A run recorded under an alias
  of its workspace is treated as the same run in the same place: `run`
  attaches to it and `next` does not relocate it.
- Run behaviour changes for a definition whose `MaxVisits` budget reads a
  counter that an edge into the capped state increments, or resets through
  `ScopedTo`. That arrival now counts the update: one more visit per `Inc`,
  or a smaller budget after a reset. Check each such cap against the visits
  it should allow; a cap written as "one per record written" now means what
  it says. The definition hash does not change, and plans already journaled
  keep the target they chose, so a resumed run follows the new order from
  its next decision.

## v0.4.4

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.4`. GitHub installs use the plugin tag
`plugin-v0.4.4`. This patch release adds one read, `wf.HarnessOf`, which
names the harness that produced an agent state's accepted output. Nothing
existing changes.

### What changed

- **`wf.HarnessOf(c, agent)` reads which harness produced an accepted output
  (sw-o2f9).** A definition that tags or routes on where an agent state's
  output came from could only infer it from the coordinator's harness, which
  changes meaning across a resume on another harness. `wf.HarnessOf` now
  returns the canonical harness name (`claude`, `codex`, ...) of the
  hand-out whose output the state last accepted in this instance: the child
  harness for a unit dispatched with `OnFamily`, otherwise the harness of
  the coordinator the unit was handed out to. It is `""` before the state
  accepts an output. The value is folded from the hand-out record of the
  accepted attempt, so a read after a resume on another coordinator harness
  still names the harness that produced the output. The state's own checks
  and route read the attempt they decide. It needs no declaration and the
  engine attaches no meaning to the name.

### Upgrading

- Nothing to change. `wf.HarnessOf` is a new read; existing definitions and
  journals behave as before.

## v0.4.3

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.3`. GitHub installs use the plugin tag
`plugin-v0.4.3`. This release adds a run budget (`run --budget`, a
registration default, raising it on resume), fetch coverage readable by the
definition, paged delivery as a registration default, and a Codex rule
preflight that reads the project rules Codex loads. A run that hits its
budget now pauses instead of ending, and the rule preflight ignores an
untrusted project's rules. Read Upgrading before you move to it.

### What changed

- **Liveness honours a stop declared with `Ends` (sw-l6xo).** An all-good
  fuzz run that ended at a `Stopped` terminal was a liveness finding unless
  a fault had been injected, even when the edge into that terminal carried
  `Edge.Ends(reason)`. An options-guarded hand-off to a person, opened by a
  `Check` variant, was reported although its author had declared it
  intentional. Now the root's last transition into the `Stopped` terminal
  passes liveness when every edge from its source to that terminal is a
  plain edge marked `Ends`. A stop reached through a timeout, an exhausted
  retry or visit cap, a failure-class route, a forwarded child stop or an
  unmarked edge is still a finding, and so is a source with both a marked
  and an unmarked edge to the terminal, since the journal does not record
  which one the run took.
- **The Codex rule preflight reads the project rules Codex loads (sw-gk89).**
  It read the Codex home's rules and `<workspace>/.codex/rules` only, so a
  rule in the repository root was missed when the run's workspace was a
  worktree, and an untrusted project's rules counted although Codex skips
  them. It now reads `.codex/rules` in every directory from the working
  directory's project root (the nearest `.git`) down to the working
  directory, as Codex layers project config, and only while Codex's
  `config.toml` trusts that root; a linked worktree counts as trusted when its
  main checkout is. When Codex would skip the project's rules, the refusal
  says the project is untrusted and names the files.
- **`MainConfig.CodexProjectRule(repo)`** returns the rules file
  (`repo/.codex/rules/super-workflow.rules`) and the rule for the binary a
  client installs at `InstalledBinary`, so an install can write a per-checkout
  rule instead of a profile-wide one. `setup-codex-rules --write` is
  unchanged.
- **Fetch coverage is readable by the definition (sw-lb6u).** Paged delivery
  recorded every fetched page per unit and attempt, but only status printed
  it. Now an agent state that declares `ReadsFetchCoverage()` can be read with
  `wf.FetchCoverageOf(c, state)`. The read returns the page count and the
  pages fetched for the prompt and for each reference input, with whether
  each reference is required. It reports the accepted attempt alone, counts a
  re-fetched page once, and returns `ok == false` when the run is not paged.
  The record means fetched, never read. Lint notes each declaring state
  (`fetch-coverage`). `Engine.UnitCoverage` reads a unit's live count. In
  `wftest`, `PagedPrompts()` with `Cap(n)` runs a simulation paged, and
  `Step.Fetching(wftest.Pages(...))` scripts the pages fetched.
- **A registration can make paged delivery its default (sw-lb6u).**
  `Registration.PagedPrompts` starts the registration's runs paged, as
  `--paged-prompts` does. `--paged-prompts=false` opts one run out.

- **Run budget from the command line and the registration (sw-zpeo).** A run
  budget could be set only through `EngineOptions.RunBudget`, so a binary
  built on `wf.MainWith` could not cap a run. `run --budget
  turns=N,tokens=N,wall=D` now sets it, over a default that
  `Registration.Budget` computes from the run's options; the flag replaces
  the limits it names and `0` removes one. It is journaled on `run_started`
  and shown in `RunStatus.Budget`. `wf.ParseBudget`, `wf.BudgetChange` and
  `wf.DefaultBudget` are the parser, the change and the default the CLI uses.
- **A budget stop of the run is a stop, and a resume raises the budget
  (sw-zpeo).** A stop that reached the run journaled `run_ended`, so the
  only way on was a new run. Now the run is stopped (`RunStatus.Stopped`,
  with `BudgetStop` naming the spent limit and `BudgetResume` the operator's
  exact resume command, which `next` and `status` also print), and only the
  run's operator raises it: `resume --budget` raises the
  limits it names, journaled on `resumed` (`ResumedData.Budget`); the stopped
  instances carry on from where they stopped. A resume that leaves the spent
  limit spent is refused. `resume` now also refuses an ended run that a stop
  had preceded, which it used to journal `resumed` on.
- **A budget stop below an instance shows on it (sw-zpeo).** An inner Map
  item the budget stopped was visible only in that inner Map's result: the
  outer `Joined` saw its parent reach a success terminal, and the run could
  end at success with no trace of the stop. Now every ancestor of a stopped
  instance has `Instance.BudgetStoppedBelow` set in its own parent's result.
- **`wftest.Check` simulates a registration's default budget (sw-zpeo).**
  With `CheckConfig.Budget` set and a budget for the variant's options,
  `Check` runs an all-good run and the same run stopped by the budget at its
  first, middle and last turns (`CheckReport.RunBudgetSeeds`). A fuzz run
  takes `FuzzConfig.RunBudget`; a run the budget stops ends with `End: "run
  budget"`, which is not a `stall-unnamed` finding.

### Upgrading

- **A run whose budget stops it no longer ends.** It stays stopped, with no
  `run_ended`, until its operator resumes it with `--budget`; a `run` with
  its run key attaches to it instead of starting a successor. A journal that
  already has `run_ended` after a budget stop stays ended. Code that waited
  for `RunEnded` with outcome `Stopped` after a budget stop checks
  `RunStatus.Stopped` and `BudgetStop` instead.
- **`run --budget` on a live run** is refused when it would change the
  budget: change it with `stop`, then `resume --budget`.
- **`RunBudget` has a `String` method**, so `%v` prints it as
  `turns=N,tokens=N,wall=D` (`none` for no limit).
- **A checker that recorded an all-good liveness finding at an `Ends`-marked
  stop as known** no longer gets that finding. Remove the known entry.
- **A Codex-coordinated run that relied on a rule in `<workspace>/.codex/rules`**
  or in an untrusted project now fails the rule preflight. Put the rule in the
  project root's `.codex/rules` (an install can write it with
  `MainConfig.CodexProjectRule`) and trust that project in Codex, or keep it in
  the Codex home's rules.
- **A definition that routes on fetch coverage** declares
  `ReadsFetchCoverage()` on the agent state it reads, and its registration
  sets `PagedPrompts`, or its runs start with `--paged-prompts`. Without
  paged delivery the read is unknown. Nothing changes for a definition that
  does not read coverage: its hash, lint and runs are as before.

## v0.4.2

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.2`. GitHub installs use the plugin tag
`plugin-v0.4.2`. This patch release changes one `wftest` behaviour: each
`Check` variant now spends its own `MaxRuns`, so a bounded check with
variants runs longer and `CheckReport.Runs` is the sum over variants. Read
Upgrading before you move a test to it.

### What changed

- **Each `Check` variant spends its own `MaxRuns` (sw-ze6r).** Variants ran
  in name order against one shared run budget, so in a bounded check the
  first variant spent it and the later ones barely ran. The edges guarded
  for them stayed uncovered, and the result depended on the variant names.
  Now every variant calibrates and simulates under its own `MaxRuns`.
  `CheckReport.Runs` is the sum over variants, and each `NotExplored` refusal
  reads `variant <name>: <target>`. A config without `Variants` is
  unchanged.

### Upgrading

- **A checker with `Variants` and a bounded `MaxRuns`** now spends up to
  `MaxRuns` per variant, so it runs longer and covers more. One that
  multiplied `MaxRuns` by its variant count to make room should drop the
  factor. A gate on `CheckReport.Runs` sees the sum over variants.

## v0.4.1

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.1`. GitHub installs use the plugin tag
`plugin-v0.4.1`. This patch release changes one interface: `HeadlessProcess`
gains a supervisor (`Start(..., status)`, `State`, `Stop`, `Sandboxed`), and a
binary whose main is not `MainWith` or `CLI` must dispatch
`wf.HeadlessSupervisorVerb`. Shell commands also drop five more inherited
`GIT_*` repository variables, and in `wftest` a keyed shell effect scripted to
exit non-zero runs again on a loop back, as in production. Codex-to-Claude
children are no longer experimental: an uncoached live Codex-to-Claude smoke
on sw-gzdt succeeded with no spurious recovery offer. Read Upgrading before
you move a binary, a test or a live run to it.

### What changed

- **Headless children are supervised, so a sandboxed coordinator sees them
  (sw-gzdt).** A Codex coordinator runs each command in its own PID
  namespace, so `next` could not see the pid that `spawn` recorded. It took
  every live claude child for dead, with a spurious recovery offer right
  after the claim, and its stop at run end did nothing. Now `spawn`
  re-executes the workflow binary as a hidden supervisor,
  `__headless-supervisor`, outside the sandbox. The supervisor starts the
  child and owns it. It writes `<log>.status` with the pid, a heartbeat
  file and then the exit code, and it watches a `.stop` request, on which
  it sends the child's process group SIGTERM, then SIGKILL. `next`,
  `recover`, `status` and the run end only read and write those files, in
  any PID namespace and on every harness. A stale heartbeat with no exit is
  unknown, left to the lease, not dead. This ends the experimental status
  of Codex-to-Claude children.
- **Shell commands drop the rest of git's repository-local variables
  (sw-xb23).** Besides `GIT_DIR` and the six sw-itkk dropped, `shell.Run`
  commands, inline and detached, now also run without
  `GIT_ALTERNATE_OBJECT_DIRECTORIES`, `GIT_GRAFT_FILE`, `GIT_SHALLOW_FILE`,
  `GIT_REPLACE_REF_BASE` and `GIT_IMPLICIT_WORK_TREE`, as the git adapter
  already does. `GIT_CONFIG_*`, identity, credential and transport
  variables still pass through.
- **The first-fetch bound holds when a supervisor dies (sw-3rdo).** A
  handed unit has no lease before its claim. So a child whose supervisor
  was killed before the child fetched its prompt stayed unknown, and its
  unit was never offered again. Past the first-fetch bound with no fetch
  and no fresh heartbeat, that launch is now dead: the unit is offered
  again under a fresh claim, and its spawn starts a new child. If the
  orphaned process still runs and fetches first, it claims the unit under
  its old claim, as any earlier offer's child may. The new child's fetch is
  then refused, so the unit never has two children working on it.
- **wftest: a keyed command that exited non-zero is not done for the
  world's check (sw-yvoy).** Since v0.4.0 the engine checks a keyed edge
  effect whose last result failed before applying it again. The fake
  `World` answered done for a `shell.run` scripted to exit non-zero with
  `wftest.Exit` or `ExitOnce`, so the engine skipped the re-run that the
  real shell adapter, which answers not done for a keyed command, would
  have made. A `shell.run` whose result exits non-zero now counts as failed
  for the check, as `FailApply` does.

### Upgrading

- `HeadlessProcess` is now `Start(..., status)`, `State(record)` (running,
  exited, unknown), `Stop(record)` and `Sandboxed()`. `headless_started`
  gains `Status`. A record without it, from an earlier binary, is judged by
  pid as before. A binary whose main is not `MainWith` or `CLI` must
  dispatch `wf.HeadlessSupervisorVerb` to `wf.RunHeadlessSupervisor`, or
  its spawns fail with "the headless supervisor ended before starting".
- **A shell command that relied on an inherited
  `GIT_ALTERNATE_OBJECT_DIRECTORIES`, `GIT_GRAFT_FILE`, `GIT_SHALLOW_FILE`,
  `GIT_REPLACE_REF_BASE` or `GIT_IMPLICIT_WORK_TREE`** no longer sees it.
  Set it in the command's own argv, for example
  `env GIT_SHALLOW_FILE=<file> git ...`.
- **wftest: a test that loops back to a keyed shell edge effect after a
  scripted non-zero `Exit`** now sees the command run again, as in
  production, and takes the route that follows its new result. A workaround
  that scripted the failure with `FailApplyIf` to force the re-run still
  works and can go back to `Exit`. A test that expected the skip asserted
  behavior production never has.

## v0.4.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.4.0`. GitHub installs use the plugin tag
`plugin-v0.4.0`. This release breaks compatibility: effects gain the outcomes
`uncertain` and `refused`, and a keyed effect is checked before it is applied
again; sandboxed runs refuse adapters that implement only `Apply`; Map keys
enter instance ids escaped; `run_started` carries a build stamp; the `spawn`
verb, offered as one bare command, and the cross-family hint add the journal
kinds `harness_checked` and `headless_started`; `LintExec` gains the
`exec-unbound` rule and takes param names (`LintExec(params...)`);
`{records}` ignores document fields; the git adapter ignores inherited
`GIT_*` repository selectors; and so do shell commands. Read Upgrading before
you move a definition, a binary or a live run to it.

### What changed

- **Every run records its build (sw-wxp8).** `run_started` gains a `Build`
  stamp: the engine and workflow modules (path, version, any replacement,
  revision, modified flag), the Go toolchain, GOOS/GOARCH and
  `JournalFormat` 1. It is read from `runtime/debug.ReadBuildInfo`. A gap is
  recorded as unknown, never guessed. A build with `-buildvcs=false`, an
  engine from a `go.work` workspace and an engine from a local-directory
  `replace` all have no revision. The stamp also says where each revision
  came from: `vcs`, `module` (a real module version) or `declared`. A build
  without VCS stamping can declare its revisions at link time:

  ```sh
  M=github.com/alepar/super-workflow/docs/proposals/go-api/wf
  go build -buildvcs=false -ldflags "-X $M.declaredWorkflowRevision=<rev> -X $M.declaredEngineRevision=<rev> -X $M.declaredModified=false" ./cmd/workflow
  ```

  A declared value only fills a gap. A VCS revision or a module version
  always wins. A fork keeps its source run's stamp. The stamp enters no
  definition hash, prompt digest or effect key.
- **`workflow version` prints this binary's stamp** (`--json` for the
  `BuildStamp`). **`status` prints the run's stamp** on a `build:` line, with
  `exact` or `not exact: <why>`. When the binary reading the status is not
  the one that created the run, status adds `this binary differs: <what>`. That
  line is a note only: nothing is refused and nothing is journaled. A run
  started before stamps shows `build: not recorded`.
- **Artifacts from a newer engine are refused by name.** Git and bd
  checkpoint metadata, the snapshot store's meta and manifest, world snapshot
  records and recorded check contexts now refuse a version this engine does
  not know. The refusal reads "<artifact> is format N; this engine reads up to M:
  written by a newer engine, so use that engine or a newer one" and wraps
  `wf.ErrNewerFormat`. Before, the refusal was a generic one, such as
  "unsupported snapshot metadata". A newer hash cache is still discarded and
  rebuilt, since it is only a cache, and its error now names the version.
- **`LintExec` reports a placeholder nothing can bind (sw-j95s).** The new rule
  `exec-unbound` flags a `{name}` in a command's or a read's argv that no param,
  builtin or stored field can bind. The engine binds every such `{name}` when
  the state runs, so that state was certain to halt on an unresolved
  placeholder. The usual cause is script source passed inline (`node -e`,
  `bash -c`), where JavaScript destructuring such as `{execFileSync}` or a
  `${var}` expansion reads as a placeholder. Put the script in a file. Edge
  effects are not checked for this, because a route may attach their run-time
  form with literal args. `LintExec` takes the names of the params a served
  entry supplies (its `Registration` `ParamSpecs`), since a definition may read
  params it never declares with `Param`.
- **A Map key no longer collides with another instance's id (sw-ivuk).** A
  Map child's id held its key as given, so the outer keys `c1` and
  `c1]/Panel[s1` gave the second outer child and the first child's inner
  `Panel` child the same id. `Engine.Next` then never returned and the
  journal grew without bound. The key now enters the id escaped: each `/`,
  `[`, `]` and `%` is written `%XX`, and every other byte is kept. The id
  also feeds unit names and artifact directories, which change the same way
  for those keys. Replay now refuses a second `child_spawned` for an id that
  is already spawned, with `ErrCorruptJournal`, so a collision is an error,
  not a hang.
- **A fork of a fork binds its own records root (sw-3b1q, sw-3nim).** No
  input or output field shadows `{records}` any more; a run param still
  binds it. A child input field named `records` that copied the root held
  the recording run's path, so a fork cut inside that child bound its
  source's records directory and the step was refused. The fork-time
  relocation check also reads a chosen edge's plan as history once a later
  transition of its instance consumed it, as it already did for a done
  effect intent's args: a literal path in that plan's effect args no longer
  refuses the fork.
- **Keyed effects are checked before any re-apply that may double them
  (sw-luwj).** Previously only an intent a crash left without a result was
  checked. A keyed effect whose last result in the run is `failed` (it ran
  and errored) or `uncertain` (see below) is now checked by its key before it
  is applied again, on a backoff retry, a retry or a loop back to the same
  edge. Done is journaled `done` and not applied. Not done is applied. An
  unknown answer is Uncertain. A NonIdempotent effect in that position is
  Uncertain (manual verification), never applied blind. `unavailable` never
  ran and is retried without a check.
- **An adapter call that timed out is `uncertain`, not `unavailable`.**
  `wf.RunTool` wraps a timeout in the new `wf.ErrTimedOut` as well as
  `wf.ErrUnavailable`, so reads behave as before. An effect whose call timed
  out is journaled with the new outcome `uncertain`. It is retried on the
  Unavailable schedule, and each retry checks first. Shell commands keep
  their own timeout (exit 124).
- **A check can return the effect's result.** The new optional
  `wf.CheckResultRuntime` (`CheckResultAt`) returns what a done check found.
  The engine journals it as the `done` result's `Result`, on crash recovery
  and before a re-apply alike. `wf.Adapters.CheckResultAt` exposes it.
- **Sandboxed runs fail closed.** A run made by a rewind or a snapshot
  restore could reach real GitHub: the in-tree `gh` runtime took no context,
  so the sandbox flag was dropped and a rewound run created its issue again.
  Now, in a sandboxed run, an effect whose runtime has no `ApplyAt` is
  refused with `wf.ErrSandboxRefused` and journaled with the new outcome
  `refused`. The edge stops Blocked with no retry, and the reason names the
  adapter, the op and why (`wf.SandboxRefusal`). A check through a runtime
  without `CheckAt` is refused too and answers Unknown. Observations are not
  refused. Shell commands that reach the network themselves are not covered.
- **In-tree adapters.** `gh`'s `IssueCreate` now searches for its key marker
  before creating, and returns the issue it finds instead of creating a
  second one. Its check returns that issue. `gh` refuses every effect and
  check in a sandboxed run (its reads still run). `git` gains `ApplyAt` and
  `CheckAt`: its ops are local, so forks run them as before. `shell` gains
  `CheckAt`.
- **`wftest.Real(world, runtime)`** runs a real adapter's own `Apply` and
  `Check` under the simulator, against a stub the test sets up. The fault
  targets still apply: `CrashAfterIntent` and the fuzz `effect-uncertain`
  fault apply the real effect first and then kill the engine, so the
  adapter's check must find it. The fuzz `effect-timeout` fault on an
  adapter op now models a real timeout (`wf.ErrTimedOut`).
- **A Map inside a Map child is a stated guarantee (sw-fcsg).** The suite
  now runs one nested fixture, a panel of seats for each candidate. It covers
  `Parallel` limits per outer item, stopped seats in both levels' results, a
  budget stop, distinct artifact paths, a crash before and after every
  journal write of the drive, and a `wftest.Check` of a nested definition.
  The guide's Map section states identity, limits, results, budget and
  recovery for nested Maps. No behavior changed.
- **`wftest.Check` simulates named option variants (sw-145v).**
  `CheckConfig.Variants` maps a name to a value of the definition's options
  struct. Check then calibrates and runs every simulation phase once per
  variant and judges coverage once on the union, so an `Edge.When` path that
  one options value never opens no longer needs a false `.Unreachable`. An
  edge or state marked unreachable that any variant reaches is a violation
  naming that variant. Findings carry `FuzzResult.Variant` and their problems
  read `variant <name>: ...`. Before simulating, every `Edge.When` guard must
  hold under at least one variant (`variants: guard holds under no variant:
  ...`). The check uses the new `Def.UnheldGuards(options...)`, which
  evaluates guards with the engine's own rule. A config without `Variants`
  behaves as before.
- **A unit can run on another harness than the coordinator's (sw-drx1).**
  `a.Dispatch(wf.OnFamily(wf.FamilyNamed("codex")), wf.ModelTier(wf.TierTop))`
  runs that state's units as headless codex children at codex's top model;
  `wf.FamilyOther` means the run's other family (codex for a claude
  coordinator, claude for a codex one; `run --family coord=harness` changes
  it). The offer is one command, `spawn <run> --claim <token>`, which starts
  the child's CLI (`codex exec`, `claude -p`, through the new
  `harness.Headless`) with the brief on stdin in its own process session,
  and returns at once.
  - **Confinement:** the child is confined by its own CLI only: Codex's
    workspace-write sandbox with approvals never, or Claude's `dontAsk` with
    an allow list.
  - **Environment:** every harness's session identity is scrubbed, and
    `SUPER_WF_PARENT` tells the child's CLI it is the coordinator's child.
  - **Run flags:** `--headless-cmd`, `--family-home` and `--child-env-drop`
    configure the launch.
  - **Tiers:** they resolve on the child's harness. `--model-map` keys
    qualified with a harness (`codex.top=...`) set its table, which is
    journaled per segment.
  - **Preflight:** each segment checks the child's CLI, its login and, for a
    Codex coordinator, the Codex rule (`setup-codex-rules` prints it, and
    `--write` writes it). An unavailable harness fails its units with class
    `unavailable` and never falls back to the coordinator's.
  - **Liveness:** a child that exits without `done` or `failed` gets a
    recovery offer at once, quoting its stderr, with no resume. A child that
    never fetches is stopped after 120 s, and its unit is offered again.
    Lost attempts and a run's end stop their children's process groups.
  - **Status:** it shows each unit's harness, its pid and why it did not
    start, and each child harness's preflight.
  - **Live testing:** a Claude coordinator with a Codex child has passed a
    live run. A Codex coordinator's launch of a Claude child passed an
    uncoached live smoke with the sw-7mam fix below. Codex-to-Claude children
    are experimental in this release: a Codex coordinator's sandboxed commands
    cannot see its headless children's processes, so it may get a spurious
    recovery offer right after a child claims its unit and cannot stop its
    children when the run ends (sw-gzdt, planned for v0.4.1).
- **A Codex coordinator's spawn offer matches its rule (sw-7mam).** `next`
  printed a cross-harness unit's offer as `cd <ws> && <wf> spawn ...`. Codex
  splits that chain into two commands, and no rule matches `cd`, so the
  spawn verb ran sandboxed even with the rule installed and refused to
  start the child. The offer is now one bare command,
  `<wf> spawn <run> --claim <token> --state-dir <dir>`, for every
  coordinator harness. Spawn needs no `cd`: it starts the child in the run's
  recorded workspace from any directory. The preflight's `codex execpolicy check`
  asks about that exact printed form (`EngineOptions.HeadlessCheck` takes
  it as a new `spawn` argument), so it cannot pass while the real command
  is refused. A spawn that finds itself sandboxed after the check passed
  now says the command was most likely run chained or altered, and no
  longer tells the person to install the rule again. Other Codex commands
  keep their `cd` prefix.
- **The git adapter ignores an inherited repository environment (sw-j721).**
  An engine started from a git hook, or with `GIT_DIR` and `GIT_WORK_TREE`
  exported for a worktree, sent the adapter's ordinary calls (commit, merge,
  worktree, status and the reads) to the repository those variables named.
  Those calls now drop the variables that select another repository
  (`GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_COMMON_DIR`,
  `GIT_OBJECT_DIRECTORY`, `GIT_CONFIG_PARAMETERS`, `GIT_CONFIG_COUNT` with its
  pairs and the rest of `git rev-parse --local-env-vars`), as snapshot calls
  and the writable probe already did. `dev manufacture`'s own `git config`
  calls run without any `GIT_*` variable. The engine's test packages that run
  git now clear every `GIT_*` variable and turn off system and global git
  config before any test starts, so a suite started under those variables
  never writes to the repository they name.
- **Shell commands ignore an inherited repository selector (sw-itkk).**
  `shell.Run` commands, inline and detached, passed `GIT_DIR` and its kin
  through, so a workflow's `git diff` under an engine started from a git
  hook read the hook's repository. They now run without `GIT_DIR`,
  `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_OBJECT_DIRECTORY`,
  `GIT_COMMON_DIR`, `GIT_NAMESPACE` and `GIT_PREFIX`: the workspace defines
  the repository. Identity, credential, transport and config variables
  (`GIT_AUTHOR_*`, `GIT_COMMITTER_*`, `GIT_SSH*`, `GIT_ASKPASS`,
  `GIT_TERMINAL_PROMPT`, `GIT_CONFIG_*`) still pass through.

### Upgrading

- **A workflow that relied on an inherited `GIT_DIR`** to point the git
  adapter at a repository other than the workspace's now gets the
  workspace's. Name the worktree in the effect or observation instead.
  `GIT_CONFIG_GLOBAL`, author and committer variables still pass through.
- **A shell command that relied on an inherited `GIT_DIR`** (or
  `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_OBJECT_DIRECTORY`,
  `GIT_COMMON_DIR`, `GIT_NAMESPACE`, `GIT_PREFIX`) now acts on its
  workspace's repository. Name the other repository in its argv, for
  example `git -C <dir>` or `git --git-dir=<dir>`.
- **`{records}` ignores document fields.** A definition that bound
  `{records}` from an input or output field gets the run's records
  directory instead. Pass a different root under another name.
- **Adapters that only implement `Apply` are refused in forks (sw-luwj).**
  A workflow's own adapter runtime must implement `ApplyAt` (and `CheckAt`,
  or `CheckResultAt`) and decide what `EffectContext.Sandboxed` means for it.
  For local ops, pass through. For a remote it cannot sandbox, refuse with
  `wf.SandboxRefusal`. Until it does, a rewound or restored run stops Blocked
  at its effects. The in-tree `fsx`, `shell`, `git`, `gh` and `bd` need
  nothing.
- **New journal outcomes.** `effect_result` gains the outcomes `uncertain`
  and `refused`. Code that reads journals or `EdgeResult` and compares
  outcomes against `failed`/`unavailable` should treat both as failures. An
  older engine does not know them and would not stop the edge on them. Do
  not drive such a run with an older binary: nothing in this release
  refuses it, and a journal format range is planned (sw-u94w).
- **A rewind no longer reaches remotes through `gh`.** A rewind used to carry
  a fix into an in-flight run now stops at that run's first `gh` effect. A
  live takeover is planned (sw-yl5d).
- **Timeouts.** A `wf.RunTool` timeout still satisfies
  `errors.Is(err, wf.ErrUnavailable)`. Test for `wf.ErrTimedOut` to tell it
  apart.
- **A NonIdempotent edge effect that failed is no longer re-applied** by a
  later traversal of the same edge in the same instance. It is held for
  manual verification.
- **Older engines read stamped journals.** They decode `run_started`
  leniently and ignore `Build`: a v0.3.0 binary's `status` reads a journal
  this engine wrote.
- **Eval and gate builds that pass `-buildvcs=false`** record an unknown
  workflow revision unless they pass the `-ldflags` above.
- **`LintExec` callers** should pass each entry's param names
  (`d.LintExec(names...)`). Without them, a read of a param that only the
  entry supplies is reported as `exec-unbound`. The call without arguments
  still compiles.
- **Map keys holding `/`, `[`, `]` or `%`** give their children new ids,
  unit names and artifact directories. Any other key keeps the id it had.
  A live run keeps the ids its journal recorded: children are matched to
  their items by key, never by recomposing the id. A child the resumed run
  spawns after the upgrade takes the escaped id. Code that parsed a key out of
  an instance id or unit name should read `item.Key`, or unescape `%XX`.
- **Checkers with option-guarded edges** can list one variant per side of
  each guard in `CheckConfig.Variants` and drop the `.Unreachable` marks
  that stood in for the untested side: once a variant reaches such an edge,
  the mark is a violation.
- **New journal kinds `harness_checked` and `headless_started`.** An older
  engine does not know them. Do not drive a run that has cross-harness
  units with an older binary. Runs with no family hints write neither.
- **`--model-map` keys that begin with a harness name and a dot**
  (`codex.top`, `claude.all.effort`) now set that harness's child table and
  no longer the coordinator's. A model key spelled that way was never
  valid, so no working map changes.
- **The coordinator rules sentence now reads** "except through the engine's
  child dispatch (the call or the spawn command next prints)". A check that
  matches the bootstrap text verbatim needs updating.
- **`wf.Instruction` and `wf.DispatchHints` gain `spawn` and `family`
  (JSON).** `wf.RunStatus` gains `Children`, and `wf.UnitStatus` gains
  `Harness`, `Pid` and `StartErr`. All are omitted when unused, so existing
  readers see no change.

## v0.3.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.3.0`. GitHub installs use the plugin tag
`plugin-v0.3.0`. This release breaks compatibility: the `harness` API loses
`Unsupported`, and most checkpoints it takes cannot be forked by older
engines. Read Upgrading before you move a definition, a binary or a live run
to it.

### What changed

- **Built-in opencode adapter.** The `harness` package now has an opencode
  adapter that uses only opencode's public surface: it reads none of
  opencode's storage, runs no program and adds no module requirements. A new
  opencode plugin, `opencode/super-workflow.js` in the engine module and the
  plugin payload, exports `OPENCODE_SESSION_ID` and
  `OPENCODE_PARENT_SESSION_ID` into every command opencode's bash tool runs;
  install it by copying or linking it into `~/.config/opencode/plugins/` or a
  project's `.opencode/plugins/`. The plugin is required: without it an
  opencode session cannot drive a run, and its driving verbs are refused,
  naming `OPENCODE_SESSION_ID`. Units are spawned and resumed with opencode's
  `task` tool, and liveness comes only from the engine's verbs, heartbeats and
  the lease. The `task` tool takes no model, so no tier resolves and a
  `--model-map` is not applied: children run on the coordinator's model. When
  the definition uses tiers or a `--model-map` is given, one degraded `tiers`
  record per run or segment says so. A bare `OPENCODE` variable counts only
  when no other harness's markers are set; when it is set without
  `OPENCODE_SESSION_ID` (a plugin-less opencode started from another harness's
  tab, say), `run` prints a note and journals one degraded `harness hint`
  record. [COORDINATOR.md](docs/proposals/go-api/COORDINATOR.md) documents the
  adapter (written against opencode 1.18.x), the plugin and its limits. The
  adapter is covered by synthetic tests and has passed a live run on
  opencode 1.18.1: the run ended in success with the child's identity
  recorded. (The notes as tagged said it was untested live; the live run
  passed after they were written.)

- **`wf.ShellBound` binds a prompt value as one shell word.** It binds like
  `wf.Bound`, path templates included, but its value is the bound text as
  exactly one POSIX shell word (`sink.Quote`), so `cd [WORKTREE]` in a prompt
  stays one argument whatever the path holds, in prose, a code span, a list
  item or a fenced block. `wf.ShellWords` quotes each element of a
  whitespace-separated list as its own word, and text with no elements binds
  empty. A shell value is never paged. Text no prompt line can carry as one
  word blocks the state: a control character (a line break, a tab, NUL), a
  backtick or invalid UTF-8. In a fork the whole bound text is checked like a
  command argument. `wf.Reference` has no effect on a shell input. The view
  and the definition hash show the mode; definitions that do not use it keep
  their hash. `sink.Command` renders a command line in text the program writes
  whole: an inline code span for one line, a fenced block otherwise.

- **World checkpoints cost what changed, not the world's size.** The git
  adapter hands the repository's object files to the run's snapshot store
  instead of writing a bundle of its whole history each time; the store keeps
  a hash cache of files it has read and trusts packs it has read back whole
  while they are unchanged. On a 310 MB repository a checkpointing submit fell
  from 11-17 s to about 0.5 s, and the store no longer grows by the repository
  at every checkpoint. Forward-incompatible: a checkpoint this engine
  takes of an ordinary clone (git metadata version 3) cannot be forked by an
  older engine, which refuses it. Shallow, partial and alternates clones still
  get version-2 bundles, and checkpoints taken by older engines fork as before.

- **`maxlen` bounds only what an agent submits.** It is checked on validate
  and done (and the calibration and recorded-output probes), no longer on
  compute outputs, Sub inputs, Map items or yield results. Those are built by
  the definition's code or read from the world, and a cap there turned
  ordinary data into a refusal or a halt with no agent to fix it. `pattern`
  is still checked everywhere. A workflow that relied on `maxlen` to refuse a
  computed, read or yielded value must check that length itself.

### Upgrading

- **`harness.Unsupported` is removed.** opencode was its only entry, and it
  now has a built-in adapter. Drop calls to it. A binary that registers its
  own `"opencode"` adapter now fails with `already registered`: remove that
  registration and use the built-in one. An adapter under another name that
  declares `OPENCODE` or `OPENCODE_SESSION_ID` as a marker now fails to
  register too, because those markers are opencode's.
- **Checkpoints are forward-incompatible.** A checkpoint v0.3.0 takes of an
  ordinary clone uses git metadata version 3, which older engines refuse with
  `git restore: invalid metadata`. Do not fork a run started or checkpointed
  under v0.3.0 with an older engine. Shallow, partial and alternates clones
  still get version-2 bundles, and checkpoints taken by older engines fork
  under v0.3.0 as before.
- **`maxlen` no longer refuses computed values.** It is checked only on what
  an agent submits. A workflow that relied on it to refuse a compute output, a
  Sub input, a Map item or a yield result must check that length itself.

## v0.2.1

v0.2.0's plugin payload was missing an engine source file and did not build;
use v0.2.1. The missing file was `wf/lint_maxlen.go`, so any workflow built
from the v0.2.0 plugin failed with `undefined: ruleMaxlenTag`. The engine
module at `docs/proposals/go-api/v0.2.0` is complete and unaffected.

- The plugin payload lists `wf/lint_maxlen.go`.
- An engine test fails when a non-test Go file is missing from the payload
  allowlist, and the package test builds the staged payload offline.

Everything in v0.2.0 below applies, including its Upgrading notes.

## v0.2.0

The engine module is `github.com/alepar/super-workflow/docs/proposals/go-api`
at tag `docs/proposals/go-api/v0.2.0`. GitHub installs use the plugin tag
`plugin-v0.2.0`. This release breaks the API; read Upgrading before you move a
definition or a live run to it.

### What changed

- **Sink types and escaping.** Values pass through typed sinks before they
  reach a shell line, Markdown, a bd label or a path. The new package `sink`
  has `Quote`, `Argv.Line` and `CheckArg` for shell lines; `Text`, `Code`,
  `Link`, `Row` and `Item` for Markdown; `NewLabel`, `MustLabel` and `Labels`
  for bd labels; and `Under` for path components that come from model output.
  `wftest/hostile` ships a shared hostile-input corpus that every renderer's
  round-trip test runs. The harness, `wf`, `bd`, `git`, `gh` and the feature
  example all use these sinks.
- **Fenced result files.** A result file that is exactly one fenced code block
  (```` ``` ```` or ```` ```json ````) holding valid JSON is unwrapped and
  parsed. The record carries a `Normalized` note. Prose around the block, two
  blocks, another info string or invalid JSON is refused as before. String,
  `any` and `RawMessage` outputs are never altered.
- **`maxlen` tag.** `maxlen:"N"` caps a string field, a list of strings or a
  pointer to either, in characters. The agent sees it as `maxLength`. It is
  checked wherever `pattern` is, and the `maxlen-tag` lint rule refuses an
  invalid tag or one on another type. Untagged definitions keep the same hash
  and schema.
- **Definition hash memo.** A definition handed to an engine is frozen and is
  walked and hashed once per process. Asset files are still read on every
  call. Hash values are unchanged.
- **Faster CLI calls.** The run lock is polled every 5ms instead of 50ms.
  `TuneGCForCLI` sets GOGC to 400 for a one-call process unless GOGC is set in
  the environment; `MainWith` calls it. Journal reads and state view walks are
  cheaper.
- **Duplicate child names.** Siblings that share a child name each run their
  own definition. The new lint rule `child-name-duplicate` refuses two child
  definitions that share a name but differ in structure or asset root, and
  `Engine.Run` refuses such a definition at start, re-attach and replay.
  Existing runs resume through `next` and `resume`.

### Upgrading

- **`git.Commit` no longer globs.** Its paths are matched literally. A
  definition that commits a pattern must call `git.CommitGlob`.
- **Git 2.36 or newer.** The engine reads `git worktree list -z`. `git status
  -z` lists a rename as two paths, the new path and then the source.
- **bd label encoding.** Labels are percent-encoded for `%`, `,`, `"`, CR, LF
  and edge whitespace.
  - Non-key labels and `RootLabel` values that hold a raw `%` or edge
    whitespace no longer match beads stamped by v0.1.0, because `ReadyIn` and
    `ListByLabel` query the encoded form.
  - An empty label is an error.
  - Key labels that hold `%` or edge whitespace changed form. `Check` also
    finds the earlier stamp where that is unambiguous.
- **gh effect-key marker.** The marker now encodes anything that would close
  the comment or break the search phrase, with no fallback to the old form.
  This matters only for a live key that holds `%`, `"`, `\`, `<`, `>` or a
  control byte.
- **Stale replay prompts.** Replaying a journal recorded by v0.1.0 shows Stale
  prompt entries where input rendering changed. Outputs still feed and the
  verdict is the same.
- **Refused control bytes.** Run ids, map item keys and integer gate answers
  that hold control bytes are refused, as is a Stop-hook command that is not
  valid UTF-8.

## v0.1.0

First public release.

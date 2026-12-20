---
name: super-workflow-eval
description: Use when building an evaluation suite for a super-workflow, A/B testing a prompt, parameter, model, or shape change from saved checkpoints, or hillclimbing workflow quality and token efficiency.
---

# Evaluate and hillclimb a super-workflow

Use the engine's built-in checkpoint, rewind, adoption, output, and usage primitives instead
of writing custom journal parsers, manual git-clone fork scripts, or token-log scrapers.
The engine gives you deterministic slicing and extraction; you supply the hypothesis,
comparison boundary, semantic grading, and keep/revert judgment.
To generate data-driven optimization hypotheses from a completed run's usage and
transcripts first, run `super-workflow-optimize` and bring its ranked candidates here.

Examples below use a **named workflow binary** (`MainConfig.Binary` set, such as `./super`),
where driver verbs live under `wf` and take `--run-id <id>` (top-level `<bin> next` is the
coordinator bootstrap verb and rejects `--adopt`). For the **generic** `workflow` CLI
(`MainConfig.Binary == ""`), drop `wf` and pass `<run>` positionally (for example,
`workflow dev rewind <run> ...`, `workflow next <run> --adopt`, `workflow outputs <run>`).

## Responsibility split

| Layer | Owns | Engine command / surface |
| --- | --- | --- |
| **Engine (`v0.11.0+`)** | World checkpoints, change detection, isolated forks, stop boundaries, parameter/model overrides, typed output dumps, slice-scoped usage | `run --snapshots --headless`, `wf dev checkpoints`, `wf dev rewind`, `wf next --adopt`, `wf drive`, `wf outputs`, `wf usage` |
| **Agent (you)** | Picking the hypothesis and allowed edit surface, naming closure-edited states (`--changed`), choosing the reconvergence stop boundary, mapping outputs when a seam breaks, semantic grading, deciding keep/revert | Thin loop over baselines + grading rubric |

If you find yourself parsing `journal.jsonl`, walking `records/artifacts/`, or copying
worktrees by hand, stop and use the corresponding engine verb below.

## Phase 1: Build the baseline (`build-eval`)

1. **Record baselines with `--snapshots` (and `--headless <harness>` for `wf drive`).**
   Every run you plan to slice later must be created with `--snapshots`. If you plan to
   drive sliced forks headlessly with `wf drive`, also pass `--headless <harness>` when
   starting the source run:

   ```sh
   <base-bin> run <def> --snapshots --headless <harness> \
     --state-dir <base-state> --workspace <base-ws> [--assets <base-assets>]
   ```

   Version-2 snapshots store checkpoints in a content-addressed bare git repository
   (`<run>/snapshots/store.git`), capturing `git` state (excluding ignored files such as
   `target/` unless listed in `MainConfig.SnapshotFiles`) plus `records/`, `out/`, and
   `prompt/`.
2. **Split into search and held-out sets.**
   Divide your baseline runs into a **search set** (used during rapid iteration) and a
   **held-out set** (untouched during iteration, used only to verify candidate wins before
   keeping them). Prefer real historical failures and representative tasks over synthetic
   happy paths.
3. **Define explicit criteria before editing.**
   For each baseline case, write down what must pass or survive (for example, "finding F4
   still appears in the deduped pool, even reworded", "no new blocking false positives",
   "slice uncached input tokens drop at least 15%"). Review the baseline set and graders
   with the user before starting the hillclimb loop.

## Phase 2: Run a checkpoint-sliced A/B

Never re-run an entire workflow when only one stage changed. Use the ended source run only
to pick a checkpoint (and for full-run acceptance); fork **both** a baseline arm and a
candidate arm from that same checkpoint to the same logical stop boundary so usage and
outputs stay strictly apples-to-apples.

1. **Pick the cut checkpoint (no files created).**

   For a definition or prompt change, inspect the first divergence:

   ```sh
   <cand-bin> wf dev rewind --run-id <run> --state-dir <base-state> --workspace <base-ws> \
     [--assets <cand-assets>] --to unchanged --dry-run --json
   ```

   - The report names the first diverged state, why it changed (`shape`, `prompt`, `checks`,
     `edges`), and the candidate cut sequence number (`Cut`).
   - **Closure caveat:** the engine cannot inspect Go code inside `Route`, `Check`, or
     `Compute` closures. When a binary changes without changing declared state identities,
     it refuses and tells you to name the edited states with `--changed <def>/<state>[,...]`.
   - **Parameter-only, model-only, or targeted-stage experiments:** `--to unchanged` cannot
     infer divergence from an unchanged definition. List checkpoints and pick an explicit
     cut instead:

     ```sh
     <base-bin> wf dev checkpoints --run-id <run> --state-dir <base-state> --json
     ```

     Then use `--to before:<state>` (refuses with candidate seqs if `<state>` has multiple
     visits so it never guesses) or `--to <seq>`.

2. **Fork both baseline and candidate from the same cut to the same stop boundary.**

   ```sh
   # Baseline fork (stops at the same reconvergence state)
   <base-bin> wf dev rewind --run-id <run> --state-dir <base-state> --workspace <base-ws> \
     --to <cut-seq> --out <base-fork-dir> --halt-before <reconvergence-state> --json \
     [--assets <base-assets>]

   # Candidate fork (same checkpoint, same logical stop, with your change/override)
   <cand-bin> wf dev rewind --run-id <run> --state-dir <base-state> --workspace <base-ws> \
     --to <cut-seq> --out <cand-fork-dir> --halt-before <reconvergence-state> --json \
     [--assets <cand-assets>] \
     [--param k=v] \
     [--model-map tier=model]
   ```

   - Pass `--halt-before ""` to clear inherited breakpoints if you want a fork to run to
     completion.
   - Never mutate an `--assets` directory while an active run references it.

3. **Adopt and drive both forks headless.**

   Carry `--assets` (the fork's asset root) into both `wf next --adopt` and `wf drive`:

   ```sh
   # Baseline fork
   <base-bin> wf next --run-id <base-fork-run> --state-dir <base-fork-dir>/state \
     --workspace <base-fork-dir>/workspace [--assets <base-assets>] --adopt
   <base-bin> wf drive --run-id <base-fork-run> --state-dir <base-fork-dir>/state \
     --workspace <base-fork-dir>/workspace [--assets <base-assets>] --json

   # Candidate fork
   <cand-bin> wf next --run-id <cand-fork-run> --state-dir <cand-fork-dir>/state \
     --workspace <cand-fork-dir>/workspace [--assets <cand-assets>] --adopt
   <cand-bin> wf drive --run-id <cand-fork-run> --state-dir <cand-fork-dir>/state \
     --workspace <cand-fork-dir>/workspace [--assets <cand-assets>] --json
   ```

   Check the exit code and payload carefully:
   - Exit `10` (`DrivePaused`): inspect the JSON output (or `wf status --json`) to confirm
     it stopped at your expected `--halt-before` breakpoint — exit `10` also signals other
     human stops (gates, halts, recovery pauses).
   - Exit `0`: run completed cleanly.
   - Exit `7`: run already ended (includes non-success ends; check terminal outcome).

4. **Extract bounded slice outputs and usage from both forks.**

   Query **both** forks with `--since-rewind` (do **not** compare a halted candidate fork
   against the full source run via `--since-seq <cut>`, because `--since-seq` is a lower
   bound with no upper bound and would include downstream work after the stop, inflating
   reported savings):

   ```sh
   # Baseline fork
   <base-bin> wf outputs --run-id <base-fork-run> --state-dir <base-fork-dir>/state \
     --since-rewind --json
   <base-bin> wf usage --run-id <base-fork-run> --state-dir <base-fork-dir>/state \
     --since-rewind --json

   # Candidate fork
   <cand-bin> wf outputs --run-id <cand-fork-run> --state-dir <cand-fork-dir>/state \
     --since-rewind --json
   <cand-bin> wf usage --run-id <cand-fork-run> --state-dir <cand-fork-dir>/state \
     --since-rewind --json
   ```

   `wf outputs` returns one flat list sorted by `seq` covering all three typed output kinds:
   - `artifact:<name>` — external `Artifact[T]` files from **accepted** submissions only
     (`path`, `hash`).
   - `state:<def>/<state>` — inline accepted agent or compute JSON (`value`, `hash`).
   - `yield:<def>/<state>` — non-empty settled `Sub`/`Map` terminal results (`value`, `hash`,
     `outcome`).

   `wf usage --since-rewind` excludes inherited pre-cut usage and never mutates cached
   full-run SQLite usage tables. (Compare `hash` first for exact equality; use `value` or
   open `path` for semantic grading.)

## Comparing across reshaped workflows

When a refactor splits or merges a step (for example, `Scout` becomes
`ScoutPlan -> ScoutScan -> ScoutMerge`), do **not** try to align internal steps:

- **Compare at the reconvergence boundary.** Cut *before* the changed region and halt
  *before* the first unchanged downstream consumer (or at the enclosing `Sub` exit).
- **Keep seams stable.** Preserved `Artifact[T]` names stay matched by `artifact:<name>`
  even when the producing state name and on-disk directory change. Preserved `Sub`/`Map`
  yields and downstream `Compute` outputs stay matched by `yield:` / `state:`.
- **When a seam genuinely breaks** (for example, one output is split into two renamed
  fields), read `wf outputs --json` and `graph` from both forks and map old to new for
  that A/B comparison.

## Phase 3: Hillclimb loop (`hillclimb`)

1. **Fix the allowed edit surface** before looping (prompt templates, `--param` toggles,
   `--model-map`, or workflow graph shape). Change **one** focused thing per iteration so
   wins and regressions stay attributable.
2. **Iterate on the search set:** propose a hypothesis -> run baseline and candidate forks
   across the search set -> inspect output diffs, semantic pass/fail, and slice usage
   deltas -> keep or revert. Discard changes that land within noise or regress a required
   criterion on any case.
3. **Promote cautiously:**
   - Re-run surviving wins on the **held-out set** to rule out overfitting.
   - Run **occasional full end-to-end runs** before locking in a change. Sliced runs are
     fast local filters; they can miss downstream compounding effects (for example, a
     noisier scout causing extra judge or fix rounds later).

## Practical hazards

- **Cut before parallel fan-outs, not inside them.** Forking a snapshot while sibling `Map`
  or `SpawnGraph` children are live treats those siblings as orphans. Always cut at the
  entry of the `Map` or `Sub`.
- **External state is not snapshotted.** Only registered `WorldSnapshotter` adapters
  (currently `git`) plus `records/`, `out/`, and `prompt/` are captured. `scratch/`, remote
  APIs, and external trackers are excluded.
- **Unambiguous fork identity.** `wf dev rewind` hashes `--halt-before`, `--param`
  (including normalized `ParamPaths`), and `--model-map` into the fork identity so identical
  retries reuse the same pending fork while distinct overrides fork separately. Snapshot
  forks still require a fresh `--out` directory.

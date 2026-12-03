# Contributing to super-workflow

The Go engine is in `docs/proposals/go-api`. It requires Go 1.26 or later.
The module path is `github.com/alepar/super-workflow/docs/proposals/go-api`.
The [engine guide](docs/proposals/go-api/README.md) describes its API and
the [public vision](SUPER-WORKFLOW-VISION.md) explains the design.

## Build and test

From the engine module, run the formatting, build and test checks.

```sh
gofmt -l .
go vet ./...
go test -count=1 -p 2 ./...
GOOS=darwin GOARCH=arm64 go build ./...
```

Regenerate `OUTPUT.txt` with `bash scripts/regen-output.sh` in that module
when a change affects the generated examples. The excerpt test compares
the checked-in file with fresh output.

From the repository root, run `bash scripts/test-authoring-skill.sh` and
`python3 scripts/test-package-plugin.py` for any change to a file listed
in `packaging/payload-files.txt`, the packaged skill, the plugin manifests
or the release tooling. Both tests read from the committed tree. The
[release guide](packaging/README.md) covers the staged checkers and
native install smoke.

## Contribute

Keep the engine usable across harnesses. Put workflow decisions in the
definition and reusable protocol or state handling in the engine.
Use synthetic fixtures to exercise behavior in tests. Include the
verification commands and results when handing off a change.

### Keep the authoring skill current

The authoring skill (`skills/super-workflow/SKILL.md` and `workflow-checks.md`) teaches
agents to write workflow definitions. A change that adds or alters something a workflow
author uses updates the skill in the same change: a builder API, a dispatch or step
option, prompt template syntax, a lint, a `wftest` helper, or a rule for how a
definition must be written. Say in the handoff which skill text changed, or that the
change has nothing an author acts on. Runner flags, journal shapes and driving protocol
belong in the engine guide and `COORDINATOR.md`, not in the skill.

### Text that is parsed

- Decide whether a string is prose or data. Prose is shown to a reader and never parsed.
  Data has a type from `form` or `sink`; do not pass it as `string`.
- Never build data by concatenation, `Sprintf` or `Join`, and never recover it with `Split`,
  `Cut`, a prefix test or a regular expression. Use the type's constructor and parser. If no
  type fits, add a grammar to `form` with its parser beside its formatter; the corpus test
  covers it automatically.
- Identifiers are minted (`F1`, `W3`), never derived from a title, a location or a message.
  A reference is checked by membership in the recorded set.
- A list is a slice or a JSON array. Do not write a list into one line that code reads back.
- Paths, revisions and digests have one type per form. Convert with the named function;
  never compare an absolute path with a relative one.
- A parser returns a value, absent, or an error. Do not turn a malformed value into "none"
  or a default. Do not match on error text; return and test the typed class.
- Do not read a screen, a log line written for people, or another tool's private files to
  decide anything.
- What an agent must return is a typed JSON output checked at submission. Put the shape in
  the prompt with the generated rendering, not in your own words.
- Scripts read JSON. A script does not `grep`, `awk` or `sed` a record this project writes.
- The gate refuses a new parsing site that is not in `parsing-allowlist.txt`. Adding a line
  there needs a reason a reviewer will accept: an external tool's output parsed in its
  adapter is one; convenience is not.
- The allowlist is `docs/proposals/go-api/parsing-allowlist.txt`, checked by
  `TestParsingAllowlist` in that module (`go test -run TestParsingAllowlist -v .` prints
  its totals). A count may go down, never up without a reviewed reason; when you remove a
  site, lower or delete its line.

### Abstractions and Go interfaces

- Default to concrete structs and generic value types. Return concrete structs; accept an interface only at a real decoupling seam (external adapters, harnesses, storage backends, or a strategy with at least two implementations). Do not wrap a single concrete engine or service in a 1:1 interface.
- Keep interfaces small and capability-complete; avoid optional-interface proliferation. Type-asserting optional capabilities (`x.(OptionalCap)`) breaks silently through decorators and test wrappers. Put universal arguments (like context or check results) in the core interface, describe static capabilities with a concrete metadata/profile struct, and provide `Unwrap()` on wrappers when an optional capability must survive decoration.
- Never switch on adapter or harness names in engine core. Core `wf/` code does not branch on `"bd"`, `"git"`, `"shell"`, `"claude"`, `"codex"`, `"pi"`, or `"agy"`; express tool and harness differences through registered adapter capabilities or harness metadata so a new workflow or harness works without editing `wf/`.
- Keep static graph primitives closed and concrete. Types that `Inspect`, `Lint`, and `Hash` walk (`Edge`, `Budget`, `Pred`, `Artifact`, `Observation`, `DispatchOption`) stay closed value types or sealed marker interfaces. Put universal per-kind behavior on `stepKind` (`childDefs`, `observations`, `outputType`, `retryPolicy`, `classRoutes`, `triggers`) instead of adding new `n.kind.(type)` switches.
- Use one pure value pipeline from typed facts to persisted outputs. Derive readiness, status lines, reports, and terminal outcomes from one immutable assessment value computed from typed facts; never mutate an assessment after persisting it, patch rendered prose on disk, or re-parse prose or pretty-printed JSON to recover a decision.
- Pass explicit per-definition wiring builders. Reusable subgraph builders take a typed config/builder struct (and a narrow strategy interface only where policy varies); never store per-`*wf.Def` wiring in package-global `sync.Map`s or pass 15+ field bags of closures.

### Writing agent prompts

- State the goal and what done looks like. Leave the method to the agent.
- Hard rules only for a machine contract the engine or a parser reads (a typed output, a printed engine step), a decision the user reserved, or a side effect outside the run. Say which of these a hard rule is.
- Each result format has one source. Render the fields and status words an agent returns from the code that reads them, and delete the old format when its reader goes away.
- Every required outcome has a valid way to report that a precondition was not met, and that report goes to a route that can act on it.
- Trust a prior agent's judgment unless the evidence conflicts. Check the machine facts that bind an action: a commit, an artifact id, a tracker status.
- Everything else is guidance. The agent may depart from it and says why in its report.
- Name the hazard and the result to observe, not a procedure: "the tests must import this worktree's copy of the package", not "check that the runner resolves inside the worktree". Commands and ordering are examples, unless the engine reads them as protocol.
- Do not write rules for situations nobody has seen. The agent handles what is not foreseen; that is why it is in the loop.
- When an agent fails by following text literally, first delete or loosen text. Add a rule only when nothing smaller fixes it.

## Merge policy

A feature lands on main as one squash commit. Published history on main is
never rewritten. Fix forward with a new commit.

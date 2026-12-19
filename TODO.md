# TODO

## AGY headless children

Headless `agy -p` children are supported as of super-workflow v0.13.0. The
adapter requires AGY 1.6.0 or later to avoid the concurrent startup recovery
defect. Keep earlier AGY versions on the paged coordinator path with native
subagents.

Watch the upstream report [antigravity-cli #1884](https://github.com/google-antigravity/antigravity-cli/issues/1884)
for regressions affecting concurrent headless launches.

## AGY cross-session prompt caching

Watch the upstream report that per-session conversation IDs and worktree
paths limit prompt-cache reuse across sibling sessions. Check the fix before
estimating savings from shared prompt delivery for AGY.
[antigravity-cli #1960](https://github.com/google-antigravity/antigravity-cli/issues/1960)

## AGY session forking

Watch upstream support for creating independent children with inherited parent
history. All of these issues were open on 2026-12-18.

- [antigravity-cli #982](https://github.com/google-antigravity/antigravity-cli/issues/982):
  headless `agy -p --fork --conversation <id>` with a new conversation ID.
- [antigravity-cli #1837](https://github.com/google-antigravity/antigravity-cli/issues/1837):
  scriptable CLI forking with worktree directory binding.
- [antigravity-cli #1316](https://github.com/google-antigravity/antigravity-cli/issues/1316):
  native `invoke_subagent` context inheritance, including full parent history
  via a proposed `parent_context` option. No dedicated `fork:` parameter
  request was found.
- [antigravity-cli #2162](https://github.com/google-antigravity/antigravity-cli/issues/2162):
  native forking with reuse of the parent's cached prefix.
- [antigravity-cli #2498](https://github.com/google-antigravity/antigravity-cli/issues/2498):
  forked sessions miss the parent's warm prompt cache on their first turn.

Verify that a fork preserves the parent conversation, inherits the intended
history and uses the child's workspace before enabling forked AGY dispatch.

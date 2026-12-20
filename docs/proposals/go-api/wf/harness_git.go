package wf

import "github.com/alepar/super-workflow/docs/proposals/go-api/harness"

// GitWritableRemedy is the one shared fix text for an agent sandbox whose repo
// git dir is not writable. git.WritableCheck returns it as its Remedy and
// Bootstrap prints it in the coordinator notes, so neither restates it.
// It only describes the setting; no code path writes any profile or sandbox
// configuration.
func GitWritableRemedy(harnessName string) string {
	if rem := harness.For(normalizeHarness(harnessName)).Coordinator().GitWritableRemedy; rem != "" {
		return rem
	}
	return "make the repo's git dir writable for the agent (its sandbox or file permissions currently deny writes to it); " +
		"for a linked worktree that is the common git dir (`git rev-parse --git-common-dir`). " +
		gitWritableCaveat
}

// gitWritableCaveat warns what a writable git dir costs: hooks and config run
// on the host, outside the agent sandbox.
const gitWritableCaveat = "Caveat: a writable git dir also lets the sandboxed agent write .git/hooks and .git/config, " +
	"which run outside the sandbox on the host's next git command"

// Package childenv decides what environment a process the engine starts
// gets. An engine started from a git hook, or with GIT_DIR exported for a
// worktree, inherits variables that would send a child's git to a repository
// other than the one the child was started for.
//
// Owns: the one table of inherited names a child does not get, by kind of
// child, and For, which builds a child's environment from it.
// Does not: scrub this process's own environment, or know a harness's
// identity markers, bd's storage overrides or a run's EnvDrop names; their
// owners remove those from what For returns.
// Extend by: a name is a row of table; a child with a different need is a
// Kind. Every exec.Cmd the engine builds takes its Env from For
// (TestChildEnvGate).
package childenv

import (
	"os"
	"path/filepath"
	"strings"
)

// Kind is the kind of child an environment is built for.
type Kind int

const (
	// Command is a child that is not the engine's own git: a workflow
	// command, a headless agent child, bd, gh, a manufacture world action,
	// a host tool. Git's repository selectors are dropped; identity,
	// credential, transport and config variables (GIT_AUTHOR_*, GIT_SSH*,
	// GIT_ASKPASS, GIT_CONFIG_*) pass. It is the zero value, so a start that
	// names no kind drops the selectors.
	Command Kind = iota
	// Engine is this program started again (a detached runner, its double
	// fork). Nothing is dropped: it builds its own children's environments.
	Engine
	// RepoGit is the git adapter's git in a repository it names with -C:
	// the names `git rev-parse --local-env-vars` prints, the
	// GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n pairs GIT_CONFIG_COUNT enables,
	// and the variables that change how git reads every pathspec.
	RepoGit
	// RepoProbe is the git-writable probe's git: RepoGit less the pathspec
	// variables.
	RepoProbe
	// IsolatedGit is git on a checkout or fork that must never reach back to
	// its source, and a fan-out coordinator in one: every GIT_* name.
	IsolatedGit
	// OwnedGit is git on a repository the engine owns: every GIT_* name, and
	// git's system and global configuration and its terminal prompt off.
	OwnedGit
)

// kinds is a set of Kind.
type kinds uint

func of(ks ...Kind) kinds {
	var set kinds
	for _, k := range ks {
		set |= 1 << k
	}
	return set
}

func (s kinds) has(k Kind) bool { return s&(1<<k) != 0 }

// row is one inherited name, or every name with one prefix, and the kinds of
// child that do not get it.
type row struct {
	name   string
	prefix bool
	drop   kinds
}

var (
	// selector: the name points git at a repository, object store, index or
	// history other than the working directory's.
	selector = of(Command, RepoGit, RepoProbe)
	// repoLocal: the rest of what git itself clears before it enters
	// another repository.
	repoLocal = of(RepoGit, RepoProbe)
)

// table is every inherited name a child does not get. The two all-GIT_*
// kinds are its last row.
var table = []row{
	{name: "GIT_DIR", drop: selector},
	{name: "GIT_WORK_TREE", drop: selector},
	{name: "GIT_IMPLICIT_WORK_TREE", drop: selector},
	{name: "GIT_INDEX_FILE", drop: selector},
	{name: "GIT_OBJECT_DIRECTORY", drop: selector},
	{name: "GIT_ALTERNATE_OBJECT_DIRECTORIES", drop: selector},
	{name: "GIT_COMMON_DIR", drop: selector},
	{name: "GIT_PREFIX", drop: selector},
	{name: "GIT_GRAFT_FILE", drop: selector},
	{name: "GIT_SHALLOW_FILE", drop: selector},
	{name: "GIT_REPLACE_REF_BASE", drop: selector},
	// Not in git's own list, so the git adapter's kinds pass it.
	{name: "GIT_NAMESPACE", drop: of(Command)},
	{name: "GIT_NO_REPLACE_OBJECTS", drop: repoLocal},
	{name: "GIT_CONFIG", drop: repoLocal},
	{name: "GIT_CONFIG_PARAMETERS", drop: repoLocal},
	{name: "GIT_CONFIG_COUNT", drop: repoLocal},
	{name: "GIT_CONFIG_KEY_", prefix: true, drop: repoLocal},
	{name: "GIT_CONFIG_VALUE_", prefix: true, drop: repoLocal},
	{name: "GIT_LITERAL_PATHSPECS", drop: of(RepoGit)},
	{name: "GIT_GLOB_PATHSPECS", drop: of(RepoGit)},
	{name: "GIT_NOGLOB_PATHSPECS", drop: of(RepoGit)},
	{name: "GIT_ICASE_PATHSPECS", drop: of(RepoGit)},
	{name: "GIT_", prefix: true, drop: of(IsolatedGit, OwnedGit)},
}

// set is what a kind's child gets whatever was inherited.
var set = map[Kind][]string{
	OwnedGit: {"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"},
}

// Drops reports whether a child of kind does not get the inherited name.
func Drops(kind Kind, name string) bool {
	for _, r := range table {
		if r.drop.has(kind) && (r.name == name || r.prefix && strings.HasPrefix(name, r.name)) {
			return true
		}
	}
	return false
}

// For is the environment of a child of kind started from environ (this
// process's os.Environ(), or one a caller already narrowed): environ less
// the names the table drops for kind, then the kind's own settings. It
// returns a new slice.
func For(kind Kind, environ []string) []string {
	env := make([]string, 0, len(environ)+len(set[kind]))
	for _, kv := range environ {
		if name, _, _ := strings.Cut(kv, "="); !Drops(kind, name) {
			env = append(env, kv)
		}
	}
	return append(env, set[kind]...)
}

// InDir is env with PWD naming dir, for a child started in dir. os/exec sets
// PWD only for a Cmd whose Env is nil; a start that used to leave Env nil
// keeps its PWD through this. An empty dir changes nothing.
func InDir(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	pwd, err := filepath.Abs(dir)
	if err != nil {
		return env
	}
	return append(env, "PWD="+pwd)
}

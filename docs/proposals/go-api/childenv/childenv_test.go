package childenv

import (
	"os"
	"slices"
	"testing"
)

// every is each exact name of the table, one name under each prefix row, and
// names no kind but the all-GIT_* ones drops.
var every = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_PREFIX", "GIT_GRAFT_FILE", "GIT_SHALLOW_FILE",
	"GIT_REPLACE_REF_BASE", "GIT_NAMESPACE", "GIT_NO_REPLACE_OBJECTS", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS",
	"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS",
	"GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
	"GIT_AUTHOR_NAME", "GIT_SSH_COMMAND", "GIT_ASKPASS", "GIT_TERMINAL_PROMPT", "GIT_CONFIG_GLOBAL", "PATH", "HOME", "GITHUB_TOKEN",
}

// Each kind drops exactly the names its callers dropped before the table
// replaced their own lists: a workflow command the shell adapter's twelve,
// the git adapter's calls git's fifteen repository-local names, the config
// pairs and the pathspec switches, the writable probe the same less the
// pathspec switches.
func TestEachKindDropsItsNames(t *testing.T) {
	selectors := []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_PREFIX", "GIT_GRAFT_FILE", "GIT_SHALLOW_FILE", "GIT_REPLACE_REF_BASE"}
	probe := append(slices.Clone(selectors), "GIT_NO_REPLACE_OBJECTS", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0")
	allGit := every[:len(every)-3]
	for _, c := range []struct {
		name string
		kind Kind
		want []string
	}{
		{"Command", Command, append(slices.Clone(selectors), "GIT_NAMESPACE")},
		{"Engine", Engine, nil},
		{"RepoGit", RepoGit, append(slices.Clone(probe), "GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS")},
		{"RepoProbe", RepoProbe, probe},
		{"IsolatedGit", IsolatedGit, allGit},
		{"OwnedGit", OwnedGit, allGit},
	} {
		var got []string
		for _, name := range every {
			if Drops(c.kind, name) {
				got = append(got, name)
			}
		}
		want := slices.Clone(c.want)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s drops %q, want %q", c.name, got, want)
		}
	}
}

func TestForBuildsAChildsEnvironment(t *testing.T) {
	environ := []string{"PATH=/bin", "GIT_DIR=/other/.git", "GIT_NAMESPACE=ns", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_AUTHOR_NAME=A", "GIT_DIRECTORY=kept"}
	for _, c := range []struct {
		name string
		kind Kind
		want []string
	}{
		{"Command", Command, []string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_AUTHOR_NAME=A", "GIT_DIRECTORY=kept"}},
		{"Engine", Engine, environ},
		{"RepoGit", RepoGit, []string{"PATH=/bin", "GIT_NAMESPACE=ns", "GIT_AUTHOR_NAME=A", "GIT_DIRECTORY=kept"}},
		{"IsolatedGit", IsolatedGit, []string{"PATH=/bin"}},
		{"OwnedGit", OwnedGit, []string{"PATH=/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}},
	} {
		if got := For(c.kind, environ); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if environ[1] != "GIT_DIR=/other/.git" {
		t.Error("For changed the environment it was given")
	}
}

func TestInDirNamesTheDirectory(t *testing.T) {
	if got := InDir([]string{"PWD=/stale"}, "/work"); !slices.Equal(got, []string{"PWD=/stale", "PWD=/work"}) {
		t.Errorf("%q", got) // os/exec keeps the last of a repeated name
	}
	if got := InDir([]string{"A=1"}, ""); !slices.Equal(got, []string{"A=1"}) {
		t.Errorf("no directory: %q", got)
	}
}

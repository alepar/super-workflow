package wf

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hostileSelectors makes the test's environment that of an engine started
// from a git hook in another repository, and returns the workspace a child
// must act on and the output selectorScript prints there.
func hostileSelectors(t *testing.T) (ws, want string) {
	t.Helper()
	repo := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return dir
	}
	ws, other := repo(), repo()
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	for _, name := range []string{"GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_PREFIX",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_GRAFT_FILE", "GIT_SHALLOW_FILE", "GIT_REPLACE_REF_BASE", "GIT_IMPLICIT_WORK_TREE"} {
		t.Setenv(name, filepath.Join(other, ".git", "fixture"))
	}
	t.Setenv("GIT_AUTHOR_NAME", "Fixture Author")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	return ws, ws + "\nauthor=Fixture Author count=0\ndir=unset tree=unset index=unset\npwd=" + ws + "\n"
}

// selectorScript prints the repository git finds, any selector that arrived,
// the identity and config variables that must, and PWD.
const selectorScript = `git rev-parse --show-toplevel; env | grep -E '^GIT_(DIR|WORK_TREE|INDEX_FILE|OBJECT_DIRECTORY|COMMON_DIR|NAMESPACE|PREFIX|ALTERNATE_OBJECT_DIRECTORIES|GRAFT_FILE|SHALLOW_FILE|REPLACE_REF_BASE|IMPLICIT_WORK_TREE)='; echo "author=$GIT_AUTHOR_NAME count=$GIT_CONFIG_COUNT"; echo "dir=${GIT_DIR-unset} tree=${GIT_WORK_TREE-unset} index=${GIT_INDEX_FILE-unset}"; echo "pwd=$PWD"`

// An adapter's tool that names no kind of child (gh, bd outside a sandbox, a
// host tool) acts on its directory's repository under a hostile inherited
// GIT_DIR; identity and config variables still arrive (sw-8fdr).
func TestAToolIgnoresAnInheritedRepositorySelector(t *testing.T) {
	ws, want := hostileSelectors(t)
	res, err := RunTool(Tool{Bin: "sh", Args: []string{"-c", selectorScript}, Dir: ws})
	if err != nil || res.Exit != 0 || res.Stdout != want {
		t.Errorf("%+v %v, want stdout %q", res, err, want)
	}
}

// A manufacture world action does too (sw-8fdr).
func TestAWorldActionIgnoresAnInheritedRepositorySelector(t *testing.T) {
	ws, want := hostileSelectors(t)
	out, err := runWorldAction(nil, ws, []string{"sh", "-c", selectorScript}, ws)
	if err != nil || out != want {
		t.Errorf("%q %v, want %q", out, err, want)
	}
}

// A headless child's preflight does too (sw-8fdr). The child itself is not
// run here: the suite's supervisor is this test binary, whose TestMain clears
// every GIT_* name before it starts the child.
func TestAHeadlessPreflightIgnoresAnInheritedRepositorySelector(t *testing.T) {
	ws, want := hostileSelectors(t)
	t.Chdir(ws)
	if out, code := runCheck([]string{"sh", "-c", selectorScript}, os.Environ()); code != 0 || string(out) != want {
		t.Errorf("%q exit %d, want %q", out, code, want)
	}
}

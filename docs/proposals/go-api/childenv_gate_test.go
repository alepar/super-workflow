package goapi_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The child environment gate: every process the engine starts gets its
// environment from childenv.For, so no start inherits git's repository
// selectors by leaving Env unset. A site is a call or literal that builds a
// process (processStarts) in non-test engine code; the declaration holding
// it must call childenv.For at least once per site. A declaration that
// cannot is a line of childEnvExceptions with its site count and a reason.
// As with the parsing allowlist, a count may go down, never up without a
// reason a reviewer accepts.

// processStarts are the constructors of a child process, by import path.
// "Cmd" is the exec.Cmd composite literal.
var processStarts = map[string][]string{
	"os/exec": {"Command", "CommandContext", "Cmd"},
	"os":      {"StartProcess"},
	"syscall": {"Exec", "ForkExec", "StartProcess"},
}

const childEnvPackage = modulePath + "childenv"

// childEnvExempt are the module directories the gate does not scan: the
// deliberately invalid lint fixtures, the development tools and the
// test-only git isolation.
var childEnvExempt = []string{"bad/", "tools/", "internal/testgit/"}

type startKey struct{ file, fn string }

// childEnvException permits count process starts in one declaration that
// take their environment some other way, for reason.
type childEnvException struct {
	count  int
	reason string
}

// childEnvExceptions is empty: every start the engine has calls childenv.For
// in its own declaration.
var childEnvExceptions = map[startKey]childEnvException{}

func TestChildEnvGate(t *testing.T) {
	starts, builds := scanProcessStarts(t)
	total := 0
	for _, n := range starts {
		total += n
	}
	t.Logf("child environment gate: %d process starts in %d declarations, %d excepted", total, len(starts), len(childEnvExceptions))
	if total == 0 {
		t.Fatal("found no process start: the scan is broken")
	}

	var problems []string
	for k, n := range starts {
		ex, excepted := childEnvExceptions[k]
		switch {
		case excepted && n > ex.count:
			problems = append(problems, fmt.Sprintf("%s %s: %d process starts, the exception permits %d; give each its Env from childenv.For", k.file, k.fn, n, ex.count))
		case excepted && n < ex.count:
			problems = append(problems, fmt.Sprintf("%s %s: %d process starts, the exception says %d; lower it (the list only shrinks)", k.file, k.fn, n, ex.count))
		case !excepted && builds[k] < n:
			problems = append(problems, fmt.Sprintf("%s %s: %d process starts and %d childenv.For calls; set each child's Env from childenv.For(kind, ...), or add a childEnvExceptions entry with a reason a reviewer will accept", k.file, k.fn, n, builds[k]))
		}
	}
	for k, ex := range childEnvExceptions {
		if _, ok := starts[k]; !ok {
			problems = append(problems, fmt.Sprintf("%s %s: no process start there any more; delete the exception", k.file, k.fn))
		}
		if strings.TrimSpace(ex.reason) == "" {
			problems = append(problems, fmt.Sprintf("%s %s: the exception has no reason", k.file, k.fn))
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

// scanProcessStarts counts, by file and enclosing top-level declaration, the
// process starts and the childenv.For calls of non-test engine code.
func scanProcessStarts(t *testing.T) (starts, builds map[startKey]int) {
	t.Helper()
	watched := map[string]map[string]bool{}
	for pkg, names := range processStarts {
		watched[pkg] = map[string]bool{}
		for _, n := range names {
			watched[pkg][n] = true
		}
	}
	starts, builds = map[startKey]int{}, map[startKey]int{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(path)
		if d.IsDir() {
			if name := d.Name(); path != "." && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			for _, dir := range childEnvExempt {
				if rel+"/" == dir {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		imports := map[string]string{}
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			name := p[strings.LastIndex(p, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			imports[name] = p
		}
		for _, decl := range f.Decls {
			k := startKey{rel, declName(decl)}
			ast.Inspect(decl, func(n ast.Node) bool {
				var fun ast.Expr
				switch e := n.(type) {
				case *ast.CallExpr:
					fun = e.Fun
				case *ast.CompositeLit:
					fun = e.Type
				default:
					return true
				}
				sel, ok := fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				x, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				_, literal := n.(*ast.CompositeLit)
				switch pkg := imports[x.Name]; {
				case watched[pkg][sel.Sel.Name] && literal == (sel.Sel.Name == "Cmd"):
					starts[k]++
				case pkg == childEnvPackage && sel.Sel.Name == "For" && !literal:
					builds[k]++
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return starts, builds
}

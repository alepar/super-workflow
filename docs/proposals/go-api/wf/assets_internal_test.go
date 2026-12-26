package wf

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssetsBindFromDefinitionNotRunInput(t *testing.T) {
	root := t.TempDir()
	parent := &instance{ID: "parent", def: New("parent").Assets(root)}
	child := &instance{ID: "child", Parent: "parent", def: New("child")}
	c := &cycle{st: &runState{started: &RunStartedData{Params: map[string]string{"assets": "/wrong"}}, insts: map[string]*instance{"parent": parent}}}
	got, err := c.scope(child).bindString("{assets}/script.sh")
	if err != nil || got != filepath.Join(root, "script.sh") {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAssetsHashBoundInputsAndCommandArguments(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"rules.md", "script.sh"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := New("assets").Assets(root)
	a := NewAgent[pfAssetAgent, string](d)
	a.Spec(PromptText("read [RULES]", Bound("RULES", "{assets}/rules.md")), RetryPolicy[pfAssetAgent]{})
	NewCommand[pfAssetCommand](d, "bash", "{assets}/script.sh")
	for _, name := range []string{"rules.md", "script.sh"} {
		before := d.Hash()
		if err := os.WriteFile(filepath.Join(root, name), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if d.Hash() == before {
			t.Fatalf("%s content not hashed", name)
		}
	}
}

func TestAssetsLiteralHashAndFlagValuePaths(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"script", "script#v2.sh", "review", "review notes.md"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("before"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := New("argv-assets").Assets(root)
	NewCommand[pfAssetCommand](d, "bash", "{assets}/script#v2.sh", "--config={assets}/review notes.md")
	for _, name := range []string{"script#v2.sh", "review notes.md"} {
		before := d.Hash()
		if err := os.WriteFile(filepath.Join(root, name), []byte("after"), 0600); err != nil {
			t.Fatal(err)
		}
		if before == d.Hash() {
			t.Errorf("argv filename %q was truncated", name)
		}
	}
}

type pfAssetAgent struct{}
type pfAssetCommand struct{}

func TestSavedAssetRootsKeepIndependentChildRoots(t *testing.T) {
	parentRoot, childRoot := t.TempDir(), t.TempDir()
	parent := New("parent-assets").Assets(parentRoot)
	child := New("child-assets").Assets(childRoot)
	parent.children = []*Def{child}
	roots := assetRoots(parent, "")
	parent.Assets(t.TempDir())
	child.Assets(t.TempDir())
	c := &cycle{e: &Engine{}, st: &runState{started: &RunStartedData{Assets: parentRoot, AssetRoots: roots}}}
	got := c.selectedAssetRoots(parent)
	if got[parent.name] != parentRoot || got[parent.name+"/"+child.name] != childRoot {
		t.Fatalf("stored roots replaced: %v", got)
	}
}

func TestSavedAssetRootsDistinguishSharedChildScopes(t *testing.T) {
	leftRoot, rightRoot := t.TempDir(), t.TempDir()
	root, left, right, leaf := New("root"), New("left").Assets(leftRoot), New("right").Assets(rightRoot), New("leaf")
	root.children = []*Def{left, right}
	left.children = []*Def{leaf}
	right.children = []*Def{leaf}
	roots := assetRoots(root, "")
	for _, side := range []*Def{left, right} {
		parent := &instance{ID: side.name, def: side}
		child := &instance{ID: "leaf", Parent: side.name, def: leaf}
		c := &cycle{e: &Engine{}, st: &runState{started: &RunStartedData{AssetRoots: roots}, insts: map[string]*instance{"": {def: root}, side.name: parent, "leaf": child}}}
		got, err := c.scope(child).bindString("{assets}/prompt.md")
		if err != nil || got != filepath.Join(side.assets, "prompt.md") {
			t.Fatalf("%s binding = %q, %v", side.name, got, err)
		}
	}
	if roots["root/left/leaf"] != leftRoot || roots["root/right/leaf"] != rightRoot {
		t.Fatalf("collapsed scopes: %v", roots)
	}
}

func TestAssetReadErrorInjectedEPERMAndNonMemoization(t *testing.T) {
	for _, useTemplate := range []bool{false, true} {
		name := "file-ref"
		if useTemplate {
			name = "typed-template"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			rel := "prompt.md"
			if useTemplate {
				rel = "prompt.tmpl.md"
			}
			if err := os.WriteFile(filepath.Join(root, rel), []byte("readable body\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			d := New("eperm-" + name).Assets(root)
			a := NewAgent[pfAssetAgent, string](d)
			end := NewTerminal[riDone](d, Success)
			edge := a.To(end, "done")
			if useTemplate {
				a.Spec(PromptTemplate("{assets}/"+rel), Retry(Const(1), edge))
			} else {
				a.Spec(PromptFile("{assets}/"+rel), Retry(Const(1), edge))
			}
			a.Then(edge)
			d.freeze()

			permErr := &os.PathError{Op: "open", Path: filepath.Join(root, rel), Err: fs.ErrPermission}
			_, err := definitionHashAssetsInChecked(d, nil, func(string) assetFS {
				return failedAssets{err: permErr}
			})
			var are *AssetReadError
			if !errors.As(err, &are) {
				t.Fatalf("err = %T (%v), want *AssetReadError", err, err)
			}
			if !errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrDefChanged) {
				t.Fatalf("err = %v: want ErrPermission=true, ErrDefChanged=false", err)
			}
			for _, want := range []string{"asset read failed:", "fix:", "--assets"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error message missing %q:\n%s", want, err.Error())
				}
			}

			// Verify failed read did NOT poison hashPlans memo table.
			if p, ok := hashPlans.Load(d); ok && len(p.(*hashPlan).hashes) != 0 {
				t.Fatalf("failed read poisoned hashPlan memo table: %v", p.(*hashPlan).hashes)
			}
			got, err := definitionHashAssetsChecked(d, nil)
			if err != nil || got == "" {
				t.Fatalf("subsequent readable hash failed: %q, %v", got, err)
			}
		})
	}
}

func TestStoreMetaDefHashMatchesEventsWithAssetsFlag(t *testing.T) {
	compileDir, override1, override2 := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(compileDir, "prompt.md"), []byte("compile-time"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(override1, "prompt.md"), []byte("override-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(override2, "prompt.md"), []byte("override-v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	makeDef := func(declared string) *Def {
		d := New("store-meta-assets").Assets(declared)
		a := NewAgent[pfAssetAgent, string](d)
		end := NewTerminal[riDone](d, Success)
		edge := a.To(end, "done")
		d.OnFailure(Blocked, end)
		a.Spec(PromptFile("{assets}/prompt.md"), Retry(Const(1), edge))
		a.Then(edge)
		return d
	}

	d := makeDef(compileDir)
	compileHash := d.Hash()
	wantHash1 := definitionHashAssets(d, assetRoots(d, override1))
	wantHash2 := definitionHashAssets(d, assetRoots(d, override2))
	if compileHash == wantHash1 || wantHash1 == wantHash2 {
		t.Fatalf("expected distinct hashes: compile=%s v1=%s v2=%s", compileHash, wantHash1, wantHash2)
	}

	state := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	cfg := MainConfig{Binary: "super", Defs: []Registration{{Def: d}}}
	var out, er bytes.Buffer
	if code := CLI(cfg, []string{"run", d.Name(), "--run-id", "sm1", "--workspace", ws, "--state-dir", state, "--assets", override1}, &out, &er); code != 0 {
		t.Fatalf("run exited %d: %s", code, &er)
	}

	dbPath := filepath.Join(state, "runs", "sm1", sqliteFile)
	checkSQLiteHashes := func(want string) {
		t.Helper()
		var metaHash string
		var eventHashes []string
		db, err := openSQLiteRun(dbPath, true)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow(`SELECT def_hash FROM store_meta WHERE id = 1`).Scan(&metaHash); err != nil {
			t.Fatalf("query store_meta.def_hash: %v", err)
		}
		rows, err := db.Query(`SELECT DISTINCT def_hash FROM events ORDER BY seq ASC`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				t.Fatal(err)
			}
			eventHashes = append(eventHashes, h)
		}
		if metaHash != want {
			t.Fatalf("store_meta.def_hash = %s, want %s (compileHash=%s)", metaHash, want, compileHash)
		}
		if len(eventHashes) == 0 || eventHashes[len(eventHashes)-1] != want {
			t.Fatalf("events def_hash = %v, want latest %s", eventHashes, want)
		}
	}
	checkSQLiteHashes(wantHash1)

	// Delete compileDir completely to prove fresh Engine loads use pinned AssetRoots,
	// never bare d.Hash(), and hit the SQLite cache without refolding events.
	if err := os.RemoveAll(compileDir); err != nil {
		t.Fatal(err)
	}

	folded := 0
	prevHook := foldHistoryHook
	foldHistoryHook = func(n int) { folded += n }
	t.Cleanup(func() { foldHistoryHook = prevHook })

	freshEngine := func() *Engine {
		dFresh := makeDef(compileDir)
		return NewEngine(rootedFileJournal(state, ws), NewAdapters(), EngineOptions{
			Defs:      []*Def{dFresh},
			Workspace: ws,
			StateRoot: state,
			RunDir:    func(r RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*Engine)
	}
	e1 := freshEngine()
	if _, err := e1.Status("sm1"); err != nil {
		t.Fatalf("Status on fresh engine failed: %v", err)
	}
	if folded != 0 {
		t.Fatalf("Status refolded %d events instead of hitting SQLite cache", folded)
	}
	if ins, err := e1.HandOut("sm1", 1); err != nil || len(ins) != 1 {
		t.Fatalf("HandOut on fresh engine: %v, %v", ins, err)
	}
	if folded != 0 {
		t.Fatalf("HandOut refolded %d events instead of hitting SQLite cache", folded)
	}

	// Adopt onto override2 and verify store_meta.def_hash updates to wantHash2.
	out.Reset()
	er.Reset()
	cfg2 := MainConfig{Binary: "super", Defs: []Registration{{Def: makeDef(compileDir)}}}
	if code := CLI(cfg2, []string{"wf", "resume", "--adopt", "--assets", override2, "--workspace", ws, "--state-dir", state}, &out, &er); code != 0 {
		t.Fatalf("resume --adopt exited %d: %s", code, &er)
	}

	folded = 0
	e2 := freshEngine()
	if _, err := e2.Status("sm1"); err != nil {
		t.Fatalf("Status after adopt failed: %v", err)
	}
	if folded != 0 {
		t.Fatalf("Status after adopt refolded %d events instead of hitting SQLite cache", folded)
	}
	// Trigger a post-adopt event and verify both store_meta.def_hash and events.def_hash match wantHash2.
	if err := e2.Stop("sm1", "post-adopt"); err != nil {
		t.Fatalf("Stop after adopt: %v", err)
	}
	checkSQLiteHashes(wantHash2)
}

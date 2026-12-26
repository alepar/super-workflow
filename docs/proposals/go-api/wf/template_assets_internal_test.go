package wf

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTemplateStateIDsRecordSharedIncludesPerState(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		"first.tmpl.md":  "{{> shared}}\n",
		"second.tmpl.md": "{{> shared}}\n",
		"shared.tmpl.md": "Original.\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := New("template-state-ids").Assets(root)
	a := NewAgent[riA, string](d)
	b := NewAgent[riDone, string](d)
	a.Spec(PromptTemplate("{assets}/first.tmpl.md"), Retry(Const(1), a.To(b, "next")))
	b.Spec(PromptTemplate("{assets}/second.tmpl.md"), Retry(Const(1), b.To(a, "done")))

	before := stateIDs(d, nil)
	if err := os.WriteFile(filepath.Join(root, "shared.tmpl.md"), []byte("Changed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after := stateIDs(d, nil)
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("state IDs = %v and %v, want two states each", before, after)
	}
	for state, old := range before {
		if !slices.Contains(changedParts(old, after[state]), "prompt") {
			t.Errorf("%s prompt identity missed the shared include", state)
		}
	}
}

func TestTemplateHashUsesTheSourcesCapturedForRender(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		"entry.tmpl.md":    "{{> included}}\n",
		"included.tmpl.md": "Original.\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := New("template-capture").Assets(root)
	a := NewAgent[riA, string](d)
	done := NewTerminal[riDone](d, Success)
	a.Spec(PromptTemplate("{assets}/entry.tmpl.md"), Retry(Const(1), a.To(done, "done")))

	pinned := d.Hash()
	assets, closeRoot := templateAssetFiles(root, hostAssets(root))
	defer closeRoot()
	if _, err := loadTemplate(a.n, assets); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "included.tmpl.md"), []byte("Changed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := d.Hash(); got == pinned {
		t.Fatal("changed include still has the pinned hash")
	}
	got := definitionHashAssetsIn(d, nil, func(dir string) assetFS {
		return templateAssetView{assetFS: hostAssets(dir), templates: assets}
	})
	if got != pinned {
		t.Fatalf("captured template hash = %s, want %s", got, pinned)
	}
}

func templateAssetCycle(root string) (*cycle, *instance, *node) {
	d := New("template-cycle").Assets(root)
	a := NewAgent[riA, string](d)
	done := NewTerminal[riDone](d, Success)
	a.Spec(PromptTemplate("{assets}/entry.tmpl.md"), Retry(Const(1), a.To(done, "done")))
	c := &cycle{e: &Engine{}, st: &runState{def: d, hash: d.Hash(), started: &RunStartedData{}}}
	return c, &instance{def: d}, a.n
}

func TestChangedTemplateLoadErrorReturnsDefinitionChange(t *testing.T) {
	for _, change := range []string{"missing include", "invalid source"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			entry := filepath.Join(root, "entry.tmpl.md")
			included := filepath.Join(root, "included.tmpl.md")
			if err := os.WriteFile(entry, []byte("{{> included}}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(included, []byte("Original.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			c, in, n := templateAssetCycle(root)
			if change == "missing include" {
				if err := os.Remove(included); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(entry, []byte("{{unclosed"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := c.checkedTemplate(in, n)
			if change == "missing include" {
				var are *AssetReadError
				if !errors.As(err, &are) || !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrDefChanged) {
					t.Fatalf("missing include error = %v, want *AssetReadError wrapping ErrNotExist (not ErrDefChanged)", err)
				}
			} else if !errors.Is(err, ErrDefChanged) {
				t.Fatalf("load error = %v, want ErrDefChanged", err)
			}
		})
	}
}

func TestTemplateForkChecksTheIncludeSymlinkTarget(t *testing.T) {
	root := t.TempDir()
	source, fork := filepath.Join(root, "source"), t.TempDir()
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "entry.tmpl.md"), []byte("{{> included}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "source.tmpl.md"), []byte("Source.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("source", "source.tmpl.md"), filepath.Join(root, "included.tmpl.md")); err != nil {
		t.Fatal(err)
	}
	c, in, n := templateAssetCycle(root)
	c.forkRoots = &[]ForkSource{{Workspace: source}}
	c.st.started.Workspace = fork
	if _, err := c.checkedTemplate(in, n); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("fork include error = %v, want ErrUnavailable", err)
	}
}

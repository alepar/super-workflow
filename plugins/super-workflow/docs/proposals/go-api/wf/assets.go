package wf

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var assetReference = regexp.MustCompile(`\{assets\}/([^\s"'` + "`" + `#{}<>|,;\)\]]+)`)

// assetFS reads assets by their root-relative name.
type assetFS interface {
	Stat(name string) (os.FileInfo, error)
	ReadFile(name string) ([]byte, error)
}

// hostAssets reads assets under root as the host's paths, links followed:
// the engine's own reads (lint, the definition hash).
type hostAssets string

func (r hostAssets) Stat(name string) (os.FileInfo, error) {
	p := filepath.Join(string(r), name)
	if h := hostAssetReadHook; h != nil {
		h(p)
	}
	return os.Stat(p)
}
func (r hostAssets) ReadFile(name string) ([]byte, error) {
	p := filepath.Join(string(r), name)
	if h := hostAssetReadHook; h != nil {
		h(p)
	}
	return os.ReadFile(p)
}

// hostAssetReadHook, when set (tests), sees each host asset read's path.
var hostAssetReadHook func(path string)

// assetContents walks declarations, never directory entries or user closures.
// Directory references bind normally but do not include their children.
func assetContents(root string, states []StateView) (map[string]string, []Problem) {
	return assetContentsIn(root, states, hostAssets(root))
}

// assetContentsIn is assetContents reading through fsys.
func assetContentsIn(root string, states []StateView, fsys assetFS) (map[string]string, []Problem) {
	reads := readAssetRefs(root, assetRefs(states), fsys, true)
	return reads.contents, reads.problems
}

// stateAssetRefs is one state's asset references, in first-reference order
// across the definition (a path another state referenced first is left
// out), with the problems found collecting them.
type stateAssetRefs struct {
	node     *node
	path     string
	template bool
	rels     []string
	problems []Problem
}

// assetRefs collects each state's asset references. It reads no file, so
// its result depends on the definition alone.
func assetRefs(states []StateView) []stateAssetRefs {
	var out []stateAssetRefs
	seen := map[string]bool{}
	for _, s := range states {
		sr := stateAssetRefs{node: s.node, path: s.Path}
		var refs, texts []string
		add := func(value string, prompt bool) {
			if _, tail, ok := strings.Cut(value, "="); ok && strings.HasPrefix(tail, "{assets}/") {
				value = tail
			}
			if strings.HasPrefix(value, "{assets}/") {
				path := strings.TrimPrefix(value, "{assets}/")
				if prompt {
					path, _, _ = strings.Cut(path, "#")
				}
				refs = append(refs, path)
			} else {
				texts = append(texts, value)
			}
		}
		if kind, ok := s.node.kind.(*agentKind); ok {
			sr.template = kind.prompt.template != nil
			if !sr.template {
				if kind.prompt.path != "" {
					add(kind.prompt.path, true)
				}
				for _, ref := range kind.prompt.candidates {
					add(ref, true)
				}
			}
			texts = append(texts, kind.prompt.text)
			for _, input := range kind.prompt.inputs {
				desc := input.inputRef()
				if desc.kind == "bound" {
					add(desc.tmpl, false)
				}
			}
		}
		for _, arg := range s.Argv {
			add(arg, false)
		}
		addArgs := func(args map[string]any) {
			values, err := genericArgs(args)
			if err != nil {
				sr.problems = append(sr.problems, s.node.problem(RuleBuild, "asset arguments: %v", err))
				return
			}
			var walk func(any)
			walk = func(value any) {
				switch v := value.(type) {
				case string:
					add(v, false)
				case []any:
					for _, item := range v {
						walk(item)
					}
				case map[string]any:
					for _, item := range v {
						walk(item)
					}
				}
			}
			walk(values)
		}
		for _, read := range nodeReads(s.node) {
			addArgs(read.Args)
		}
		addEffects := func(effects []Effect) {
			for _, effect := range effects {
				if external, ok := effect.(ExternalEffect); ok {
					addArgs(external.Args)
				}
			}
		}
		for _, use := range s.uses {
			addEffects(use.effects)
		}
		for _, edge := range s.node.edges {
			if edge.when != nil && !s.node.routable(edge) {
				addEffects(edge.effects)
			}
		}
		for _, text := range texts {
			for _, match := range assetReference.FindAllStringSubmatch(text, -1) {
				refs = append(refs, match[1])
			}
		}
		for _, rel := range refs {
			if !seen[rel] {
				seen[rel] = true
				sr.rels = append(sr.rels, rel)
			}
		}
		out = append(out, sr)
	}
	return out
}

// AssetReadFailure records one declared workflow asset or asset root that
// could not be opened or read from the filesystem.
type AssetReadFailure struct {
	Root string
	Rel  string // empty if the root directory itself failed to open
	Err  error
}

// AssetReadError reports that one or more declared workflow assets could not
// be opened or read (for example EPERM in a sandbox or ENOENT after moving
// an asset directory). It intentionally does NOT wrap ErrDefChanged.
type AssetReadError struct {
	Failures []AssetReadFailure
}

func (e *AssetReadError) Unwrap() []error {
	if e == nil {
		return nil
	}
	errs := make([]error, 0, len(e.Failures))
	for _, f := range e.Failures {
		if f.Err != nil {
			errs = append(errs, f.Err)
		}
	}
	return errs
}

func (e *AssetReadError) Error() string {
	if e == nil || len(e.Failures) == 0 {
		return "asset read failed"
	}
	f := e.Failures[0]
	target := f.Root
	if f.Rel != "" {
		if target != "" {
			target = filepath.Join(target, f.Rel)
		} else {
			target = f.Rel
		}
	}
	more := ""
	if len(e.Failures) > 1 {
		more = fmt.Sprintf(" (+%d more asset read errors)", len(e.Failures)-1)
	}
	fix := "fix: verify the asset path is readable, or pass --assets <dir>"
	switch {
	case errors.Is(f.Err, fs.ErrPermission):
		fix = "fix: grant read access to this asset directory, or pass --assets <readable-dir> (or resume --adopt --assets <readable-dir> for an existing run)"
	case errors.Is(f.Err, fs.ErrNotExist):
		fix = "fix: restore the missing asset path, or pass --assets <dir> (or resume --adopt --assets <dir> for an existing run)"
	}
	return fmt.Sprintf("asset read failed: %s: %v%s\n%s", target, f.Err, more, fix)
}

type assetReads struct {
	contents      map[string]string
	templateFiles map[*node][]string
	problems      []Problem
	readErrs      []AssetReadFailure
}

// readAssetRefs reads each reference under root through fsys: a file's
// content digest, "directory", or "unavailable" with a problem. The typed
// template dependency graph is also available per state for state IDs.
func readAssetRefs(root string, refs []stateAssetRefs, fsys assetFS, check bool) assetReads {
	var reads assetReads
	var templates assetFS
	var rawTemplates assetFS
	var recordedTemplateErr map[string]bool
	diskBacked := isDiskBackedAssetFS(fsys)
	for _, sr := range refs {
		reads.problems = append(reads.problems, sr.problems...)
		if sr.template {
			if templates == nil {
				if diskBacked {
					if _, isConfined := fsys.(confinedAssets); isConfined {
						rawTemplates = fsys
					} else {
						var closeRoot func()
						rawTemplates, closeRoot = openTemplateAssets(root)
						defer closeRoot()
					}
					templates = &cachedTemplateAssets{assetFS: rawTemplates, reads: map[string]templateAssetRead{}}
				} else {
					var closeRoot func()
					templates, closeRoot = templateAssetFiles(root, fsys)
					defer closeRoot()
				}
			}
			if diskBacked && !check {
				if files, digests, ok := lookupCaptureTemplateCache(sr.node, root, rawTemplates); ok {
					if reads.contents == nil {
						reads.contents = map[string]string{}
					}
					if reads.templateFiles == nil {
						reads.templateFiles = map[*node][]string{}
					}
					reads.templateFiles[sr.node] = slices.Clone(files)
					for _, file := range files {
						reads.contents[file] = digests[file]
					}
					goto readRels
				}
			}
			var t *checkedTemplate
			var err error
			if check {
				if diskBacked {
					if cached, ok := lookupCheckedTemplateCache(sr.node, root, rawTemplates); ok {
						t = cached
					}
				}
				if t == nil {
					t, err = loadTemplate(sr.node, templates)
					if err == nil && diskBacked {
						storeCheckedTemplateCache(sr.node, root, rawTemplates, t)
					}
				}
			} else {
				t, _, _, err = captureTemplate(sr.node, templates)
			}
			reads.problems = append(reads.problems, templateProblems(sr.path, err)...)
			if reads.contents == nil {
				reads.contents = map[string]string{}
			}
			files := slices.Sorted(maps.Keys(t.sources))
			if reads.templateFiles == nil {
				reads.templateFiles = map[*node][]string{}
			}
			reads.templateFiles[sr.node] = files
			stateDigests := make(map[string]string, len(files))
			for _, file := range files {
				digest := "sha256:" + hashBytes([]byte(t.sources[file]))
				reads.contents[file] = digest
				stateDigests[file] = digest
			}
			if !check && err == nil && diskBacked {
				storeCaptureTemplateCache(sr.node, root, rawTemplates, t, stateDigests)
			}
			if root != "" {
				if cta, ok := templates.(*cachedTemplateAssets); ok {
					for _, name := range slices.Sorted(maps.Keys(cta.reads)) {
						r := cta.reads[name]
						if r.err == nil || recordedTemplateErr[name] {
							continue
						}
						if recordedTemplateErr == nil {
							recordedTemplateErr = map[string]bool{}
						}
						recordedTemplateErr[name] = true
						reads.readErrs = append(reads.readErrs, AssetReadFailure{Root: root, Rel: name, Err: r.err})
					}
					if len(cta.reads) == 0 {
						if fa, ok := cta.assetFS.(failedAssets); ok && !recordedTemplateErr[""] {
							if recordedTemplateErr == nil {
								recordedTemplateErr = map[string]bool{}
							}
							recordedTemplateErr[""] = true
							reads.readErrs = append(reads.readErrs, AssetReadFailure{Root: root, Err: fa.err})
						}
					}
				}
			}
		}
	readRels:
		for _, rel := range sr.rels {
			if _, seen := reads.contents[rel]; seen {
				continue // a typed template's bytes were already read through confinement
			}
			if reads.contents == nil {
				reads.contents = map[string]string{}
			}
			reads.contents[rel] = "unavailable"
			var err error
			var fsReadAttempted bool
			switch {
			case root == "":
				err = fmt.Errorf("declare Assets(root)")
			case !filepath.IsLocal(rel):
				err = fmt.Errorf("path must stay within the asset root")
			default:
				fsReadAttempted = true
				var info os.FileInfo
				info, err = fsys.Stat(rel)
				if err == nil {
					if info.IsDir() {
						reads.contents[rel] = "directory"
					} else if diskBacked {
						sk := statKeyOf(info)
						if digest, ok := lookupAssetDigestCache(root, rel, sk); ok {
							reads.contents[rel] = digest
						} else {
							if h := onAssetReadHook; h != nil {
								h(root, rel)
							}
							var data []byte
							data, err = fsys.ReadFile(rel)
							if err == nil {
								digest = "sha256:" + hashBytes(data)
								reads.contents[rel] = digest
								storeAssetDigestCache(root, rel, sk, digest)
							}
						}
					} else {
						var data []byte
						data, err = fsys.ReadFile(rel)
						if err == nil {
							reads.contents[rel] = "sha256:" + hashBytes(data)
						}
					}
				}
			}
			if err != nil {
				reads.problems = append(reads.problems, sr.node.problem(RuleBuild, "asset %q: %v", rel, err))
				if fsReadAttempted {
					reads.readErrs = append(reads.readErrs, AssetReadFailure{Root: root, Rel: rel, Err: err})
				}
			}
		}
	}
	return reads
}

func ruleAssets(c *lintCtx) []Problem {
	root := c.d.assets
	for i := len(c.ancestors) - 1; root == "" && i >= 0; i-- {
		root = c.ancestors[i].assets
	}
	_, problems := assetContents(root, c.states)
	for _, p := range c.d.params {
		if strings.EqualFold(p.name, "assets") {
			problems = append(problems, Problem{Rule: RuleBuild, Msg: "assets is an engine binding, not a run parameter"})
		}
		if strings.EqualFold(p.name, scratchName) {
			problems = append(problems, Problem{Rule: RuleBuild, Msg: "scratch is an engine binding, not a run parameter"})
		}
	}
	return problems
}

func effectiveAssets(d *Def, override string) string {
	root := override
	if root == "" {
		root = d.assets
	}
	if root == "" {
		return ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return root
	}
	return abs
}

// resolveWorkspaceAssets prefers a repo-local skills directory under workspace
// (.agents/skills, then .claude/skills) over an empty or $HOME/global declared
// asset root when --assets is omitted, provided the candidate satisfies d's
// declared asset references.
func resolveWorkspaceAssets(d *Def, workspace string) string {
	if workspace == "" {
		return ""
	}
	if d != nil && d.assets != "" && !isGlobalAssetRoot(d.assets) {
		return ""
	}
	for _, rel := range []string{filepath.Join(".agents", "skills"), filepath.Join(".claude", "skills")} {
		candidate := filepath.Join(workspace, rel)
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		abs := effectiveAssets(nil, candidate)
		if d != nil && len(assetProblems(d, assetRoots(d, abs))) > 0 {
			continue
		}
		return abs
	}
	return ""
}

// isGlobalAssetRoot reports whether root points under a user-global config/tool
// directory ($HOME/.claude, $HOME/.codex, $HOME/.agents, $HOME/.gemini,
// $HOME/.config, $HOME/.local) or standard system install prefixes rather than
// an intentional project or test asset path.
func isGlobalAssetRoot(root string) bool {
	if root == "" {
		return false
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)
	var homes []string
	if h := os.Getenv("HOME"); h != "" {
		if ha, err := filepath.Abs(h); err == nil {
			homes = append(homes, filepath.Clean(ha))
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		if ha, err := filepath.Abs(h); err == nil {
			ha = filepath.Clean(ha)
			if !slices.Contains(homes, ha) {
				homes = append(homes, ha)
			}
		}
	}
	var bases []string
	for _, home := range homes {
		for _, sub := range []string{".claude", ".codex", ".agents", ".gemini", ".config", ".local"} {
			bases = append(bases, filepath.Join(home, sub))
		}
	}
	bases = append(bases, "/usr", "/opt", "/etc")
	for _, base := range bases {
		if rel, err := filepath.Rel(base, abs); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// lintServedAssets checks the selected root without mutating a definition shared by callers.
func (d *Def) lintServedAssets(root string) []Problem {
	return d.lintServedAssetRoots(assetRoots(d, root))
}

func (d *Def) lintServedAssetRoots(roots map[string]string) []Problem {
	selected := append([]rule(nil), rules...)
	selected[0] = func(c *lintCtx) []Problem {
		names := make([]string, 0, len(c.ancestors)+1)
		for _, ancestor := range c.ancestors {
			names = append(names, ancestor.name)
		}
		names = append(names, c.d.name)
		_, ps := assetContents(roots[strings.Join(names, "/")], c.states)
		return ps
	}
	return append(lintDef(d, "", map[*Def]bool{}, selected, true), lintDef(d, "", map[*Def]bool{}, servedRules, false)...)
}

// assetRoots captures each definition's effective root, including inherited
// roots. It preserves child definitions with independent asset declarations.
func assetRoots(d *Def, override string) map[string]string {
	roots := map[string]string{}
	var walk func(DefView, string)
	walk = func(v DefView, prefix string) {
		key := prefix + v.Name
		root := v.assetRoot
		if override != "" {
			root = override
		}
		if root != "" {
			roots[key] = effectiveAssets(nil, root)
		}
		for _, child := range v.Children {
			walk(child, key+"/")
		}
	}
	walk(inspectStructure(d), "")
	return nilIfEmpty(roots)
}

func pinnedAssetRoots(d *Def, started *RunStartedData) map[string]string {
	roots := assetRoots(d, "")
	if started == nil {
		return roots
	}
	if roots == nil {
		roots = map[string]string{}
	}
	for name, root := range started.AssetRoots {
		roots[name] = root
	}
	// Legacy migrated records carry only the explicitly selected root.
	if len(started.AssetRoots) == 0 && started.Assets != "" {
		return assetRoots(d, started.Assets)
	}
	return nilIfEmpty(roots)
}

func (c *cycle) selectedAssetRoots(d *Def) map[string]string {
	if c.e.opts.Assets != "" || c.st.started == nil {
		return assetRoots(d, c.e.opts.Assets)
	}
	return pinnedAssetRoots(d, c.st.started)
}

// assetProblems is every asset d's states read that roots do not hold, as
// definitionHashAssets walks them. Every definition is checked, one with no
// root against the empty root, so a state reading {assets}/ there is a
// problem too.
func assetProblems(d *Def, roots map[string]string) []Problem {
	var out []Problem
	var walk func(DefView, string)
	walk = func(v DefView, prefix string) {
		key := prefix + v.Name
		_, problems := assetContents(roots[key], v.States)
		out = append(out, problems...)
		for _, child := range v.Children {
			walk(child, key+"/")
		}
	}
	walk(inspectStructure(d), "")
	return out
}

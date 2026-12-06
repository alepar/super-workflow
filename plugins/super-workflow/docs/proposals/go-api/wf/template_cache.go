package wf

import (
	"maps"
	"path/filepath"
	"slices"
	"sync"
)

// Stat-validated process caches for parsed/checked prompt templates and asset
// file digests (sw-w9ad.1).
//
// Every lookup validates the cached entry's fileStatKey(s) via Stat against
// the caller's real disk-backed assetFS (hostAssets or confinedAssets) before
// reusing it, so any on-disk edit invalidates immediately and confinement
// checks always run. Synthetic or captured assetFS implementations (such as
// templateAssetView or servedAsset) bypass these caches.

type cachedFileStat struct {
	rel  string
	stat fileStatKey
}

type templateCacheKey struct {
	root string
	node *node
}

type checkedTemplateCacheEntry struct {
	entry    string
	sections []string
	tmpl     *checkedTemplate
	files    []cachedFileStat
}

type captureTemplateCacheEntry struct {
	entry     string
	sections  []string
	files     []cachedFileStat
	fileNames []string
	digests   map[string]string
}

type assetDigestKey struct {
	root string
	rel  string
}

type assetDigestEntry struct {
	stat   fileStatKey
	digest string
}

var (
	templateCheckedMu    sync.RWMutex
	templateCheckedCache = map[templateCacheKey]*checkedTemplateCacheEntry{}

	templateCaptureMu    sync.RWMutex
	templateCaptureCache = map[templateCacheKey]*captureTemplateCacheEntry{}

	assetDigestMu    sync.RWMutex
	assetDigestCache = map[assetDigestKey]assetDigestEntry{}
)

// Test hooks for observing cache misses (parse / disk read).
var (
	onTemplateParseHook func(entry string)
	onAssetReadHook     func(root, rel string)
)

func isDiskBackedAssetFS(fsys assetFS) bool {
	switch fsys.(type) {
	case hostAssets, confinedAssets:
		return true
	default:
		return false
	}
}

func validateCachedFiles(assets assetFS, files []cachedFileStat) bool {
	for _, f := range files {
		fi, err := assets.Stat(f.rel)
		if err != nil || fi.IsDir() || statKeyOf(fi) != f.stat {
			return false
		}
	}
	return true
}

func statTemplateSources(assets assetFS, sources map[string]string) ([]cachedFileStat, []string, bool) {
	names := slices.Sorted(maps.Keys(sources))
	files := make([]cachedFileStat, 0, len(names))
	for _, name := range names {
		fi, err := assets.Stat(name)
		if err != nil || fi.IsDir() {
			return nil, nil, false
		}
		files = append(files, cachedFileStat{rel: name, stat: statKeyOf(fi)})
	}
	return files, names, true
}

func templateCacheKeyFor(root string, n *node) templateCacheKey {
	return templateCacheKey{root: filepath.Clean(root), node: n}
}

func lookupCheckedTemplateCache(n *node, root string, assets assetFS) (*checkedTemplate, bool) {
	if root == "" || !isDiskBackedAssetFS(assets) {
		return nil, false
	}
	k := templateCacheKeyFor(root, n)
	templateCheckedMu.RLock()
	entry, ok := templateCheckedCache[k]
	templateCheckedMu.RUnlock()
	if !ok {
		return nil, false
	}
	p := n.kind.(*agentKind).prompt
	if !slices.Equal(entry.sections, p.templateSections()) {
		return nil, false
	}
	if !validateCachedFiles(assets, entry.files) {
		return nil, false
	}
	return entry.tmpl, true
}

func storeCheckedTemplateCache(n *node, root string, assets assetFS, t *checkedTemplate) {
	if root == "" || t == nil || !isDiskBackedAssetFS(assets) {
		return
	}
	files, names, ok := statTemplateSources(assets, t.sources)
	if !ok {
		return
	}
	sections := slices.Clone(t.sections)
	k := templateCacheKeyFor(root, n)
	templateCheckedMu.Lock()
	templateCheckedCache[k] = &checkedTemplateCacheEntry{
		entry:    t.entry,
		sections: sections,
		tmpl:     t,
		files:    files,
	}
	templateCheckedMu.Unlock()

	digests := make(map[string]string, len(names))
	for _, name := range names {
		digests[name] = "sha256:" + hashBytes([]byte(t.sources[name]))
	}
	templateCaptureMu.Lock()
	templateCaptureCache[k] = &captureTemplateCacheEntry{
		entry:     t.entry,
		sections:  sections,
		files:     files,
		fileNames: names,
		digests:   digests,
	}
	templateCaptureMu.Unlock()
}

func lookupCaptureTemplateCache(n *node, root string, assets assetFS) ([]string, map[string]string, bool) {
	if root == "" || !isDiskBackedAssetFS(assets) {
		return nil, nil, false
	}
	k := templateCacheKeyFor(root, n)
	templateCaptureMu.RLock()
	entry, ok := templateCaptureCache[k]
	templateCaptureMu.RUnlock()
	if !ok {
		return nil, nil, false
	}
	p := n.kind.(*agentKind).prompt
	if !slices.Equal(entry.sections, p.templateSections()) {
		return nil, nil, false
	}
	if !validateCachedFiles(assets, entry.files) {
		return nil, nil, false
	}
	return entry.fileNames, entry.digests, true
}

func storeCaptureTemplateCache(n *node, root string, assets assetFS, t *checkedTemplate, digests map[string]string) {
	if root == "" || t == nil || !isDiskBackedAssetFS(assets) {
		return
	}
	files, names, ok := statTemplateSources(assets, t.sources)
	if !ok {
		return
	}
	k := templateCacheKeyFor(root, n)
	templateCaptureMu.Lock()
	templateCaptureCache[k] = &captureTemplateCacheEntry{
		entry:     t.entry,
		sections:  slices.Clone(t.sections),
		files:     files,
		fileNames: names,
		digests:   maps.Clone(digests),
	}
	templateCaptureMu.Unlock()
}

func lookupAssetDigestCache(root, rel string, stat fileStatKey) (string, bool) {
	if root == "" {
		return "", false
	}
	k := assetDigestKey{root: filepath.Clean(root), rel: rel}
	assetDigestMu.RLock()
	entry, ok := assetDigestCache[k]
	assetDigestMu.RUnlock()
	if !ok || entry.stat != stat {
		return "", false
	}
	return entry.digest, true
}

func storeAssetDigestCache(root, rel string, stat fileStatKey, digest string) {
	if root == "" {
		return
	}
	k := assetDigestKey{root: filepath.Clean(root), rel: rel}
	assetDigestMu.Lock()
	assetDigestCache[k] = assetDigestEntry{stat: stat, digest: digest}
	assetDigestMu.Unlock()
}

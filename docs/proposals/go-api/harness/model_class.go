package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/childenv"
	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

// Model class identifiers returned by ClassifyModel and ModelClassifier.
const (
	ModelClassCompact  = "compact"
	ModelClassStandard = "standard"
	ModelClassFrontier = "frontier"
	ModelClassUnknown  = "unknown"
)

// ModelTarget describes a catalogued model's family ("claude", "gpt",
// "gemini", "open") and template class ("light", "standard", "strong", "top").
type ModelTarget struct {
	Family string
	Class  string
}

// ModelClassForTemplateClass maps a template class ("light", "standard",
// "strong", "top") to its ModelClass ("compact", "standard", "frontier"), or
// ModelClassUnknown when unrecognized.
func ModelClassForTemplateClass(class string) string {
	switch class {
	case "light":
		return ModelClassCompact
	case "standard":
		return ModelClassStandard
	case "strong", "top":
		return ModelClassFrontier
	default:
		return ModelClassUnknown
	}
}

// knownModelTargets is the single catalog of concrete model IDs whose family
// and template class apply across every harness.
var knownModelTargets = map[string]ModelTarget{
	"claude-haiku-5-5":      {Family: "claude", Class: "light"},
	"claude-sonnet-5-5":     {Family: "claude", Class: "standard"},
	"claude-opus-5-5":       {Family: "claude", Class: "strong"},
	"gpt-6-luna":            {Family: "gpt", Class: "light"},
	"gpt-6.2-sol":           {Family: "gpt", Class: "standard"},
	"gpt-6.1-terra":         {Family: "gpt", Class: "strong"},
	"gpt-6.2-astra":         {Family: "gpt", Class: "top"},
	"gemini-3.8-flash-low":  {Family: "gemini", Class: "standard"},
	"gemini-3.8-flash-high": {Family: "gemini", Class: "standard"},
	"openrouter/deepseek/deepseek-v4.1-flash-1017": {Family: "open", Class: "light"},
	"openrouter/z-ai/glm-5.3-flash":                {Family: "open", Class: "strong"},
}

var claudeModelAliases = map[string]ModelTarget{
	"haiku":  {Family: "claude", Class: "light"},
	"sonnet": {Family: "claude", Class: "standard"},
	"opus":   {Family: "claude", Class: "strong"},
	"fable":  {Family: "claude", Class: "top"},
}

var agyModelAliases = map[string]ModelTarget{
	"flash_lite": {Family: "gemini", Class: "light"},
	"flash":      {Family: "gemini", Class: "standard"},
	"pro":        {Family: "gemini", Class: "strong"},
	"hydrogen":   {Family: "gemini", Class: "light"},
	"helium":     {Family: "gemini", Class: "standard"},
	"carbon":     {Family: "gemini", Class: "strong"},
	"neon":       {Family: "gemini", Class: "top"},
}

type adapterUnwrapper interface {
	Unwrap() Adapter
}

const maxUnwrapDepth = 16

// LookupModelTarget resolves model against the concrete model catalog first,
// then against harness-scoped aliases and Lookup on a.Models() (unwrapping
// adapter decorators that implement Unwrap() Adapter up to a fixed depth
// bound). Unrecognized or inherited models return the zero ModelTarget.
func LookupModelTarget(a Adapter, model string) ModelTarget {
	if model == "" {
		return ModelTarget{}
	}
	if t, ok := knownModelTargets[model]; ok {
		return t
	}
	for range maxUnwrapDepth {
		if a == nil {
			return ModelTarget{}
		}
		ms := a.Models()
		if t, ok := ms.Aliases[model]; ok {
			return t
		}
		if ms.Lookup != nil {
			return ms.Lookup(model)
		}
		if len(ms.Aliases) > 0 {
			return ModelTarget{}
		}
		u, ok := a.(adapterUnwrapper)
		if !ok {
			return ModelTarget{}
		}
		a = u.Unwrap()
	}
	return ModelTarget{}
}

// ClassifyModel classifies model using a.Models().Classify, unwrapping adapter
// decorators that implement Unwrap() Adapter up to a fixed depth bound. Empty,
// missing, or unrecognized values normalize to ModelClassUnknown ("unknown").
func ClassifyModel(a Adapter, model string) string {
	for range maxUnwrapDepth {
		if a == nil {
			return ModelClassUnknown
		}
		if classify := a.Models().Classify; classify != nil {
			return normalizeModelClass(classify(model))
		}
		u, ok := a.(adapterUnwrapper)
		if !ok {
			return ModelClassUnknown
		}
		a = u.Unwrap()
	}
	return ModelClassUnknown
}

// ModelDiscoveryHint returns the discovery command or source hint declared on
// a.Models().DiscoveryHint, unwrapping adapter decorators up to maxUnwrapDepth.
func ModelDiscoveryHint(a Adapter) string {
	for range maxUnwrapDepth {
		if a == nil {
			return ""
		}
		if hint := a.Models().DiscoveryHint; hint != "" {
			return hint
		}
		u, ok := a.(adapterUnwrapper)
		if !ok {
			return ""
		}
		a = u.Unwrap()
	}
	return ""
}

const (
	modelDiscoveryTimeout  = 5 * time.Second
	modelDiscoveryCacheTTL = 5 * time.Second
	modelDiscoveryCacheMax = 64
)

type modelDiscoveryCacheKey struct {
	harness   string
	bin       string
	headless  bool
	pathEnv   string
	homeEnv   string
	codexHome string
	piDir     string
	agyDir    string
	cacheMod  int64
}

type modelDiscoveryCacheEntry struct {
	models []string
	at     time.Time
}

var (
	modelDiscoveryMu    sync.Mutex
	modelDiscoveryCache = map[modelDiscoveryCacheKey]modelDiscoveryCacheEntry{}
)

// ResetModelDiscoveryCache clears the short-lived in-process DiscoverModels cache.
func ResetModelDiscoveryCache() {
	modelDiscoveryMu.Lock()
	clear(modelDiscoveryCache)
	modelDiscoveryMu.Unlock()
}

// DiscoverModels queries the live supported model list for adapter a (via
// a.Models().ListModels, unwrapping decorators up to maxUnwrapDepth). When the
// adapter declares no ListModels or the underlying CLI/cache is absent or
// unavailable in offline/test environments, it returns (nil, nil).
func DiscoverModels(ctx context.Context, a Adapter, env Env, bin string, headless bool) ([]string, error) {
	if env == nil {
		env = os.Getenv
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var fn func(context.Context, Env, string, bool) ([]string, error)
	var name string
	cur := a
	for range maxUnwrapDepth {
		if cur == nil {
			break
		}
		if name == "" {
			name = cur.Name()
		}
		if ms := cur.Models(); ms.ListModels != nil {
			fn = ms.ListModels
			break
		}
		u, ok := cur.(adapterUnwrapper)
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	if fn == nil {
		return nil, nil
	}
	codexDir := home(env, "CODEX_HOME", ".codex")
	key := modelDiscoveryCacheKey{
		harness:   name,
		bin:       bin,
		headless:  headless,
		pathEnv:   env("PATH"),
		homeEnv:   env("HOME"),
		codexHome: codexDir,
		piDir:     env("PI_CODING_AGENT_DIR"),
		agyDir:    env("ANTIGRAVITY_APP_DATA_DIR"),
		cacheMod:  fileMtimeNano(filepath.Join(codexDir, "models_cache.json")),
	}
	now := time.Now()
	modelDiscoveryMu.Lock()
	if hit, ok := modelDiscoveryCache[key]; ok && now.Sub(hit.at) < modelDiscoveryCacheTTL {
		out := slices.Clone(hit.models)
		modelDiscoveryMu.Unlock()
		return out, nil
	}
	modelDiscoveryMu.Unlock()

	models, err := fn(ctx, env, bin, headless)
	if err != nil {
		return nil, err
	}
	modelDiscoveryMu.Lock()
	if len(modelDiscoveryCache) >= modelDiscoveryCacheMax {
		clear(modelDiscoveryCache)
	}
	modelDiscoveryCache[key] = modelDiscoveryCacheEntry{models: slices.Clone(models), at: time.Now()}
	modelDiscoveryMu.Unlock()
	return models, nil
}

func resolveDiscoveryBinary(env Env, bin string) (string, bool) {
	if bin == "" {
		return "", false
	}
	if filepath.IsAbs(bin) || filepath.Base(bin) != bin {
		st, err := os.Stat(bin)
		if err != nil || st.IsDir() {
			return "", false
		}
		return bin, true
	}
	pathEnv := env("PATH")
	if pathEnv == os.Getenv("PATH") {
		p, err := exec.LookPath(bin)
		return p, err == nil
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, bin)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand, true
		}
	}
	return "", false
}

func discoverySubprocessEnv(env Env) []string {
	base := os.Environ()
	overrideKeys := []string{"PATH", "HOME", "CODEX_HOME", "PI_CODING_AGENT_DIR", "ANTIGRAVITY_APP_DATA_DIR"}
	overrides := map[string]string{}
	for _, k := range overrideKeys {
		overrides[k] = env(k)
	}
	out := make([]string, 0, len(base)+len(overrideKeys))
	seen := map[string]bool{}
	for _, kv := range base {
		k, _, ok := form.ParseParamKV(kv)
		if !ok {
			out = append(out, kv)
			continue
		}
		if v, tracked := overrides[k]; tracked {
			seen[k] = true
			if v != "" {
				out = append(out, k+"="+v)
			}
			continue
		}
		out = append(out, kv)
	}
	for _, k := range overrideKeys {
		if !seen[k] && overrides[k] != "" {
			out = append(out, k+"="+overrides[k])
		}
	}
	return out
}

func runDiscoveryCommand(ctx context.Context, env Env, bin string, args ...string) ([]byte, error) {
	if env == nil {
		env = os.Getenv
	}
	exe, ok := resolveDiscoveryBinary(env, bin)
	if !ok {
		return nil, os.ErrNotExist
	}
	tctx, cancel := context.WithTimeout(ctx, modelDiscoveryTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, exe, args...)
	cmd.Env = childenv.For(childenv.Command, discoverySubprocessEnv(env))
	return cmd.Output()
}

func normalizeModelClass(cls string) string {
	switch cls {
	case ModelClassCompact, ModelClassStandard, ModelClassFrontier:
		return cls
	default:
		return ModelClassUnknown
	}
}

func knownModelClass(aliases map[string]ModelTarget, lowerModel string) string {
	if t, ok := knownModelTargets[lowerModel]; ok {
		if cls := ModelClassForTemplateClass(t.Class); cls != ModelClassUnknown {
			return cls
		}
	}
	if t, ok := aliases[lowerModel]; ok {
		if cls := ModelClassForTemplateClass(t.Class); cls != ModelClassUnknown {
			return cls
		}
	}
	return ""
}

// modelClass classifies Claude model names and aliases.
func (claude) modelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if cls := knownModelClass(claudeModelAliases, m); cls != "" {
		return cls
	}
	switch {
	case hasModelToken(m, "haiku"):
		return ModelClassCompact
	case hasModelToken(m, "sonnet"):
		return ModelClassStandard
	case hasModelToken(m, "opus") || hasModelToken(m, "fable"):
		return ModelClassFrontier
	default:
		return ""
	}
}

// modelClass classifies Codex model names.
func (codex) modelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if cls := knownModelClass(nil, m); cls != "" {
		return cls
	}
	switch {
	case hasModelToken(m, "luna") || hasModelToken(m, "mini") || hasModelToken(m, "nano"):
		return ModelClassCompact
	case hasModelToken(m, "sol"):
		return ModelClassStandard
	case hasModelToken(m, "astra") || hasModelToken(m, "terra") || hasModelAlphaNumToken(m, "gpt-5") || hasModelAlphaNumToken(m, "o3"):
		return ModelClassFrontier
	default:
		return ""
	}
}

func agyLookupModelTarget(model string) ModelTarget {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" || m == agyInherit {
		return ModelTarget{}
	}
	if t, ok := knownModelTargets[m]; ok {
		return t
	}
	if t, ok := agyModelAliases[m]; ok {
		return t
	}
	switch {
	case hasModelToken(m, "neon"):
		return ModelTarget{Family: "gemini", Class: "top"}
	case hasModelToken(m, "carbon") || hasModelToken(m, "pro"):
		return ModelTarget{Family: "gemini", Class: "strong"}
	case hasModelToken(m, "helium") || hasModelToken(m, "flash"):
		return ModelTarget{Family: "gemini", Class: "standard"}
	case hasModelToken(m, "hydrogen") || hasModelToken(m, "flash_lite"):
		return ModelTarget{Family: "gemini", Class: "light"}
	default:
		return ModelTarget{}
	}
}

// modelClass classifies Antigravity tier names, explicit display names, and
// catalogued or element-coded concrete models.
func (agy) modelClass(model string) string {
	return ModelClassForTemplateClass(agyLookupModelTarget(model).Class)
}

func genericModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if cls := knownModelClass(nil, m); cls != "" {
		return cls
	}
	// Bare "flash" is a harness-dependent alias (e.g. standard on agy vs
	// compact in qualified model IDs like deepseek-v4.1-flash). Defer to
	// unknown when no harness context is present.
	if m == "flash" {
		return ""
	}
	for _, tok := range []string{"flash", "mini", "nano", "haiku", "luna"} {
		if hasModelToken(m, tok) {
			return ModelClassCompact
		}
	}
	for _, tok := range []string{"sonnet", "sol"} {
		if hasModelToken(m, tok) {
			return ModelClassStandard
		}
	}
	for _, tok := range []string{"opus", "astra", "pro", "terra", "fable"} {
		if hasModelToken(m, tok) {
			return ModelClassFrontier
		}
	}
	if hasModelAlphaNumToken(m, "gpt-5") || hasModelAlphaNumToken(m, "o3") {
		return ModelClassFrontier
	}
	return ""
}

// hasModelToken reports whether lowercased model m contains tok bounded by
// non-alphabetic characters (or string edges), preventing false positives such
// as "pro" matching "provider" or "sol" matching "console".
func hasModelToken(m, tok string) bool {
	if tok == "" || len(m) < len(tok) {
		return false
	}
	for i := 0; i+len(tok) <= len(m); i++ {
		if m[i:i+len(tok)] != tok {
			continue
		}
		if i > 0 && isASCIIAlpha(m[i-1]) {
			continue
		}
		if end := i + len(tok); end < len(m) && isASCIIAlpha(m[end]) {
			continue
		}
		return true
	}
	return false
}

// hasModelAlphaNumToken reports whether lowercased model m contains tok bounded
// by non-alphanumeric characters (or string edges), matching versioned family
// prefixes like "gpt-5", "gpt-5.4", "o3", and "o3-pro" while rejecting "gpt-50"
// or "o30".
func hasModelAlphaNumToken(m, tok string) bool {
	if tok == "" || len(m) < len(tok) {
		return false
	}
	for i := 0; i+len(tok) <= len(m); i++ {
		if m[i:i+len(tok)] != tok {
			continue
		}
		if i > 0 && isASCIIAlphaNum(m[i-1]) {
			continue
		}
		if end := i + len(tok); end < len(m) && isASCIIAlphaNum(m[end]) {
			continue
		}
		return true
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z'
}

func isASCIIAlphaNum(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9')
}

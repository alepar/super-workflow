package harness

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

const (
	codexMCPListCacheTTL = 10 * time.Second
	codexMCPListCacheMax = 64
)

type codexListedMCPServer struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type codexMCPCacheKey struct {
	bin              string
	codexHome        string
	dir              string
	profile          string
	configMtime      int64
	profileConfMtime int64
}

type codexMCPCacheEntry struct {
	servers []codexListedMCPServer
	at      time.Time
}

var (
	codexMCPCacheMu sync.Mutex
	codexMCPCache   = map[codexMCPCacheKey]codexMCPCacheEntry{}
)

// ResetCodexMCPListCache clears the in-process `codex mcp list --json` cache (used in tests).
func ResetCodexMCPListCache() {
	codexMCPCacheMu.Lock()
	clear(codexMCPCache)
	codexMCPCacheMu.Unlock()
}

func envSliceValue(environ []string, name string) string {
	if name == "" {
		return ""
	}
	for _, kv := range environ {
		if k, v, ok := form.ParseParamKV(kv); ok && k == name {
			return v
		}
	}
	return ""
}

func codexHomeFromEnvSlice(environ []string) string {
	if h := envSliceValue(environ, "CODEX_HOME"); h != "" {
		return h
	}
	if h := envSliceValue(environ, "HOME"); h != "" {
		return filepath.Join(h, ".codex")
	}
	return ""
}

func fileMtimeNano(path string) int64 {
	if path == "" {
		return 0
	}
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.ModTime().UnixNano()
}

func parseCodexMCPListJSON(out []byte) ([]codexListedMCPServer, bool) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, false
	}
	var direct []codexListedMCPServer
	if json.Unmarshal(trimmed, &direct) == nil {
		return normalizeCodexListedServers(direct), true
	}
	for i := range trimmed {
		if trimmed[i] != '[' {
			continue
		}
		var cand []codexListedMCPServer
		if json.NewDecoder(bytes.NewReader(trimmed[i:])).Decode(&cand) == nil {
			return normalizeCodexListedServers(cand), true
		}
	}
	return nil, false
}

func normalizeCodexListedServers(in []codexListedMCPServer) []codexListedMCPServer {
	if len(in) == 0 {
		return nil
	}
	out := make([]codexListedMCPServer, 0, len(in))
	for _, s := range in {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		out = append(out, codexListedMCPServer{Name: name, Enabled: s.Enabled})
	}
	return out
}

func discoverCodexMCPServers(ctx LaunchContext, profile string, fallbackBin string) ([]codexListedMCPServer, bool) {
	if ctx.RunCheck == nil {
		return nil, false
	}
	bin := cmp.Or(ctx.Bin, fallbackBin, "codex")
	cHome := codexHomeFromEnvSlice(ctx.Env)
	var cfgMtime, profMtime int64
	if cHome != "" {
		cfgMtime = fileMtimeNano(filepath.Join(cHome, "config.toml"))
		if profile != "" {
			profMtime = fileMtimeNano(filepath.Join(cHome, profile+".config.toml"))
		}
	}
	key := codexMCPCacheKey{
		bin:              bin,
		codexHome:        cHome,
		dir:              ctx.Dir,
		profile:          profile,
		configMtime:      cfgMtime,
		profileConfMtime: profMtime,
	}
	now := time.Now()
	codexMCPCacheMu.Lock()
	if ent, ok := codexMCPCache[key]; ok && now.Sub(ent.at) < codexMCPListCacheTTL {
		servers := slices.Clone(ent.servers)
		codexMCPCacheMu.Unlock()
		return servers, true
	}
	codexMCPCacheMu.Unlock()

	var argv []string
	if profile != "" {
		argv = []string{bin, "-p", profile, "mcp", "list", "--json"}
	} else {
		argv = []string{bin, "mcp", "list", "--json"}
	}
	out, exit := ctx.RunCheck(argv, ctx.Env, ctx.Dir)
	if exit != 0 {
		return nil, false
	}
	servers, ok := parseCodexMCPListJSON(out)
	if !ok {
		return nil, false
	}
	codexMCPCacheMu.Lock()
	if len(codexMCPCache) >= codexMCPListCacheMax {
		clear(codexMCPCache)
	}
	codexMCPCache[key] = codexMCPCacheEntry{servers: slices.Clone(servers), at: now}
	codexMCPCacheMu.Unlock()
	return servers, true
}

type codexMCPConfigDoc struct {
	MCPServers map[string]codexMCPConfigEntry `json:"mcpServers"`
}

type codexMCPConfigEntry struct {
	Type        string            `json:"type"`
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env"`
	Cwd         string            `json:"cwd"`
	URL         string            `json:"url"`
	Headers     map[string]string `json:"headers"`
	HTTPHeaders map[string]string `json:"httpHeaders"`
	Disabled    bool              `json:"disabled"`
}

type parsedCodexMCPConfig struct {
	servers  map[string]codexMCPConfigEntry
	disabled map[string]bool
	unsup    []UnsupportedOption
}

func parseCodexMCPConfig(path string) parsedCodexMCPConfig {
	res := parsedCodexMCPConfig{
		servers:  map[string]codexMCPConfigEntry{},
		disabled: map[string]bool{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		res.unsup = append(res.unsup, UnsupportedOption{
			Feature: "mcp-config",
			Reason:  fmt.Sprintf("cannot read MCP config %q for codex translation: %v", path, err),
		})
		return res
	}
	var doc codexMCPConfigDoc
	if err := json.Unmarshal(raw, &doc); err != nil || doc.MCPServers == nil {
		var rawObj map[string]json.RawMessage
		if err == nil && json.Unmarshal(raw, &rawObj) == nil {
			if _, hasKey := rawObj["mcpServers"]; hasKey && string(bytes.TrimSpace(rawObj["mcpServers"])) == "{}" {
				return res
			}
		}
		res.unsup = append(res.unsup, UnsupportedOption{
			Feature: "mcp-config",
			Reason:  fmt.Sprintf("MCP config %q is not a valid JSON object with mcpServers", path),
		})
		return res
	}
	for _, name := range slices.Sorted(maps.Keys(doc.MCPServers)) {
		if err := form.CheckMCPServerName(name); err != nil {
			res.unsup = append(res.unsup, UnsupportedOption{
				Feature: "mcp-config",
				Reason:  fmt.Sprintf("MCP config %s contains an invalid server identifier", path),
			})
			continue
		}
		entry := doc.MCPServers[name]
		if entry.Disabled {
			res.disabled[name] = true
			continue
		}
		t := strings.ToLower(strings.TrimSpace(entry.Type))
		switch {
		case entry.Command != "" && entry.URL == "" && (t == "" || t == "stdio"):
			if _, err := sink.TOMLString(entry.Command); err != nil {
				res.unsup = append(res.unsup, UnsupportedOption{
					Feature: "mcp-config",
					Reason:  fmt.Sprintf("MCP server %q in %s has an invalid UTF-8 or NUL command", name, path),
				})
				continue
			}
			if len(entry.Args) > 0 {
				if _, err := sink.TOMLStringArray(entry.Args); err != nil {
					res.unsup = append(res.unsup, UnsupportedOption{
						Feature: "mcp-config",
						Reason:  fmt.Sprintf("MCP server %q in %s has invalid UTF-8 or NUL args", name, path),
					})
					continue
				}
			}
			if entry.Cwd != "" {
				if _, err := sink.TOMLString(entry.Cwd); err != nil {
					res.unsup = append(res.unsup, UnsupportedOption{
						Feature: "mcp-config",
						Reason:  fmt.Sprintf("MCP server %q in %s has an invalid UTF-8 or NUL cwd", name, path),
					})
					continue
				}
			}
			res.servers[name] = entry
		case entry.URL != "" && entry.Command == "" && (t == "" || t == "http" || t == "streamable-http" || t == "streamable_http"):
			if _, err := sink.TOMLString(entry.URL); err != nil {
				res.unsup = append(res.unsup, UnsupportedOption{
					Feature: "mcp-config",
					Reason:  fmt.Sprintf("MCP server %q in %s has an invalid UTF-8 or NUL url", name, path),
				})
				continue
			}
			res.servers[name] = entry
		default:
			res.unsup = append(res.unsup, UnsupportedOption{
				Feature: "mcp-config",
				Reason:  fmt.Sprintf("MCP server %q in %s uses unsupported transport %q (codex supports stdio command or streamable-HTTP url)", name, path, entry.Type),
			})
		}
	}
	return res
}

func formatCodexStdioMCPTable(entry codexMCPConfigEntry, envVarNames []string) (string, error) {
	cmdVal, err := sink.TOMLString(entry.Command)
	if err != nil {
		return "", err
	}
	fields := []sink.TOMLField{
		{Key: "enabled", Value: sink.TOMLBool(true)},
		{Key: "command", Value: cmdVal},
	}
	if len(entry.Args) > 0 {
		argsVal, err := sink.TOMLStringArray(entry.Args)
		if err != nil {
			return "", err
		}
		fields = append(fields, sink.TOMLField{Key: "args", Value: argsVal})
	}
	if len(envVarNames) > 0 {
		envVarsVal, err := sink.TOMLStringArray(envVarNames)
		if err != nil {
			return "", err
		}
		fields = append(fields, sink.TOMLField{Key: "env_vars", Value: envVarsVal})
	}
	if entry.Cwd != "" {
		cwdVal, err := sink.TOMLString(entry.Cwd)
		if err != nil {
			return "", err
		}
		fields = append(fields, sink.TOMLField{Key: "cwd", Value: cwdVal})
	}
	tbl, err := sink.TOMLInlineTable(fields)
	if err != nil {
		return "", err
	}
	return tbl.String(), nil
}

func formatCodexHTTPMCPTable(entry codexMCPConfigEntry, envHTTPHeaders map[string]string) (string, error) {
	urlVal, err := sink.TOMLString(entry.URL)
	if err != nil {
		return "", err
	}
	fields := []sink.TOMLField{
		{Key: "enabled", Value: sink.TOMLBool(true)},
		{Key: "url", Value: urlVal},
	}
	if len(envHTTPHeaders) > 0 {
		hdrVal, err := sink.TOMLStringMap(envHTTPHeaders)
		if err != nil {
			return "", err
		}
		fields = append(fields, sink.TOMLField{Key: "env_http_headers", Value: hdrVal})
	}
	tbl, err := sink.TOMLInlineTable(fields)
	if err != nil {
		return "", err
	}
	return tbl.String(), nil
}

func codexProtectedLaunchEnvPatterns() []string {
	return append(
		HeadlessReserved(),
		"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "PWD",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"LD_*", "DYLD_*", "WF_*", "SUPER_WORKFLOW_*", "CODEX_*", "OPENAI_*",
	)
}

func isProtectedCodexLaunchEnv(key string, patterns []string) bool {
	return len(ScrubbedEnv([]string{form.FormatParamKV(key, "1")}, patterns)) == 0
}

func mintCodexMCPHeaderEnvVar(server string, idx int, taken map[string]bool) string {
	san := form.SanitizeEnvVarToken(server)
	base := fmt.Sprintf("WF_MCP_HDR_%s_%d", san, idx)
	if !taken[base] {
		return base
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s_%d", base, n)
		if !taken[cand] {
			return cand
		}
	}
}

func formatCodexDisabledSkillsOverride(paths []string) (string, error) {
	sorted := canonicalSortedNonEmpty(paths)
	tables := make([]sink.TOMLValue, 0, len(sorted))
	for _, p := range sorted {
		pv, err := sink.TOMLString(p)
		if err != nil {
			return "", err
		}
		tbl, err := sink.TOMLInlineTable([]sink.TOMLField{
			{Key: "path", Value: pv},
			{Key: "enabled", Value: sink.TOMLBool(false)},
		})
		if err != nil {
			return "", err
		}
		tables = append(tables, tbl)
	}
	return "skills.config=" + sink.TOMLTableArray(tables).String(), nil
}

func hasAnyMCPRule(rules []string) bool {
	for _, r := range rules {
		if _, _, ok := form.ParseMCPToolServer(r, nil); ok {
			return true
		}
	}
	return false
}

func canonicalSortedNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Clip(slices.Compact(out))
}

// buildCodexMCPAndSkillArgs translates HeadlessSpawn's MCP, tool, min-tool, and
// skill controls into Codex `-c` TOML overrides plus secret-carrying child
// environment bindings (`env_vars` / `env_http_headers` indirection), reporting
// any unsupported or partially-enforced options in unsupported.
func buildCodexMCPAndSkillArgs(ctx LaunchContext, req HeadlessSpawn, bin string, useAppServer bool) (args []string, extraEnv []string, unsupported []UnsupportedOption) {
	var parsed parsedCodexMCPConfig
	if req.MCPConfig != "" {
		parsed = parseCodexMCPConfig(req.MCPConfig)
		unsupported = append(unsupported, parsed.unsup...)
	}

	needDiscovery := req.NoMCP ||
		req.MCPConfig != "" ||
		len(req.MinMCPTools) > 0 ||
		hasAnyMCPRule(req.DisallowedTools) ||
		hasAnyMCPRule(req.ExtraAllowedTools)

	var listed []codexListedMCPServer
	discoveryOK := false
	if needDiscovery {
		listed, discoveryOK = discoverCodexMCPServers(ctx, req.Profile, bin)
	}

	configuredEnabled := map[string]bool{}
	knownServerSet := map[string]bool{}
	for _, s := range listed {
		knownServerSet[s.Name] = true
		if s.Enabled {
			configuredEnabled[s.Name] = true
		}
	}
	for name := range parsed.servers {
		knownServerSet[name] = true
	}
	for name := range parsed.disabled {
		knownServerSet[name] = true
	}

	activeServers := map[string]bool{}
	toDisable := map[string]bool{}

	if req.NoMCP {
		if discoveryOK {
			for name := range configuredEnabled {
				if _, keep := parsed.servers[name]; !keep {
					toDisable[name] = true
				}
			}
		} else {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "no-mcp",
				Reason:  "codex mcp list --json unavailable; -c mcp_servers={} fallback may not disable config.toml servers",
			})
		}
		for name := range parsed.servers {
			activeServers[name] = true
		}
	} else {
		for name := range configuredEnabled {
			if parsed.disabled[name] {
				toDisable[name] = true
			} else {
				activeServers[name] = true
			}
		}
		for name := range parsed.servers {
			activeServers[name] = true
		}
	}
	if !discoveryOK && len(parsed.disabled) > 0 {
		for _, srv := range slices.Sorted(maps.Keys(parsed.disabled)) {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "mcp-config",
				Reason:  fmt.Sprintf("codex mcp list --json unavailable; cannot disable configured MCP server %q without discovery", srv),
			})
		}
	}

	knownServers := slices.Sorted(maps.Keys(knownServerSet))

	disabledToolsByServer := map[string][]string{}
	for _, rule := range req.DisallowedTools {
		srv, tool, ok := form.ParseMCPToolServer(rule, knownServers)
		if !ok {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "disallowed-tools",
				Reason:  fmt.Sprintf("codex exec supports MCP tool rules (mcp__<server>__<tool>) only; built-in tool rule %q cannot be enforced", rule),
			})
			continue
		}
		if tool == "*" {
			if activeServers[srv] || configuredEnabled[srv] {
				delete(activeServers, srv)
				delete(parsed.servers, srv)
				if configuredEnabled[srv] {
					toDisable[srv] = true
				}
			} else if !discoveryOK {
				unsupported = append(unsupported, UnsupportedOption{
					Feature: "disallowed-tools",
					Reason:  fmt.Sprintf("codex mcp list --json unavailable; cannot verify server %q for deny rule %q", srv, rule),
				})
			}
			continue
		}
		if activeServers[srv] {
			disabledToolsByServer[srv] = append(disabledToolsByServer[srv], tool)
		} else if !toDisable[srv] && !discoveryOK {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "disallowed-tools",
				Reason:  fmt.Sprintf("codex mcp list --json unavailable; skipped disabled_tools on unverified server %q for rule %q", srv, rule),
			})
		}
	}

	// Encode active MCPConfig servers with env_vars / env_http_headers indirection so
	// credentials pass via LaunchPlan.Env rather than command-line argv.
	overrides := map[string]string{}
	assignedEnv := map[string]string{}
	takenNames := map[string]bool{}
	for _, kv := range ctx.Env {
		if k, _, ok := form.ParseParamKV(kv); ok {
			takenNames[k] = true
		}
	}
	protectedPatterns := codexProtectedLaunchEnvPatterns()
	for _, srv := range slices.Sorted(maps.Keys(parsed.servers)) {
		if !activeServers[srv] {
			continue
		}
		entry := parsed.servers[srv]
		rejectServer := func(reason string) {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "mcp-config",
				Reason:  reason,
			})
			delete(activeServers, srv)
			delete(disabledToolsByServer, srv)
			if configuredEnabled[srv] {
				toDisable[srv] = true
			}
		}
		if entry.Command != "" {
			envKeys := slices.Sorted(maps.Keys(entry.Env))
			validEnv := true
			for _, k := range envKeys {
				v := entry.Env[k]
				if err := form.CheckEnvVarName(k); err != nil {
					rejectServer(fmt.Sprintf("MCP server %q in %s has invalid env variable name %q", srv, req.MCPConfig, k))
					validEnv = false
					break
				}
				if err := form.CheckEnvVarValue(v); err != nil {
					rejectServer(fmt.Sprintf("MCP server %q in %s has invalid UTF-8 or NUL value for env variable %q", srv, req.MCPConfig, k))
					validEnv = false
					break
				}
				if isProtectedCodexLaunchEnv(k, protectedPatterns) {
					rejectServer(fmt.Sprintf("MCP server %q in %s cannot override protected launch env variable %q", srv, req.MCPConfig, k))
					validEnv = false
					break
				}
				if prev, exists := assignedEnv[k]; exists && prev != v {
					rejectServer(fmt.Sprintf("MCP server %q in %s defines conflicting value for env variable %q across active MCP servers", srv, req.MCPConfig, k))
					validEnv = false
					break
				}
			}
			if !validEnv {
				continue
			}
			tbl, err := formatCodexStdioMCPTable(entry, envKeys)
			if err != nil {
				rejectServer(fmt.Sprintf("MCP server %q in %s cannot be encoded as TOML", srv, req.MCPConfig))
				continue
			}
			for _, k := range envKeys {
				assignedEnv[k] = entry.Env[k]
				takenNames[k] = true
			}
			overrides[srv] = tbl
			continue
		}

		// Streamable-HTTP entry
		var mergedHeaders map[string]string
		if len(entry.Headers) > 0 || len(entry.HTTPHeaders) > 0 {
			mergedHeaders = map[string]string{}
			maps.Copy(mergedHeaders, entry.Headers)
			maps.Copy(mergedHeaders, entry.HTTPHeaders)
		}
		hdrKeys := slices.Sorted(maps.Keys(mergedHeaders))
		validHdr := true
		for _, hk := range hdrKeys {
			if _, err := sink.TOMLKey(hk); err != nil {
				rejectServer(fmt.Sprintf("MCP server %q in %s has an invalid HTTP header name", srv, req.MCPConfig))
				validHdr = false
				break
			}
			if err := form.CheckEnvVarValue(mergedHeaders[hk]); err != nil {
				rejectServer(fmt.Sprintf("MCP server %q in %s has invalid UTF-8 or NUL value for HTTP header %q", srv, req.MCPConfig, hk))
				validHdr = false
				break
			}
		}
		if !validHdr {
			continue
		}
		var envHTTPHeaders map[string]string
		pendingHdrEnv := map[string]string{}
		if len(hdrKeys) > 0 {
			envHTTPHeaders = make(map[string]string, len(hdrKeys))
			for idx, hk := range hdrKeys {
				envVar := mintCodexMCPHeaderEnvVar(srv, idx, takenNames)
				takenNames[envVar] = true
				envHTTPHeaders[hk] = envVar
				pendingHdrEnv[envVar] = mergedHeaders[hk]
			}
		}
		tbl, err := formatCodexHTTPMCPTable(entry, envHTTPHeaders)
		if err != nil {
			rejectServer(fmt.Sprintf("MCP server %q in %s cannot be encoded as TOML", srv, req.MCPConfig))
			continue
		}
		maps.Copy(assignedEnv, pendingHdrEnv)
		overrides[srv] = tbl
	}
	for _, k := range slices.Sorted(maps.Keys(assignedEnv)) {
		extraEnv = append(extraEnv, form.FormatParamKV(k, assignedEnv[k]))
	}

	enabledToolsByServer := map[string][]string{}
	for _, rule := range req.ExtraAllowedTools {
		srv, tool, ok := form.ParseMCPToolServer(rule, knownServers)
		if !ok {
			if !req.Seed {
				unsupported = append(unsupported, UnsupportedOption{
					Feature: "allowed-tools",
					Reason:  fmt.Sprintf("codex exec supports MCP tool rules (mcp__<server>__<tool>) only; built-in tool rule %q cannot be enforced", rule),
				})
			}
			continue
		}
		if !activeServers[srv] {
			if !req.Seed {
				unsupported = append(unsupported, UnsupportedOption{
					Feature: "allowed-tools",
					Reason:  fmt.Sprintf("MCP server %q for allowed tool rule %q is not active in codex", srv, rule),
				})
			}
			continue
		}
		if tool != "*" {
			enabledToolsByServer[srv] = append(enabledToolsByServer[srv], tool)
		}
	}

	// 1. Disable servers (or emit -c mcp_servers={} when NoMCP has no individual servers to disable).
	if len(toDisable) > 0 {
		for _, srv := range slices.Sorted(maps.Keys(toDisable)) {
			key, err := sink.TOMLKey(srv)
			if err != nil {
				continue
			}
			args = append(args, "-c", "mcp_servers."+key+".enabled=false")
		}
	} else if req.NoMCP && len(overrides) == 0 {
		args = append(args, "-c", "mcp_servers={}")
	}

	// 2. Inject MCPConfig server definitions.
	for _, srv := range slices.Sorted(maps.Keys(overrides)) {
		if !activeServers[srv] {
			continue
		}
		key, err := sink.TOMLKey(srv)
		if err != nil {
			continue
		}
		args = append(args, "-c", "mcp_servers."+key+"="+overrides[srv])
	}

	// 3. Per-server enabled_tools.
	for _, srv := range slices.Sorted(maps.Keys(enabledToolsByServer)) {
		if !activeServers[srv] {
			continue
		}
		key, err := sink.TOMLKey(srv)
		if err != nil {
			continue
		}
		arr, err := sink.TOMLStringArray(canonicalSortedNonEmpty(enabledToolsByServer[srv]))
		if err != nil {
			continue
		}
		args = append(args, "-c", "mcp_servers."+key+".enabled_tools="+arr.String())
	}

	// 4. Per-server disabled_tools.
	for _, srv := range slices.Sorted(maps.Keys(disabledToolsByServer)) {
		if !activeServers[srv] {
			continue
		}
		key, err := sink.TOMLKey(srv)
		if err != nil {
			continue
		}
		arr, err := sink.TOMLStringArray(canonicalSortedNonEmpty(disabledToolsByServer[srv]))
		if err != nil {
			continue
		}
		args = append(args, "-c", "mcp_servers."+key+".disabled_tools="+arr.String())
	}

	// 5. Required MCP servers from MinMCPTools (safely gated on activeServers).
	for _, srv := range slices.Sorted(maps.Keys(req.MinMCPTools)) {
		minCount := req.MinMCPTools[srv]
		if minCount <= 0 {
			continue
		}
		if activeServers[srv] {
			if key, err := sink.TOMLKey(srv); err == nil {
				args = append(args, "-c", "mcp_servers."+key+".required=true")
			}
			if !useAppServer {
				unsupported = append(unsupported, UnsupportedOption{
					Feature: "min-mcp-tools",
					Reason:  fmt.Sprintf("codex enforces startup of %q via mcp_servers.%s.required=true, but codex exec --json does not expose per-server tool counts to verify >= %d tools", srv, srv, minCount),
				})
			}
		} else if !useAppServer {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "min-mcp-tools",
				Reason:  fmt.Sprintf("MCP server %q is not active in codex (required >= %d tools); skipped mcp_servers.%s.required=true", srv, minCount, srv),
			})
		}
	}

	// 6. Built-in tool allowlist, blanket skill disable, and per-path skill exclusion.
	codexCaps := codexHeadless{}.Capabilities()
	if builtin := canonicalSortedNonEmpty(req.BuiltinTools); len(builtin) > 0 && !(len(builtin) == 1 && builtin[0] == form.BuiltinToolsDefault) {
		unsupported = append(unsupported, UnsupportedOption{
			Feature: "builtin-tools",
			Reason:  codexCaps.BuiltinTools.Reason,
		})
	}
	if req.NoSkills {
		unsupported = append(unsupported, UnsupportedOption{
			Feature: "no-skills",
			Reason:  codexCaps.NoSkills.Reason,
		})
	}
	if len(req.DisabledSkillPaths) > 0 {
		if ov, err := formatCodexDisabledSkillsOverride(req.DisabledSkillPaths); err == nil {
			args = append(args, "-c", ov)
		} else {
			unsupported = append(unsupported, UnsupportedOption{
				Feature: "skill-isolation",
				Reason:  fmt.Sprintf("invalid skill path for codex skills.config override: %v", err),
			})
		}
	}

	return args, extraEnv, unsupported
}

func codexToolPrefixKey(p HeadlessToolPolicy) string {
	var mcpAllowed []string
	for _, r := range p.AllowedTools {
		if srv, tool, ok := form.ParseMCPToolServer(r, nil); ok && tool != "*" {
			mcpAllowed = append(mcpAllowed, form.FormatMCPToolName(srv, tool))
		}
	}
	var mcpDisallowed []string
	for _, r := range p.DisallowedTools {
		if srv, tool, ok := form.ParseMCPToolServer(r, nil); ok {
			mcpDisallowed = append(mcpDisallowed, form.FormatMCPToolName(srv, tool))
		}
	}
	mcpAllowed = canonicalSortedNonEmpty(mcpAllowed)
	mcpDisallowed = canonicalSortedNonEmpty(mcpDisallowed)
	disabledSkills := canonicalSortedNonEmpty(p.DisabledSkillPaths)
	if !p.NoMCP && p.MCPConfig == "" && len(mcpAllowed) == 0 && len(mcpDisallowed) == 0 && len(disabledSkills) == 0 {
		return ""
	}
	var b strings.Builder
	if p.NoMCP {
		b.WriteString("no-mcp")
	}
	if p.MCPConfig != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("mcp-config=")
		b.WriteString(strconv.Quote(p.MCPConfig))
	}
	writeList := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(label)
		b.WriteString("=[")
		for i, item := range items {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(item))
		}
		b.WriteByte(']')
	}
	writeList("allowed-tools", mcpAllowed)
	writeList("disallowed-tools", mcpDisallowed)
	writeList("disable-skills", disabledSkills)
	return b.String()
}

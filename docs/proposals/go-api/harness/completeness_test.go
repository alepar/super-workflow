package harness

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func parseNonTestHarnessFiles(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir(.): %v", err)
	}
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		files[name] = f
	}
	if len(files) == 0 {
		t.Fatal("found zero non-test .go files in harness/")
	}
	return fset, files
}

func TestBuiltInAdaptersDoNotEmbedGeneric(t *testing.T) {
	fset, files := parseNonTestHarnessFiles(t)
	for name, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, field := range st.Fields.List {
				if len(field.Names) > 0 {
					continue
				}
				switch ft := field.Type.(type) {
				case *ast.Ident:
					if ft.Name == "Generic" {
						pos := fset.Position(field.Pos())
						t.Errorf("%s:%d: struct %s embeds Generic; built-in adapters must implement Adapter directly", name, pos.Line, ts.Name.Name)
					}
				case *ast.StarExpr:
					if id, ok := ft.X.(*ast.Ident); ok && id.Name == "Generic" {
						pos := fset.Position(field.Pos())
						t.Errorf("%s:%d: struct %s embeds *Generic; built-in adapters must implement Adapter directly", name, pos.Line, ts.Name.Name)
					}
				}
			}
			return true
		})
	}
}

func TestCapabilitiesLiteralsExhaustive(t *testing.T) {
	rt := reflect.TypeFor[HeadlessCapabilities]()
	wantFields := make([]string, 0, rt.NumField())
	for i := range rt.NumField() {
		wantFields = append(wantFields, rt.Field(i).Name)
	}
	slices.Sort(wantFields)

	fset, files := parseNonTestHarnessFiles(t)
	literalCount := 0
	for name, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			id, ok := cl.Type.(*ast.Ident)
			if !ok || id.Name != "HeadlessCapabilities" {
				return true
			}
			literalCount++
			pos := fset.Position(cl.Pos())
			seen := make(map[string]bool, len(cl.Elts))
			for _, elt := range cl.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					t.Errorf("%s:%d: unkeyed element in HeadlessCapabilities literal", name, pos.Line)
					continue
				}
				keyIdent, ok := kv.Key.(*ast.Ident)
				if !ok {
					t.Errorf("%s:%d: non-ident key in HeadlessCapabilities literal", name, pos.Line)
					continue
				}
				seen[keyIdent.Name] = true
			}
			for _, field := range wantFields {
				if !seen[field] {
					t.Errorf("%s:%d: HeadlessCapabilities literal omits field %s", name, pos.Line, field)
				}
			}
			return true
		})
	}
	if literalCount < 3 {
		t.Fatalf("found %d HeadlessCapabilities literals in harness/, want at least 3 (claude, codex, agy)", literalCount)
	}
}

func TestBuiltInHarnessesComplete(t *testing.T) {
	rt := reflect.TypeFor[HeadlessCapabilities]()
	names := append(slices.Clone(Names()), "generic")
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			a := For(name)
			if err := validateAdapter(a); err != nil {
				t.Fatalf("validateAdapter(%q): %v", name, err)
			}
			hl := a.Headless()
			if hl == nil {
				return
			}
			caps := hl.Capabilities()
			rv := reflect.ValueOf(caps)
			for i := range rt.NumField() {
				fieldName := rt.Field(i).Name
				c, ok := rv.Field(i).Interface().(Capability)
				if !ok {
					t.Fatalf("HeadlessCapabilities.%s has unexpected type %s", fieldName, rt.Field(i).Type)
				}
				if err := validateCapability(name, fieldName, c); err != nil {
					t.Errorf("%v", err)
				}
			}
		})
	}
}

func hasUnsupportedFeature(unsup []UnsupportedOption, feature string) bool {
	for _, u := range unsup {
		if u.Feature == feature {
			if strings.TrimSpace(u.Reason) == "" {
				return false
			}
			return true
		}
	}
	return false
}

func TestHeadlessBuildLaunchContract(t *testing.T) {
	ResetCodexMCPListCache()
	t.Cleanup(ResetCodexMCPListCache)

	mcpConfigPath := filepath.Join(t.TempDir(), "mcp.json")
	mcpDoc := map[string]any{
		"mcpServers": map[string]any{
			"gamma": map[string]any{
				"command": "echo",
				"args":    []string{"ok"},
			},
		},
	}
	rawMCP, err := json.Marshal(mcpDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpConfigPath, rawMCP, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := LaunchContext{
		Dir: t.TempDir(),
		Env: []string{"CODEX_HOME=" + t.TempDir()},
		RunCheck: func(argv, _ []string, _ string) ([]byte, int) {
			if slices.Contains(argv, "mcp") && slices.Contains(argv, "list") {
				return []byte(`[{"name":"alpha","enabled":true},{"name":"beta","enabled":true}]`), 0
			}
			return nil, 1
		},
	}

	headlessCount := 0
	for _, name := range Names() {
		hl := HeadlessFor(name)
		if hl == nil {
			continue
		}
		headlessCount++
		t.Run(name, func(t *testing.T) {
			caps := hl.Capabilities()
			base := HeadlessSpawn{
				Workspace: "/w",
				StateDir:  "/s",
				WF:        "/bin/wf",
			}
			basePlan, err := hl.BuildLaunch(ctx, base)
			if err != nil {
				t.Fatalf("baseline BuildLaunch: %v", err)
			}
			if len(basePlan.Unsupported) != 0 {
				t.Fatalf("baseline BuildLaunch reported unsupported options: %+v", basePlan.Unsupported)
			}

			// 1. NoMCP
			{
				req := base
				req.NoMCP = true
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("NoMCP BuildLaunch: %v", err)
				}
				if caps.NoMCP.Supported() {
					if slices.Equal(plan.Argv, basePlan.Argv) {
						t.Errorf("NoMCP supported on %s, but Argv did not change: %v", name, plan.Argv)
					}
					if hasUnsupportedFeature(plan.Unsupported, "no-mcp") {
						t.Errorf("NoMCP with active RunCheck unexpectedly reported unsupported: %+v", plan.Unsupported)
					}
				} else if !hasUnsupportedFeature(plan.Unsupported, "no-mcp") {
					t.Errorf("NoMCP unsupported on %s, but LaunchPlan.Unsupported = %+v", name, plan.Unsupported)
				}
			}

			// 2. MCPConfig
			{
				req := base
				req.MCPConfig = mcpConfigPath
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("MCPConfig BuildLaunch: %v", err)
				}
				if caps.MCPConfig.Supported() {
					if slices.Equal(plan.Argv, basePlan.Argv) {
						t.Errorf("MCPConfig supported on %s, but Argv did not change: %v", name, plan.Argv)
					}
					if hasUnsupportedFeature(plan.Unsupported, "mcp-config") {
						t.Errorf("valid stdio MCPConfig unexpectedly reported unsupported on %s: %+v", name, plan.Unsupported)
					}
				} else if !hasUnsupportedFeature(plan.Unsupported, "mcp-config") {
					t.Errorf("MCPConfig unsupported on %s, but LaunchPlan.Unsupported = %+v", name, plan.Unsupported)
				}
			}

			// 3. AllowedTools (MCP rule + built-in rule)
			{
				reqMCP := base
				reqMCP.ExtraAllowedTools = []string{"mcp__alpha__ping"}
				planMCP, err := hl.BuildLaunch(ctx, reqMCP)
				if err != nil {
					t.Fatalf("AllowedTools(MCP) BuildLaunch: %v", err)
				}
				if caps.AllowedTools.Supported() {
					if slices.Equal(planMCP.Argv, basePlan.Argv) {
						t.Errorf("AllowedTools(MCP) supported on %s, but Argv did not change", name)
					}
				} else if !hasUnsupportedFeature(planMCP.Unsupported, "allowed-tools") {
					t.Errorf("AllowedTools unsupported on %s, but LaunchPlan.Unsupported = %+v", name, planMCP.Unsupported)
				}

				reqBuiltin := base
				reqBuiltin.ExtraAllowedTools = []string{"WebSearch"}
				planBuiltin, err := hl.BuildLaunch(ctx, reqBuiltin)
				if err != nil {
					t.Fatalf("AllowedTools(builtin) BuildLaunch: %v", err)
				}
				switch caps.AllowedTools.Level {
				case SupportNative:
					if slices.Equal(planBuiltin.Argv, basePlan.Argv) {
						t.Errorf("AllowedTools native on %s, but built-in rule did not change Argv", name)
					}
				case SupportPartial, SupportUnsupported:
					if slices.Equal(planBuiltin.Argv, basePlan.Argv) && !hasUnsupportedFeature(planBuiltin.Unsupported, "allowed-tools") {
						t.Errorf("AllowedTools partial/unsupported on %s dropped built-in rule silently: %+v", name, planBuiltin)
					}
				}
			}

			// 4. DisallowedTools (MCP rule + built-in rule)
			{
				reqMCP := base
				reqMCP.DisallowedTools = []string{"mcp__alpha__drop"}
				planMCP, err := hl.BuildLaunch(ctx, reqMCP)
				if err != nil {
					t.Fatalf("DisallowedTools(MCP) BuildLaunch: %v", err)
				}
				if caps.DisallowedTools.Supported() {
					if slices.Equal(planMCP.Argv, basePlan.Argv) {
						t.Errorf("DisallowedTools(MCP) supported on %s, but Argv did not change", name)
					}
				} else if !hasUnsupportedFeature(planMCP.Unsupported, "disallowed-tools") {
					t.Errorf("DisallowedTools unsupported on %s, but LaunchPlan.Unsupported = %+v", name, planMCP.Unsupported)
				}

				reqBuiltin := base
				reqBuiltin.DisallowedTools = []string{"WebFetch"}
				planBuiltin, err := hl.BuildLaunch(ctx, reqBuiltin)
				if err != nil {
					t.Fatalf("DisallowedTools(builtin) BuildLaunch: %v", err)
				}
				switch caps.DisallowedTools.Level {
				case SupportNative:
					if slices.Equal(planBuiltin.Argv, basePlan.Argv) {
						t.Errorf("DisallowedTools native on %s, but built-in rule did not change Argv", name)
					}
				case SupportPartial, SupportUnsupported:
					if slices.Equal(planBuiltin.Argv, basePlan.Argv) && !hasUnsupportedFeature(planBuiltin.Unsupported, "disallowed-tools") {
						t.Errorf("DisallowedTools partial/unsupported on %s dropped built-in rule silently: %+v", name, planBuiltin)
					}
				}
			}

			// 5. MinMCPTools
			{
				req := base
				req.MinMCPTools = map[string]int{"alpha": 2}
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("MinMCPTools BuildLaunch: %v", err)
				}
				if caps.InitToolList.Supported() {
					if hasUnsupportedFeature(plan.Unsupported, "min-mcp-tools") {
						t.Errorf("%s supports InitToolList, so MinMCPTools must not report unsupported: %+v", name, plan.Unsupported)
					}
				} else {
					if !hasUnsupportedFeature(plan.Unsupported, "min-mcp-tools") {
						t.Errorf("%s lacks InitToolList, so MinMCPTools must report min-mcp-tools in Unsupported: %+v", name, plan.Unsupported)
					}
					if caps.RequiredMCP.Supported() && slices.Equal(plan.Argv, basePlan.Argv) {
						t.Errorf("%s supports RequiredMCP, so active server alpha must modify Argv: %v", name, plan.Argv)
					}
				}
			}

			// 6. DisabledSkillPaths
			{
				req := base
				req.DisabledSkillPaths = []string{"/skills/demo/SKILL.md"}
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("DisabledSkillPaths BuildLaunch: %v", err)
				}
				if caps.SkillIsolation.Supported() {
					if slices.Equal(plan.Argv, basePlan.Argv) {
						t.Errorf("SkillIsolation supported on %s, but DisabledSkillPaths did not change Argv", name)
					}
				} else if !hasUnsupportedFeature(plan.Unsupported, "skill-isolation") {
					t.Errorf("SkillIsolation unsupported on %s, but LaunchPlan.Unsupported = %+v", name, plan.Unsupported)
				}
			}

			// 7. Sandbox (against Writable baseline so SandboxReadOnly always alters confinement when supported)
			{
				wBase := base
				wBase.Writable = true
				wPlan, err := hl.BuildLaunch(ctx, wBase)
				if err != nil {
					t.Fatalf("Writable baseline BuildLaunch: %v", err)
				}
				req := wBase
				req.Sandbox = SandboxReadOnly
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("Sandbox BuildLaunch: %v", err)
				}
				if caps.Sandbox.Supported() {
					if slices.Equal(plan.Argv, wPlan.Argv) {
						t.Errorf("Sandbox supported on %s, but SandboxReadOnly did not change Writable Argv", name)
					}
				} else if !hasUnsupportedFeature(plan.Unsupported, "sandbox") {
					t.Errorf("Sandbox unsupported on %s, but LaunchPlan.Unsupported = %+v", name, plan.Unsupported)
				}
			}

			// 8. Profile
			{
				req := base
				req.Profile = "review"
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("Profile BuildLaunch: %v", err)
				}
				if caps.Profile.Supported() {
					if slices.Equal(plan.Argv, basePlan.Argv) {
						t.Errorf("Profile supported on %s, but Profile did not change Argv", name)
					}
				} else if !hasUnsupportedFeature(plan.Unsupported, "profile") {
					t.Errorf("Profile unsupported on %s, but LaunchPlan.Unsupported = %+v", name, plan.Unsupported)
				}
			}

			// 9. CapabilityHints
			{
				req := base
				req.Network = true
				plan, err := hl.BuildLaunch(ctx, req)
				if err != nil {
					t.Fatalf("CapabilityHints BuildLaunch: %v", err)
				}
				if caps.CapabilityHints.Supported() {
					if slices.Equal(plan.Argv, basePlan.Argv) {
						t.Errorf("CapabilityHints supported on %s, but Network did not change Argv", name)
					}
				} else if !hasUnsupportedFeature(plan.Unsupported, "capability-hints") {
					t.Errorf("CapabilityHints unsupported on %s, but LaunchPlan.Unsupported = %+v", name, plan.Unsupported)
				}
			}

			// 10. SessionFork & EphemeralLeafForks
			{
				forkBase := base
				forkBase.ForkOf = "parent-sess-1"
				forkPlan, err := hl.BuildLaunch(ctx, forkBase)
				if caps.SessionFork.Supported() {
					if err != nil {
						t.Fatalf("SessionFork supported on %s, but BuildLaunch failed: %v", name, err)
					}
					if slices.Equal(forkPlan.Argv, basePlan.Argv) {
						t.Errorf("SessionFork supported on %s, but ForkOf did not change Argv", name)
					}
					ephReq := forkBase
					ephReq.Ephemeral = true
					ephPlan, err := hl.BuildLaunch(ctx, ephReq)
					if err != nil {
						t.Fatalf("Ephemeral fork BuildLaunch on %s: %v", name, err)
					}
					if caps.EphemeralLeafForks.Supported() {
						if slices.Equal(ephPlan.Argv, forkPlan.Argv) {
							t.Errorf("EphemeralLeafForks supported on %s, but Ephemeral did not change fork Argv", name)
						}
					} else if !hasUnsupportedFeature(ephPlan.Unsupported, "ephemeral") {
						t.Errorf("EphemeralLeafForks unsupported on %s, but LaunchPlan.Unsupported = %+v", name, ephPlan.Unsupported)
					}
				} else {
					if err == nil {
						t.Errorf("SessionFork unsupported on %s, but BuildLaunch(ForkOf) succeeded: %v", name, forkPlan.Argv)
					}
					ephFresh := base
					ephFresh.Ephemeral = true
					ephPlan, err := hl.BuildLaunch(ctx, ephFresh)
					if err != nil {
						t.Fatalf("Ephemeral fresh BuildLaunch on %s: %v", name, err)
					}
					if !hasUnsupportedFeature(ephPlan.Unsupported, "ephemeral") {
						t.Errorf("EphemeralLeafForks unsupported on %s, but LaunchPlan.Unsupported = %+v", name, ephPlan.Unsupported)
					}
				}
			}

			// 11. SessionResume
			{
				resReq := base
				resReq.ResumeOf = "prior-sess-1"
				resPlan, err := hl.BuildLaunch(ctx, resReq)
				if caps.SessionResume.Supported() {
					if err != nil {
						t.Fatalf("SessionResume supported on %s, but BuildLaunch(ResumeOf) failed: %v", name, err)
					}
					if slices.Equal(resPlan.Argv, basePlan.Argv) {
						t.Errorf("SessionResume supported on %s, but ResumeOf did not change Argv", name)
					}
				} else if err == nil {
					t.Errorf("SessionResume unsupported on %s, but BuildLaunch(ResumeOf) succeeded: %v", name, resPlan.Argv)
				}
			}
		})
	}
	if headlessCount < 3 {
		t.Fatalf("tested %d headless harnesses, want at least 3", headlessCount)
	}
}

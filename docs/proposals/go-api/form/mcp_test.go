package form_test

import (
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

func TestParseMCPToolServer(t *testing.T) {
	known := []string{"gh", "srv__v2", "srv"}
	cases := []struct {
		tool       string
		known      []string
		wantServer string
		wantTool   string
		wantOK     bool
	}{
		{"mcp__herdr-threads__thread_list", nil, "herdr-threads", "thread_list", true},
		{"mcp__github__*", nil, "github", "*", true},
		{"mcp__srv__v2__run_query", known, "srv__v2", "run_query", true},
		{"mcp__srv__run_query", known, "srv", "run_query", true},
		{"mcp__srv__v2__run_query", nil, "srv", "v2__run_query", true},
		{"Read", nil, "", "", false},
		{"Bash(git status *)", nil, "", "", false},
		{"mcp__", nil, "", "", false},
		{"mcp____tool", nil, "", "", false},
		{"mcp__srv__", nil, "", "", false},
		{"mcp__-bad__tool", nil, "", "", false},
		{"mcp__bad=srv__tool", nil, "", "", false},
		{"mcp__srv__bad tool", nil, "", "", false},
	}
	for _, tc := range cases {
		srv, tl, ok := form.ParseMCPToolServer(tc.tool, tc.known)
		if ok != tc.wantOK || srv != tc.wantServer || tl != tc.wantTool {
			t.Errorf("ParseMCPToolServer(%q, %v) = (%q, %q, %v), want (%q, %q, %v)",
				tc.tool, tc.known, srv, tl, ok, tc.wantServer, tc.wantTool, tc.wantOK)
		}
		if tc.wantOK && tc.known == nil {
			if got := form.FormatMCPToolName(srv, tl); got != tc.tool {
				t.Errorf("FormatMCPToolName(%q, %q) = %q, want %q", srv, tl, got, tc.tool)
			}
		}
	}
}

func TestParseMinMCPToolFlags(t *testing.T) {
	srv, n, err := form.ParseMinMCPToolFlag("herdr-threads=4")
	if err != nil || srv != "herdr-threads" || n != 4 {
		t.Fatalf("ParseMinMCPToolFlag = (%q, %d, %v)", srv, n, err)
	}
	if got := form.FormatMinMCPToolFlag(srv, n); got != "herdr-threads=4" {
		t.Fatalf("FormatMinMCPToolFlag = %q", got)
	}

	for _, bad := range []string{"", "herdr", "herdr=", "=3", "herdr=0", "herdr=-1", "herdr=03", "herdr=+3", "-herdr=2", "herdr =2", "herdr=2 "} {
		if _, _, err := form.ParseMinMCPToolFlag(bad); err == nil {
			t.Errorf("ParseMinMCPToolFlag(%q) accepted", bad)
		}
	}

	role, srv, n, err := form.ParseRoleMinMCPToolFlag("main/judge=herdr-threads=2")
	if err != nil || role != "main/judge" || srv != "herdr-threads" || n != 2 {
		t.Fatalf("ParseRoleMinMCPToolFlag = (%q, %q, %d, %v)", role, srv, n, err)
	}
	if got := form.FormatRoleMinMCPToolFlag(role, srv, n); got != "main/judge=herdr-threads=2" {
		t.Fatalf("FormatRoleMinMCPToolFlag = %q", got)
	}

	for _, bad := range []string{"", "judge", "judge=herdr", "=herdr=2", "bad role=herdr=2", "judge=herdr=0", "judge=-bad=2"} {
		if _, _, _, err := form.ParseRoleMinMCPToolFlag(bad); err == nil {
			t.Errorf("ParseRoleMinMCPToolFlag(%q) accepted", bad)
		}
	}
}

func TestEnvVarNameAndSanitize(t *testing.T) {
	for _, good := range []string{"API_TOKEN", "_X", "A0_B1", "lower_case"} {
		if err := form.CheckEnvVarName(good); err != nil {
			t.Errorf("CheckEnvVarName(%q) = %v", good, err)
		}
	}
	for _, bad := range []string{"", "0START", "BAD-KEY", "BAD.KEY", "A=B", "A B", "A\x00B"} {
		if err := form.CheckEnvVarName(bad); err == nil {
			t.Errorf("CheckEnvVarName(%q) accepted", bad)
		}
	}
	if err := form.CheckEnvVarValue("Bearer ok-value"); err != nil {
		t.Errorf("CheckEnvVarValue valid = %v", err)
	}
	if err := form.CheckEnvVarValue("bad\x00val"); err == nil {
		t.Error("CheckEnvVarValue accepted NUL")
	}
	if got := form.SanitizeEnvVarToken("remote-api.v2"); got != "REMOTE_API_V2" {
		t.Errorf("SanitizeEnvVarToken = %q, want REMOTE_API_V2", got)
	}
	if got := form.SanitizeEnvVarToken("---"); got != "SRV" {
		t.Errorf("SanitizeEnvVarToken(---) = %q, want SRV", got)
	}
}

package sink_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

func TestTOMLSinkEncoding(t *testing.T) {
	if got, err := sink.TOMLKey("herdr-threads_1"); err != nil || got != "herdr-threads_1" {
		t.Fatalf("TOMLKey bare = (%q, %v)", got, err)
	}
	if got, err := sink.TOMLKey("db.prod"); err != nil || got != `"db.prod"` {
		t.Fatalf("TOMLKey dotted = (%q, %v)", got, err)
	}
	if got, err := sink.TOMLKey(""); err != nil || got != `""` {
		t.Fatalf("TOMLKey empty = (%q, %v)", got, err)
	}

	// Control characters that Go's %q writes as \a, \v, or \x1b must use \uXXXX in TOML 1.0.
	v, err := sink.TOMLString("a\ab\vc\x1b\"\\\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := `"a\u0007b\u000Bc\u001B\"\\\n"`; v.String() != want {
		t.Fatalf("TOMLString = %s, want %s", v.String(), want)
	}
	if strings.Contains(v.String(), `\x`) || strings.Contains(v.String(), `\a`) || strings.Contains(v.String(), `\v`) {
		t.Fatalf("TOMLString emitted invalid TOML escape: %s", v.String())
	}

	if _, err := sink.TOMLString("bad\x00nul"); !errors.Is(err, sink.ErrNUL) {
		t.Fatalf("TOMLString(NUL) = %v, want ErrNUL", err)
	}
	if _, err := sink.TOMLString(string([]byte{0xff})); !errors.Is(err, sink.ErrInvalidUTF8) {
		t.Fatalf("TOMLString(non-UTF8) = %v, want ErrInvalidUTF8", err)
	}

	arr, err := sink.TOMLStringArray([]string{"--port", "8080"})
	if err != nil {
		t.Fatal(err)
	}
	envTbl, err := sink.TOMLStringMap(map[string]string{"B": "2", "A.KEY": "1"})
	if err != nil {
		t.Fatal(err)
	}
	cmdVal, _ := sink.TOMLString("/usr/bin/mcp")
	tbl, err := sink.TOMLInlineTable([]sink.TOMLField{
		{Key: "enabled", Value: sink.TOMLBool(true)},
		{Key: "command", Value: cmdVal},
		{Key: "args", Value: arr},
		{Key: "env", Value: envTbl},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantTbl := `{enabled = true, command = "/usr/bin/mcp", args = ["--port", "8080"], env = {"A.KEY" = "1", B = "2"}}`
	if tbl.String() != wantTbl {
		t.Fatalf("TOMLInlineTable =\n  %s\nwant\n  %s", tbl.String(), wantTbl)
	}
}

func TestRedactTOMLMCPServerOverride(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"-c", "-c"},
		{`approval_policy="never"`, `approval_policy="never"`},
		{"mcp_servers={}", "mcp_servers={}"},
		{`mcp_servers={stdio = {command = "mcp-test"}}`, "mcp_servers={<redacted>}"},
		{"mcp_servers.existing.enabled=false", "mcp_servers.existing.enabled=false"},
		{`mcp_servers."dotted.srv".enabled=false`, `mcp_servers."dotted.srv".enabled=false`},
		{"mcp_servers.gamma.required=true", "mcp_servers.gamma.required=true"},
		{`mcp_servers.gamma.enabled_tools=["query"]`, `mcp_servers.gamma.enabled_tools=["query"]`},
		{`mcp_servers.gamma.disabled_tools=["mutate"]`, `mcp_servers.gamma.disabled_tools=["mutate"]`},
		{
			`mcp_servers.stdio={enabled = true, command = "mcp-test", env = {API_TOKEN = "test_sentinel_1"}}`,
			"mcp_servers.stdio={<redacted>}",
		},
		{
			`mcp_servers."dotted.srv"={enabled = true, url = "https://user:test_sentinel_2@example.invalid"}`,
			`mcp_servers."dotted.srv"={<redacted>}`,
		},
		{
			`-c=mcp_servers.remote={enabled = true, url = "https://example.invalid", http_headers = {Authorization = "Bearer test_sentinel_3"}}`,
			"-c=mcp_servers.remote={<redacted>}",
		},
		{
			`mcp_servers.remote.http_headers.Authorization="Bearer test_sentinel_4"`,
			`mcp_servers.remote.http_headers.Authorization="<redacted>"`,
		},
		{
			`mcp_servers.remote.url="https://user:test_sentinel_5@example.invalid"`,
			`mcp_servers.remote.url="<redacted>"`,
		},
	}
	for _, tc := range cases {
		if got := sink.RedactTOMLMCPServerOverride(tc.in); got != tc.want {
			t.Errorf("RedactTOMLMCPServerOverride(%q) =\n  %q\nwant\n  %q", tc.in, got, tc.want)
		}
	}
}

//go:build darwin

package wf

import "testing"

func TestDarwinSandboxed(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"unsandboxed", nil, ""},
		{"codex seatbelt", map[string]string{"CODEX_SANDBOX": "seatbelt"}, "seatbelt"},
		{"codex network disabled", map[string]string{"CODEX_SANDBOX_NETWORK_DISABLED": "1"}, "seatbelt"},
		{"codex network disabled zero", map[string]string{"CODEX_SANDBOX_NETWORK_DISABLED": "0"}, ""},
		{"app sandbox", map[string]string{"APP_SANDBOX_CONTAINER_ID": "com.example.app"}, "app-sandbox"},
		{"codex sandbox takes precedence", map[string]string{"CODEX_SANDBOX": "seatbelt", "APP_SANDBOX_CONTAINER_ID": "x"}, "seatbelt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := darwinSandboxed(env(tc.env)); got != tc.want {
				t.Errorf("darwinSandboxed(%v) = %q, want %q", tc.env, got, tc.want)
			}
		})
	}
}

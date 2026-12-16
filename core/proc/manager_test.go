package proc

import (
	"runtime"
	"slices"
	"testing"
)

func TestOpenerEnvPreservesCaseDistinctProxyVarsAndDefaultTerm(t *testing.T) {
	m := NewManager()
	m.SetEnvProvider(func() []string {
		return []string{
			"ALL_PROXY=http://127.0.0.1:8080",
			"HTTP_PROXY=http://127.0.0.1:8080",
			"HTTPS_PROXY=http://127.0.0.1:8080",
			"all_proxy=http://127.0.0.1:8080",
			"http_proxy=http://127.0.0.1:8080",
			"https_proxy=http://127.0.0.1:8080",
		}
	})

	env := m.openerEnv()
	if !slices.Contains(env, "TERM=xterm-256color") {
		t.Fatalf("openerEnv lost default TERM: %v", env)
	}
	if !slices.Contains(env, "COLORTERM=truecolor") {
		t.Fatalf("openerEnv lost default COLORTERM: %v", env)
	}
	if runtime.GOOS != "windows" {
		for _, want := range []string{
			"ALL_PROXY=http://127.0.0.1:8080",
			"HTTP_PROXY=http://127.0.0.1:8080",
			"HTTPS_PROXY=http://127.0.0.1:8080",
			"all_proxy=http://127.0.0.1:8080",
			"http_proxy=http://127.0.0.1:8080",
			"https_proxy=http://127.0.0.1:8080",
		} {
			if !slices.Contains(env, want) {
				t.Fatalf("openerEnv dropped %q on %s: %v", want, runtime.GOOS, env)
			}
		}
	}
}

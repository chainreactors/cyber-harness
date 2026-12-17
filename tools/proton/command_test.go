package proton_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/pkg/testutil/hosttest"
	protoncmd "github.com/chainreactors/cyber/tools/proton"
	"github.com/chainreactors/cyber/tools/proton/resources"
	terminaltool "github.com/chainreactors/cyber/tools/terminal"
	"github.com/chainreactors/cyber/tools/toolargs"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// e2eBash creates a BashTool with the proton pseudo-command registered,
// wired through the full tmux.Manager pipe infrastructure.
func e2eBash(t *testing.T) (*terminaltool.BashTool, string) {
	t.Helper()
	dir := t.TempDir()

	registry := hosttest.Commands(t, protoncmd.NewCommand(dir, resources.Config, nil, "", nil))

	bash := terminaltool.NewBashTool(dir, 30, nil)
	bash.SetCommandRegistry(registry)
	return bash, filepath.ToSlash(dir)
}

func run(t *testing.T, bash *terminaltool.BashTool, cmd string) string {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"command": cmd})
	res, err := bash.Execute(context.Background(), string(data))
	if err != nil {
		t.Fatalf("execute %q: %v", cmd, err)
	}
	return coretool.ResultText(res)
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0755)
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(p)
}

func requireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-only")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -i <file>  (direct file scan)
// ---------------------------------------------------------------------------

func TestE2E_ProtonScanFile_DetectsAllCategories(t *testing.T) {
	bash, dir := e2eBash(t)
	path := writeFile(t, dir, "all_secrets.txt", `
# Cloud
AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE
AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY

# Tokens
GITHUB_TOKEN=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
GITLAB_TOKEN=glpat-ABCDEFGHIJKLMNOPqrst
SLACK_TOKEN=xoxb-1234567890-abcdefghij

# Payment
STRIPE_KEY=sk_test_FAKE00000000000000000000ab

# Private key
-----BEGIN RSA PRIVATE KEY-----
MIIEowIBAAKCAQEA...
-----END RSA PRIVATE KEY-----

# JWT
eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U

# Database
DATABASE_URL=postgres://admin:s3cret@db.example.com:5432/myapp

# Generic
API_KEY="sk_prod_abcdefghijklmnopqrst"
SECRET_KEY="mysupersecretkey12345"
password="hunter2isnotgood"

# Credentials in URL
WEBHOOK=https://admin:pa55word@hooks.example.com/notify

# Internal
BACKEND=10.0.1.50:8080
`)
	out := run(t, bash, "proton -i "+path)
	t.Logf("output:\n%s", out)

	// Verify key patterns were detected (match by content, not template ID)
	expects := []string{
		"AKIAIOSFODNN7EXAMPLE",
		"ghp_",
		"glpat-",
		"private-key",
		"findings",
	}
	for _, s := range expects {
		if !strings.Contains(out, s) {
			t.Errorf("output should contain %q", s)
		}
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -i <dir>  (directory walk)
// ---------------------------------------------------------------------------

func TestE2E_ProtonScanDir_MultiFile(t *testing.T) {
	bash, dir := e2eBash(t)

	writeFile(t, dir, "src/config.py", `
API_KEY = "sk_test_FAKE00000000000000000000dc"
DB = "mysql://root:toor@10.0.0.1:3306/app"
`)
	writeFile(t, dir, "src/utils.go", `
package utils
// no secrets here
func Hello() string { return "world" }
`)
	writeFile(t, dir, "deploy/.env", `
GITHUB_TOKEN=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
SECRET_KEY="production_secret_key_value"
`)
	// Should be skipped (binary extension)
	writeFile(t, dir, "assets/logo.png", "not really a png but has the extension")

	out := run(t, bash, "proton -i "+dir)
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "config.py") {
		t.Error("should scan config.py")
	}
	if !strings.Contains(out, ".env") {
		t.Error("should scan .env")
	}
	if strings.Contains(out, "utils.go") {
		t.Error("should not report findings in clean utils.go")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -e <regex>  (custom expression)
// ---------------------------------------------------------------------------

func TestE2E_ProtonExpression(t *testing.T) {
	bash, dir := e2eBash(t)
	writeFile(t, dir, "data.txt", `
normal line
CUSTOM_MATCH_12345
another line
CUSTOM_MATCH_67890
`)

	out := run(t, bash, `proton -i `+dir+` -e "CUSTOM_MATCH_[0-9]+"`)
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "CUSTOM_MATCH_12345") {
		t.Error("should match first custom pattern")
	}
	if !strings.Contains(out, "CUSTOM_MATCH_67890") {
		t.Error("should match second custom pattern")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton --severity  (filter)
// ---------------------------------------------------------------------------

func TestE2E_ProtonSeverityFilter(t *testing.T) {
	bash, dir := e2eBash(t)
	writeFile(t, dir, "mixed.txt", `
AKIAIOSFODNN7EXAMPLE
ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
sk_test_FAKE00000000000000000000ab
`)

	out := run(t, bash, "proton -i "+dir+" --severity high")
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "high") {
		t.Error("should contain high severity findings")
	}
	if strings.Contains(out, "[low]") {
		t.Error("should NOT contain low severity")
	}
	if strings.Contains(out, "[info]") {
		t.Error("should NOT contain info severity")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -j  (JSON output)
// ---------------------------------------------------------------------------

func TestE2E_ProtonJSON(t *testing.T) {
	bash, dir := e2eBash(t)
	writeFile(t, dir, "secret.txt", `TOKEN=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij`)

	out := run(t, bash, "proton -i "+dir+" -j")
	t.Logf("output:\n%s", out)

	jsonLines := 0
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" || strings.HasPrefix(line, "[proton]") {
			continue
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Errorf("not valid JSON: %q", line)
			continue
		}
		jsonLines++
		if _, ok := m["template-id"]; !ok {
			t.Errorf("JSON missing template-id: %v", m)
		}
		if _, ok := m["severity"]; !ok {
			t.Errorf("JSON missing severity: %v", m)
		}
	}
	if jsonLines == 0 {
		t.Error("expected at least one JSON finding")
	}
}

// ---------------------------------------------------------------------------
// E2E: echo ... | proton  (shell → pseudo pipe, stdin)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_EchoToProton(t *testing.T) {
	requireUnix(t)
	bash, _ := e2eBash(t)

	out := run(t, bash, `echo -e "AKIAIOSFODNN7EXAMPLE\nghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij\nnormal_text" | proton`)
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "AKIA") {
		t.Error("should detect AWS key pattern from pipe")
	}
	if !strings.Contains(out, "findings") {
		t.Error("should show summary")
	}
}

// ---------------------------------------------------------------------------
// E2E: cat file | proton  (shell → pseudo pipe)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_CatToProton(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)
	writeFile(t, dir, "leaked.conf", `
[database]
url = postgres://dbuser:dbpass123@10.0.2.1:5432/prod
[github]
token = ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
`)

	out := run(t, bash, "cat "+filepath.Join(dir, "leaked.conf")+" | proton")
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "ghp_") {
		t.Error("should detect GitHub token from pipe")
	}
	if !strings.Contains(out, "findings") {
		t.Error("should show findings summary")
	}
}

// ---------------------------------------------------------------------------
// E2E: cat file | proton -e <regex>  (shell → pseudo pipe + expression)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_CatToProtonWithExpression(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)
	writeFile(t, dir, "log.txt", `
2024-01-15 auth: user=admin action=login ip=192.168.1.100
2024-01-15 auth: user=root action=sudo ip=10.0.0.1
2024-01-15 app: user=guest action=view ip=172.16.0.5
`)

	out := run(t, bash, `cat `+filepath.Join(dir, "log.txt")+` | proton -e "user=root"`)
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "user=root") {
		t.Error("should match custom expression from pipe")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -i file | grep critical  (pseudo → shell pipe)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_ProtonToGrep(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)
	writeFile(t, dir, "mix.txt", `
AKIAIOSFODNN7EXAMPLE
ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
sk_test_FAKE00000000000000000000ab
`)

	out := run(t, bash, "proton -i "+dir+" | grep high")
	t.Logf("output:\n%s", out)

	lines := strings.Split(strings.TrimSpace(out), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		if !strings.Contains(line, "high") {
			t.Errorf("grep should only pass high lines, got: %q", line)
		}
	}
	if len(lines) == 0 {
		t.Error("expected at least one high severity finding")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -i file | wc -l  (pseudo → shell pipe, count)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_ProtonToWc(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)
	writeFile(t, dir, "keys.txt", `
AKIAIOSFODNN7EXAMPLE
ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
sk_test_FAKE00000000000000000000ab
`)

	out := run(t, bash, "proton -i "+dir+" -j | wc -l")
	t.Logf("output: %q", strings.TrimSpace(out))

	count := strings.TrimSpace(out)
	// Should have at least 3 JSON lines (one per distinct finding)
	if count == "0" || count == "" {
		t.Error("wc -l should return non-zero count")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton -i file | grep | wc  (pseudo → chained shell pipes)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_ProtonToGrepToWc(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)
	writeFile(t, dir, "all.txt", `
AKIAIOSFODNN7EXAMPLE
ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij
sk_test_FAKE00000000000000000000ab
api_key="medium_severity_key_here_123"
10.0.1.5:8080
`)

	out := run(t, bash, "proton -i "+dir+" | grep high | wc -l")
	t.Logf("output: %q", strings.TrimSpace(out))

	count := strings.TrimSpace(out)
	if count == "0" {
		t.Error("should have high severity findings")
	}
}

// ---------------------------------------------------------------------------
// E2E: curl simulation | proton  (simulated HTTP response)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_CurlSimToProton(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)

	// Simulate a curl response by writing a realistic API response
	writeFile(t, dir, "api_response.json", `{
  "config": {
    "aws_access_key": "AKIAIOSFODNN7EXAMPLE",
    "aws_secret_key": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
    "database_url": "postgres://admin:p@ss@db.internal:5432/prod",
    "debug": true
  }
}`)

	// cat simulates what curl would return
	out := run(t, bash, "cat "+filepath.Join(dir, "api_response.json")+" | proton")
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "AKIA") {
		t.Error("should detect AWS key in API response")
	}
	if !strings.Contains(out, "findings") {
		t.Error("should show findings summary")
	}
}

// ---------------------------------------------------------------------------
// E2E: echo | proton -j | grep  (shell → pseudo → shell, full chain)
// ---------------------------------------------------------------------------

func TestE2E_Pipe_ShellToPseudoToShell(t *testing.T) {
	requireUnix(t)
	bash, _ := e2eBash(t)

	// This tests the full three-stage pipeline isn't supported in one command yet,
	// but pseudo | shell is supported. Test the two-step approach:
	// Step 1: echo | proton -j  (shell → pseudo)
	out := run(t, bash, `echo "AKIAIOSFODNN7EXAMPLE" | proton -j`)
	t.Logf("step1 output:\n%s", out)

	found := false
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" || strings.HasPrefix(line, "[proton]") {
			continue
		}
		var m map[string]interface{}
		if json.Unmarshal([]byte(line), &m) == nil {
			if id, ok := m["template-id"].(string); ok && strings.Contains(id, "aws") {
				found = true
			}
		}
	}
	if !found {
		t.Error("should detect AWS key in echo → proton -j pipe")
	}
}

// ---------------------------------------------------------------------------
// E2E: proton (no args) → error
// ---------------------------------------------------------------------------

func TestE2E_ProtonNoArgs_Error(t *testing.T) {
	bash, _ := e2eBash(t)
	out := run(t, bash, "proton")
	t.Logf("output: %s", out)
	if !strings.Contains(out, "target required") && !strings.Contains(out, "exit code") {
		t.Error("proton with no args should report error")
	}
}

func TestE2E_ProtonExecutionDirAndStdinList(t *testing.T) {
	requireUnix(t)
	bash, dir := e2eBash(t)
	sub := filepath.Join(dir, "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, sub, "secret.txt", "token=AKIAIOSFODNN7EXAMPLE\n")

	// 1. cd nested && proton -e ... scans execution.Dir (nested), not host CWD.
	out := run(t, bash, "cd "+sub+" && proton -e 'AKIA[0-9A-Z]{16}'")
	if !strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("proton default target did not scan execution.Dir: %q", out)
	}

	// 2. cd nested && printf 'secret.txt\n' | proton -l - reads list from stdin and resolves relative to execution.Dir.
	out = run(t, bash, "cd "+sub+" && printf 'secret.txt\\n' | proton -l -")
	if !strings.Contains(out, "AKIA") {
		t.Fatalf("proton -l - failed to scan stdin list in execution.Dir: %q", out)
	}

	// 3. Single-dash nuclei-style -list resolves relative to execution.Dir.
	writeFile(t, sub, "paths.txt", "secret.txt\n")
	out = run(t, bash, "cd "+sub+" && proton -list paths.txt")
	if !strings.Contains(out, "AKIA") {
		t.Fatalf("proton -list paths.txt failed in execution.Dir: %q", out)
	}

	// 4. Empty -l - with -e must NOT fall back to scanning execution.Dir.
	out = run(t, bash, "cd "+sub+" && printf '' | proton -l - -e 'AKIA[0-9A-Z]{16}'")
	if strings.Contains(out, "AKIA") {
		t.Fatalf("empty proton -l - -e fell back to scanning workDir: %q", out)
	}

	// 5. proton --timeout 1 honors timeout while reading blocked stdin via CommandBridge.
	started := time.Now()
	_, err := bash.RunForeground(t.Context(), `mkfifo p && (sleep 10 > p) & spid=$!; proton --timeout 1 < p; rc=$?; kill "$spid" 2>/dev/null; wait "$spid" 2>/dev/null; exit "$rc"`, terminaltool.Options{WorkDir: sub, Timeout: 8 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("proton --timeout 1 stalled on blocked stdin for %s", elapsed)
	}
}

// ---------------------------------------------------------------------------
// E2E: proton --help
// ---------------------------------------------------------------------------

func TestE2E_ProtonHelp(t *testing.T) {
	bash, _ := e2eBash(t)
	out := run(t, bash, "proton --help")
	if !strings.Contains(out, "proton -") {
		t.Error("--help should print usage")
	}
}

// ---------------------------------------------------------------------------
// E2E: no findings → clean output
// ---------------------------------------------------------------------------

func TestE2E_ProtonNoFindings(t *testing.T) {
	bash, dir := e2eBash(t)
	writeFile(t, dir, "clean.txt", `
Hello World
This file has no secrets
Just regular text content
x = 42
`)

	out := run(t, bash, "proton -i "+filepath.ToSlash(filepath.Join(dir, "clean.txt")))
	t.Logf("output:\n%s", out)

	if !strings.Contains(out, "no findings") {
		t.Error("should report 'no findings' for clean file")
	}
}

func TestProtonIndependentResourcesOccurrencesAndExclusions(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report")
	if err := os.Mkdir(report, 0700); err != nil {
		t.Fatal(err)
	}
	content := "LAB_TOKEN_12345\nLAB_TOKEN_67890\n"
	if err := os.WriteFile(filepath.Join(dir, "input.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(report, "prior.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := protoncmd.NewCommand(dir, resources.Config, nil, "", nil, report)
	var output bytes.Buffer
	_, err := cmd.Run(t.Context(), &coretool.Execution{Args: []string{"-i", dir, "-e", `LAB_TOKEN_[0-9]+`, "-j"}, Dir: dir, Stdout: &output, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "prior.txt") {
		t.Fatal("report scanned recursively")
	}
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var entry struct {
			Events []struct {
				Value string `json:"value"`
				Line  int    `json:"line"`
			} `json:"events"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if len(entry.Events) >= 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("multiple occurrences were lost: %s", output.String())
	}
	_, err = cmd.Run(t.Context(), &coretool.Execution{Args: []string{"-i", filepath.Join(dir, "missing")}, Dir: dir, Stdout: io.Discard, Stderr: io.Discard})
	if err == nil {
		t.Fatal("missing input was presented as a clean scan")
	}
}

func TestProtonStdinRequiresContent(t *testing.T) {
	for _, test := range []struct {
		name      string
		stdin     io.Reader
		wantError bool
	}{
		{"absent", nil, true},
		{"eof", strings.NewReader(""), true},
		{"content", strings.NewReader("AKIAIOSFODNN7EXAMPLE"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			command := protoncmd.NewCommand(dir, resources.Config, nil, "", nil)
			var output bytes.Buffer
			_, err := command.Run(t.Context(), &coretool.Execution{Args: []string{"-j"}, Dir: dir, Stdin: test.stdin, Stdout: &output, Stderr: io.Discard})
			if test.wantError {
				if err == nil || !strings.Contains(err.Error(), "target required") {
					t.Fatalf("empty stdin must not count as a scan target: %v", err)
				}
			} else if err != nil || !strings.Contains(output.String(), "AKIAIOSFODNN7EXAMPLE") {
				t.Fatalf("stdin content was not scanned: output=%s error=%v", output.String(), err)
			}
		})
	}
}

func TestProtonCategoriesAllCommaAndRepeated(t *testing.T) {
	dir := t.TempDir()
	sampleFile := writeFile(t, dir, "sample.txt", "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\nGITHUB_TOKEN=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij\n")
	cmd := protoncmd.NewCommand(dir, resources.Config, nil, "", nil)

	listTemplates := func(args ...string) []string {
		t.Helper()
		var out bytes.Buffer
		fullArgs := append([]string{"--template-list", "-j"}, args...)
		if _, err := cmd.Run(t.Context(), &coretool.Execution{Args: fullArgs, Dir: dir, Stdout: &out, Stderr: io.Discard}); err != nil {
			t.Fatalf("proton %v error = %v", fullArgs, err)
		}
		var ids []string
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if line == "" {
				continue
			}
			var entry struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("invalid template JSON %q: %v", line, err)
			}
			ids = append(ids, entry.ID)
		}
		sort.Strings(ids)
		return ids
	}

	keysOnly := listTemplates("-c", "keys")
	allIDs := listTemplates("-c", "all")
	commaIDs := listTemplates("-c", "keys,spray")
	repeatedIDs := listTemplates("-c", "keys", "-c", "spray")

	if len(allIDs) <= len(keysOnly) {
		t.Fatalf("expected -c all (%d rules) to include more rules than -c keys (%d rules)", len(allIDs), len(keysOnly))
	}
	if strings.Join(allIDs, ",") != strings.Join(commaIDs, ",") {
		t.Fatalf("-c all (%d) and -c keys,spray (%d) produced different rule sets", len(allIDs), len(commaIDs))
	}
	if strings.Join(allIDs, ",") != strings.Join(repeatedIDs, ",") {
		t.Fatalf("-c all (%d) and -c keys -c spray (%d) produced different rule sets", len(allIDs), len(repeatedIDs))
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "all", args: []string{"-i", sampleFile, "-c", "all"}},
		{name: "comma", args: []string{"-i", sampleFile, "-c", "keys,spray"}},
		{name: "repeated", args: []string{"-i", sampleFile, "-c", "keys", "-c", "spray"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if _, err := cmd.Run(t.Context(), &coretool.Execution{Args: tc.args, Dir: dir, Stdout: &out, Stderr: io.Discard}); err != nil {
				t.Fatalf("proton %v error = %v", tc.args, err)
			}
			if !strings.Contains(out.String(), "AKIAIOSFODNN7EXAMPLE") {
				t.Fatalf("proton %v did not report expected finding:\n%s", tc.args, out.String())
			}
		})
	}

	var out bytes.Buffer
	_, err := cmd.Run(t.Context(), &coretool.Execution{Args: []string{"-i", sampleFile, "-c", "nonexistent"}, Dir: dir, Stdout: &out, Stderr: io.Discard})
	if err == nil {
		t.Fatal("expected error for unknown category")
	}
	if !strings.Contains(err.Error(), "no rules loaded") || !strings.Contains(err.Error(), "builtin categories: keys, spray, all") {
		t.Fatalf("unexpected error for unknown category: %v", err)
	}
}

func TestProtonMissingTemplatePathReportsPath(t *testing.T) {
	dir := t.TempDir()
	sampleFile := writeFile(t, dir, "sample.txt", "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\n")
	cmd := protoncmd.NewCommand(dir, resources.Config, nil, "", nil)

	_, err := cmd.Run(t.Context(), &coretool.Execution{Args: []string{"-i", sampleFile, "-t", "missing-rules.yaml"}, Dir: dir, Stdout: io.Discard, Stderr: io.Discard})
	if err == nil {
		t.Fatal("expected error for missing template path")
	}
	want := filepath.Join(dir, "missing-rules.yaml") + " does not exist"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want it to contain %q", err, want)
	}

	if err := os.Mkdir(filepath.Join(dir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Run(t.Context(), &coretool.Execution{Args: []string{"-i", sampleFile, "-c", "keys", "-t", "rules"}, Dir: dir, Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("relative -t under the execution directory error = %v", err)
	}
}

func TestProtonExplicitStreamInputsMultiGroupAndFDGuard(t *testing.T) {
	dir := t.TempDir()
	command := protoncmd.NewCommand(dir, resources.Config, nil, "", nil)

	// 1. Explicit -i - reads from execution.Stdin instead of failing os.Stat("-").
	var out bytes.Buffer
	if _, err := command.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-i", "-", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader("AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\n"),
		Stdout: &out,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("proton -i - failed: %v", err)
	}
	if !strings.Contains(out.String(), "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("proton -i - missed finding: %s", out.String())
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 2. Forwarded pipe via -i /dev/fd/N is materialized once so multiple scanner
	// groups all scan the full payload instead of draining the pipe on group 1.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	go func() {
		_, _ = io.WriteString(pw, "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\nGITHUB_TOKEN=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA...\n-----END RSA PRIVATE KEY-----\n")
		_ = pw.Close()
	}()
	out.Reset()
	allowedCtx := toolargs.WithAllowedFDs(t.Context(), []int{int(pr.Fd())})
	if _, err := command.Run(allowedCtx, &coretool.Execution{
		Args:   []string{"-i", fmt.Sprintf("/dev/fd/%d", pr.Fd()), "-j"},
		Dir:    dir,
		Stdout: &out,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("proton -i /dev/fd/<pipe> failed: %v", err)
	}
	for _, want := range []string{"AKIAIOSFODNN7EXAMPLE", "ghp_", "private-key"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("proton -i /dev/fd/<pipe> missed %q across groups: %s", want, out.String())
		}
	}

	// 3. Stalled -i /dev/fd/<pipe> honors --timeout instead of blocking forever.
	stallR, stallW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stallR.Close()
	defer stallW.Close()
	started := time.Now()
	stallCtx := toolargs.WithAllowedFDs(t.Context(), []int{int(stallR.Fd())})
	_, err = command.Run(stallCtx, &coretool.Execution{
		Args:   []string{"-i", fmt.Sprintf("/dev/fd/%d", stallR.Fd()), "--timeout", "1"},
		Dir:    dir,
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	if err == nil {
		t.Fatal("proton -i /dev/fd/<stalled> --timeout 1 succeeded unexpectedly")
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("proton -i /dev/fd/<stalled> --timeout 1 stalled for %s", elapsed)
	}

	// 4. Unforwarded /dev/fd/N is rejected on -i, -t, and -o under restricted allowlist.
	restrictedCtx := toolargs.WithAllowedFDs(t.Context(), nil)
	fdPath := fmt.Sprintf("/dev/fd/%d", stallR.Fd())
	for _, args := range [][]string{
		{"-i", fdPath},
		{"-t", fdPath, "-i", dir},
		{"-i", "-", "-o", fdPath},
	} {
		_, runErr := command.Run(restrictedCtx, &coretool.Execution{
			Args:   args,
			Dir:    dir,
			Stdin:  strings.NewReader("AKIAIOSFODNN7EXAMPLE\n"),
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "not forwarded") {
			t.Fatalf("proton %v err = %v, want unforwarded FD error", args, runErr)
		}
	}

	// 5. Empty `-l -` still validates `-o` against unforwarded FD / symlink before early return.
	fdLink := filepath.Join(dir, "fd-out-link")
	if err := os.Symlink(fdPath, fdLink); err != nil {
		t.Fatal(err)
	}
	for _, outTarget := range []string{fdPath, "fd-out-link"} {
		_, runErr := command.Run(restrictedCtx, &coretool.Execution{
			Args:   []string{"-l", "-", "-o", outTarget},
			Dir:    dir,
			Stdin:  strings.NewReader("# only comment\n"),
			Stdout: io.Discard,
			Stderr: io.Discard,
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "not forwarded") {
			t.Fatalf("proton -l - (empty) -o %s err = %v, want unforwarded FD error", outTarget, runErr)
		}
	}

	// 6. Repeated stdin consumers (`-i - -i -`) share cached stdin instead of draining the second read.
	out.Reset()
	if _, err := command.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-i", "-", "-i", "-", "-j"},
		Dir:    dir,
		Stdin:  strings.NewReader("AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\n"),
		Stdout: &out,
		Stderr: io.Discard,
	}); err != nil {
		t.Fatalf("proton -i - -i - failed: %v", err)
	}
	if !strings.Contains(out.String(), "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("proton -i - -i - missed finding: %s", out.String())
	}

	// 7. Output write errors on `-o` (broken forwarded pipe) are propagated instead of ignored.
	epR, epW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = epR.Close() // close read end so writing returns EPIPE
	defer epW.Close()
	epCtx := toolargs.WithAllowedFDs(t.Context(), []int{int(epW.Fd())})
	if _, err := command.Run(epCtx, &coretool.Execution{
		Args:   []string{"-i", "-", "-j", "-o", fmt.Sprintf("/dev/fd/%d", epW.Fd())},
		Dir:    dir,
		Stdin:  strings.NewReader("AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\n"),
		Stdout: io.Discard,
		Stderr: io.Discard,
	}); err == nil {
		t.Fatal("proton -o <broken pipe> succeeded unexpectedly; write error was dropped")
	}
}

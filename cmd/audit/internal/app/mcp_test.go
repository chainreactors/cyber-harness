package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chainreactors/cyber/agent"
	"github.com/chainreactors/cyber/agent/provider"
	agentsession "github.com/chainreactors/cyber/agent/session"
	"github.com/chainreactors/cyber/cmd/audit/internal/toolchain"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/pkg/profile"
	mcptools "github.com/chainreactors/cyber/tools/mcp"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestMCPConfigFailurePrecedesToolsAndEmitsJSON(t *testing.T) {
	workspace := t.TempDir()
	badConfig := filepath.Join(workspace, "bad-mcp.json")
	if err := os.WriteFile(badConfig, []byte(`{"ida":{"command":"idalib-mcp","url":"http://127.0.0.1:1/mcp"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing": filepath.Join(workspace, "missing-mcp.json"),
		"invalid": badConfig,
	} {
		t.Run(name, func(t *testing.T) {
			toolCalls := 0
			var out strings.Builder
			err := run(t.Context(), []string{
				"--workdir", workspace,
				"--data-dir", t.TempDir(),
				"--mcp-config", path,
				"--provider", "openai", "--base-url", "http://127.0.0.1:1", "--api-key", "fixture", "--model", "fixture",
				"-p", "Review", "--output-format", "json", "--quiet", "--no-color",
			}, &out, io.Discard, func(*toolchain.Manager, context.Context, io.Writer) ([]toolchain.Status, error) {
				toolCalls++
				return nil, nil
			})
			if err == nil || toolCalls != 0 {
				t.Fatalf("err=%v toolCalls=%d", err, toolCalls)
			}
			var result struct {
				IsError bool `json:"is_error"`
			}
			if decodeErr := json.Unmarshal([]byte(out.String()), &result); decodeErr != nil || !result.IsError {
				t.Fatalf("expected JSON error result: decode=%v out=%s", decodeErr, out.String())
			}
		})
	}
}

func TestAuditCLIWithMCPConfigExposesCommandInBash(t *testing.T) {
	mcpServer := server.NewMCPServer("audit-mcp-fixture", "1", server.WithToolCapabilities(false))
	mcpServer.AddTool(
		mcpsdk.NewTool("decompile", mcpsdk.WithString("symbol", mcpsdk.Required())),
		func(_ context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return mcpsdk.NewToolResultText("int " + req.GetString("symbol", "") + "(void) { return 0; }"), nil
		},
	)
	mcpHTTP := httptest.NewServer(server.NewStreamableHTTPServer(mcpServer))
	defer mcpHTTP.Close()

	workspace := t.TempDir()
	reportDir := filepath.Join(workspace, "report")
	mcpConfigPath := filepath.Join(workspace, "mcp.json")
	cfgBody, err := json.Marshal(map[string]any{
		"re": map[string]any{"url": mcpHTTP.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpConfigPath, cfgBody, 0600); err != nil {
		t.Fatal(err)
	}

	c := coverage{
		Reviewed: true, Scope: "mcp fixture", Examined: []string{"sample"},
		Excluded: []string{}, Unsupported: []string{}, Unresolved: []string{},
		Checks: []checkRecord{
			{Tool: "osv-scanner", Status: "not_applicable", Evidence: "Binary fixture"},
			{Tool: "proton", Status: "not_applicable", Evidence: "Binary fixture"},
		},
	}
	coverageJSON, _ := json.Marshal(c)

	step := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "cyber-audit") {
			textReply(w, "pong")
			return
		}
		if step == 0 && !strings.Contains(string(body), "re --list") {
			t.Errorf("MCP command docs missing from system prompt")
		}
		step++
		switch step {
		case 1:
			toolReply(w, "bash", map[string]any{"command": "re decompile --symbol main > report/raw/decompile.json"})
		case 2:
			toolReply(w, "write", map[string]any{"path": "report/coverage.json", "content": string(coverageJSON)})
		case 3:
			toolReply(w, "write", map[string]any{"path": "report/index.md", "content": "---\nokf_version: \"0.2\"\n---\n\n# MCP Audit\n\nSee [decompile](raw/decompile.json).\n"})
		default:
			streamReply(w, "Completed MCP audit.")
		}
	}))
	defer provider.Close()

	var stdout, stderr strings.Builder
	err = run(t.Context(), []string{
		"--workdir", workspace,
		"--report-dir", reportDir,
		"--data-dir", t.TempDir(),
		"--mcp-config", mcpConfigPath,
		"--provider", "openai", "--base-url", provider.URL, "--api-key", "fixture", "--model", "fixture",
		"-p", "Decompile main through MCP", "--quiet", "--no-color", "--timeout", "30",
	}, &stdout, &stderr, fakeTools)
	if err != nil {
		t.Fatalf("run: %v\nstderr=%s", err, stderr.String())
	}
	raw, err := os.ReadFile(filepath.Join(reportDir, "raw", "decompile.json"))
	if err != nil || !strings.Contains(string(raw), "int main(void)") {
		t.Fatalf("missing decompile output: err=%v raw=%s", err, raw)
	}
}

type testLoopFunc func(context.Context, agent.Config) (*agent.Result, error)

func (f testLoopFunc) Run(ctx context.Context, cfg agent.Config) (*agent.Result, error) {
	return f(ctx, cfg)
}

func TestMCPStaysAvailableUntilLoopDrains(t *testing.T) {
	mcpServer := server.NewMCPServer("audit-mcp-drain", "1", server.WithToolCapabilities(false))
	mcpServer.AddTool(
		mcpsdk.NewTool("ping"),
		func(_ context.Context, _ mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return mcpsdk.NewToolResultText("pong"), nil
		},
	)
	mcpHTTP := httptest.NewServer(server.NewStreamableHTTPServer(mcpServer))
	defer mcpHTTP.Close()

	providerHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		textReply(w, "pong")
	}))
	defer providerHTTP.Close()

	workspace := t.TempDir()
	option := testOption(t, providerHTTP.URL)
	started := make(chan struct{})
	drainCallErr := make(chan error, 1)
	var drainOut strings.Builder
	var p *auditProfile
	var err error
	p, err = newAuditProfile(
		profile.Request{
			Option:       &option,
			ProviderMode: provider.StartupRequired,
			Logger:       telemetry.NopLogger(),
			Session: &agentsession.Config{
				PrimarySessionID: "main",
				Loop: testLoopFunc(func(ctx context.Context, _ agent.Config) (*agent.Result, error) {
					close(started)
					<-ctx.Done()
					_, callErr := p.runtime.CommandRegistry().Execute(context.Background(), "re", &coretool.Execution{
						Args:   []string{"ping"},
						Stdout: &drainOut,
					})
					drainCallErr <- callErr
					return nil, ctx.Err()
				}),
			},
		},
		workspace,
		10,
		nil,
		testManager(t, option.DataDir).Manager,
		nil,
		map[string]mcptools.Config{"re": {URL: mcpHTTP.URL}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	taskCfg, err := p.runtime.TaskConfig()
	if err != nil {
		t.Fatal(err)
	}
	runDone := make(chan error, 1)
	go func() {
		_, err := taskCfg.Loop.Run(context.Background(), taskCfg)
		runDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not start")
	}
	if err := p.Close(t.Context()); err != nil {
		t.Fatalf("close: %v", err)
	}
	<-runDone
	if callErr := <-drainCallErr; callErr != nil || !strings.Contains(drainOut.String(), "pong") {
		t.Fatalf("MCP command closed before loop drained: err=%v out=%q", callErr, drainOut.String())
	}
	if p.runtime.CommandRegistry().Has("re") {
		t.Fatal("MCP command remained registered after profile close")
	}
}

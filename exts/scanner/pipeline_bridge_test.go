package scanner

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/extension"
	coretool "github.com/chainreactors/cyber/core/tool"
	curltools "github.com/chainreactors/cyber/tools/curl"
	gotools "github.com/chainreactors/cyber/tools/gogo"
	neutrontools "github.com/chainreactors/cyber/tools/neutron"
	spraytools "github.com/chainreactors/cyber/tools/spray"
	terminaltool "github.com/chainreactors/cyber/tools/terminal"
	zombietools "github.com/chainreactors/cyber/tools/zombie"
)

func TestMain(m *testing.M) {
	terminaltool.HandleShim(map[string]coretool.LocalRunner{
		"curl":    curltools.RunLocal,
		"gogo":    gotools.RunLocal,
		"neutron": neutrontools.RunLocal,
		"spray":   spraytools.RunLocal,
		"zombie":  zombietools.RunLocal,
	})
	os.Exit(m.Run())
}

func TestRealGogoSprayCurlPipelines(t *testing.T) {
	// Ensure local httptest loopback targets are never routed through ambient host proxy env.
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, "")
	}
	// Spin up 3 real local HTTP targets with distinct titles and /secret responses.
	type target struct {
		srv    *httptest.Server
		port   int
		title  string
		secret string
	}
	var targets []target
	for i, spec := range []struct {
		title, secret, body string
	}{
		{"Alpha Portal", "SECRET_ALPHA_001", strings.Repeat("alpha-portal-dashboard-telemetry ", 8)},
		{"Beta Admin", "SECRET_BETA_002", strings.Repeat("beta-admin-control-plane-configuration-panel ", 20)},
		{"Gamma API", "SECRET_GAMMA_003", strings.Repeat("gamma-gateway-openapi-graphql-endpoint-status ", 35)},
	} {
		spec := spec
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/secret" {
				w.Header().Set("Content-Type", "text/plain")
				fmt.Fprintln(w, spec.secret)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, "<html><head><title>%s</title></head><body><h1>svc-%d</h1><p>%s</p></body></html>", spec.title, i+1, spec.body)
		}))
		t.Cleanup(srv.Close)
		_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		port, _ := strconv.Atoi(portStr)
		targets = append(targets, target{srv: srv, port: port, title: spec.title, secret: spec.secret})
	}
	portList := fmt.Sprintf("%d,%d,%d", targets[0].port, targets[1].port, targets[2].port)

	dir := t.TempDir()
	var bash *terminaltool.BashTool
	installed := installScanner(t, dir, Config{}, extension.Func{LoadFunc: func(scope *extension.Scope) error {
		var err error
		bash, err = extension.Use[*terminaltool.BashTool](scope)
		return err
	}})
	if !installed.commands.Has("gogo") || !installed.commands.Has("spray") || !installed.commands.Has("curl") {
		t.Skip("real gogo/spray/curl engines unavailable in this environment")
	}
	recorder := newFunctionalRecorder(installed.events)

	var shells []terminaltool.ShellInfo
	if runtime.GOOS == "windows" {
		if def := terminaltool.DetectShell(); def.POSIX {
			shells = append(shells, def)
		}
		if p, err := exec.LookPath("pwsh"); err == nil {
			shells = append(shells, terminaltool.ShellInfo{Kind: "pwsh", Binary: p, POSIX: false})
		}
		if p, err := exec.LookPath("cmd"); err == nil {
			shells = append(shells, terminaltool.ShellInfo{Kind: "cmd", Binary: p, POSIX: false})
		}
	} else {
		shells = append(shells, terminaltool.DetectShell())
	}

	runShell := func(t *testing.T, script string) (int, string, time.Duration) {
		t.Helper()
		var out strings.Builder
		start := time.Now()
		execRes, err := bash.RunForeground(t.Context(), script, terminaltool.Options{
			WorkDir:  dir,
			Timeout:  60 * time.Second,
			OnOutput: func(data []byte) { _, _ = out.Write(data) },
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunForeground(%q): %v", script, err)
		}
		info, _ := execRes.Session()
		return info.ExitStatus(), out.String(), elapsed
	}

	// Baseline: direct gogo via unified native shell + bridge
	t.Run("direct_gogo", func(t *testing.T) {
		mark := recorder.mark()
		code, out, elapsed := runShell(t, fmt.Sprintf("gogo -i 127.0.0.1 -p %s -o jl", portList))
		if code != 0 {
			t.Fatalf("direct gogo exit=%d out=%s", code, out)
		}
		for _, tgt := range targets {
			if !strings.Contains(out, strconv.Itoa(tgt.port)) {
				t.Fatalf("direct gogo missing port %d:\n%s", tgt.port, out)
			}
		}
		events := recorder.since(mark)
		t.Logf("direct gogo (3 ports): elapsed=%v artifacts=%d", elapsed.Round(time.Millisecond), len(events))
	})

	for _, sh := range shells {
		sh := sh
		t.Run(sh.Kind, func(t *testing.T) {
			bash.WithShell(sh)

			switch sh.Kind {
			case "bash", "sh":
				extractURLs := `awk -F'"' '/"ip":/{ip="";port="";for(i=1;i<=NF;i++){if($i=="ip")ip=$(i+2);if($i=="port")port=$(i+2)} if(ip!=""&&port!="")print "http://"ip":"port}'`

				// 1. gogo | awk | sort -u | spray -l - -j
				t.Run("gogo_pipe_awk_pipe_spray_stdin", func(t *testing.T) {
					mark := recorder.mark()
					script := fmt.Sprintf(`set -o pipefail; gogo -i 127.0.0.1 -p %s -o jl | %s | sort -u | spray -l - -j`, portList, extractURLs)
					code, out, elapsed := runShell(t, script)
					if code != 0 {
						t.Fatalf("exit=%d out:\n%s", code, out)
					}
					for _, tgt := range targets {
						if !strings.Contains(out, tgt.title) {
							t.Fatalf("spray missing title %q:\n%s", tgt.title, out)
						}
					}
					events := recorder.since(mark)
					gogoEv, sprayEv := 0, 0
					for _, ev := range events {
						if ev.Tool == "gogo" {
							gogoEv++
						}
						if ev.Tool == "spray" {
							sprayEv++
						}
					}
					if gogoEv < 3 || sprayEv < 3 {
						t.Fatalf("expected >=3 gogo and >=3 spray AOP artifacts, got gogo=%d spray=%d", gogoEv, sprayEv)
					}
					t.Logf("[%s] gogo | awk | sort | spray -l - -j: elapsed=%v artifacts(gogo=%d, spray=%d)",
						sh.Kind, elapsed.Round(time.Millisecond), gogoEv, sprayEv)
				})

				// 2. gogo | awk | xargs -P 3 spray -u {} -j (concurrent bridge calls to spray)
				t.Run("gogo_pipe_xargs_parallel_spray", func(t *testing.T) {
					script := fmt.Sprintf(`gogo -i 127.0.0.1 -p %s -o jl | %s | sort -u | xargs -P 3 -I {} spray -u {} -j`, portList, extractURLs)
					code, out, elapsed := runShell(t, script)
					if code != 0 {
						t.Fatalf("exit=%d out:\n%s", code, out)
					}
					for _, tgt := range targets {
						if !strings.Contains(out, tgt.title) {
							t.Fatalf("xargs spray missing title %q:\n%s", tgt.title, out)
						}
					}
					t.Logf("[%s] gogo | awk | xargs -P 3 spray -u {}: elapsed=%v", sh.Kind, elapsed.Round(time.Millisecond))
				})

				// 3. Full 3-tool chain: gogo -> spray -> curl /secret (including curl AOP artifacts)
				t.Run("gogo_pipe_spray_pipe_curl_3stage", func(t *testing.T) {
					mark := recorder.mark()
					extractSprayURL := `awk -F'"' '/"url":/{for(i=1;i<=NF;i++)if($i=="url"){u=$(i+2); sub(/\/$/, "", u); print u; break}}'`
					script := fmt.Sprintf(`set -o pipefail; gogo -i 127.0.0.1 -p %s -o jl | %s | sort -u | spray -l - -j | %s | sort -u | xargs -I {} curl -s {}/secret`,
						portList, extractURLs, extractSprayURL)
					code, out, elapsed := runShell(t, script)
					if code != 0 {
						t.Fatalf("exit=%d out:\n%s", code, out)
					}
					for _, tgt := range targets {
						if !strings.Contains(out, tgt.secret) {
							t.Fatalf("3-stage pipeline missing %q:\n%s", tgt.secret, out)
						}
					}
					curlArts := 0
					for _, ev := range recorder.since(mark) {
						if strings.HasSuffix(ev.Target, "/secret") {
							curlArts++
						}
					}
					if curlArts < 3 {
						t.Fatalf("expected >=3 curl /secret AOP artifacts in shim-local mode, got %d", curlArts)
					}
					t.Logf("[%s] gogo -> spray -> curl (3-tool chain): elapsed=%v curl_artifacts=%d", sh.Kind, elapsed.Round(time.Millisecond), curlArts)
				})

				// 4. Native process substitution <(cmd) directly into gogo/spray/curl in shim subprocess
				if sh.Kind == "bash" && runtime.GOOS != "windows" {
					t.Run("native_procsub_gogo_spray_curl", func(t *testing.T) {
						script := fmt.Sprintf(`set -o pipefail; spray -l <(gogo -i 127.0.0.1 -p %s -o jl | %s | sort -u) -c <(printf 'threads: 1\n') -j`, portList, extractURLs)
						code, out, elapsed := runShell(t, script)
						if code != 0 {
							t.Fatalf("procsub spray <(gogo ...) -c <(yaml) exit=%d out:\n%s", code, out)
						}
						for _, tgt := range targets {
							if !strings.Contains(out, tgt.title) {
								t.Fatalf("procsub spray missing title %q:\n%s", tgt.title, out)
							}
						}
						t.Logf("[bash] spray -l <(gogo ...) -c <(yaml): elapsed=%v", elapsed.Round(time.Millisecond))
					})
				}

			case "pwsh":
				// 1. Native PowerShell JSON object pipeline: gogo | ConvertFrom-Json | spray -l - -j
				t.Run("gogo_pipe_ConvertFromJson_pipe_spray_stdin", func(t *testing.T) {
					mark := recorder.mark()
					script := fmt.Sprintf(`gogo -i 127.0.0.1 -p %s -o jl | Where-Object { $_ -match '^\{' } | ConvertFrom-Json | ForEach-Object { "http://$($_.ip):$($_.port)" } | Sort-Object -Unique | spray -l - -j`, portList)
					code, out, elapsed := runShell(t, script)
					if code != 0 {
						t.Fatalf("exit=%d out:\n%s", code, out)
					}
					for _, tgt := range targets {
						if !strings.Contains(out, tgt.title) {
							t.Fatalf("pwsh spray missing title %q:\n%s", tgt.title, out)
						}
					}
					events := recorder.since(mark)
					t.Logf("[pwsh] gogo | ConvertFrom-Json | spray -l - -j: elapsed=%v artifacts=%d", elapsed.Round(time.Millisecond), len(events))
				})

				// 2. Full 3-tool PowerShell object chain: gogo -> spray -> curl /secret
				t.Run("gogo_pipe_spray_pipe_curl_3stage", func(t *testing.T) {
					script := fmt.Sprintf(`gogo -i 127.0.0.1 -p %s -o jl | Where-Object { $_ -match '^\{' } | ConvertFrom-Json | ForEach-Object { "http://$($_.ip):$($_.port)" } | Sort-Object -Unique | spray -l - -j | Where-Object { $_ -match '^\{' } | ConvertFrom-Json | ForEach-Object { curl -s ($_.url.TrimEnd('/') + '/secret') }`, portList)
					code, out, elapsed := runShell(t, script)
					if code != 0 {
						t.Fatalf("exit=%d out:\n%s", code, out)
					}
					for _, tgt := range targets {
						if !strings.Contains(out, tgt.secret) {
							t.Fatalf("pwsh 3-stage missing %q:\n%s", tgt.secret, out)
						}
					}
					t.Logf("[pwsh] gogo -> spray -> curl (3-tool chain): elapsed=%v", elapsed.Round(time.Millisecond))
				})

			case "cmd":
				// Real cmd pipeline: gogo -> findstr + spray -l - -> curl
				t.Run("gogo_and_spray_stdin_in_cmd", func(t *testing.T) {
					mark := recorder.mark()
					script := fmt.Sprintf(`gogo -i 127.0.0.1 -p %s -o jl | findstr /C:"127.0.0.1" > gogo_cmd.jl && (echo http://127.0.0.1:%d& echo http://127.0.0.1:%d& echo http://127.0.0.1:%d) | spray -l - -j`,
						portList, targets[0].port, targets[1].port, targets[2].port)
					code, out, elapsed := runShell(t, script)
					if code != 0 {
						t.Fatalf("exit=%d out:\n%s", code, out)
					}
					raw, err := os.ReadFile(dir + string(os.PathSeparator) + "gogo_cmd.jl")
					if err != nil || !strings.Contains(string(raw), strconv.Itoa(targets[0].port)) {
						t.Fatalf("gogo_cmd.jl invalid: %q err=%v", raw, err)
					}
					for _, tgt := range targets {
						if !strings.Contains(out, tgt.title) {
							t.Fatalf("cmd spray missing title %q:\n%s", tgt.title, out)
						}
					}
					events := recorder.since(mark)
					t.Logf("[cmd] gogo > file && (...) | spray -l - -j: elapsed=%v artifacts=%d", elapsed.Round(time.Millisecond), len(events))
				})
			}
		})
	}
}

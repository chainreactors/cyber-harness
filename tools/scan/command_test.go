package scan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	operationpb "github.com/chainreactors/cyber/aop/operation"
	toolpb "github.com/chainreactors/cyber/aop/tool"
	coreevents "github.com/chainreactors/cyber/core/events"
	"github.com/chainreactors/cyber/core/operation"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/pkg/output"
	"github.com/chainreactors/cyber/tools/scan/engine"
	"github.com/chainreactors/cyber/tools/scan/pipeline"
	"github.com/chainreactors/cyber/tools/toolargs"
	"github.com/chainreactors/fingers/common"
	"github.com/chainreactors/logs"
	"github.com/chainreactors/neutron/operators"
	neutronhttp "github.com/chainreactors/neutron/protocols/http"
	"github.com/chainreactors/neutron/templates"
	sdkgogo "github.com/chainreactors/sdk/gogo"
	sdkneutron "github.com/chainreactors/sdk/neutron"
	"github.com/chainreactors/sdk/pkg/association"
	sdktypes "github.com/chainreactors/sdk/pkg/types"
	"github.com/chainreactors/sdk/spray"
	sdkzombie "github.com/chainreactors/sdk/zombie"
	spraypkg "github.com/chainreactors/spray/pkg"
	"github.com/chainreactors/utils/parsers"
)

func newTestPipeline(t *testing.T, ctx context.Context, caps []pipeline.Capability[event], coll *collector) *pipeline.Pipeline[event] {
	t.Helper()
	observe := func(observation pipeline.Observation[event]) {
		if coll != nil {
			coll.Observe(observation)
		}
	}
	p, err := pipeline.New(ctx, caps, observe)
	if err != nil {
		t.Fatalf("pipeline.New() error = %v", err)
	}
	return p
}

func testSeeds(events ...event) []event {
	return events
}

func TestScanRunsWithOnlySprayStage(t *testing.T) {
	sprayEng, _ := spray.NewEngine(nil)
	cmd := New(&engine.Set{Spray: sprayEng})
	var stdout bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{"-i", "http://127.0.0.1:1", "--mode", "quick", "--timeout", "1"}, Stdout: &stdout, Stderr: &stdout})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	out := stdout.String()
	if out != output.StripANSI(out) {
		t.Fatalf("command output contains ANSI escapes: %q", out)
	}
	if !strings.Contains(output.StripANSI(out), "[summary] completed") {
		t.Fatalf("output missing summary: %q", out)
	}
}

func TestScanProfilesAssembleCapabilities(t *testing.T) {
	quick, err := profileForMode("quick")
	if err != nil {
		t.Fatalf("quick profile error = %v", err)
	}
	for _, name := range []string{capGogoPortscan, capSprayCheck, capCoreWeb, capSprayCrawl, capZombieWeakpass, capNeutronPOC} {
		if !quick.Enabled(name) {
			t.Fatalf("quick profile missing %s", name)
		}
	}
	wantQuickDepth := 2
	if quick.Enabled("katana_crawl") {
		wantQuickDepth = 1
	}
	if quick.CrawlDepth != wantQuickDepth {
		t.Fatalf("quick crawl depth = %d, want %d", quick.CrawlDepth, wantQuickDepth)
	}
	for _, name := range []string{capSprayPlugins, capSprayBrute} {
		if quick.Enabled(name) {
			t.Fatalf("quick profile should not enable %s", name)
		}
	}

	full, err := profileForMode("full")
	if err != nil {
		t.Fatalf("full profile error = %v", err)
	}
	for _, name := range []string{capGogoPortscan, capSprayCheck, capCoreWeb, capSprayPlugins, capSprayCrawl, capSprayBrute, capZombieWeakpass, capNeutronPOC} {
		if !full.Enabled(name) {
			t.Fatalf("full profile missing %s", name)
		}
	}
	if full.CrawlDepth != 2 {
		t.Fatalf("full crawl depth = %d, want 2", full.CrawlDepth)
	}
}

func TestBroadPOCDerivesUnfingerprintedTarget(t *testing.T) {
	result := &parsers.SprayResult{
		IsValid:   true,
		UrlString: "http://127.0.0.1:8080",
		Status:    http.StatusOK,
	}
	var events []event
	deriveWebProbeResult(true, capSprayCheck, targetEvent(capSprayCheck, newWebProbeTarget("", result)), func(event event) {
		events = append(events, event)
	})

	if !hasTargetKind(events, targetPOC) {
		t.Fatalf("derived events missing broad poc target: %#v", events)
	}
}

func TestDefaultDiscoveryPorts(t *testing.T) {
	if got := defaultDiscoveryPorts(scanModeQuick); got != scanQuickDefaultPorts {
		t.Fatalf("quick ports = %q", got)
	}
	if got := defaultDiscoveryPorts(scanModeFull); got != scanFullDefaultPorts {
		t.Fatalf("full ports = %q", got)
	}
}

func TestScanUsageContainsOnlyCanonicalFlags(t *testing.T) {
	usage := Usage()
	if !strings.Contains(usage, "Usage:") || !strings.Contains(usage, "scan [OPTIONS]") {
		t.Fatalf("usage was not rendered by the scan go-flags parser:\n%s", usage)
	}
	for _, flag := range []string{"input", "verify", "broad-poc", "max-neutron-per-finger"} {
		if !strings.Contains(usage, "--"+flag) && !strings.Contains(usage, "/"+flag) {
			t.Fatalf("usage missing generated flag %q:\n%s", flag, usage)
		}
	}
	if strings.Contains(usage, "--verify-timeout") {
		t.Fatal("usage should not advertise removed --verify-timeout")
	}
	if strings.Contains(usage, "--port        ") || strings.Contains(usage, "--port top100") {
		t.Fatal("usage should not advertise removed --port alias")
	}
	if strings.Contains(usage, "--ai") {
		t.Fatal("usage should not advertise removed --ai alias")
	}
}

func TestScanRejectsRemovedAIFlag(t *testing.T) {
	cmd := New(&engine.Set{})
	var stdout bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{
		"-i", "http://127.0.0.1",
		"--ai",
		"--no-color",
	}, Stdout: &stdout, Stderr: &stdout})
	if err == nil {
		t.Fatal("Execute() with removed --ai flag should fail")
	}
	if !strings.Contains(err.Error(), "unknown flag") || !strings.Contains(err.Error(), "ai") {
		t.Fatalf("error = %v, want unknown ai flag", err)
	}
}

func TestScanWarnsWhenDiscoveryFlagsCannotAffectGogoCapability(t *testing.T) {
	var logBuf bytes.Buffer
	cmd := New(&engine.Set{}, WithLogger(telemetry.NewLogger(telemetry.LogConfig{Output: &logBuf})))
	profile := profile{Capabilities: capabilitySet(capGogoPortscan)}
	caps := cmd.buildCapabilities(flags{Ports: "top100"}, profile)
	if len(caps) != 0 {
		t.Fatalf("capabilities = %d, want 0 without gogo engine", len(caps))
	}
	if !strings.Contains(logBuf.String(), "option=port status=ignored reason=engine_unavailable") {
		t.Fatalf("warning log missing discovery ignore message: %q", logBuf.String())
	}
}

func TestScanWarnsWhenCredentialFlagsCannotAffectWeakpassCapability(t *testing.T) {
	var logBuf bytes.Buffer
	cmd := New(&engine.Set{}, WithLogger(telemetry.NewLogger(telemetry.LogConfig{Output: &logBuf})))
	profile := profile{Capabilities: capabilitySet(capZombieWeakpass)}
	caps := cmd.buildCapabilities(flags{Users: []string{"root"}}, profile)
	if len(caps) != 0 {
		t.Fatalf("capabilities = %d, want 0 without zombie engine", len(caps))
	}
	if !strings.Contains(logBuf.String(), "option=user,pwd status=ignored reason=engine_unavailable") {
		t.Fatalf("warning log missing credential ignore message: %q", logBuf.String())
	}
}

func TestScanWarnsWhenWebFlagsCannotAffectSprayCapability(t *testing.T) {
	var logBuf bytes.Buffer
	cmd := New(&engine.Set{}, WithLogger(telemetry.NewLogger(telemetry.LogConfig{Output: &logBuf})))
	profile := profile{Capabilities: capabilitySet(capSprayPlugins)}
	caps := cmd.buildCapabilities(flags{Dictionaries: []string{"paths.txt"}}, profile)
	if len(caps) != 0 {
		t.Fatalf("capabilities = %d, want 0 without spray engine", len(caps))
	}
	if !strings.Contains(logBuf.String(), "option=dict,rule,word,default-dict,advance status=ignored reason=engine_unavailable") {
		t.Fatalf("warning log missing web ignore message: %q", logBuf.String())
	}
}

func TestWebTargetScopeUsesAssetHost(t *testing.T) {
	got := webTargetScope(newWebTarget("http://127.0.0.1:4200/", "app.local"))
	want := []string{"127.0.0.1:4200", "app.local", "app.local:4200"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scope = %#v, want %#v", got, want)
	}
}

func TestSprayResultScopeRejectsExternalURLs(t *testing.T) {
	base := "http://127.0.0.1:4200/"
	if got := sanitizeSprayResultScope(base, &parsers.SprayResult{UrlString: "https://github.com/trending"}); got != nil {
		t.Fatalf("external result kept: %#v", got)
	}
	got := sanitizeSprayResultScope(base, &parsers.SprayResult{
		UrlString:   "http://127.0.0.1:4200/assets/app.js",
		RedirectURL: "https://github.com/login",
		IsValid:     true,
		Status:      200,
		BodyLength:  12,
		ContentType: "text/javascript",
		ReqDepth:    1,
	})
	if got == nil {
		t.Fatal("same asset result was dropped")
		return
	}
	if got.RedirectURL != "" {
		t.Fatalf("external redirect was not cleared: %#v", got.RedirectURL)
	}
}

func TestScanBuildCapabilitiesUsesCapacityDrivenWorkers(t *testing.T) {
	gogoEng, _ := sdkgogo.NewEngine(nil)
	sprayEng, _ := spray.NewEngine(nil)
	cmd := New(&engine.Set{
		Gogo:  gogoEng,
		Spray: sprayEng,
	})
	profile := profile{Capabilities: capabilitySet(
		capGogoPortscan,
		capSprayCheck,
		capSprayPlugins,
		capSprayCrawl,
		capSprayBrute,
	)}

	// --thread 1000 distributes: gogo=800, spray=100
	// per-invocation auto-derived: gogo=500, spray=20
	f := flags{Thread: 1000}
	caps := cmd.buildCapabilities(f, profile)
	workers := make(map[string]int, len(caps))
	for _, cap := range caps {
		workers[cap.Name] = cap.Worker
	}

	// gogo: 800/500 = 1, spray: 100/20 = 5
	want := map[string]int{
		capGogoPortscan: 1,
		capSprayCheck:   5,
		capSprayPlugins: 5,
		capSprayCrawl:   5,
		capSprayBrute:   5,
	}
	for name, wantWorkers := range want {
		if got := workers[name]; got != wantWorkers {
			t.Fatalf("%s workers = %d, want %d", name, got, wantWorkers)
		}
	}
}

func TestScanBuildCapabilitiesAdaptsToHighThread(t *testing.T) {
	gogoEng, _ := sdkgogo.NewEngine(nil)
	sprayEng, _ := spray.NewEngine(nil)
	cmd := New(&engine.Set{
		Gogo:  gogoEng,
		Spray: sprayEng,
	})
	profile := profile{Capabilities: capabilitySet(capGogoPortscan, capSprayCheck)}

	// --thread 2000 distributes: gogo=1600, spray=200
	// per-invocation auto-derived: gogo=500, spray=20
	f := flags{Thread: 2000}
	caps := cmd.buildCapabilities(f, profile)
	workers := make(map[string]int, len(caps))
	for _, cap := range caps {
		workers[cap.Name] = cap.Worker
	}

	// gogo: 1600/500 = 3, spray: 200/20 = 10
	if got := workers[capGogoPortscan]; got != 3 {
		t.Fatalf("gogo workers = %d, want 3", got)
	}
	if got := workers[capSprayCheck]; got != 10 {
		t.Fatalf("spray_check workers = %d, want 10", got)
	}
}

func TestScanBuildCapabilitiesLowThreadCapsPerInvocation(t *testing.T) {
	gogoEng, _ := sdkgogo.NewEngine(nil)
	sprayEng, _ := spray.NewEngine(nil)
	cmd := New(&engine.Set{
		Gogo:  gogoEng,
		Spray: sprayEng,
	})
	profile := profile{Capabilities: capabilitySet(capGogoPortscan, capSprayCheck)}

	// --thread 100 distributes: gogo=80, spray=10
	// per-invocation capped: gogo=min(500,80)=80, spray=min(20,10)=10
	f := flags{Thread: 100}
	caps := cmd.buildCapabilities(f, profile)
	workers := make(map[string]int, len(caps))
	for _, cap := range caps {
		workers[cap.Name] = cap.Worker
	}

	// gogo: 80/80 = 1, spray: 10/10 = 1
	if got := workers[capGogoPortscan]; got != 1 {
		t.Fatalf("gogo workers = %d, want 1", got)
	}
	if got := workers[capSprayCheck]; got != 1 {
		t.Fatalf("spray_check workers = %d, want 1", got)
	}
}

func TestScanSeedTargetsFromInputs(t *testing.T) {
	tests := []struct {
		name  string
		input string
		kinds []targetKind
	}{
		{
			name:  "url",
			input: "http://example.com",
			kinds: []targetKind{targetWeb},
		},
		{
			name:  "hostport web",
			input: "127.0.0.1:8080",
			kinds: []targetKind{targetScan, targetWeb},
		},
		{
			name:  "cidr",
			input: "192.168.1.0/24",
			kinds: []targetKind{targetScan},
		},
		{
			name:  "service url",
			input: "ssh://root@127.0.0.1:22",
			kinds: []targetKind{targetWeakpass},
		},
		{
			name:  "invalid path without scheme",
			input: "example.com/path",
			kinds: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []targetKind
			for _, target := range seedTargetsFromInput(tt.input) {
				got = append(got, target.Kind())
			}
			if !reflect.DeepEqual(got, tt.kinds) {
				t.Fatalf("kinds = %#v, want %#v", got, tt.kinds)
			}
		})
	}
}

func TestScanReadInputsFromListFile(t *testing.T) {
	listFile := filepath.Join(t.TempDir(), "targets.txt")
	if err := os.WriteFile(listFile, []byte(`
# cidr, ip, and url list
127.0.0.1/32
  192.0.2.10
http://127.0.0.1:8080
https://example.com

`), 0644); err != nil {
		t.Fatal(err)
	}

	got, err := readInputs(t.Context(), []string{"  http://localhost:18080  ", ""}, listFile, nil)
	if err != nil {
		t.Fatalf("readInputs() error = %v", err)
	}
	want := []string{
		"http://localhost:18080",
		"127.0.0.1/32",
		"192.0.2.10",
		"http://127.0.0.1:8080",
		"https://example.com",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputs = %#v, want %#v", got, want)
	}

	// Verify stdin stream list ("-" and "/dev/stdin") works via toolargs.ReadTargetLines.
	for _, streamPath := range []string{"-", "/dev/stdin"} {
		gotStdin, err := readInputs(t.Context(), nil, streamPath, strings.NewReader("# comment\nhttps://stdin.example\n"))
		if err != nil {
			t.Fatalf("readInputs(%q): %v", streamPath, err)
		}
		if !reflect.DeepEqual(gotStdin, []string{"https://stdin.example"}) {
			t.Fatalf("readInputs(%q) = %#v", streamPath, gotStdin)
		}
	}
}

func TestScanBuildSeedTargetsFromBatchInputs(t *testing.T) {
	tests := []struct {
		name   string
		inputs []string
		want   map[targetKind]int
	}{
		{
			name:   "cidr",
			inputs: []string{"127.0.0.1/32"},
			want: map[targetKind]int{
				targetScan: 1,
			},
		},
		{
			name:   "iplist",
			inputs: []string{"127.0.0.1", "192.0.2.10"},
			want: map[targetKind]int{
				targetScan: 2,
			},
		},
		{
			name:   "urllist",
			inputs: []string{"http://127.0.0.1:8080", "https://example.com"},
			want: map[targetKind]int{
				targetWeb: 2,
			},
		},
		{
			name:   "mixed",
			inputs: []string{"127.0.0.1/32", "127.0.0.1", "127.0.0.1:8080", "http://example.com", "ssh://root@127.0.0.1:22", "example.com/path"},
			want: map[targetKind]int{
				targetScan:     3,
				targetWeb:      2,
				targetWeakpass: 1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := countEventTargetKinds(buildSeedEvents(tt.inputs, nil))
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("seed target counts = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestHTTPBasicAuthCapabilityEmitsWeakpassOnlyForBasicChallenge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/basic":
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/bearer":
			w.Header().Set("WWW-Authenticate", `Bearer realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	cmd := New(&engine.Set{})
	run := func(rawURL string, status int) []event {
		var events []event
		cmd.checkBasicAuth(context.Background(), flags{Timeout: 1}, targetEvent(capSprayCheck, newWebProbeTarget("", &parsers.SprayResult{
			IsValid:   true,
			UrlString: rawURL,
			Status:    status,
		})),

			func(event event) {
				events = append(events, event)
			})
		return events
	}

	events := run(server.URL+"/basic", http.StatusUnauthorized)
	if len(events) != 1 || !hasTargetKind(events, targetWeakpass) {
		t.Fatalf("basic auth events = %#v, want one weakpass target", events)
	}
	target, ok := events[0].Target.(weakpassTarget)
	if !ok {
		t.Fatalf("target = %T, want weakpassTarget", events[0].Target)
	}
	if target.Target.Service != "http" || target.Target.Param["path"] != "basic" {
		t.Fatalf("weakpass target = %#v, want http basic path", target.Target)
	}

	if events := run(server.URL+"/bearer", http.StatusUnauthorized); len(events) != 0 {
		t.Fatalf("bearer auth events = %#v, want none", events)
	}
	if events := run(server.URL+"/basic", http.StatusOK); len(events) != 0 {
		t.Fatalf("non-401 probe events = %#v, want none", events)
	}
}

func TestHasBasicAuthChallenge(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   bool
	}{
		{name: "basic", values: []string{`Basic realm="test"`}, want: true},
		{name: "multiple challenges", values: []string{`Digest realm="test", Basic realm="fallback"`}, want: true},
		{name: "bearer", values: []string{`Bearer realm="test"`}, want: false},
		{name: "empty", values: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasBasicAuthChallenge(tt.values); got != tt.want {
				t.Fatalf("hasBasicAuthChallenge(%#v) = %v, want %v", tt.values, got, tt.want)
			}
		})
	}
}

func TestZombieTargetFromGogoSkipsHTTPService(t *testing.T) {
	result := parsers.NewGOGOResult("127.0.0.1", "22")
	result.Protocol = "http"
	if target, ok := zombieTargetFromGogo(result); ok {
		t.Fatalf("zombieTargetFromGogo(http on ssh port) = %#v, want none", target)
	}

	var events []event
	deriveServiceResult(false, capGogoPortscan, targetEvent(capGogoPortscan, serviceTarget{Result: result}), func(event event) {
		events = append(events, event)
	})
	if hasTargetKind(events, targetWeakpass) {
		t.Fatalf("derived HTTP service events include weakpass target: %#v", events)
	}
	if !hasTargetKind(events, targetWeb) {
		t.Fatalf("derived HTTP service events missing web target: %#v", events)
	}
}

func TestScanTargetKeys(t *testing.T) {
	tests := []struct {
		name   string
		target target
		want   string
	}{
		{
			name:   "web normalizes url and host header",
			target: newWebTarget("HTTP://Example.COM:80/a", "VHost.EXAMPLE"),
			want:   "http://example.com:80/a|host=vhost.example",
		},
		{
			name:   "poc normalizes fingers",
			target: newPOCTarget("HTTP://Example.COM", []string{"Nginx", "nginx", "PHP"}),
			want:   "http://example.com|nginx,php",
		},
		{
			name:   "weakpass includes auth",
			target: newWeakpassTarget(mustZombieTarget(t, "ssh://root:pass@127.0.0.1:22")),
			want:   "ssh://127.0.0.1:22|root|pass",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.target.Key(); got != tt.want {
				t.Fatalf("key = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestScanTargetConstructorsNormalizeFields(t *testing.T) {
	web := newWebTarget(" http://example.com ", " Host.EXAMPLE ")
	if web.URL != "http://example.com" || web.HostHeader != "host.example" {
		t.Fatalf("web target = %#v", web)
	}
	poc := newPOCTarget(" http://example.com ", []string{"Nginx", "nginx", "PHP"})
	if poc.Target != "http://example.com" || !reflect.DeepEqual(poc.Fingers, []string{"nginx", "php"}) {
		t.Fatalf("poc target = %#v", poc)
	}
}

func TestWebProbeEventKeyIncludesSource(t *testing.T) {
	result := &parsers.SprayResult{IsValid: true, UrlString: "http://example.com", Status: 200}
	check := targetEvent(capSprayCheck, newWebProbeTarget("", result))
	plugin := targetEvent(capSprayPlugins, newWebProbeTarget("", result))
	if check.Key() == plugin.Key() {
		t.Fatalf("web probes from distinct sources have the same key: %q", check.Key())
	}
}

func TestPOCCapabilitySkipsUnfingerprintedTargetsByDefault(t *testing.T) {
	cmd := New(&engine.Set{})
	var events []event
	cmd.checkPOCs(context.Background(), flags{}, newPOCTarget("http://127.0.0.1", nil), func(event event) {
		events = append(events, event)
	})

	if len(events) != 0 {
		t.Fatalf("events = %#v, want none", events)
	}
}

func TestPOCCapabilitySkipsFingerWithoutMappedTemplates(t *testing.T) {
	neutronEngine := newScanTestNeutronEngine(t, scanTestTemplate("nginx-poc", "nginx"))
	index := association.NewIndex()
	index.Build(nil, neutronEngine.Get())
	cmd := New(&engine.Set{Neutron: neutronEngine, Index: index})

	var events []event
	cmd.checkPOCs(context.Background(), flags{}, newPOCTarget("http://127.0.0.1", []string{"unknown"}), func(event event) {
		events = append(events, event)
	})

	if len(events) != 0 {
		t.Fatalf("events = %#v, want none", events)
	}
}

func TestSelectNeutronTemplatesRequiresFingerUnlessBroad(t *testing.T) {
	selected, filtered := engine.SelectNeutronTemplates(nil, nil, engine.NeutronOptions{})
	if len(selected) != 0 || !filtered {
		t.Fatalf("default selection = %#v filtered=%v, want empty filtered selection", selected, filtered)
	}

	selected, filtered = engine.SelectNeutronTemplates(nil, nil, engine.NeutronOptions{Broad: true})
	if len(selected) != 0 || filtered {
		t.Fatalf("broad selection = %#v filtered=%v, want unfiltered selection", selected, filtered)
	}
}

func TestScanDerivesTargetsFromResults(t *testing.T) {
	result := parsers.NewGOGOResult("127.0.0.1", "80")
	result.Protocol = "http"
	result.Frameworks = common.Frameworks{
		"nginx": common.NewFramework("nginx", common.FrameFromFingers),
	}

	var events []event
	deriveServiceResult(false, capGogoPortscan, targetEvent(capGogoPortscan, serviceTarget{Result: result}), func(event event) {
		events = append(events, event)
	})

	if !hasTargetKind(events, targetWeb) {
		t.Fatalf("derived events missing web target: %#v", events)
	}
	if !hasTargetKind(events, targetPOC) {
		t.Fatalf("derived events missing poc target: %#v", events)
	}
}

func TestScanPipelineDoesNotDispatchLootOrError(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	var runs int
	capabilities := []pipeline.Capability[event]{
		{
			Name:   "web",
			Routes: routes(acceptsTarget(targetWeb), ""),
			Worker: 1,
			Run: func(_ context.Context, _ event, _ func(event)) {
				runs++
			},
		},
	}
	p := newTestPipeline(t, context.Background(), capabilities, coll)
	p.Run(testSeeds(
		lootEvent("test", fingerprintLoot("http://127.0.0.1", []string{"nginx"}, false)),
		event{Kind: eventError, Source: "test", Error: "boom"},
	))

	if runs != 0 {
		t.Fatalf("capability runs = %d, want 0", runs)
	}
	if len(coll.seenFinger) != 1 {
		t.Fatalf("fingerprints = %d, want 1", len(coll.seenFinger))
	}
	if len(coll.errors) != 1 {
		t.Fatalf("errors = %d, want 1", len(coll.errors))
	}
}

func TestLootPriorityDefaults(t *testing.T) {
	fp := fingerprintLoot("http://127.0.0.1", []string{"nginx"}, false)
	if got := fp.Priority; got != priorityLow {
		t.Fatalf("fingerprint priority = %s, want %s", got, priorityLow)
	}
	fpFocus := fingerprintLoot("http://127.0.0.1", []string{"struts2"}, true)
	if got := fpFocus.Priority; got != priorityHigh {
		t.Fatalf("focus fingerprint priority = %s, want %s", got, priorityHigh)
	}
	wp := weakpassLoot(&parsers.ZombieResult{IP: "127.0.0.1", Port: "22", Service: "ssh"})
	if got := wp.Priority; got != priorityHigh {
		t.Fatalf("weakpass priority = %s, want %s", got, priorityHigh)
	}
	vl := vulnLoot(&sdktypes.TemplateResult{Target: "http://127.0.0.1", TemplateID: "test", Severity: "high", TemplateName: "test high"})
	if got := vl.Priority; got != priorityHigh {
		t.Fatalf("vuln priority = %s, want %s", got, priorityHigh)
	}
}

func TestFocusFingerprintIsDerivedAsHighPriority(t *testing.T) {
	frame := common.NewFramework("struts2", common.FrameFromFingers)
	frame.IsFocus = true
	result := parsers.NewGOGOResult("127.0.0.1", "8080")
	result.Protocol = "http"
	result.Frameworks = common.Frameworks{"struts2": frame}

	var events []event
	deriveServiceResult(false, capGogoPortscan, targetEvent(capGogoPortscan, serviceTarget{Result: result}), func(event event) {
		events = append(events, event)
	})

	var got *parsers.Loot
	for _, event := range events {
		if event.Kind == eventLoot && event.Loot != nil && event.Loot.Kind == parsers.LootFingerprint {
			got = event.Loot
			break
		}
	}
	if got == nil {
		t.Fatal("no fingerprint loot found")
		return
	}
	focus, _ := got.Data["focus"].(bool)
	if !focus || got.Priority != priorityHigh {
		t.Fatalf("focus fingerprint loot = %#v, want high priority focus", got)
	}
}

func TestScanPipelineFanoutAndDedup(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	var mu sync.Mutex
	seen := make([]string, 0)

	capabilities := []pipeline.Capability[event]{
		{
			Name:   "service-to-web",
			Routes: routes(acceptsTarget(targetService), ""),
			Worker: 1,
			Run: func(_ context.Context, e event, emit func(event)) {
				mu.Lock()
				seen = append(seen, "service-to-web")
				mu.Unlock()
				service, ok := e.Target.(serviceTarget)
				if !ok || service.Result == nil {
					return
				}
				emit(targetEvent("test", newWebTarget(service.Result.GetBaseURL(), "")))
			},
		},
		{
			Name:   "web-to-finger",
			Routes: routes(acceptsTarget(targetWeb), "service-to-web"),
			Worker: 1,
			Run: func(_ context.Context, e event, emit func(event)) {
				mu.Lock()
				seen = append(seen, "web-to-finger")
				mu.Unlock()
				web, ok := e.Target.(webTarget)
				if !ok {
					return
				}
				emit(lootEvent("test", fingerprintLoot(web.URL, []string{"nginx"}, false)))
			},
		},
	}

	p := newTestPipeline(t, context.Background(), capabilities, coll)
	result := parsers.NewGOGOResult("127.0.0.1", "80")
	result.Protocol = "http"
	service := targetEvent("test", serviceTarget{Result: result})
	p.Run(testSeeds(service, service))

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(seen, []string{"service-to-web", "web-to-finger"}) {
		t.Fatalf("seen capability runs = %#v", seen)
	}
	if len(coll.seenWeb) != 1 {
		t.Fatalf("web endpoints = %d, want 1", len(coll.seenWeb))
	}
	if len(coll.seenFinger) != 1 {
		t.Fatalf("fingerprints = %d, want 1", len(coll.seenFinger))
	}
	if coll.services != 1 {
		t.Fatalf("gogo results = %d, want 1", coll.services)
	}
	if len(coll.trace) != 0 {
		t.Fatalf("trace entries = %d, want 0 without debug", len(coll.trace))
	}
}

func mustZombieTarget(t *testing.T, raw string) sdkzombie.Target {
	t.Helper()
	parsed, ok := parseInputURL(raw)
	if !ok {
		t.Fatalf("parseInputURL(%q) failed", raw)
	}
	target, ok := zombieTargetFromParsedURL(parsed)
	if !ok {
		t.Fatalf("zombieTargetFromParsedURL(%q) failed", raw)
	}
	return target
}

func newScanTestNeutronEngine(t *testing.T, items ...*templates.Template) *sdkneutron.Engine {
	t.Helper()
	engine, err := sdkneutron.NewEngineWithTemplates((sdkneutron.Templates{}).Merge(items))
	if err != nil {
		t.Fatalf("NewEngineWithTemplates() error = %v", err)
	}
	return engine
}

func scanTestTemplate(id string, fingers ...string) *templates.Template {
	return &templates.Template{
		Id:      id,
		Fingers: fingers,
		Info: templates.Info{
			Name:     id,
			Severity: "high",
		},
		RequestsHTTP: []*neutronhttp.Request{
			{
				Method: "GET",
				Path:   []string{"{{BaseURL}}"},
				Operators: operators.Operators{
					Matchers: []*operators.Matcher{
						{Type: "word", Words: []string{"definitely-not-present"}},
					},
				},
			},
		},
	}
}

func countEventTargetKinds(events []event) map[targetKind]int {
	counts := make(map[targetKind]int)
	for _, e := range events {
		if e.Kind == eventTarget && e.Target != nil {
			counts[e.Target.Kind()]++
		}
	}
	return counts
}

func hasTargetKind(events []event, kind targetKind) bool {
	for _, event := range events {
		if event.Kind == eventTarget && event.Target != nil && event.Target.Kind() == kind {
			return true
		}
	}
	return false
}

func TestScanPipelineDebugTrace(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, true)
	capabilities := []pipeline.Capability[event]{
		{
			Name:   "noop",
			Routes: routes(acceptsTarget(targetWeb), ""),
			Worker: 1,
			Run:    func(context.Context, event, func(event)) {},
		},
	}
	p := newTestPipeline(t, context.Background(), capabilities, coll)
	p.Run(testSeeds(targetEvent("test", newWebTarget("http://127.0.0.1", ""))))

	if len(coll.trace) == 0 {
		t.Fatal("expected debug trace entries")
	}
	if !strings.Contains(strings.Join(coll.trace, "\n"), "dispatch") {
		t.Fatalf("trace missing dispatch entry: %#v", coll.trace)
	}
}

func TestScanPipelineCancelReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once

	coll := newCollector([]string{"seed"}, nil, false, false)
	capabilities := []pipeline.Capability[event]{
		{
			Name:   "wait",
			Routes: routes(acceptsTarget(targetWeb), ""),
			Worker: 1,
			Run: func(ctx context.Context, _ event, _ func(event)) {
				once.Do(func() { close(started) })
				<-ctx.Done()
			},
		},
	}
	p := newTestPipeline(t, ctx, capabilities, coll)

	go func() {
		p.Run(testSeeds(targetEvent("test", newWebTarget("http://127.0.0.1", ""))))
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("capability did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pipeline did not return after context cancellation")
	}
}

func TestScanSummaryJSONLines(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	coll.json = true
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent("test", serviceTarget{Result: parsers.NewGOGOResult("127.0.0.1", "80")})})
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent("spray_check", newWebProbeTarget("", &parsers.SprayResult{
		IsValid:   true,
		UrlString: "http://127.0.0.1:80",
		Status:    401,
		Distance:  1,
	}))})

	out := formatJSONLines(coll)
	if hasANSI(out) {
		t.Fatalf("json output contains ANSI: %q", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("json lines = %d, want 2: %q", len(lines), out)
	}
	var gogoResult parsers.GOGOResult
	if err := json.Unmarshal([]byte(lines[0]), &gogoResult); err != nil {
		t.Fatalf("unmarshal gogo json: %v", err)
	}
	if gogoResult.Ip != "127.0.0.1" || gogoResult.Port != "80" {
		t.Fatalf("gogo json = %#v", gogoResult)
	}
	var sprayResult parsers.SprayResult
	if err := json.Unmarshal([]byte(lines[1]), &sprayResult); err != nil {
		t.Fatalf("unmarshal spray json: %v", err)
	}
	if sprayResult.UrlString != "http://127.0.0.1:80" || sprayResult.Status != 401 {
		t.Fatalf("spray json = %#v", sprayResult)
	}
}

func TestScanSkipsFailedSprayProbeResults(t *testing.T) {
	cases := []struct {
		name   string
		result *parsers.SprayResult
	}{
		{
			name: "request error",
			result: &parsers.SprayResult{
				UrlString: "https://127.0.0.1:1080",
				Source:    parsers.UpgradeSource,
				Reason:    "request failed",
				ErrString: `Get "https://127.0.0.1:1080": EOF`,
			},
		},
		{
			name: "compare failed",
			result: &parsers.SprayResult{
				UrlString:  "http://127.0.0.1:32768/test.war",
				Source:     parsers.BakSource,
				Status:     401,
				BodyLength: 64,
				Title:      "json data",
				Reason:     "compare failed",
			},
		},
		{
			name: "index baseline",
			result: &parsers.SprayResult{
				IsValid:    true,
				UrlString:  "http://127.0.0.1:32768/",
				Source:     parsers.InitIndexSource,
				Status:     200,
				BodyLength: 128,
			},
		},
		{
			name: "random baseline",
			result: &parsers.SprayResult{
				IsValid:    true,
				UrlString:  "http://127.0.0.1:32768/__random__",
				Source:     parsers.InitRandomSource,
				Status:     404,
				BodyLength: 64,
			},
		},
		{
			name: "fuzzy baseline",
			result: &parsers.SprayResult{
				IsValid:    true,
				IsFuzzy:    true,
				UrlString:  "http://127.0.0.1:32768/orders.log.old",
				Source:     parsers.AppendSource,
				Status:     401,
				BodyLength: 64,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			coll := newCollector([]string{"seed"}, &buf, false, false)
			coll.Observe(pipeline.Observation[event]{
				Action: pipeline.ActionAccept,
				Event:  targetEvent("spray_check", newWebProbeTarget("", tc.result)),
			})

			if got := buf.String(); got != "" {
				t.Fatalf("stream output = %q, want empty", got)
			}
			if coll.probes != 0 {
				t.Fatalf("spray results = %d, want 0", coll.probes)
			}
			var derived []event
			deriveWebProbeResult(false, "spray_check", targetEvent("spray_check", newWebProbeTarget("", tc.result)), func(event event) {
				derived = append(derived, event)
			})

			if len(derived) != 0 {
				t.Fatalf("derived events = %#v, want none", derived)
			}
		})
	}
}

func TestScanSkipsInternalPluginCheckBaseline(t *testing.T) {
	result := &parsers.SprayResult{
		IsValid:    true,
		UrlString:  "http://127.0.0.1:8081",
		Source:     parsers.CheckSource,
		Status:     500,
		BodyLength: 114,
		Title:      "json data",
	}
	observationEvent := targetEvent(capSprayPlugins, newWebProbeTarget("", result))
	if line := formatEventLine(observationEvent, false); line != "" {
		t.Fatalf("plugin check baseline line = %q, want empty", line)
	}

	var buf bytes.Buffer
	coll := newCollector([]string{"seed"}, &buf, false, false)
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: observationEvent})
	if got := buf.String(); got != "" {
		t.Fatalf("stream output = %q, want empty", got)
	}
	if coll.probes != 0 {
		t.Fatalf("spray results = %d, want 0", coll.probes)
	}

	checkEvent := targetEvent(capSprayCheck, newWebProbeTarget("", result))
	if line := formatEventLine(checkEvent, false); !strings.Contains(line, "[web] http://127.0.0.1:8081 500 114") {
		t.Fatalf("primary spray_check line = %q, want user-facing web prefix", line)
	}
}

func TestScanStreamsAcceptedResults(t *testing.T) {
	var buf bytes.Buffer
	coll := newCollector([]string{"seed"}, &buf, true, false)
	result := parsers.NewGOGOResult("127.0.0.1", "80")
	result.Protocol = "http"
	result.Status = "200"

	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capGogoPortscan, serviceTarget{Result: result})})

	raw := buf.String()
	if !hasANSI(raw) {
		t.Fatalf("colored stream output missing ANSI: %q", raw)
	}
	out := output.StripANSI(raw)
	if !strings.Contains(out, "[web] http://127.0.0.1:80 200 http") {
		t.Fatalf("stream output = %q", out)
	}
	if strings.Contains(out, "##") {
		t.Fatalf("stream output should be single-line event output: %q", out)
	}
}

func TestScanColorizesWebProbePrefixOnly(t *testing.T) {
	var buf bytes.Buffer
	coll := newCollector([]string{"seed"}, &buf, true, false)
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capSprayPlugins, newWebProbeTarget("", &parsers.SprayResult{
		IsValid:    true,
		UrlString:  "http://127.0.0.1:32768/test.war",
		Source:     parsers.BakSource,
		Status:     401,
		BodyLength: 64,
		Spended:    26,
		Title:      "json data",
	}))})

	raw := buf.String()
	for _, want := range []string{
		logs.Green("[web]"),
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("colored output missing %q in %q", want, raw)
		}
	}
	if strings.Contains(raw, logs.Yellow("401")) || strings.Contains(raw, logs.Green(`"json data"`)) {
		t.Fatalf("scan output should not parse and color parser fields: %q", raw)
	}
	out := output.StripANSI(raw)
	if !strings.Contains(out, `[web] http://127.0.0.1:32768/test.war 401 64 26ms "json data"`) {
		t.Fatalf("plain colored output shape changed: %q", out)
	}
}

func TestScanUnifiesFrameworkOutput(t *testing.T) {
	frameworks := common.Frameworks{
		"nginx":   common.NewFramework("nginx", common.FrameFromFingers),
		"struts2": common.NewFramework("struts2", common.FrameFromFingers),
	}
	gogoResult := parsers.NewGOGOResult("127.0.0.1", "8080")
	gogoResult.Protocol = "http"
	gogoResult.Status = "200"
	gogoResult.Frameworks = frameworks

	sprayResult := &parsers.SprayResult{
		IsValid:    true,
		UrlString:  "http://127.0.0.1:8080",
		Source:     parsers.CheckSource,
		Status:     200,
		BodyLength: 12,
		Frameworks: frameworks,
	}

	lines := []string{
		formatEventLine(targetEvent(capGogoPortscan, serviceTarget{Result: gogoResult}), false),
		formatEventLine(targetEvent(capSprayCheck, newWebProbeTarget("", sprayResult)), false),
	}
	for _, line := range lines {
		if !strings.Contains(line, "[nginx,struts2]") {
			t.Fatalf("framework output is not unified: %q", line)
		}
		for _, polluted := range []string{"fp=", "frameworks=", "||", "[nginx] [struts2]"} {
			if strings.Contains(line, polluted) {
				t.Fatalf("framework output contains old style %q: %q", polluted, line)
			}
		}
	}
}

func TestScanLootPriorityUsesFocusOutputOnly(t *testing.T) {
	plain := formatEventLine(lootEvent(capSprayCheck, fingerprintLoot("http://127.0.0.1", []string{"nginx"}, false)), false)
	if plain != "" {
		t.Fatalf("plain non-focus fingerprint output = %q, want empty", plain)
	}
	plainFocus := formatEventLine(lootEvent(capSprayCheck, fingerprintLoot("http://127.0.0.1", []string{"struts2"}, true)), false)
	if strings.Contains(plain, " low ") || strings.Contains(plain, " high ") {
		t.Fatalf("plain loot output should not print priority text: %q", plain)
	}
	if !strings.Contains(plainFocus, "[fingerprint]") || !strings.Contains(plainFocus, "struts2") {
		t.Fatalf("plain focus output shape changed: %q", plainFocus)
	}

	colored := formatEventLine(lootEvent(capSprayCheck, fingerprintLoot("http://127.0.0.1", []string{"struts2"}, true)), true)
	if strings.Contains(output.StripANSI(colored), " high ") {
		t.Fatalf("colored loot output should not print priority text: %q", colored)
	}
	if !strings.Contains(colored, logs.Red("[fingerprint]")) {
		t.Fatalf("colored loot output should encode high priority in color: %q", colored)
	}
}

func TestScanStreamsWithoutColor(t *testing.T) {
	var buf bytes.Buffer
	coll := newCollector([]string{"seed"}, &buf, false, false)
	result := parsers.NewGOGOResult("127.0.0.1", "80")
	result.Protocol = "http"
	result.Status = "200"

	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capGogoPortscan, serviceTarget{Result: result})})

	out := buf.String()
	if hasANSI(out) {
		t.Fatalf("uncolored stream output contains ANSI: %q", out)
	}
	if !strings.Contains(out, "[web] http://127.0.0.1:80 200 http") {
		t.Fatalf("stream output = %q", out)
	}
}

func TestScanSummaryUsesStructuredFields(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	result := parsers.NewGOGOResult("127.0.0.1", "80")
	result.Protocol = "http"
	result.Status = "200"

	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionCapabilityStart, Capability: capGogoPortscan, Event: targetEvent("", newScanTarget("127.0.0.1", ""))})
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capGogoPortscan, serviceTarget{Result: result})})
	coll.Finish()

	out := formatSummary(coll, false)
	for _, want := range []string{
		"[summary] completed 1 target 1 service 0 web 0 probes 0 fingerprints 0 loots 0 errors 0 tasks 0 requests",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary output missing %q:\n%s", want, out)
		}
	}
}

func TestScanSummaryAggregatesEngineStats(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: statsEvent(capGogoPortscan, sdktypes.Stats{
		Engine:   "gogo",
		Task:     "scan",
		Targets:  2,
		Tasks:    4,
		Requests: 4,
		Results:  1,
		Duration: 10 * time.Millisecond,
	})})
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: statsEvent(capSprayCheck, sdktypes.Stats{
		Engine:   "spray",
		Task:     "check",
		Targets:  1,
		Tasks:    3,
		Requests: 5,
		Results:  2,
		Errors:   1,
		Duration: 20 * time.Millisecond,
	})})
	coll.Finish()

	out := formatSummary(coll, false)
	if !strings.Contains(out, "7 tasks 9 requests") {
		t.Fatalf("summary missing aggregated stats:\n%s", out)
	}
}

func TestProjectorSlowStreamDoesNotHoldStateLock(t *testing.T) {
	writer := &blockingWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	coll := newCollector([]string{"seed"}, writer, false, false)
	result := parsers.NewGOGOResult("127.0.0.1", "80")
	result.Protocol = "http"
	result.Status = "200"

	observeDone := make(chan struct{})
	go func() {
		coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capGogoPortscan, serviceTarget{Result: result})})
		close(observeDone)
	}()

	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("stream writer was not called")
	}

	jsonDone := make(chan struct{})
	go func() {
		_ = formatJSONLines(coll)
		close(jsonDone)
	}()

	select {
	case <-jsonDone:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("projector state lock was held while writing stream output")
	}

	close(writer.release)
	select {
	case <-observeDone:
	case <-time.After(time.Second):
		t.Fatal("Observe did not finish after stream writer was released")
	}
}

func TestScanPlainTextStripsANSI(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent("spray_check", newWebProbeTarget("", &parsers.SprayResult{
		IsValid:    true,
		UrlString:  "http://127.0.0.1:80",
		Source:     parsers.CheckSource,
		Status:     200,
		BodyLength: 12,
		Distance:   1,
	}))})
	coll.Finish()

	out := formatSummary(coll, false)
	if hasANSI(out) {
		t.Fatalf("plain text output contains ANSI: %q", out)
	}
	if !strings.Contains(out, "[web] http://127.0.0.1:80 200 12 sim:1") {
		t.Fatalf("plain text output missing parser content: %q", out)
	}
}

func TestCollectorCountsAcceptedScannerValues(t *testing.T) {
	coll := newCollector([]string{"seed"}, nil, false, false)
	service := parsers.NewGOGOResult("127.0.0.1", "8080")
	service.Protocol = "http"
	service.Midware = "http"

	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capGogoPortscan, serviceTarget{Result: service})})
	coll.Observe(pipeline.Observation[event]{Action: pipeline.ActionAccept, Event: targetEvent(capSprayCheck, newWebProbeTarget("", &parsers.SprayResult{
		IsValid:    true,
		UrlString:  "http://127.0.0.1:8080/admin",
		Status:     200,
		Title:      "admin",
		Distance:   1,
		Frameworks: common.Frameworks{"nginx": {Name: "nginx", IsFocus: true}},
	}))})
	coll.Finish()

	if coll.services != 1 {
		t.Fatalf("services = %d", coll.services)
	}
	if coll.probes != 1 {
		t.Fatalf("probes = %d", coll.probes)
	}
}

func TestScanCommandDoesNotExposeIndependentFileWriter(t *testing.T) {
	usage := Usage()
	if strings.Contains(usage, "--file") || strings.Contains(usage, "/file") || strings.Contains(usage, "Write raw scanner records") {
		t.Fatalf("scan usage still exposes a side-channel file writer:\n%s", usage)
	}
}

func hasANSI(value string) bool {
	return strings.Contains(value, "\x1b[")
}

type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

func TestPipelinePerRouteDedupIsolation(t *testing.T) {
	// Two capabilities both subscribe to seed webTargets.
	// The same URL sent as seed should be deduped within each route,
	// but both capabilities should still process it once.
	var mu sync.Mutex
	runs := make(map[string]int)

	capabilities := []pipeline.Capability[event]{
		{
			Name:   "cap-a",
			Routes: routes(acceptsTarget(targetWeb), ""),
			Worker: 1,
			Run: func(_ context.Context, _ event, _ func(event)) {
				mu.Lock()
				runs["cap-a"]++
				mu.Unlock()
			},
		},
		{
			Name:   "cap-b",
			Routes: routes(acceptsTarget(targetWeb), ""),
			Worker: 1,
			Run: func(_ context.Context, _ event, _ func(event)) {
				mu.Lock()
				runs["cap-b"]++
				mu.Unlock()
			},
		},
	}

	p := newTestPipeline(t, context.Background(), capabilities, nil)
	url1 := targetEvent("test", newWebTarget("http://127.0.0.1", ""))
	url2 := targetEvent("test", newWebTarget("http://127.0.0.2", ""))
	// Send url1 twice + url2 once
	p.Run(testSeeds(url1, url1, url2))

	mu.Lock()
	defer mu.Unlock()
	// Each cap runs once per unique URL = 2 times each
	if runs["cap-a"] != 2 {
		t.Fatalf("cap-a runs = %d, want 2", runs["cap-a"])
	}
	if runs["cap-b"] != 2 {
		t.Fatalf("cap-b runs = %d, want 2", runs["cap-b"])
	}
}

func TestPipelineDAGValidationRejectsCycle(t *testing.T) {
	capabilities := []pipeline.Capability[event]{
		{
			Name:   "A",
			Routes: []pipeline.Route[event]{{From: "B", Accept: func(event) bool { return true }}},
			Worker: 1,
			Run:    func(context.Context, event, func(event)) {},
		},
		{
			Name:   "B",
			Routes: []pipeline.Route[event]{{From: "A", Accept: func(event) bool { return true }}},
			Worker: 1,
			Run:    func(context.Context, event, func(event)) {},
		},
	}

	_, err := pipeline.New(context.Background(), capabilities, nil)
	if err == nil {
		t.Fatal("expected cycle detection error")
	}
	if !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("error = %q, want cycle mention", err)
	}
}

func TestPipelineDAGValidationAcceptsValidGraph(t *testing.T) {
	capabilities := []pipeline.Capability[event]{
		{
			Name:   "A",
			Routes: []pipeline.Route[event]{{From: "", Accept: func(event) bool { return true }}},
			Worker: 1,
			Run:    func(context.Context, event, func(event)) {},
		},
		{
			Name:   "B",
			Routes: []pipeline.Route[event]{{From: "A", Accept: func(event) bool { return true }}},
			Worker: 1,
			Run:    func(context.Context, event, func(event)) {},
		},
		{
			Name:   "C",
			Routes: []pipeline.Route[event]{{From: "A"}, {From: "B"}},
			Worker: 1,
			Run:    func(context.Context, event, func(event)) {},
		},
	}

	_, err := pipeline.New(context.Background(), capabilities, nil)
	if err != nil {
		t.Fatalf("unexpected error for valid DAG: %v", err)
	}
}

func TestPipelineRouteDedupPreventsRedundantWork(t *testing.T) {
	// producer emits the same webTarget 3 times; consumer should only run once.
	var consumerRuns int
	capabilities := []pipeline.Capability[event]{
		{
			Name:   "producer",
			Routes: routes(acceptsTarget(targetScan), ""),
			Worker: 1,
			Run: func(_ context.Context, _ event, emit func(event)) {
				for i := 0; i < 3; i++ {
					emit(targetEvent("producer", newWebTarget("http://dup.example.com", "")))
				}
			},
		},
		{
			Name:   "consumer",
			Routes: routes(acceptsTarget(targetWeb), "producer"),
			Worker: 1,
			Run: func(_ context.Context, _ event, _ func(event)) {
				consumerRuns++
			},
		},
	}

	p := newTestPipeline(t, context.Background(), capabilities, nil)
	p.Run(testSeeds(targetEvent("test", newScanTarget("10.0.0.1", ""))))

	if consumerRuns != 1 {
		t.Fatalf("consumer runs = %d, want 1 (dedup should suppress duplicates)", consumerRuns)
	}
}

func TestCleanupGogoTempFilesRemovesSockLock(t *testing.T) {
	dir := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldwd); err != nil {
			t.Fatal(err)
		}
	}()

	filename := filepath.Join(dir, engine.GogoTempLogFile)
	if err := os.WriteFile(filename, []byte("temp"), 0o600); err != nil {
		t.Fatal(err)
	}

	engine.CleanupGogoTempFiles()

	if _, err := os.Stat(filename); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, stat error = %v", filename, err)
	}
}

func TestCleanupGogoTempFilesIgnoresMissingFile(t *testing.T) {
	dir := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldwd); err != nil {
			t.Fatal(err)
		}
	}()

	engine.CleanupGogoTempFiles()
}

func TestAcceptedArtifactsPublishScannerFacts(t *testing.T) {
	bus := coreevents.New()
	cmd := New(&engine.Set{}, WithEvents(bus))

	var events []*aop.Event
	unsub := bus.Observe(func(event *aop.Event) {
		events = append(events, event)
	})
	defer unsub.Cancel()

	ctx := operation.ContextWithInvocation(context.Background(), operation.Invocation{
		CallID: "scan-call-1", SessionID: "scan-session", TurnID: "scan-turn", Emitter: "scan",
	})
	inputs := []event{
		targetEvent(capGogoPortscan, serviceTarget{Result: &parsers.GOGOResult{Ip: "127.0.0.1", Port: "8080", Protocol: "http"}}),
		targetEvent(capSprayCheck, newWebProbeTarget("", &parsers.SprayResult{IsValid: true, UrlString: "http://127.0.0.1:8080/", Status: 200})),
	}
	for _, input := range inputs {
		artifact := input.Artifact
		if err := cmd.EmitArtifactJSONCtx(ctx, artifact.ResultID, artifact.Tool, artifact.Kind, artifact.Target, artifact.Data); err != nil {
			t.Fatal(err)
		}
	}

	if len(events) != 2 {
		t.Fatalf("events = %d, want 2: %#v", len(events), events)
	}
	wants := []struct{ tool, kind string }{
		{"gogo", toolpb.ArtifactKindService}, {"spray", toolpb.ArtifactKindWeb},
	}
	for index, event := range events {
		artifact := new(toolpb.Artifact)
		if event.GetExtension() == nil || event.GetExtension().UnmarshalTo(artifact) != nil {
			t.Fatalf("artifact event = %#v", event)
		}
		ref := new(operationpb.Ref)
		found, err := aop.FindTypedExtension(event, ref)
		if artifact.Tool != wants[index].tool || artifact.Kind != wants[index].kind || err != nil || !found || ref.GetCallId() != "scan-call-1" || artifact.ResultId == "" {
			t.Fatalf("artifact = %#v, want %#v", artifact, wants[index])
		}
	}
}

func TestAcceptedArtifactAndFinalLootShareResultIdentity(t *testing.T) {
	bus := coreevents.New()
	cmd := New(&engine.Set{}, WithEvents(bus))
	var events []*aop.Event
	unsub := bus.Observe(func(event *aop.Event) { events = append(events, event) })
	defer unsub.Cancel()

	ctx := operation.ContextWithInvocation(context.Background(), operation.Invocation{
		CallID: "scan-call-1", SessionID: "scan-session", TurnID: "scan-turn", Emitter: "scan",
	})
	record := &sdktypes.TemplateResult{
		Target: "http://127.0.0.1:5000", TemplateID: "test-rce", Severity: "critical", Matched: true,
		Request: "GET / HTTP/1.1", Response: "HTTP/1.1 200 OK",
	}
	artifactRecord, err := newArtifactResult("neutron", toolpb.ArtifactKindVuln, record.Target, record)
	if err != nil {
		t.Fatal(err)
	}
	artifactRecord.ResultID = "result-1"
	if err := cmd.EmitArtifactJSONCtx(ctx, artifactRecord.ResultID, artifactRecord.Tool, artifactRecord.Kind, artifactRecord.Target, artifactRecord.Data); err != nil {
		t.Fatal(err)
	}
	coll := &collector{
		loots: []parsers.Loot{{
			Kind: parsers.LootVuln, Target: record.Target, Priority: "critical",
			Tags: []string{"rce"}, Data: map[string]any{
				"result_id": "result-1", "artifact_tool": "neutron", "verification_status": "confirmed",
			},
		}}}
	if err := cmd.emitLoots(ctx, coll); err != nil {
		t.Fatal(err)
	}

	if len(events) != 2 {
		t.Fatalf("events = %d, want artifact + loot", len(events))
	}
	artifact := new(toolpb.Artifact)
	if err := events[0].GetExtension().UnmarshalTo(artifact); err != nil {
		t.Fatal(err)
	}
	if artifact.Tool != "neutron" || artifact.ResultId != "result-1" {
		t.Fatalf("artifact = %#v", artifact)
	}
	loot := new(toolpb.Loot)
	if err := events[1].GetExtension().UnmarshalTo(loot); err != nil {
		t.Fatal(err)
	}
	if loot.Tool != "neutron" || loot.ResultId != artifact.ResultId || loot.VerificationStatus != "confirmed" {
		t.Fatalf("loot = %#v", loot)
	}
}

func TestWebProbeUsesConfiguredDictionaryAndCrawl(t *testing.T) {
	var mu sync.Mutex
	requests := make(map[string]string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path] = r.Host
		mu.Unlock()
		if r.URL.Path == "/" {
			_, _ = w.Write([]byte("<title>Public home page</title><a href=\"/linked\">Linked page</a>"))
			return
		}
		if r.URL.Path != "/private" && r.URL.Path != "/linked" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("<title>Private dictionary result</title>"))
	}))
	defer server.Close()
	dictionary := filepath.Join(t.TempDir(), "paths.txt")
	if err := os.WriteFile(dictionary, []byte("private\n"), 0600); err != nil {
		t.Fatal(err)
	}
	defer spraypkg.ResetResourceProvider()
	sdk, err := spray.NewEngine(spray.NewConfig().WithResourceProvider(func(name string) []byte {
		if name == "http" || name == "socket" {
			return []byte("[]")
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer sdk.Close()
	command := New(&engine.Set{Spray: sdk})
	for _, test := range []struct {
		name, path   string
		dictionaries []string
		options      engine.SprayOptions
	}{
		{name: "dictionary", path: "/private", dictionaries: []string{dictionary}},
		{name: "crawl", path: "/linked", options: engine.SprayOptions{Crawl: true, CrawlDepth: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			mu.Lock()
			clear(requests)
			mu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var failures []string
			command.probeWeb(ctx, flags{Dictionaries: test.dictionaries, SprayThreads: 2, Timeout: 1},
				newWebTarget(server.URL, "app.local"), capSprayBrute, test.options,
				func(e event) {
					if e.Kind == eventError {
						failures = append(failures, e.Error)
					}
				})
			if ctx.Err() != nil || len(failures) > 0 {
				t.Fatalf("web probe failed: context=%v failures=%v", ctx.Err(), failures)
			}
			mu.Lock()
			defer mu.Unlock()
			if requests[test.path] != "app.local" {
				t.Fatalf("configured discovery or host was lost: %v", requests)
			}
		})
	}
}

func TestScanRejectsUnforwardedFDDictAndRuleFlags(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	cmd := New(&engine.Set{})
	fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
	restrictedCtx := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, flag := range []string{"--dict", "--rule"} {
		var out bytes.Buffer
		_, runErr := cmd.Run(restrictedCtx, &coretool.Execution{
			Args:   []string{"-i", "http://127.0.0.1:1", flag, fdPath},
			Dir:    t.TempDir(),
			Stdout: &out,
			Stderr: &out,
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "not forwarded") {
			t.Fatalf("scan %s %s err = %v, want unforwarded FD error", flag, fdPath, runErr)
		}
	}

	// Built-in presets (`--dict default`, `--rule default`) stay intact under workDir,
	// while existing relative files resolve to full paths.
	dir := t.TempDir()
	dictFile := filepath.Join(dir, "custom.txt")
	if err := os.WriteFile(dictFile, []byte("admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-i", "http://127.0.0.1", "--dict", "default", "--rule", "default", "--dict", "custom.txt"}
	resolved := toolargs.ResolveRelativePaths(args, scanFileFlags, scanValueFlags, dir)
	resolved = toolargs.ResolveRelativeExistingPaths(resolved, scanExistingFileFlags, scanValueFlags, dir)
	want := []string{"-i", "http://127.0.0.1", "--dict", "default", "--rule", "default", "--dict", dictFile}
	if !reflect.DeepEqual(resolved, want) {
		t.Fatalf("scan preset/existing resolution = %#v, want %#v", resolved, want)
	}

	// Cached stdin allows `-l -` and `--dict -` (or duplicate `-l -`) without draining.
	cached := toolargs.CacheStdin(strings.NewReader("http://127.0.0.1:1\n"))
	first, err := toolargs.ReadTargetLines(t.Context(), "-", cached)
	if err != nil || len(first) != 1 {
		t.Fatalf("first ReadTargetLines = %v, %v", first, err)
	}
	second, err := toolargs.ReadTargetLines(t.Context(), "-", cached)
	if err != nil || !reflect.DeepEqual(second, first) {
		t.Fatalf("second ReadTargetLines = %v, %v, want %v", second, err, first)
	}
}

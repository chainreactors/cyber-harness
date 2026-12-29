package arsenal

import (
	"testing"

	crtm "github.com/chainreactors/crtm/pkg"
	"github.com/chainreactors/crtm/pkg/registry"
)

func TestHarnessCatalog(t *testing.T) {
	manager, err := NewManager(t.TempDir(), crtm.ManagerOption{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, entry := range manager.ListTools() {
		if seen[entry.Name] || entry.Version == "" || entry.Repo == "" || len(entry.Platforms) == 0 {
			t.Fatalf("incomplete or duplicate catalog entry: %+v", entry)
		}
		seen[entry.Name] = true
	}
	for _, test := range []struct{ name, os, arch, asset, executable, tag string }{
		{"radare2", "windows", "amd64", "r2blob-1.2.3-w64.zip", "r2blob.static.exe", "1.2.3"},
		{"zword", "darwin", "arm64", "zword-v1.2.3-aarch64-apple-darwin.tar.gz", "zword", "v1.2.3"},
		{"zword", "linux", "amd64", "zword-v1.2.3-x86_64-unknown-linux-gnu.tar.gz", "zword", "v1.2.3"},
		{"zword", "linux", "arm64", "zword-v1.2.3-aarch64-unknown-linux-gnu.tar.gz", "zword", "v1.2.3"},
		{"zword", "windows", "amd64", "zword-v1.2.3-x86_64-pc-windows-msvc.zip", "zword.exe", "v1.2.3"},
		{"zword", "windows", "arm64", "zword-v1.2.3-aarch64-pc-windows-msvc.zip", "zword.exe", "v1.2.3"},
		{"capa", "windows", "amd64", "capa-v1.2.3-windows.zip", "capa.exe", "v1.2.3"},
		{"capa", "linux", "amd64", "capa-v1.2.3-linux.zip", "capa", "v1.2.3"},
		{"capa", "linux", "arm64", "capa-v1.2.3-linux-arm64.zip", "capa", "v1.2.3"},
		{"capa", "darwin", "amd64", "capa-v1.2.3-macos.zip", "capa", "v1.2.3"},
		{"capa", "darwin", "arm64", "capa-v1.2.3-macos-arm64.zip", "capa", "v1.2.3"},
		{"floss", "windows", "amd64", "floss-v1.2.3-windows.zip", "floss.exe", "v1.2.3"},
		{"floss", "linux", "amd64", "floss-v1.2.3-linux.zip", "floss", "v1.2.3"},
		{"floss", "darwin", "arm64", "floss-v1.2.3-macos.zip", "floss", "v1.2.3"},
		{"rizin", "windows", "amd64", "rizin-windows-static-v1.2.3.zip", "rizin.exe", "v1.2.3"},
		{"goresym", "windows", "amd64", "GoReSym-windows.zip", "GoReSym.exe", "v1.2.3"},
		{"goresym", "linux", "amd64", "GoReSym-linux.zip", "GoReSym", "v1.2.3"},
		{"goresym", "darwin", "amd64", "GoReSym-mac.zip", "GoReSym", "v1.2.3"},
		{"redress", "windows", "amd64", "redress-v1.2.3-windows.zip", "redress.exe", "v1.2.3"},
		{"redress", "linux", "amd64", "redress-v1.2.3-linux-amd64.tar.gz", "redress", "v1.2.3"},
		{"redress", "darwin", "amd64", "redress-v1.2.3-macos.tar.gz", "redress", "v1.2.3"},
		{"upx", "windows", "amd64", "upx-1.2.3-win64.zip", "upx.exe", "v1.2.3"},
		{"7zz", "windows", "amd64", "7z2603-x64.exe", "7z.exe", "1.2.3"},
		{"ddc", "darwin", "arm64", "ddc-v1.2.3-aarch64-apple-darwin", "ddc", "v1.2.3"},
		{"ddc", "linux", "amd64", "ddc-v1.2.3-x86_64-unknown-linux-musl", "ddc", "v1.2.3"},
		{"ddc", "windows", "arm64", "ddc-v1.2.3-aarch64-pc-windows-msvc.exe", "ddc.exe", "v1.2.3"},
		{"apkscope", "darwin", "arm64", "apkscope_macos_aarch64", "apkscope", "v1.2.3"},
		{"apkscope", "linux", "arm64", "apkscope_linux_musl_aarch64", "apkscope", "v1.2.3"},
		{"apkscope", "windows", "amd64", "apkscope_windows_x86_64.exe", "apkscope.exe", "v1.2.3"},
		{"yara-x", "darwin", "arm64", "yara-x-v1.2.3-aarch64-apple-darwin.tar.gz", "yr", "v1.2.3"},
		{"yara-x", "linux", "amd64", "yara-x-v1.2.3-x86_64-unknown-linux-gnu.tar.gz", "yr", "v1.2.3"},
		{"yara-x", "windows", "amd64", "yara-x-v1.2.3-x86_64-pc-windows-msvc.zip", "yr.exe", "v1.2.3"},
		{"wasm-tools", "darwin", "arm64", "wasm-tools-1.2.3-aarch64-macos.tar.gz", "wasm-tools", "v1.2.3"},
		{"wasm-tools", "linux", "amd64", "wasm-tools-1.2.3-x86_64-musl.tar.gz", "wasm-tools", "v1.2.3"},
		{"wasm-tools", "windows", "arm64", "wasm-tools-1.2.3-aarch64-windows.zip", "wasm-tools.exe", "v1.2.3"},
		{"checksec", "darwin", "arm64", "checksec_1.2.3_darwin_arm64.tar.gz", "checksec", "1.2.3"},
		{"checksec", "linux", "amd64", "checksec_1.2.3_linux_amd64.tar.gz", "checksec", "1.2.3"},
		{"gitleaks", "darwin", "arm64", "gitleaks_1.2.3_darwin_arm64.tar.gz", "gitleaks", "v1.2.3"},
		{"gitleaks", "linux", "amd64", "gitleaks_1.2.3_linux_x64.tar.gz", "gitleaks", "v1.2.3"},
		{"gitleaks", "windows", "amd64", "gitleaks_1.2.3_windows_x64.zip", "gitleaks.exe", "v1.2.3"},
		{"scc", "darwin", "arm64", "scc_Darwin_arm64.tar.gz", "scc", "v1.2.3"},
		{"scc", "linux", "amd64", "scc_Linux_x86_64.tar.gz", "scc", "v1.2.3"},
		{"scc", "windows", "arm64", "scc_Windows_arm64.zip", "scc.exe", "v1.2.3"},
		{"jq", "darwin", "arm64", "jq-macos-arm64", "jq", "jq-1.2.3"},
		{"jq", "linux", "amd64", "jq-linux-amd64", "jq", "jq-1.2.3"},
		{"jq", "windows", "amd64", "jq-win64.exe", "jq.exe", "jq-1.2.3"},
		{"trivy", "darwin", "arm64", "trivy_1.2.3_macOS-ARM64.tar.gz", "trivy", "v1.2.3"},
		{"trivy", "linux", "amd64", "trivy_1.2.3_Linux-64bit.tar.gz", "trivy", "v1.2.3"},
		{"trivy", "windows", "amd64", "trivy_1.2.3_windows-64bit.zip", "trivy.exe", "v1.2.3"},
		{"zizmor", "darwin", "arm64", "zizmor-aarch64-apple-darwin.tar.gz", "zizmor", "v1.2.3"},
		{"zizmor", "linux", "amd64", "zizmor-x86_64-unknown-linux-gnu.tar.gz", "zizmor", "v1.2.3"},
		{"zizmor", "windows", "amd64", "zizmor-x86_64-pc-windows-msvc.zip", "zizmor.exe", "v1.2.3"},
		{"opengrep", "darwin", "arm64", "opengrep_osx_arm64", "opengrep", "v1.2.3"},
		{"opengrep", "linux", "amd64", "opengrep_linux_x86", "opengrep", "v1.2.3"},
	} {
		entry, ok := manager.Catalog().Find(test.name)
		if !ok {
			t.Fatalf("harness tool %s missing at runtime", test.name)
		}
		asset, executable, err := entry.AssetFor("1.2.3", test.os, test.arch)
		if err != nil || asset != test.asset || executable != test.executable || entry.ReleaseTag("1.2.3") != test.tag {
			t.Fatalf("%s/%s/%s: asset=%q exec=%q tag=%q err=%v", test.name, test.os, test.arch, asset, executable, entry.ReleaseTag("1.2.3"), err)
		}
	}
	for _, unsupported := range []struct{ name, os, arch string }{
		{"radare2", "windows", "arm64"},
		{"zword", "darwin", "amd64"},
		{"capa", "windows", "arm64"},
		{"floss", "darwin", "amd64"},
		{"floss", "linux", "arm64"},
		{"rizin", "windows", "arm64"},
		{"goresym", "darwin", "arm64"},
		{"redress", "linux", "arm64"},
		{"upx", "windows", "arm64"},
		{"7zz", "windows", "arm64"},
		{"checksec", "windows", "amd64"},
		{"jq", "windows", "arm64"},
		{"trivy", "windows", "arm64"},
		{"zizmor", "windows", "arm64"},
		{"opengrep", "windows", "amd64"},
	} {
		entry, ok := manager.Catalog().Find(unsupported.name)
		if !ok {
			t.Fatalf("harness tool %s missing at runtime", unsupported.name)
		}
		if _, _, err := entry.AssetFor(entry.Version, unsupported.os, unsupported.arch); err == nil {
			t.Fatalf("%s claims unsupported %s/%s artifact", unsupported.name, unsupported.os, unsupported.arch)
		}
	}
	// A distribution can still pin its own definition without changing Arsenal.
	override := registry.ToolEntry{Name: "capa", Version: "1.0.0", Repo: "example/capa"}
	manager, err = NewManager(t.TempDir(), crtm.ManagerOption{Catalog: []registry.ToolEntry{override}})
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := manager.Catalog().Find("capa")
	if entry.Version != override.Version || entry.Repo != override.Repo {
		t.Fatal("catalog overwrote distribution definition")
	}
}

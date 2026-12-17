package gogo

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	gogopkg "github.com/chainreactors/gogo/v2/pkg"
	sdkgogo "github.com/chainreactors/sdk/gogo"
)

func TestExecuteInstallsResourceProviderBeforePrepare(t *testing.T) {
	defer gogopkg.ResetResourceProvider()

	var calls atomic.Int32
	engine, err := sdkgogo.NewEngine(sdkgogo.NewConfig().WithResourceProvider(func(string) []byte {
		calls.Add(1)
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	_, err = New(engine).Run(context.Background(), &coretool.Execution{Args: []string{"-P", "extract"}, Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("resource provider was not called during gogo prepare")
	}
}

func TestExecuteDebugActivatesTelemetryLogger(t *testing.T) {
	var logs bytes.Buffer
	cmd := New(nil).WithLogger(telemetry.NewLogger(telemetry.LogConfig{Output: &logs}))

	var output bytes.Buffer
	if _, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{"--debug", "--help"}, Stdout: &output, Stderr: &output}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "● gogo debug enabled") {
		t.Fatalf("debug logs = %q", got)
	}
}

func TestQuickReferenceUsesCurrentFlagAndPresetContract(t *testing.T) {
	quick := New(nil).QuickReference()
	for _, want := range []string{
		"-t, --thread <n>",
		"-o <format>",
		"-f <file>",
		"-O <format>",
		"-C             Disable compressed file output",
		"-f results.jsonl -O jl -C",
		"-j <json-file>",
		"-P port",
		"Runtime port preset/tag/alias, range, or explicit ports (currently observed: top1, top2, top3, all, -",
		"Do not infer top100/top1000/top2k/top12k/full as port presets from another release",
	} {
		if !strings.Contains(quick, want) {
			t.Fatalf("QuickReference missing %q: %s", want, quick)
		}
	}
	if strings.Contains(quick, "Presets: top1, top2, top100") {
		t.Fatalf("QuickReference still advertises obsolete presets: %s", quick)
	}
}

func TestNormalizeArgsKeepsOutputFormatsAndResolvesFiles(t *testing.T) {
	dir := t.TempDir()
	got := normalizeArgs([]string{
		"-i", "127.0.0.1",
		"-o", "jsonl",
		"-f", "out.jsonl",
		"--json", "previous.dat",
		"--file-output=jsonl",
		"--exclude-file=exclude.txt",
	}, dir)
	want := []string{
		"-i", "127.0.0.1",
		"-o", "jsonl",
		"-f", filepath.Join(dir, "out.jsonl"),
		"--json", filepath.Join(dir, "previous.dat"),
		"--file-output=jsonl",
		"--exclude-file=" + filepath.Join(dir, "exclude.txt"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeArgs() = %#v, want %#v", got, want)
	}
}

func TestNormalizeArgsPreservesMissingNativeFileArgument(t *testing.T) {
	got := normalizeArgs([]string{"-i", "127.0.0.1", "-j", "-t", "100"}, "")
	want := []string{"-i", "127.0.0.1", "-j", "-t", "100"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeArgs() = %#v, want %#v", got, want)
	}
}

func TestRunResolvesFileArgumentsAgainstExecutionDir(t *testing.T) {
	cmd := New(nil)
	shared := t.TempDir()
	cmd.SetWorkDir(shared)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "targets.txt"), []byte("127.0.0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"-l", "targets.txt", "-p", "1", "-f", "results.jsonl", "-O", "jl", "-C"},
		Dir:    dir,
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("Run() error = %v\n%s", err, output.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "results.jsonl")); err != nil {
		t.Fatalf("output file not written to the execution directory: %v\n%s", err, output.String())
	}
	if _, err := os.Stat(filepath.Join(shared, "results.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("output file written to the shared command directory: %v", err)
	}
}

func TestQuickReferenceAndPlaybookDocumentOutputAndAutoFileContract(t *testing.T) {
	quick := New(nil).QuickReference()
	for _, want := range []string{
		"-f <file>",
		"-O <format>",
		"-C             Disable compressed file output",
		"--af",
		"--path <dir>",
		"prefer -f <file> -O jl -C for readable output",
	} {
		if !strings.Contains(quick, want) {
			t.Fatalf("QuickReference missing %q:\n%s", want, quick)
		}
	}

	playbookPath := filepath.Join("..", "..", "exts", "scanner", "skills", "cyber", "okf", "easm", "gogo.md")
	raw, err := os.ReadFile(playbookPath)
	if err != nil {
		t.Fatalf("read gogo playbook %s: %v", playbookPath, err)
	}
	playbook := string(raw)
	for _, want := range []string{
		"`-f <path>`",
		"`-O <format>`",
		"`-C` / `--compress`",
		"`--af` / `--hf`",
		"`--path <dir>`",
		"`-f <path> -O jl -C`",
	} {
		if !strings.Contains(playbook, want) {
			t.Fatalf("gogo.md missing %q:\n%s", want, playbook)
		}
	}
}

func TestNormalizeArgsInjectsAndResolvesAutoFilePath(t *testing.T) {
	dir := t.TempDir()
	absOut := filepath.Join(t.TempDir(), "explicit")

	tests := []struct {
		name    string
		workDir string
		in      []string
		want    []string
	}{
		{
			name:    "af without path injects workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path", dir},
		},
		{
			name:    "hf without path injects workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--hf"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--hf", "--path", dir},
		},
		{
			name:    "smart mode -m s injects workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1/24", "-m", "s"},
			want:    []string{"-i", "127.0.0.1/24", "-m", "s", "--path", dir},
		},
		{
			name:    "smart mode -m ss injects workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1/16", "--mod=ss"},
			want:    []string{"-i", "127.0.0.1/16", "--mod=ss", "--path", dir},
		},
		{
			name:    "clustered short smart mode -qms injects workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1/24", "-qms"},
			want:    []string{"-i", "127.0.0.1/24", "-qms", "--path", dir},
		},
		{
			name:    "ping pre-scan injects workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1/24", "--ping"},
			want:    []string{"-i", "127.0.0.1/24", "--ping", "--path", dir},
		},
		{
			name:    "explicit relative --path sub resolves without extra injection",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path", "sub"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path", filepath.Join(dir, "sub")},
		},
		{
			name:    "explicit relative --path=sub resolves without extra injection",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path=sub"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path=" + filepath.Join(dir, "sub")},
		},
		{
			name:    "explicit absolute --path is preserved",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path", absOut},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path", absOut},
		},
		{
			name:    "explicit empty --path falls back to workDir",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path="},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path=", "--path", dir},
		},
		{
			name:    "disabled --af=false does not inject --path",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af=false"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af=false"},
		},
		{
			name:    "default mode does not inject --path",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-m", "default"},
			want:    []string{"-i", "127.0.0.1", "-m", "default"},
		},
		{
			name:    "flag value equal to --af does not trigger injection",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--filter", "--af"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--filter", "--af"},
		},
		{
			name:    "inserts --path before double dash",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af", "--", "extra"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af", "--path", dir, "--", "extra"},
		},
		{
			name:    "ignores --af after double dash",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--", "--af"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--", "--af"},
		},
		{
			name:    "empty workDir does not inject --path",
			workDir: "",
			in:      []string{"-i", "127.0.0.1", "-p", "80", "--af"},
			want:    []string{"-i", "127.0.0.1", "-p", "80", "--af"},
		},
		{
			name:    "trailing bare --path is preserved for parser validation",
			workDir: dir,
			in:      []string{"-i", "127.0.0.1", "--af", "--path"},
			want:    []string{"-i", "127.0.0.1", "--af", "--path"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeArgs(tc.in, tc.workDir)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("normalizeArgs(%#v, %q) = %#v, want %#v", tc.in, tc.workDir, got, tc.want)
			}
		})
	}
}

func newTestGogoEngine(t *testing.T) *sdkgogo.Engine {
	t.Helper()
	engine, err := sdkgogo.NewEngine(sdkgogo.NewConfig())
	if err != nil {
		t.Fatalf("sdkgogo.NewEngine: %v", err)
	}
	return engine
}

func startLocalProbeListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 127.0.0.1:0: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\nok"))
			}(conn)
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listener addr: %v", err)
	}
	return port
}

func dirEntrySet(t *testing.T, dir string) map[string]struct{} {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	out := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		out[entry.Name()] = struct{}{}
	}
	return out
}

func assertNoNewEntries(t *testing.T, dir string, before map[string]struct{}) {
	t.Helper()
	after := dirEntrySet(t, dir)
	var added []string
	for name := range after {
		if _, existed := before[name]; !existed {
			added = append(added, name)
		}
	}
	if len(added) > 0 {
		t.Fatalf("unexpected files created in %s: %v", dir, added)
	}
}

func TestRunAutoFileWritesToExecutionDirAndNotExecutableDir(t *testing.T) {
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	exeDir := filepath.Dir(exePath)
	beforeExeDir := dirEntrySet(t, exeDir)

	port := startLocalProbeListener(t)
	shared := t.TempDir()
	execDir := t.TempDir()

	cmd := New(newTestGogoEngine(t))
	cmd.SetWorkDir(shared)

	var output bytes.Buffer
	_, err = cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"-i", "127.0.0.1", "-p", port, "--af"},
		Dir:    execDir,
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("Run(--af) error = %v\n%s", err, output.String())
	}

	assertNoNewEntries(t, exeDir, beforeExeDir)
	assertNoNewEntries(t, shared, map[string]struct{}{})

	entries, err := os.ReadDir(execDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", execDir, err)
	}
	var datFiles []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".dat") {
			datFiles = append(datFiles, entry.Name())
		}
	}
	if len(datFiles) == 0 {
		t.Fatalf("expected auto-generated .dat file in execution dir %s, got entries=%v\n%s", execDir, entries, output.String())
	}
}

func TestRunHiddenFileWritesToExecutionDirAndNotExecutableDir(t *testing.T) {
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	exeDir := filepath.Dir(exePath)
	beforeExeDir := dirEntrySet(t, exeDir)

	port := startLocalProbeListener(t)
	execDir := t.TempDir()

	var output bytes.Buffer
	_, err = New(newTestGogoEngine(t)).Run(context.Background(), &coretool.Execution{
		Args:   []string{"-i", "127.0.0.1", "-p", port, "--hf"},
		Dir:    execDir,
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("Run(--hf) error = %v\n%s", err, output.String())
	}

	assertNoNewEntries(t, exeDir, beforeExeDir)

	entries, err := os.ReadDir(execDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", execDir, err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected hidden output file in execution dir %s\n%s", execDir, output.String())
	}
}

func TestRunAutoFileFallsBackToCommandWorkDir(t *testing.T) {
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	exeDir := filepath.Dir(exePath)
	beforeExeDir := dirEntrySet(t, exeDir)

	port := startLocalProbeListener(t)
	workDir := t.TempDir()

	cmd := New(newTestGogoEngine(t))
	cmd.SetWorkDir(workDir)

	var output bytes.Buffer
	_, err = cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"-i", "127.0.0.1", "-p", port, "--af", "-O", "jl", "-C"},
		Stdout: &output,
		Stderr: &output,
	})
	if err != nil {
		t.Fatalf("Run(--af fallback workDir) error = %v\n%s", err, output.String())
	}

	assertNoNewEntries(t, exeDir, beforeExeDir)

	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", workDir, err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected auto-generated output file in command workDir %s\n%s", workDir, output.String())
	}
	data, err := os.ReadFile(filepath.Join(workDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("read output file: %v", err)
	}
	if !strings.Contains(string(data), "127.0.0.1") || !strings.Contains(string(data), port) {
		t.Fatalf("auto-generated jl file missing scan target/port: %s", string(data))
	}
}

func TestRunExplicitRelativePathSubWritesIntoSubdirectory(t *testing.T) {
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	exeDir := filepath.Dir(exePath)
	beforeExeDir := dirEntrySet(t, exeDir)

	port := startLocalProbeListener(t)

	for _, tc := range []struct {
		name     string
		pathArgs []string
	}{
		{name: "separate flag", pathArgs: []string{"--path", "sub"}},
		{name: "inline equals", pathArgs: []string{"--path=sub"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execDir := t.TempDir()
			subDir := filepath.Join(execDir, "sub")
			if err := os.MkdirAll(subDir, 0o755); err != nil {
				t.Fatal(err)
			}

			args := append([]string{"-i", "127.0.0.1", "-p", port, "--af", "-O", "jl", "-C"}, tc.pathArgs...)
			var output bytes.Buffer
			_, err := New(newTestGogoEngine(t)).Run(context.Background(), &coretool.Execution{
				Args:   args,
				Dir:    execDir,
				Stdout: &output,
				Stderr: &output,
			})
			if err != nil {
				t.Fatalf("Run(%v) error = %v\n%s", args, err, output.String())
			}

			assertNoNewEntries(t, exeDir, beforeExeDir)

			subEntries, err := os.ReadDir(subDir)
			if err != nil {
				t.Fatalf("ReadDir(%s): %v", subDir, err)
			}
			if len(subEntries) == 0 {
				t.Fatalf("expected auto-generated output file in %s\n%s", subDir, output.String())
			}

			// execDir itself should only contain the "sub" directory, not stray auto files.
			rootEntries, err := os.ReadDir(execDir)
			if err != nil {
				t.Fatalf("ReadDir(%s): %v", execDir, err)
			}
			if len(rootEntries) != 1 || rootEntries[0].Name() != "sub" {
				t.Fatalf("unexpected entries in %s: %v", execDir, rootEntries)
			}
		})
	}
}

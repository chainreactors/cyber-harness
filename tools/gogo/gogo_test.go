package gogo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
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

func TestRunReadsStreamTargetListsAndEmptyStdin(t *testing.T) {
	cmd := New(nil)
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "-", "-p", "80"},
		Stdin:  strings.NewReader("# comment only\n\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("empty stdin list returned error: %v", err)
	}

	dir := t.TempDir()
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "/dev/stdin", "-p", "1", "-f", "stdin.jsonl", "-O", "jl", "-C"},
		Dir:    dir,
		Stdin:  strings.NewReader("127.0.0.1\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("Run(-l /dev/stdin) error = %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "stdin.jsonl")); err != nil {
		t.Fatalf("output file missing after -l /dev/stdin run: %v", err)
	}

	// -L reads from execution.Stdin (not host os.Stdin); empty -L exits cleanly.
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-L", "-p", "1"},
		Dir:    dir,
		Stdin:  strings.NewReader("# empty\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("gogo -L on empty stdin returned error: %v", err)
	}
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-L", "-p", "1", "-f", "dashL.jsonl", "-O", "jl", "-C"},
		Dir:    dir,
		Stdin:  strings.NewReader("127.0.0.1\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("gogo -L run failed: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "dashL.jsonl")); err != nil {
		t.Fatalf("output file missing after -L run: %v", err)
	}

	// --help must not block trying to read stdin when -l - is also present.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-l", "-", "--help"},
		Stdin:  pr,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("gogo -l - --help failed: %v", err)
	}
}

func TestGogoClusteredStdinFlagsWorkflowAndFDAllowlist(t *testing.T) {
	// 1. Clustered -eL, -W, and -F stdin must expand cleanly without reading host os.Stdin.
	got := expandGogoStdinFlags([]string{"-eL", "-evW", "-p", "-L", "-f/dev/stdout"})
	want := []string{"-e", "-l", "-", "-e", "-v", "-w", "-", "-p", "-L", "-f", "/dev/stdout"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expandGogoStdinFlags = %#v, want %#v", got, want)
	}

	cmd := New(nil)
	dir := t.TempDir()
	var out bytes.Buffer
	// Empty -eL and empty -W must exit cleanly via execution.Stdin without touching os.Stdin.
	for _, args := range [][]string{
		{"-eL", "-p", "1"},
		{"-W"},
		{"-F", "stdin"},
	} {
		out.Reset()
		if _, err := cmd.Run(t.Context(), &coretool.Execution{
			Args:   args,
			Dir:    dir,
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &out,
		}); err != nil {
			t.Fatalf("gogo %v on empty execution.Stdin failed: %v", args, err)
		}
	}

	// 2. Unforwarded /dev/fd/N and direct /dev/stdout on output/aux flags must be rejected.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	guarded := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, badArgs := range [][]string{
		{"-i", "127.0.0.1", "-p", "1", "--ef", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-i", "127.0.0.1", "-p", "1", "--ff", fmt.Sprintf("/dev/fd/%d", r.Fd())},
		{"-i", "127.0.0.1", "-p", "1", "-f", "/dev/stdout"},
		{"-i", "127.0.0.1", "-p", "1", "-f/dev/stdout"},
		{"-i", "127.0.0.1", "-p", "1", "-f", fmt.Sprintf("/dev/fd/%d", w.Fd())},
		{"-i", "127.0.0.1", "-p", "1", "--payload", fmt.Sprintf("k=/dev/fd/%d", r.Fd())},
	} {
		out.Reset()
		if _, err := cmd.Run(guarded, &coretool.Execution{Args: badArgs, Dir: dir, Stdout: &out, Stderr: &out}); err == nil {
			t.Fatalf("gogo %v succeeded under WithAllowedFDs guard", badArgs)
		}
	}
}

func TestGogoPayloadResolutionSymlinkFDAndExistingEF(t *testing.T) {
	dir := t.TempDir()
	wordsFile := filepath.Join(dir, "words.txt")
	if err := os.WriteFile(wordsFile, []byte("admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	yamlFile := filepath.Join(dir, "exploits.yaml")
	if err := os.WriteFile(yamlFile, []byte("name: test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. --payload resolves existing relative file against workDir while leaving literal values untouched.
	gotPayload, err := resolveAndValidateGogoPayloadFlags(t.Context(), []string{
		"--payload", "k=words.txt",
		"--payload=lit=not-a-file",
	}, dir)
	if err != nil {
		t.Fatalf("resolveAndValidateGogoPayloadFlags: %v", err)
	}
	wantPayload := []string{"--payload", "k=" + wordsFile, "--payload=lit=not-a-file"}
	if !reflect.DeepEqual(gotPayload, wantPayload) {
		t.Fatalf("resolved payloads = %#v, want %#v", gotPayload, wantPayload)
	}

	// 2. --ef resolves existing files against workDir while keeping inline base64 strings intact.
	efArgs := toolargs.ResolveRelativeExistingPaths([]string{"--ef", "exploits.yaml", "--ef", "bmFtZTogdGVzdAo="}, gogoExistingFileFlags, gogoValueFlags, dir)
	wantEF := []string{"--ef", yamlFile, "--ef", "bmFtZTogdGVzdAo="}
	if !reflect.DeepEqual(efArgs, wantEF) {
		t.Fatalf("resolved --ef = %#v, want %#v", efArgs, wantEF)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 3. Relative traversal and symlinks to unforwarded /dev/fd/N are rejected on --payload and --ef.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
	fdLink := filepath.Join(dir, "fd-link")
	if err := os.Symlink(fdPath, fdLink); err != nil {
		t.Fatal(err)
	}
	relFD, err := filepath.Rel(dir, fdPath)
	if err != nil {
		t.Fatal(err)
	}

	cmd := New(nil)
	guarded := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, badArgs := range [][]string{
		{"-i", "127.0.0.1", "-p", "1", "--payload", "k=fd-link"},
		{"-i", "127.0.0.1", "-p", "1", "--payload", "k=" + relFD},
		{"-i", "127.0.0.1", "-p", "1", "--ef", "fd-link"},
		{"-i", "127.0.0.1", "-p", "1", "--ef", relFD},
	} {
		var out bytes.Buffer
		if _, err := cmd.Run(guarded, &coretool.Execution{Args: badArgs, Dir: dir, Stdout: &out, Stderr: &out}); err == nil {
			t.Fatalf("gogo %v succeeded under WithAllowedFDs guard", badArgs)
		}
	}
}

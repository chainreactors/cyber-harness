package gogo

import (
	"bytes"
	"context"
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

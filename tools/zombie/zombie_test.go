package zombie

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
)

func TestExecuteDebugActivatesTelemetryLogger(t *testing.T) {
	var logs bytes.Buffer
	cmd := New(nil).WithLogger(telemetry.NewLogger(telemetry.LogConfig{Output: &logs}))

	var output bytes.Buffer
	if _, err := cmd.Run(context.Background(), &coretool.Execution{Args: []string{"--debug", "--help"}, Stdout: &output, Stderr: &output}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "● zombie debug enabled") {
		t.Fatalf("debug logs = %q", got)
	}
}

func TestExecuteRejectsInvalidCallScopedProxy(t *testing.T) {
	cmd := New(nil).WithProxy("http://startup.example:8080")
	var output bytes.Buffer
	_, err := cmd.Run(context.Background(), &coretool.Execution{
		Args:   []string{"--help"},
		Env:    []string{"ALL_PROXY=not-a-proxy"},
		Stdout: &output,
		Stderr: &output,
	})
	if err == nil || !strings.Contains(err.Error(), "invalid proxy") {
		t.Fatalf("Run() error = %v, want invalid call-scoped proxy error", err)
	}
}

func TestResolveRelativePathsOnlyRewritesZombieFileFlags(t *testing.T) {
	dir := t.TempDir()
	got := toolargs.ResolveRelativePaths([]string{
		"-l",
		"-o", "string",
		"-I", "ips.txt",
		"--IP=more-ips.txt",
		"-U", "users.txt",
		"--USER=more-users.txt",
		"-P", "pwds.txt",
		"--PWD=more-pwds.txt",
		"-A", "auth.txt",
		"--AUTH=more-auth.txt",
		"-j", "scan.json",
		"--json=more-scan.json",
		"-g", "gogo.json",
		"--gogo=more-gogo.json",
		"-f", "out.json",
		"--file=more-out.json",
	}, zombieFileFlags, zombieValueFlags, dir)
	want := []string{
		"-l",
		"-o", "string",
		"-I", filepath.Join(dir, "ips.txt"),
		"--IP=" + filepath.Join(dir, "more-ips.txt"),
		"-U", filepath.Join(dir, "users.txt"),
		"--USER=" + filepath.Join(dir, "more-users.txt"),
		"-P", filepath.Join(dir, "pwds.txt"),
		"--PWD=" + filepath.Join(dir, "more-pwds.txt"),
		"-A", filepath.Join(dir, "auth.txt"),
		"--AUTH=" + filepath.Join(dir, "more-auth.txt"),
		"-j", filepath.Join(dir, "scan.json"),
		"--json=" + filepath.Join(dir, "more-scan.json"),
		"-g", filepath.Join(dir, "gogo.json"),
		"--gogo=" + filepath.Join(dir, "more-gogo.json"),
		"-f", filepath.Join(dir, "out.json"),
		"--file=" + filepath.Join(dir, "more-out.json"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveRelativePaths() = %#v, want %#v", got, want)
	}
}

func TestEnsureOutputDrain(t *testing.T) {
	args := []string{"-i", "127.0.0.1:6379", "-s", "redis"}
	got := ensureOutputDrain(args)
	want := append(append([]string(nil), args...), "--file", os.DevNull)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ensureOutputDrain() = %#v, want %#v", got, want)
	}
	if len(args) != 4 {
		t.Fatalf("ensureOutputDrain mutated input: %#v", args)
	}

	explicit := []string{"-i", "127.0.0.1:6379", "--file", "results.json"}
	if got := ensureOutputDrain(explicit); !reflect.DeepEqual(got, explicit) {
		t.Fatalf("explicit output changed: %#v", got)
	}
}

func TestRunHandlesEmptyStreamInputAndNonBlockingHelp(t *testing.T) {
	cmd := New(nil)
	var out bytes.Buffer
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-I", "-"},
		Stdin:  strings.NewReader("# comment only\n"),
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("zombie -I - on empty stdin returned error: %v", err)
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	out.Reset()
	if _, err := cmd.Run(t.Context(), &coretool.Execution{
		Args:   []string{"-I", "-", "--help"},
		Stdin:  pr,
		Stdout: &out,
		Stderr: &out,
	}); err != nil {
		t.Fatalf("zombie -I - --help failed: %v", err)
	}
}

func TestZombieEmptyAuxiliaryStreamHelpValueBoundaryAndFDGuard(t *testing.T) {
	// 1. Empty auxiliary -U stream must materialize a 0-byte user file rather than
	// omitting -U and falling back to zombie's built-in default user dictionary.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			_ = c.Close()
		}
	}()

	cmd := New(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	_, _ = cmd.Run(ctx, &coretool.Execution{
		Args:   []string{"-i", ln.Addr().String(), "-s", "ssh", "--no-honeypot", "-U", "-", "-p", "secret", "-t", "1"},
		Stdin:  strings.NewReader("# comment only\n"),
		Stdout: &out,
		Stderr: &out,
	})
	if got := conns.Load(); got != 0 {
		t.Fatalf("zombie -U - --no-honeypot with empty stdin made %d TCP connection(s) (fell back to default usernames)", got)
	}

	// 2. -p -h treats "-h" as password value, not help flag.
	if toolargs.HasHelpFlag([]string{"-i", "127.0.0.1:22", "-s", "ssh", "-p", "-h"}, zombieValueFlags) {
		t.Fatal("HasHelpFlag misclassified value of -p (-h) as help")
	}

	// 3. Unforwarded /dev/fd/N and /dev/stdout on non-stream file flags are rejected.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
	restrictedCtx := toolargs.WithAllowedFDs(t.Context(), nil)
	for _, args := range [][]string{
		{"-i", "127.0.0.1:22", "-s", "ssh", "-d", fdPath},
		{"-i", "127.0.0.1:22", "-s", "ssh", "-f", fdPath},
		{"-i", "127.0.0.1:22", "-s", "ssh", "--userrule", fdPath},
		{"-i", "127.0.0.1:22", "-s", "ssh", "-f", "/dev/stdout"},
	} {
		out.Reset()
		_, runErr := cmd.Run(restrictedCtx, &coretool.Execution{
			Args:   args,
			Stdout: &out,
			Stderr: &out,
		})
		if runErr == nil {
			t.Fatalf("zombie %v succeeded unexpectedly under restricted FD allowlist", args)
		}
	}
}

func TestWarnCommaSeparatedUsers(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantWarn bool
	}{
		{"comma in -u warns", []string{"-i", "10.0.0.1:22", "-s", "ssh", "-u", "root,admin"}, true},
		{"comma in --user= warns", []string{"-i", "10.0.0.1:22", "-s", "ssh", "--user=root,admin"}, true},
		{"single -u does not warn", []string{"-i", "10.0.0.1:22", "-s", "ssh", "-u", "root", "-u", "admin"}, false},
		{"comma in -p does not warn", []string{"-i", "10.0.0.1:22", "-s", "ssh", "-u", "root", "-p", "a,b"}, false},
		{"comma in -u with -d dict does not warn", []string{"-i", "10.0.0.1:22", "-s", "ssh", "-u", "a,b", "-d", "words.txt"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			warnCommaSeparatedUsers(tc.args, &stderr)
			got := stderr.String()
			if tc.wantWarn && !strings.Contains(got, "contains a comma") {
				t.Fatalf("stderr = %q, want comma warning", got)
			}
			if !tc.wantWarn && got != "" {
				t.Fatalf("stderr = %q, want no warning", got)
			}
		})
	}
}

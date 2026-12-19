package toolargs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestHostBridgeRejectsFDAndFIFOPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix FD/FIFO path semantics")
	}
	dir := t.TempDir()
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

	hostCtx := WithHostBridge(t.Context())
	for _, p := range []string{
		fdPath,
		fmt.Sprintf("/proc/self/fd/%d", r.Fd()),
		fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), r.Fd()),
		fmt.Sprintf("/proc/self/root/dev/fd/%d", r.Fd()),
		fdLink,
		filepath.Join(dir, relFD),
	} {
		if _, err := OpenInput(hostCtx, p, strings.NewReader("ignored")); err == nil {
			t.Errorf("OpenInput(hostCtx, %q) unexpectedly succeeded", p)
		}
		if _, err := OpenOutput(hostCtx, p, false, io.Discard, io.Discard); err == nil {
			t.Errorf("OpenOutput(hostCtx, %q) unexpectedly succeeded", p)
		}
		if err := ValidateOutputPath(hostCtx, p); err == nil {
			t.Errorf("ValidateOutputPath(hostCtx, %q) unexpectedly succeeded", p)
		}
		if err := ValidateNonStreamPath(hostCtx, p); err == nil {
			t.Errorf("ValidateNonStreamPath(hostCtx, %q) unexpectedly succeeded", p)
		}
	}

	// Standard streams still route cleanly in host-bridge mode.
	data, err := ReadInputBytes(hostCtx, "-", strings.NewReader("hello-stdin"))
	if err != nil || string(data) != "hello-stdin" {
		t.Fatalf("ReadInputBytes(-) = %q, %v", data, err)
	}
	data, err = ReadInputBytes(hostCtx, "/dev/stdin", strings.NewReader("hello-dev"))
	if err != nil || string(data) != "hello-dev" {
		t.Fatalf("ReadInputBytes(/dev/stdin) = %q, %v", data, err)
	}
	var out bytes.Buffer
	wc, err := OpenOutput(hostCtx, "/dev/stdout", false, &out, io.Discard)
	if err != nil {
		t.Fatalf("OpenOutput(/dev/stdout): %v", err)
	}
	_, _ = io.WriteString(wc, "ok")
	_ = wc.Close()
	if out.String() != "ok" {
		t.Fatalf("stdout = %q, want ok", out.String())
	}

	// Non-host-bridge (shim-local) mode allows opening native /dev/fd/N directly.
	if err := ValidateOutputPath(t.Context(), fdPath); err != nil {
		t.Fatalf("ValidateOutputPath(local, %q) = %v, want nil", fdPath, err)
	}
	_, _ = w.WriteString("from-local-pipe")
	_ = w.Close()
	got, err := ReadInputBytes(t.Context(), fdPath, nil)
	if err != nil || string(got) != "from-local-pipe" {
		t.Fatalf("ReadInputBytes(local, %q) = %q, %v", fdPath, got, err)
	}
}

func TestCacheStdinReadsOnceAndHonorsCancel(t *testing.T) {
	cached := CacheStdin(strings.NewReader("line1\n# comment\nline2\n"))
	first, err := ReadTargetLines(t.Context(), "-", cached)
	if err != nil || !reflect.DeepEqual(first, []string{"line1", "line2"}) {
		t.Fatalf("first = %v, %v", first, err)
	}
	second, err := ReadTargetLines(t.Context(), "/dev/stdin", cached)
	if err != nil || !reflect.DeepEqual(second, []string{"line1", "line2"}) {
		t.Fatalf("second = %v, %v", second, err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadInputBytes(canceled, "-", strings.NewReader("abc")); err == nil {
		t.Fatal("expected error on canceled context")
	}
}

func TestMaterializeDashStdinAndHasNonDashFlag(t *testing.T) {
	dash := map[string]bool{"-l": true, "--list": true, "-d": true}
	targets := map[string]bool{"-l": true, "--list": true}
	values := map[string]bool{"-l": true, "--list": true, "-d": true, "-p": true}

	rewritten, empty, cleanup, err := MaterializeDashStdin(
		t.Context(),
		[]string{"-l", "-", "-p", "80", "--", "-l", "-"},
		dash, dash, targets, values,
		strings.NewReader("127.0.0.1\n"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if empty {
		t.Fatal("expected non-empty target")
	}
	if rewritten[0] != "-l" || rewritten[1] == "-" || rewritten[4] != "--" || rewritten[6] != "-" {
		t.Fatalf("unexpected rewritten args: %v", rewritten)
	}
	raw, err := os.ReadFile(rewritten[1])
	if err != nil || string(raw) != "127.0.0.1\n" {
		t.Fatalf("materialized content = %q, %v", raw, err)
	}

	_, empty2, cleanup2, err := MaterializeDashStdin(
		t.Context(),
		[]string{"-l", "-"},
		dash, dash, targets, values,
		strings.NewReader("# comment only\n  \n"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if !empty2 {
		t.Fatal("expected emptyTarget=true for whitespace-only stdin")
	}

	if HasNonDashFlag([]string{"-l", "-"}, targets, values) {
		t.Fatal("HasNonDashFlag(-l -) = true, want false")
	}
	if !HasNonDashFlag([]string{"-l", "targets.txt"}, targets, values) {
		t.Fatal("HasNonDashFlag(-l targets.txt) = false, want true")
	}
}

func TestBoolFlagEnabledWithHandlesMultiLetterSingleDashFlags(t *testing.T) {
	valueFlags := map[string]bool{"-d": true, "-H": true, "-rl": true}
	targets := map[string]bool{"-debug": true, "--debug": true}

	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"-debug"}, true},
		{[]string{"-debug=false"}, false},
		{[]string{"--debug"}, true},
		{[]string{"-H", "--debug"}, false},
		{[]string{"-rl", "-debug"}, false},
		{[]string{"-d3", "-debug"}, true},
		{[]string{"--", "-debug"}, false},
	} {
		if got := BoolFlagEnabledWith(tc.args, targets, valueFlags); got != tc.want {
			t.Errorf("BoolFlagEnabledWith(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

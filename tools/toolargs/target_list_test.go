package toolargs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReadTargetLinesRegularFileAndStdin(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "targets.txt")
	longTarget := "https://example.com/" + strings.Repeat("a", 80<<10)
	content := "# comment\n\n  https://a.example  \n" + longTarget + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := ReadTargetLines(t.Context(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://a.example", longTarget}
	if !slices.Equal(got, want) {
		t.Fatalf("got %d lines, want %d", len(got), len(want))
	}

	for _, name := range []string{"-", "/dev/stdin", "/dev/fd/0", "/proc/self/fd/0"} {
		gotStdin, err := ReadTargetLines(t.Context(), name, strings.NewReader("# skip\n10.0.0.1\n10.0.0.2\n"))
		if err != nil {
			t.Fatalf("ReadTargetLines(%q): %v", name, err)
		}
		if !slices.Equal(gotStdin, []string{"10.0.0.1", "10.0.0.2"}) {
			t.Fatalf("ReadTargetLines(%q) = %q", name, gotStdin)
		}
	}

	// Standard output streams must never be opened for reading.
	for _, outName := range []string{"/dev/stdout", "/dev/stderr", "/dev/fd/1", "/dev/fd/2", "/proc/self/fd/1", "/proc/self/fd/2"} {
		if _, err := OpenInput(t.Context(), outName, strings.NewReader("ignored")); err == nil {
			t.Fatalf("OpenInput(%q) unexpectedly succeeded", outName)
		}
	}
}

func TestReadTargetLinesFDPipeEOFAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/dev/fd pipe paths are Unix-only")
	}

	t.Run("eof", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		go func() {
			_, _ = w.WriteString("# head\n192.0.2.1\n192.0.2.2\n")
			_ = w.Close()
		}()
		fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
		got, err := ReadTargetLines(t.Context(), fdPath, nil)
		if err != nil {
			t.Fatalf("ReadTargetLines(%s): %v", fdPath, err)
		}
		if !slices.Equal(got, []string{"192.0.2.1", "192.0.2.2"}) {
			t.Fatalf("got %q, want [192.0.2.1 192.0.2.2]", got)
		}
	})

	t.Run("cancel_unblocks_blocked_pipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()

		ctx, cancel := context.WithCancel(t.Context())
		fdPath := fmt.Sprintf("/dev/fd/%d", r.Fd())
		errCh := make(chan error, 1)
		go func() {
			_, rerr := ReadTargetLines(ctx, fdPath, nil)
			errCh <- rerr
		}()

		time.Sleep(50 * time.Millisecond)
		started := time.Now()
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Fatalf("cancel took %s", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ReadTargetLines did not unblock on ctx cancel for /dev/fd pipe")
		}
	})

	t.Run("read_input_bytes_pipe_and_cancel", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		go func() {
			_, _ = w.Write([]byte("raw\x00bytes\n"))
			_ = w.Close()
		}()
		got, err := ReadInputBytes(t.Context(), fmt.Sprintf("/dev/fd/%d", r.Fd()), nil)
		if err != nil || string(got) != "raw\x00bytes\n" {
			t.Fatalf("ReadInputBytes = %q err=%v", got, err)
		}

		r2, w2, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		defer w2.Close()
		ctx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, rerr := ReadInputBytes(ctx, fmt.Sprintf("/dev/fd/%d", r2.Fd()), nil)
			errCh <- rerr
		}()
		time.Sleep(50 * time.Millisecond)
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadInputBytes cancel err = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ReadInputBytes did not unblock on ctx cancel")
		}
	})
}

func TestResolvePathAndExistingPaths(t *testing.T) {
	dir := t.TempDir()
	for _, untouched := range []string{"-", "/dev/stdin", "/dev/fd/63", "/proc/self/fd/63"} {
		if got := ResolvePath(untouched, dir); got != untouched {
			t.Fatalf("ResolvePath(%q) = %q, want unchanged", untouched, got)
		}
	}
	if got := ResolvePath("sub/list.txt", dir); got != filepath.Join(dir, "sub/list.txt") {
		t.Fatalf("ResolvePath(relative) = %q", got)
	}

	// ResolveRelativeExistingPaths must resolve existing files while preserving URLs/hosts/headers,
	// skipping values of other flags, and stopping at "--".
	existingFile := filepath.Join(dir, "urls.txt")
	if err := os.WriteFile(existingFile, []byte("https://a.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dualFlags := map[string]bool{"-list": true, "-u": true, "-H": true}
	dualValFlags := map[string]bool{"-list": true, "-u": true, "-H": true, "-s": true}
	resolved := ResolveRelativeExistingPaths(
		[]string{"-s", "-u", "-list", "https://example.com", "-u", "urls.txt", "-list=example.com", "-H", "X-Test: 1", "--", "-u", "urls.txt"},
		dualFlags,
		dualValFlags,
		dir,
	)
	wantResolved := []string{"-s", "-u", "-list", "https://example.com", "-u", existingFile, "-list=example.com", "-H", "X-Test: 1", "--", "-u", "urls.txt"}
	if !slices.Equal(resolved, wantResolved) {
		t.Fatalf("ResolveRelativeExistingPaths = %q, want %q", resolved, wantResolved)
	}
}

func TestOpenOutputStreamsAndFDAllowlist(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	for _, p := range []string{"-", "/dev/stdout", "/dev/./stdout", "/dev/fd/1", "/proc/self/fd/1"} {
		w, err := OpenOutput(t.Context(), p, false, &outBuf, &errBuf)
		if err != nil {
			t.Fatalf("OpenOutput(%q): %v", p, err)
		}
		if _, err := io.WriteString(w, "O"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"/dev/stderr", "/dev/fd/2", "/proc/self/fd/2"} {
		w, err := OpenOutput(t.Context(), p, false, &outBuf, &errBuf)
		if err != nil {
			t.Fatalf("OpenOutput(%q): %v", p, err)
		}
		if _, err := io.WriteString(w, "E"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if outBuf.String() != "OOOOO" || errBuf.String() != "EEE" {
		t.Fatalf("std output routing mismatch: out=%q err=%q", outBuf.String(), errBuf.String())
	}
	for _, inPath := range []string{"/dev/stdin", "/dev/fd/0", "/proc/self/fd/0"} {
		if _, err := OpenOutput(t.Context(), inPath, false, &outBuf, &errBuf); err == nil {
			t.Fatalf("OpenOutput(%q) unexpectedly succeeded", inPath)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	// Unforwarded FDs must be rejected when WithAllowedFDs guard is installed.
	guarded := WithAllowedFDs(t.Context(), nil)
	if _, err := OpenInput(guarded, fmt.Sprintf("/dev/fd/%d", r.Fd()), nil); err == nil {
		t.Fatal("OpenInput allowed unforwarded host FD under bridge allowlist")
	}
	if _, err := OpenOutput(guarded, fmt.Sprintf("/dev/fd/%d", w.Fd()), false, &outBuf, &errBuf); err == nil {
		t.Fatal("OpenOutput allowed unforwarded host FD under bridge allowlist")
	}

	// Wrong access direction must be rejected immediately.
	allowedWrite := WithAllowedFDs(t.Context(), []int{int(w.Fd())})
	if _, err := OpenInput(allowedWrite, fmt.Sprintf("/dev/fd/%d", w.Fd()), nil); err == nil {
		t.Fatal("OpenInput accepted write-only pipe FD")
	}
	allowedRead := WithAllowedFDs(t.Context(), []int{int(r.Fd())})
	if _, err := OpenOutput(allowedRead, fmt.Sprintf("/dev/fd/%d", r.Fd()), false, &outBuf, &errBuf); err == nil {
		t.Fatal("OpenOutput accepted read-only pipe FD")
	}

	// Forwarded write-only pipe FD succeeds (no macOS O_RDWR EACCES).
	outWriter, err := OpenOutput(allowedWrite, fmt.Sprintf("/dev/fd/%d", w.Fd()), false, &outBuf, &errBuf)
	if err != nil {
		t.Fatalf("OpenOutput on write-only pipe failed: %v", err)
	}
	gotCh := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		gotCh <- string(data)
	}()
	if _, err := io.WriteString(outWriter, "via-procsub-out"); err != nil {
		t.Fatal(err)
	}
	_ = outWriter.Close()
	_ = w.Close()
	if got := <-gotCh; got != "via-procsub-out" {
		t.Fatalf("write-pipe data = %q, want via-procsub-out", got)
	}
}

func TestMaterializeStreamFlagsPreservesOrderAndDeduplicatesStdin(t *testing.T) {
	flags := map[string]StreamFlagSpec{
		"-l":             {Mode: StreamFlagLines, Target: true},
		"--exclude-file": {Mode: StreamFlagLines},
		"-j":             {Mode: StreamFlagBytes, Target: true},
	}
	valueFlags := map[string]bool{"-l": true, "--exclude-file": true, "-j": true, "-p": true}
	mat, err := MaterializeStreamFlags(t.Context(), []string{"-l", "-", "-l", "real.txt", "--exclude-file=/dev/fd/0", "--", "-l", "-"}, flags, valueFlags, strings.NewReader("# hdr\n10.0.0.1\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer mat.Cleanup()
	if mat.AllTargetsEmpty() || mat.Count != 2 || mat.TargetCount != 1 || mat.NonEmptyTargets != 1 {
		t.Fatalf("unexpected materialized state: count=%d targets=%d/%d args=%q", mat.Count, mat.NonEmptyTargets, mat.TargetCount, mat.Args)
	}
	// First -l was replaced in-place BEFORE "-l real.txt" so real.txt stays last,
	// and tokens after "--" remain verbatim.
	if len(mat.Args) != 8 || mat.Args[0] != "-l" || mat.Args[2] != "-l" || mat.Args[3] != "real.txt" || !strings.HasPrefix(mat.Args[4], "--exclude-file=") || !slices.Equal(mat.Args[5:], []string{"--", "-l", "-"}) {
		t.Fatalf("flag ordering not preserved: %q", mat.Args)
	}
	firstBytes, err := os.ReadFile(mat.Args[1])
	if err != nil || string(firstBytes) != "10.0.0.1\n" {
		t.Fatalf("first temp file = %q err=%v", firstBytes, err)
	}
	secondPath := strings.TrimPrefix(mat.Args[4], "--exclude-file=")
	secondBytes, err := os.ReadFile(secondPath)
	if err != nil || string(secondBytes) != "10.0.0.1\n" {
		t.Fatalf("deduplicated stdin temp file = %q err=%v", secondBytes, err)
	}
	mat.Cleanup()
	if _, err := os.Stat(mat.Args[1]); !os.IsNotExist(err) {
		t.Fatalf("temp file not cleaned up: %s", mat.Args[1])
	}

	// Empty stdin target sets AllTargetsEmpty=true and omits the flag.
	emptyMat, err := MaterializeStreamFlags(t.Context(), []string{"-l", "-", "-p", "80"}, flags, valueFlags, strings.NewReader("# only comment\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer emptyMat.Cleanup()
	if !emptyMat.AllTargetsEmpty() || !slices.Equal(emptyMat.Args, []string{"-p", "80"}) {
		t.Fatalf("empty materialize = empty=%v args=%q", emptyMat.AllTargetsEmpty(), emptyMat.Args)
	}
}

func TestMaterializeStreamFlagsTargetVsAuxiliaryEmptyAndObfuscatedFD(t *testing.T) {
	specs := map[string]StreamFlagSpec{
		"-I": {Mode: StreamFlagLines, Target: true},
		"-U": {Mode: StreamFlagLines, Target: false},
		"-c": {Mode: StreamFlagBytes, Suffix: ".yaml"},
	}
	valueFlags := map[string]bool{"-I": true, "-U": true, "-c": true, "-p": true}

	// Empty target stream omits -I and reports AllTargetsEmpty even when auxiliary -U is also present.
	mat, err := MaterializeStreamFlags(t.Context(), []string{"-I", "-", "-U", "-"}, specs, valueFlags, strings.NewReader("# empty\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer mat.Cleanup()
	if !mat.AllTargetsEmpty() {
		t.Fatalf("expected AllTargetsEmpty=true, got targets=%d/%d", mat.NonEmptyTargets, mat.TargetCount)
	}
	// Auxiliary -U MUST stay present pointing to a 0-byte temp file (never omitted!).
	if len(mat.Args) != 2 || mat.Args[0] != "-U" {
		t.Fatalf("empty auxiliary -U should stay materialized, got %q", mat.Args)
	}
	auxData, err := os.ReadFile(mat.Args[1])
	if err != nil || len(auxData) != 0 {
		t.Fatalf("empty auxiliary temp file = %q err=%v", auxData, err)
	}

	// Suffix is preserved for extension-sensitive config loaders.
	matCfg, err := MaterializeStreamFlags(t.Context(), []string{"-c", "-"}, specs, valueFlags, strings.NewReader("key: val\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer matCfg.Cleanup()
	if len(matCfg.Args) != 2 || !strings.HasSuffix(matCfg.Args[1], ".yaml") {
		t.Fatalf("suffix not preserved: %q", matCfg.Args)
	}

	// Obfuscated FD paths (/dev/./fd/4, /proc/<pid>/fd/4, /proc/thread-self/fd/4) must be blocked by allowlist.
	guarded := WithAllowedFDs(t.Context(), nil)
	for _, obfuscated := range []string{
		"/dev/./fd/4",
		"/dev//fd/4",
		"/proc/self/./fd/4",
		"/proc/thread-self/fd/4",
		fmt.Sprintf("/proc/%d/fd/4", os.Getpid()),
	} {
		if fd, ok := ParseFDPath(obfuscated); !ok || fd != 4 {
			t.Fatalf("ParseFDPath(%q) = (%d, %v), want (4, true)", obfuscated, fd, ok)
		}
		if err := ValidateFileFlags(guarded, []string{"-f", obfuscated}, map[string]bool{"-f": true}, map[string]bool{"-f": true}); err == nil {
			t.Fatalf("ValidateFileFlags allowed obfuscated unforwarded FD %q", obfuscated)
		}
	}
}

func TestFlagHelpersRespectValueFlagsDoubleDashAndShortClusters(t *testing.T) {
	valueFlags := map[string]bool{"-p": true, "-f": true, "-l": true, "-w": true}
	boolShorts := map[rune]bool{'e': true, 'v': true, 'L': true, 'W': true, 'h': true}
	expand := map[rune][]string{'L': {"-l", "-"}, 'W': {"-w", "-"}}

	// HasHelpFlag ignores values of valueFlags and tokens after "--".
	if HasHelpFlag([]string{"-p", "-h"}, valueFlags) {
		t.Fatal("HasHelpFlag misclassified password '-h' as help flag")
	}
	if HasHelpFlag([]string{"--", "-h"}, valueFlags) {
		t.Fatal("HasHelpFlag scanned past '--'")
	}
	if !HasHelpFlag([]string{"-p", "secret", "--help"}, valueFlags) {
		t.Fatal("HasHelpFlag missed real --help")
	}

	// ExpandGoFlagsShortArgs splits valid clusters and expansions while leaving malformed forms & values intact.
	got := ExpandGoFlagsShortArgs(
		[]string{"-eL", "-evW", "-f/dev/stdout", "-p", "-eL", "-ef", "out.txt", "-ef=out2.txt", "-efOO", "-L=garbage", "-L=", "--", "-eL"},
		boolShorts,
		valueFlags,
		expand,
	)
	want := []string{
		"-e", "-l", "-",
		"-e", "-v", "-w", "-",
		"-f", "/dev/stdout",
		"-p", "-eL",
		"-e", "-f", "out.txt",
		"-e", "-f=out2.txt",
		"-efOO",
		"-L=garbage",
		"-L=",
		"--", "-eL",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExpandGoFlagsShortArgs = %q\nwant %q", got, want)
	}

	// BoolFlagEnabledWith follows last-flag-wins semantics and handles =bool & attached short value flags.
	jsonTargets := map[string]bool{"-j": true, "--json": true}
	if BoolFlagEnabledWith([]string{"-j", "--json=false"}, jsonTargets, valueFlags) {
		t.Fatal("BoolFlagEnabledWith ignored trailing --json=false")
	}
	if !BoolFlagEnabledWith([]string{"--json=false", "-j"}, jsonTargets, valueFlags) {
		t.Fatal("BoolFlagEnabledWith ignored trailing -j")
	}
	if BoolFlagEnabledWith([]string{"-j=false"}, jsonTargets, valueFlags) {
		t.Fatal("BoolFlagEnabledWith misread -j=false as true")
	}
	if BoolFlagEnabledWith([]string{"-p-j"}, jsonTargets, valueFlags) {
		t.Fatal("BoolFlagEnabledWith misread attached short value -p-j as -j")
	}

	// HasAnyFlag treats attached short value flags with '=' as the short flag, not the full left side.
	uTargets := map[string]bool{"-u": true}
	if !HasAnyFlag([]string{"-uhttp://host/?a=1"}, uTargets, map[string]bool{"-u": true}) {
		t.Fatal("HasAnyFlag missed attached short flag -uhttp://host/?a=1")
	}
	if HasAnyFlag([]string{"-p", "-u"}, uTargets, map[string]bool{"-p": true, "-u": true}) {
		t.Fatal("HasAnyFlag misread value of -p as -u")
	}

	// NormalizeFlags skips values after clustered short value flags (e.g. -je -timeout)
	// without skipping the next arg after an attached short value (-uhttp://...).
	normValueFlags := map[string]bool{"-e": true, "-u": true, "--timeout": true}
	normAliases := map[string]string{"-to": "-timeout"}
	normKnown := map[string]struct{}{"-timeout": {}}
	normGot := NormalizeFlags(
		[]string{"-je", "-timeout", "-uhttp://example.com", "-to", "5"},
		normKnown, normAliases, normValueFlags,
	)
	normWant := []string{"-je", "-timeout", "-uhttp://example.com", "--timeout", "5"}
	if !slices.Equal(normGot, normWant) {
		t.Fatalf("NormalizeFlags = %q, want %q", normGot, normWant)
	}
}

func TestCacheStdinAndWhitespaceOnlyAuxiliaryStreamBytes(t *testing.T) {
	cached := CacheStdin(strings.NewReader("alpha\nbeta\n"))
	first, err := ReadInputBytes(t.Context(), "-", cached)
	if err != nil || string(first) != "alpha\nbeta\n" {
		t.Fatalf("first ReadInputBytes = %q err=%v", first, err)
	}
	second, err := ReadTargetLines(t.Context(), "/dev/stdin", cached)
	if err != nil || !slices.Equal(second, []string{"alpha", "beta"}) {
		t.Fatalf("second ReadTargetLines = %q err=%v", second, err)
	}

	// Whitespace-only auxiliary StreamFlagBytes must keep its exact bytes verbatim
	// instead of being truncated to 0 bytes.
	specs := map[string]StreamFlagSpec{
		"-f": {Mode: StreamFlagBytes, Target: false},
	}
	mat, err := MaterializeStreamFlags(t.Context(), []string{"-f", "-"}, specs, map[string]bool{"-f": true}, strings.NewReader(" \t\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer mat.Cleanup()
	if len(mat.Args) != 2 || mat.Args[0] != "-f" {
		t.Fatalf("unexpected materialized args: %q", mat.Args)
	}
	data, err := os.ReadFile(mat.Args[1])
	if err != nil || string(data) != " \t\n" {
		t.Fatalf("auxiliary StreamFlagBytes = %q err=%v, want verbatim whitespace", data, err)
	}

	// Extended Linux /proc variants (/proc/.../task/<tid>/fd/N and /proc/.../root/...).
	for _, p := range []string{
		"/proc/self/task/12345/fd/4",
		"/proc/thread-self/task/7/fd/4",
		fmt.Sprintf("/proc/%d/task/99/fd/4", os.Getpid()),
		"/proc/self/root/dev/fd/4",
		"/proc/self/task/12/root/dev/fd/4",
		"/proc/self/root/proc/self/fd/4",
	} {
		if fd, ok := ParseFDPath(p); !ok || fd != 4 {
			t.Fatalf("ParseFDPath(%q) = (%d, %v), want (4, true)", p, fd, ok)
		}
	}
	if !IsStdinPath("/proc/self/root/dev/stdin") {
		t.Fatal("IsStdinPath missed /proc/self/root/dev/stdin")
	}
}

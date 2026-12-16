package toolargs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxTargetLineBytes = 1 << 20

var (
	errUnforwardedFD  = errors.New("file descriptor is not forwarded to this execution")
	errDirectOSStream = errors.New("direct OS stream or file descriptor path is not supported by this flag")
)

type allowedFDsKey struct{}

// WithAllowedFDs restricts /dev/fd/N and /proc/self/fd/N opens (N >= 3) within
// ctx to the explicit host file descriptors forwarded for one bridge call.
// Passing an empty slice still installs the guard so unforwarded shim FD paths
// can never touch the host process's own file descriptor table.
func WithAllowedFDs(ctx context.Context, fds []int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	allowed := make(map[int]struct{}, len(fds))
	for _, fd := range fds {
		allowed[fd] = struct{}{}
	}
	return context.WithValue(ctx, allowedFDsKey{}, allowed)
}

// IsFDAllowed reports whether fd (>= 3) may be opened under ctx.
// Direct in-process callers without a bridge FD allowlist are allowed.
func IsFDAllowed(ctx context.Context, fd int) bool {
	if ctx == nil {
		return true
	}
	allowed, ok := ctx.Value(allowedFDsKey{}).(map[int]struct{})
	if !ok {
		return true
	}
	_, exists := allowed[fd]
	return exists
}

type streamPathKind uint8

const (
	streamPathRegular streamPathKind = iota
	streamPathStdin
	streamPathStdout
	streamPathStderr
	streamPathFD
	streamPathFDTraversal
	streamPathFIFO
)

func cleanDevicePath(value string) string {
	if !strings.HasPrefix(value, "/") {
		return value
	}
	cleaned := path.Clean(value)
	for range 8 {
		after, ok := stripProcSelfPrefix(cleaned)
		if !ok || !strings.HasPrefix(after, "root/") {
			break
		}
		cleaned = path.Clean(strings.TrimPrefix(after, "root"))
	}
	return cleaned
}

// stripProcSelfPrefix strips "/proc/(self|thread-self|<pid>)/[task/<tid>/]" from
// an already-cleaned path and returns the remainder after the trailing slash.
func stripProcSelfPrefix(cleaned string) (string, bool) {
	rest, ok := strings.CutPrefix(cleaned, "/proc/")
	if !ok {
		return "", false
	}
	var after string
	switch {
	case strings.HasPrefix(rest, "self/"):
		after = strings.TrimPrefix(rest, "self/")
	case strings.HasPrefix(rest, "thread-self/"):
		after = strings.TrimPrefix(rest, "thread-self/")
	default:
		pidPrefix := strconv.Itoa(os.Getpid()) + "/"
		if !strings.HasPrefix(rest, pidPrefix) {
			return "", false
		}
		after = strings.TrimPrefix(rest, pidPrefix)
	}
	if taskRest, ok := strings.CutPrefix(after, "task/"); ok {
		tid, rem, found := strings.Cut(taskRest, "/")
		if !found || !isASCIIUnsigned(tid) {
			return "", false
		}
		after = rem
	}
	return after, true
}

func isASCIIUnsigned(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseFDPrefix(cleaned string) (fd int, hasSubpath bool, ok bool) {
	var rest string
	if strings.HasPrefix(cleaned, "/dev/fd/") {
		rest = strings.TrimPrefix(cleaned, "/dev/fd/")
	} else if after, matched := stripProcSelfPrefix(cleaned); matched && strings.HasPrefix(after, "fd/") {
		rest = strings.TrimPrefix(after, "fd/")
	} else {
		return -1, false, false
	}
	numStr, _, hasSlash := strings.Cut(rest, "/")
	if !isASCIIUnsigned(numStr) {
		return -1, false, false
	}
	n, err := strconv.Atoi(numStr)
	if err != nil || n < 0 {
		return -1, false, false
	}
	return n, hasSlash, true
}

// ParseFDPath parses /dev/fd/N, /proc/self/fd/N, /proc/thread-self/fd/N,
// /proc/<pid>/fd/N, /proc/.../task/<tid>/fd/N, or /proc/.../root/... equivalents
// (for the current host PID) into a non-negative descriptor number, normalizing
// redundant slashes and dot segments so obfuscated paths cannot bypass FD
// allowlist checks.
func ParseFDPath(value string) (int, bool) {
	n, hasSubpath, ok := parseFDPrefix(cleanDevicePath(value))
	if !ok || hasSubpath {
		return -1, false
	}
	return n, true
}

func classifyLexicalStreamPath(value string, allowBareDash bool) (streamPathKind, int) {
	if allowBareDash && value == "-" {
		return streamPathStdin, 0
	}
	cleaned := cleanDevicePath(value)
	switch cleaned {
	case "/dev/stdin":
		return streamPathStdin, 0
	case "/dev/stdout":
		return streamPathStdout, 1
	case "/dev/stderr":
		return streamPathStderr, 2
	}
	if strings.HasPrefix(cleaned, "/dev/stdin/") || strings.HasPrefix(cleaned, "/dev/stdout/") || strings.HasPrefix(cleaned, "/dev/stderr/") {
		return streamPathFDTraversal, -1
	}
	if fd, hasSubpath, ok := parseFDPrefix(cleaned); ok {
		if hasSubpath {
			return streamPathFDTraversal, fd
		}
		switch fd {
		case 0:
			return streamPathStdin, 0
		case 1:
			return streamPathStdout, 1
		case 2:
			return streamPathStderr, 2
		default:
			return streamPathFD, fd
		}
	}
	return streamPathRegular, -1
}

func inspectPath(value string, allowBareDash bool) (streamPathKind, int, error) {
	if value == "" {
		return streamPathRegular, -1, nil
	}
	if kind, fd := classifyLexicalStreamPath(value, allowBareDash); kind != streamPathRegular {
		return kind, fd, nil
	}
	return inspectDiskPath(value)
}

// IsStdinPath reports whether value names standard input ("-", "/dev/stdin",
// "/dev/fd/0", or "/proc/self/fd/0").
func IsStdinPath(value string) bool {
	kind, _ := classifyLexicalStreamPath(value, true)
	return kind == streamPathStdin
}

// IsStdoutPath reports whether value resolves (lexically or via symlinks) to
// standard output ("/dev/stdout", "/dev/fd/1", or "/proc/self/fd/1").
func IsStdoutPath(value string) bool {
	kind, _, err := inspectPath(value, false)
	return err == nil && kind == streamPathStdout
}

// IsStderrPath reports whether value names standard error ("/dev/stderr",
// "/dev/fd/2", or "/proc/self/fd/2").
func IsStderrPath(value string) bool {
	kind, _ := classifyLexicalStreamPath(value, false)
	return kind == streamPathStderr
}

// IsStreamListPath reports whether value lexically names a standard stream or
// file descriptor path rather than a regular filesystem path.
func IsStreamListPath(value string) bool {
	kind, _ := classifyLexicalStreamPath(value, true)
	return kind != streamPathRegular
}

// IsStreamInputPath reports whether value resolves (lexically, via relative
// path traversal, or through symlinks) to a standard stream, file descriptor
// path, or named pipe (FIFO). It also returns true on symlink-loop errors so
// callers route through OpenInput and surface the error cleanly.
func IsStreamInputPath(value string, allowBareDash bool) bool {
	kind, _, err := inspectPath(value, allowBareDash)
	return err != nil || kind != streamPathRegular
}

// ValidateNonStreamPath rejects standard-stream, /dev/fd/N, and named pipe
// paths (including bare "-", relative traversals, and symlinks) for arguments
// that require a regular filesystem path (such as SDK output files or directory
// walks). Unforwarded bridge FDs report errUnforwardedFD.
func ValidateNonStreamPath(ctx context.Context, path string) error {
	kind, fd, err := inspectPath(path, true)
	if err != nil {
		return err
	}
	switch kind {
	case streamPathRegular:
		return nil
	case streamPathFD, streamPathFDTraversal:
		if fd >= 3 && !IsFDAllowed(ctx, fd) {
			return &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return &os.PathError{Op: "open", Path: path, Err: errDirectOSStream}
	default:
		return &os.PathError{Op: "open", Path: path, Err: errDirectOSStream}
	}
}

// ValidateDevicePath rejects OS standard-stream, /dev/fd/N, and named pipe
// device paths (including relative traversals and symlinks) while allowing
// bare "-" (useful for dual-purpose flags where "-" may be a literal value).
func ValidateDevicePath(ctx context.Context, path string) error {
	if path == "-" {
		return nil
	}
	return ValidateNonStreamPath(ctx, path)
}

// ValidateOutputPath verifies that path is allowed for toolargs.OpenOutput:
// empty, "-", stdout/stderr paths, allowed forwarded FDs, regular files, and
// FIFOs are permitted, while stdin paths and unforwarded FDs (including via
// relative traversals or symlinks) are rejected.
func ValidateOutputPath(ctx context.Context, path string) error {
	if path == "" || path == "-" {
		return nil
	}
	kind, fd, err := inspectPath(path, false)
	if err != nil {
		return err
	}
	switch kind {
	case streamPathStdin:
		return &os.PathError{Op: "open", Path: path, Err: errors.New("cannot write to stdin")}
	case streamPathFD:
		if fd >= 3 && !IsFDAllowed(ctx, fd) {
			return &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return nil
	case streamPathFDTraversal:
		if fd >= 3 && !IsFDAllowed(ctx, fd) {
			return &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return &os.PathError{Op: "open", Path: path, Err: errDirectOSStream}
	default:
		return nil
	}
}

// ValidateFileFlags verifies that none of the specified flags carry a direct OS
// stream or file descriptor path. It stops at "--" and skips values of flags
// listed in valueFlags.
func ValidateFileFlags(ctx context.Context, args []string, fileFlags, valueFlags map[string]bool) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if fileFlags[key] {
				if err := ValidateNonStreamPath(ctx, val); err != nil {
					return err
				}
			}
			continue
		}
		if fileFlags[arg] && i+1 < len(args) {
			i++
			if err := ValidateNonStreamPath(ctx, args[i]); err != nil {
				return err
			}
			continue
		}
		if valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return nil
}

type contextReader interface {
	ReadContext(ctx context.Context, p []byte) (int, error)
}

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

type writeDeadliner interface {
	SetWriteDeadline(t time.Time) error
}

type stdinCache struct {
	mu     sync.Mutex
	src    io.Reader
	loaded bool
	data   []byte
}

// CacheStdin wraps stdin so repeated OpenInput calls for stdin paths within one
// command invocation read from the underlying stream at most once while honoring
// ctx cancellation on the initial read.
func CacheStdin(stdin io.Reader) io.Reader {
	if stdin == nil {
		return nil
	}
	if _, ok := stdin.(*stdinCache); ok {
		return stdin
	}
	return &stdinCache{src: stdin}
}

func (s *stdinCache) Read(p []byte) (int, error) {
	return s.src.Read(p)
}

func (s *stdinCache) load(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		return s.data, nil
	}
	rc := wrapStdinReader(ctx, s.src)
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	s.data = data
	s.loaded = true
	return s.data, nil
}

func wrapStdinReader(ctx context.Context, stdin io.Reader) *ctxReadCloser {
	rc := &ctxReadCloser{ctx: ctx, r: stdin}
	if ctx != nil && ctx.Err() == nil {
		if _, isCtx := stdin.(contextReader); !isCtx {
			if rd, ok := stdin.(readDeadliner); ok {
				var mu sync.Mutex
				var closed, deadlineSet bool
				rc.stop = context.AfterFunc(ctx, func() {
					mu.Lock()
					if !closed {
						deadlineSet = true
						_ = rd.SetReadDeadline(time.Unix(1, 0))
					}
					mu.Unlock()
				})
				rc.onClose = func() {
					mu.Lock()
					closed = true
					reset := deadlineSet
					mu.Unlock()
					if reset {
						_ = rd.SetReadDeadline(time.Time{})
					}
				}
			}
		}
	}
	return rc
}

// OpenInput opens path for reading: stdin paths ("-", "/dev/stdin", "/dev/fd/0",
// "/proc/self/fd/0", or symlinks to them) read from stdin with context
// cancellation, stdout/stderr paths are rejected, forwarded process-substitution
// FD paths ("/dev/fd/N", "/proc/.../fd/N" with N >= 3) open via context-cancelable
// non-blocking pipe I/O on Unix after checking the bridge FD allowlist, named
// pipes (FIFOs) open non-blocking with cancelable writer wait, and regular paths
// open as files. Callers must Close the returned ReadCloser.
func OpenInput(ctx context.Context, path string, stdin io.Reader) (io.ReadCloser, error) {
	kind, fd, err := inspectPath(path, true)
	if err != nil {
		return nil, err
	}
	switch kind {
	case streamPathStdin:
		if stdin == nil {
			return nil, fmt.Errorf("stdin is unavailable for %q input", path)
		}
		if sc, ok := stdin.(*stdinCache); ok {
			data, err := sc.load(ctx)
			if err != nil {
				return nil, err
			}
			return &ctxReadCloser{ctx: ctx, r: bytes.NewReader(data)}, nil
		}
		return wrapStdinReader(ctx, stdin), nil
	case streamPathStdout, streamPathStderr:
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("cannot read from output stream")}
	case streamPathFD:
		if !IsFDAllowed(ctx, fd) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return openInputFD(ctx, fd, path)
	case streamPathFDTraversal:
		if fd >= 3 && !IsFDAllowed(ctx, fd) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: errDirectOSStream}
	default:
		return openDiskInput(ctx, path)
	}
}

// OpenOutput opens path for writing: "-" and stdout/stderr paths (including
// symlinks) route to the execution's stdout/stderr writers (without closing
// them), stdin paths are rejected, forwarded write-end process-substitution FD
// paths (>(cmd)) open write-only with non-blocking context cancellation on Unix
// after checking the bridge FD allowlist, named pipes (FIFOs) open non-blocking
// with cancelable reader wait, and regular paths return an *os.File opened with
// O_WRONLY|O_CREATE.
func OpenOutput(ctx context.Context, path string, appendMode bool, stdout, stderr io.Writer) (io.WriteCloser, error) {
	if path == "-" {
		if stdout == nil {
			return nil, fmt.Errorf("stdout is unavailable for %q output", path)
		}
		return nopWriteCloser{w: stdout}, nil
	}
	kind, fd, err := inspectPath(path, false)
	if err != nil {
		return nil, err
	}
	switch kind {
	case streamPathStdout:
		if stdout == nil {
			return nil, fmt.Errorf("stdout is unavailable for %q output", path)
		}
		return nopWriteCloser{w: stdout}, nil
	case streamPathStderr:
		if stderr == nil {
			return nil, fmt.Errorf("stderr is unavailable for %q output", path)
		}
		return nopWriteCloser{w: stderr}, nil
	case streamPathStdin:
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("cannot write to stdin")}
	case streamPathFD:
		if !IsFDAllowed(ctx, fd) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return openOutputFD(ctx, fd, path)
	case streamPathFDTraversal:
		if fd >= 3 && !IsFDAllowed(ctx, fd) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: errDirectOSStream}
	default:
		return openDiskOutput(ctx, path, appendMode)
	}
}

// MaterializeInputFile reads path (regular file, stdin, or forwarded FD) via
// OpenInput into a temporary file so callers requiring seekable or repeatable
// file reads receive context-cancelable, allowlist-enforced stream input.
// Callers are responsible for removing the returned temporary file.
func MaterializeInputFile(ctx context.Context, path string, stdin io.Reader) (string, int64, error) {
	r, err := OpenInput(ctx, path, stdin)
	if err != nil {
		return "", 0, err
	}
	defer r.Close()
	tmp, err := os.CreateTemp("", "cyber-stream-input-*")
	if err != nil {
		return "", 0, fmt.Errorf("create stream input file: %w", err)
	}
	tmpPath := tmp.Name()
	n, copyErr := io.Copy(tmp, r)
	if copyErr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		if ctx != nil && ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		return "", 0, copyErr
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("close stream input file: %w", err)
	}
	return tmpPath, n, nil
}

// ReadInputBytes reads raw bytes from path (file, stdin, or process substitution)
// while honoring ctx cancellation.
func ReadInputBytes(ctx context.Context, path string, stdin io.Reader) ([]byte, error) {
	r, err := OpenInput(ctx, path, stdin)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return data, err
}

// ReadTargetLines reads non-empty, non-comment target lines from path (file,
// stdin, or process substitution) while honoring ctx cancellation.
func ReadTargetLines(ctx context.Context, path string, stdin io.Reader) ([]string, error) {
	r, err := OpenInput(ctx, path, stdin)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	lines, err := scanTargetLines(r)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return lines, err
}

// StreamFlagMode controls how MaterializeStreamFlags serializes stream input
// into a temporary file for SDK runners that only accept filesystem paths.
type StreamFlagMode uint8

const (
	// StreamFlagBytes preserves raw input bytes verbatim (e.g. JSON or binary input).
	StreamFlagBytes StreamFlagMode = iota
	// StreamFlagLines filters blank and #-comment lines via ReadTargetLines.
	StreamFlagLines
)

// StreamFlagSpec describes how MaterializeStreamFlags handles one flag.
type StreamFlagSpec struct {
	Mode StreamFlagMode
	// Target marks a primary target/input stream flag. When a Target stream is
	// empty, its flag is omitted from Args and tracked via TargetCount /
	// NonEmptyTargets so empty pipelines can exit cleanly. Auxiliary flags
	// (Target == false, such as credential lists or dicts) materialize an empty
	// temp file so downstream SDKs never fall back to built-in defaults.
	Target bool
	// Suffix appends an optional file extension to the temporary file name
	// (e.g. ".yaml" for format-by-extension config loaders).
	Suffix string
}

// MaterializedStreams holds rewritten args and cleanup state from MaterializeStreamFlags.
type MaterializedStreams struct {
	Args            []string
	Count           int
	TargetCount     int
	NonEmptyTargets int
	Cleanup         func()
}

// AllTargetsEmpty reports whether at least one primary target stream was
// provided and every one of them yielded zero usable items.
func (m *MaterializedStreams) AllTargetsEmpty() bool {
	return m != nil && m.TargetCount > 0 && m.NonEmptyTargets == 0
}

// MaterializeStreamFlags replaces occurrences of flags whose value is a stream
// path ("-", "/dev/stdin", "/dev/fd/N", "/proc/self/fd/N", symlinks to them, or
// named pipes) in-place with temporary files so SDKs requiring regular files
// receive context-cancelable, allowlist-checked stream input while preserving
// exact flag ordering. It stops at "--" and skips values of other flags listed
// in valueFlags.
func MaterializeStreamFlags(ctx context.Context, args []string, flags map[string]StreamFlagSpec, valueFlags map[string]bool, stdin io.Reader) (*MaterializedStreams, error) {
	var tmpFiles []string
	cleanup := func() {
		for _, p := range tmpFiles {
			_ = os.Remove(p)
		}
	}
	stdin = CacheStdin(stdin)

	out := make([]string, 0, len(args))
	count := 0
	targetCount := 0
	nonEmptyTargets := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		var flagName, val string
		var spec StreamFlagSpec
		var inlineEq, matched bool
		if key, v, ok := strings.Cut(arg, "="); ok {
			if s, exists := flags[key]; exists && IsStreamInputPath(v, true) {
				flagName, val, spec, inlineEq, matched = key, v, s, true, true
			}
		} else if s, exists := flags[arg]; exists && i+1 < len(args) && IsStreamInputPath(args[i+1], true) {
			flagName, val, spec, matched = arg, args[i+1], s, true
			i++
		}
		if !matched {
			out = append(out, arg)
			if valueFlags[arg] && i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		count++
		if spec.Target {
			targetCount++
		}

		var content []byte
		var isEmpty bool
		if spec.Mode == StreamFlagLines {
			lines, err := ReadTargetLines(ctx, val, stdin)
			if err != nil {
				cleanup()
				return nil, err
			}
			if len(lines) == 0 {
				isEmpty = true
			} else {
				content = []byte(strings.Join(lines, "\n") + "\n")
			}
		} else {
			raw, err := ReadInputBytes(ctx, val, stdin)
			if err != nil {
				cleanup()
				return nil, err
			}
			content = raw
			isEmpty = len(bytes.TrimSpace(raw)) == 0
		}

		if isEmpty && spec.Target {
			continue
		}

		tmpPath, err := writeStreamTempFile(content, spec.Suffix)
		if err != nil {
			cleanup()
			return nil, err
		}
		tmpFiles = append(tmpFiles, tmpPath)
		if spec.Target {
			nonEmptyTargets++
		}
		if inlineEq {
			out = append(out, flagName+"="+tmpPath)
		} else {
			out = append(out, flagName, tmpPath)
		}
	}

	return &MaterializedStreams{
		Args:            out,
		Count:           count,
		TargetCount:     targetCount,
		NonEmptyTargets: nonEmptyTargets,
		Cleanup:         cleanup,
	}, nil
}

func writeStreamTempFile(content []byte, suffix string) (string, error) {
	tmp, err := os.CreateTemp("", "cyber-stream-input-*"+suffix)
	if err != nil {
		return "", fmt.Errorf("create stream input file: %w", err)
	}
	path := tmp.Name()
	if len(content) > 0 {
		if _, err := tmp.Write(content); err != nil {
			_ = tmp.Close()
			_ = os.Remove(path)
			return "", fmt.Errorf("write stream input file: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close stream input file: %w", err)
	}
	return path, nil
}

type ctxReadCloser struct {
	ctx     context.Context
	r       io.Reader
	closer  io.Closer
	stop    func() bool
	onClose func()
}

func (c *ctxReadCloser) Read(p []byte) (int, error) {
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		if cr, ok := c.r.(contextReader); ok {
			return cr.ReadContext(c.ctx, p)
		}
	}
	n, err := c.r.Read(p)
	if err != nil && c.ctx != nil && c.ctx.Err() != nil {
		return n, c.ctx.Err()
	}
	return n, err
}

func (c *ctxReadCloser) Close() error {
	if c.stop != nil {
		c.stop()
	}
	if c.onClose != nil {
		c.onClose()
	}
	if c.closer != nil {
		return c.closer.Close()
	}
	return nil
}

type ctxWriteCloser struct {
	ctx    context.Context
	w      io.Writer
	closer io.Closer
	stop   func() bool
}

func (c *ctxWriteCloser) Write(p []byte) (int, error) {
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := c.w.Write(p)
	if err != nil && c.ctx != nil && c.ctx.Err() != nil {
		return n, c.ctx.Err()
	}
	return n, err
}

func (c *ctxWriteCloser) SetWriteDeadline(t time.Time) error {
	if wd, ok := c.w.(writeDeadliner); ok {
		return wd.SetWriteDeadline(t)
	}
	return nil
}

func (c *ctxWriteCloser) Close() error {
	if c.stop != nil {
		c.stop()
	}
	if c.closer != nil {
		return c.closer.Close()
	}
	return nil
}

type nopWriteCloser struct {
	w io.Writer
}

func (n nopWriteCloser) Write(p []byte) (int, error) { return n.w.Write(p) }
func (n nopWriteCloser) SetWriteDeadline(t time.Time) error {
	if wd, ok := n.w.(writeDeadliner); ok {
		return wd.SetWriteDeadline(t)
	}
	return nil
}
func (nopWriteCloser) Close() error { return nil }

func scanTargetLines(r io.Reader) ([]string, error) {
	var lines []string
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxTargetLineBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	return lines, scanner.Err()
}

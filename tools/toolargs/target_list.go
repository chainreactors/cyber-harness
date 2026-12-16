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

func cleanDevicePath(value string) string {
	if !strings.HasPrefix(value, "/") {
		return value
	}
	return path.Clean(value)
}

// ParseFDPath parses /dev/fd/N, /proc/self/fd/N, /proc/thread-self/fd/N, or
// /proc/<pid>/fd/N (for the current host PID) into a non-negative descriptor
// number, normalizing redundant slashes and dot segments so obfuscated paths
// such as /dev/./fd/4 cannot bypass FD allowlist checks.
func ParseFDPath(value string) (int, bool) {
	cleaned := cleanDevicePath(value)
	var rest string
	switch {
	case strings.HasPrefix(cleaned, "/dev/fd/"):
		rest = strings.TrimPrefix(cleaned, "/dev/fd/")
	case strings.HasPrefix(cleaned, "/proc/self/fd/"):
		rest = strings.TrimPrefix(cleaned, "/proc/self/fd/")
	case strings.HasPrefix(cleaned, "/proc/thread-self/fd/"):
		rest = strings.TrimPrefix(cleaned, "/proc/thread-self/fd/")
	case strings.HasPrefix(cleaned, "/proc/"):
		pidPrefix := "/proc/" + strconv.Itoa(os.Getpid()) + "/fd/"
		if !strings.HasPrefix(cleaned, pidPrefix) {
			return -1, false
		}
		rest = strings.TrimPrefix(cleaned, pidPrefix)
	default:
		return -1, false
	}
	if rest == "" {
		return -1, false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return -1, false
		}
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return -1, false
	}
	return n, true
}

// IsStdinPath reports whether value names standard input ("-", "/dev/stdin",
// "/dev/fd/0", or "/proc/self/fd/0").
func IsStdinPath(value string) bool {
	if value == "-" || cleanDevicePath(value) == "/dev/stdin" {
		return true
	}
	fd, ok := ParseFDPath(value)
	return ok && fd == 0
}

// IsStdoutPath reports whether value names standard output ("/dev/stdout",
// "/dev/fd/1", or "/proc/self/fd/1").
func IsStdoutPath(value string) bool {
	if cleanDevicePath(value) == "/dev/stdout" {
		return true
	}
	fd, ok := ParseFDPath(value)
	return ok && fd == 1
}

// IsStderrPath reports whether value names standard error ("/dev/stderr",
// "/dev/fd/2", or "/proc/self/fd/2").
func IsStderrPath(value string) bool {
	if cleanDevicePath(value) == "/dev/stderr" {
		return true
	}
	fd, ok := ParseFDPath(value)
	return ok && fd == 2
}

// IsDeviceStreamPath reports whether value names an OS standard-stream or file
// descriptor device path ("/dev/stdin", "/dev/stdout", "/dev/stderr",
// "/dev/fd/N", or "/proc/self/fd/N"), excluding bare "-".
func IsDeviceStreamPath(value string) bool {
	if value == "-" {
		return false
	}
	return IsStreamListPath(value)
}

// IsStreamListPath reports whether value names a standard stream or file
// descriptor path rather than a regular filesystem path.
func IsStreamListPath(value string) bool {
	if IsStdinPath(value) || IsStdoutPath(value) || IsStderrPath(value) {
		return true
	}
	_, ok := ParseFDPath(value)
	return ok
}

// ValidateNonStreamPath rejects standard-stream and /dev/fd/N paths (including
// bare "-") for arguments that require a regular filesystem path (such as SDK
// output files or directory walks). Unforwarded bridge FDs report errUnforwardedFD.
func ValidateNonStreamPath(ctx context.Context, path string) error {
	if fd, ok := ParseFDPath(path); ok && fd >= 3 && !IsFDAllowed(ctx, fd) {
		return &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
	}
	if IsStreamListPath(path) {
		return &os.PathError{Op: "open", Path: path, Err: errDirectOSStream}
	}
	return nil
}

// ValidateDevicePath rejects OS standard-stream and /dev/fd/N device paths
// while allowing bare "-" (useful for dual-purpose flags where "-" may be a
// literal value rather than stdin).
func ValidateDevicePath(ctx context.Context, path string) error {
	if path == "-" {
		return nil
	}
	return ValidateNonStreamPath(ctx, path)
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

// OpenInput opens path for reading: stdin paths ("-", "/dev/stdin", "/dev/fd/0",
// "/proc/self/fd/0") read from stdin with context cancellation, stdout/stderr
// paths are rejected, forwarded process-substitution FD paths ("/dev/fd/N",
// "/proc/self/fd/N" with N >= 3) open via context-cancelable non-blocking pipe
// I/O on Unix after checking the bridge FD allowlist, and all other paths open
// as regular files. Callers must Close the returned ReadCloser.
func OpenInput(ctx context.Context, path string, stdin io.Reader) (io.ReadCloser, error) {
	if IsStdinPath(path) {
		if stdin == nil {
			return nil, fmt.Errorf("stdin is unavailable for %q input", path)
		}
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
		return rc, nil
	}
	if IsStdoutPath(path) || IsStderrPath(path) {
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("cannot read from output stream")}
	}
	if fd, ok := ParseFDPath(path); ok {
		if !IsFDAllowed(ctx, fd) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		f, isPipe, err := openInputFD(fd, path)
		if err != nil {
			return nil, err
		}
		var stop func() bool
		if ctx != nil && isPipe {
			stop = context.AfterFunc(ctx, func() { _ = f.Close() })
		}
		return &ctxReadCloser{ctx: ctx, r: f, closer: f, stop: stop}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &ctxReadCloser{ctx: ctx, r: f, closer: f}, nil
}

// OpenOutput opens path for writing: "-" and stdout/stderr paths route to the
// execution's stdout/stderr writers (without closing them), stdin paths are
// rejected, forwarded write-end process-substitution FD paths (>(cmd)) open
// write-only with non-blocking context cancellation on Unix after checking the
// bridge FD allowlist, and regular paths return an *os.File opened with
// O_WRONLY|O_CREATE.
func OpenOutput(ctx context.Context, path string, appendMode bool, stdout, stderr io.Writer) (io.WriteCloser, error) {
	if path == "-" || IsStdoutPath(path) {
		if stdout == nil {
			return nil, fmt.Errorf("stdout is unavailable for %q output", path)
		}
		return nopWriteCloser{w: stdout}, nil
	}
	if IsStderrPath(path) {
		if stderr == nil {
			return nil, fmt.Errorf("stderr is unavailable for %q output", path)
		}
		return nopWriteCloser{w: stderr}, nil
	}
	if IsStdinPath(path) {
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("cannot write to stdin")}
	}
	if fd, ok := ParseFDPath(path); ok {
		if !IsFDAllowed(ctx, fd) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errUnforwardedFD}
		}
		f, isPipe, err := openOutputFD(fd, path)
		if err != nil {
			return nil, err
		}
		var stop func() bool
		if ctx != nil && isPipe {
			stop = context.AfterFunc(ctx, func() { _ = f.Close() })
		}
		return &ctxWriteCloser{ctx: ctx, w: f, closer: f, stop: stop}, nil
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if appendMode {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	return os.OpenFile(path, flags, 0o666)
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

// ExtractStreamListFlags strips occurrences of listFlags whose value is a stream
// path ("-", "/dev/stdin", "/dev/fd/N", "/proc/self/fd/N"), reads their target
// lines with ReadTargetLines (deduplicating repeated stdin reads), and returns
// the remaining args alongside the extracted lines. It stops at "--" and skips
// values of other flags listed in valueFlags.
func ExtractStreamListFlags(ctx context.Context, args []string, listFlags, valueFlags map[string]bool, stdin io.Reader) ([]string, []string, bool, error) {
	var lines []string
	var readStdinOnce bool
	var consumed bool
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		var val string
		var matched bool
		if key, v, ok := strings.Cut(arg, "="); ok && listFlags[key] && IsStreamListPath(v) {
			val = v
			matched = true
		} else if listFlags[arg] && i+1 < len(args) && IsStreamListPath(args[i+1]) {
			val = args[i+1]
			matched = true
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
		consumed = true
		if IsStdinPath(val) {
			if readStdinOnce {
				continue
			}
			readStdinOnce = true
		}
		got, err := ReadTargetLines(ctx, val, stdin)
		if err != nil {
			return nil, nil, true, err
		}
		lines = append(lines, got...)
	}
	return out, lines, consumed, nil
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
	// DeviceOnly restricts interception to device paths (/dev/stdin, /dev/fd/N,
	// /proc/self/fd/N, etc.), leaving bare "-" literal.
	DeviceOnly bool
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
// path ("-", "/dev/stdin", "/dev/fd/N", "/proc/self/fd/N") in-place with temporary
// files so SDKs requiring regular files receive context-cancelable, allowlist-checked
// stream input while preserving exact flag ordering. It stops at "--" and skips
// values of other flags listed in valueFlags.
func MaterializeStreamFlags(ctx context.Context, args []string, flags map[string]StreamFlagSpec, valueFlags map[string]bool, stdin io.Reader) (*MaterializedStreams, error) {
	var tmpFiles []string
	cleanup := func() {
		for _, p := range tmpFiles {
			_ = os.Remove(p)
		}
	}
	var stdinLoaded bool
	var stdinBytes []byte
	readStdin := func(path string) ([]byte, error) {
		if !stdinLoaded {
			data, err := ReadInputBytes(ctx, path, stdin)
			if err != nil {
				return nil, err
			}
			stdinBytes = data
			stdinLoaded = true
		}
		return stdinBytes, nil
	}
	matchesStream := func(spec StreamFlagSpec, val string) bool {
		if spec.DeviceOnly {
			return IsDeviceStreamPath(val)
		}
		return IsStreamListPath(val)
	}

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
			if s, exists := flags[key]; exists && matchesStream(s, v) {
				flagName, val, spec, inlineEq, matched = key, v, s, true, true
			}
		} else if s, exists := flags[arg]; exists && i+1 < len(args) && matchesStream(s, args[i+1]) {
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
			var lines []string
			var err error
			if IsStdinPath(val) {
				raw, rerr := readStdin(val)
				if rerr != nil {
					cleanup()
					return nil, rerr
				}
				lines, err = scanTargetLines(bytes.NewReader(raw))
			} else {
				lines, err = ReadTargetLines(ctx, val, stdin)
			}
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
			var raw []byte
			var err error
			if IsStdinPath(val) {
				raw, err = readStdin(val)
			} else {
				raw, err = ReadInputBytes(ctx, val, stdin)
			}
			if err != nil {
				cleanup()
				return nil, err
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				isEmpty = true
			} else {
				content = raw
			}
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
func (nopWriteCloser) Close() error                  { return nil }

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

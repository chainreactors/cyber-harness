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
	errHostStreamUnsupported = errors.New("file descriptor or FIFO is not forwarded to host-mode command")
	errDirectOSStream        = errors.New("direct OS stream or file descriptor path is not supported by this flag")
)

type hostBridgeKey struct{}

// WithHostBridge marks ctx as executing inside the host process on behalf of a
// bridge shim (mode="host"). Host-mode tools reject /dev/fd/N (N >= 3),
// /proc/.../fd/N, and named FIFO paths so a shim can never reference the host
// process's own file descriptor table or block host goroutines on a FIFO.
func WithHostBridge(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, hostBridgeKey{}, true)
}

// IsHostBridge reports whether ctx is a host-mode bridge execution.
func IsHostBridge(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(hostBridgeKey{}).(bool)
	return v
}

type streamPathKind uint8

const (
	streamPathRegular streamPathKind = iota
	streamPathStdin
	streamPathStdout
	streamPathStderr
	streamPathFD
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

func classifyLexicalStreamPath(value string, allowBareDash bool) streamPathKind {
	if allowBareDash && value == "-" {
		return streamPathStdin
	}
	cleaned := cleanDevicePath(value)
	switch cleaned {
	case "/dev/stdin":
		return streamPathStdin
	case "/dev/stdout":
		return streamPathStdout
	case "/dev/stderr":
		return streamPathStderr
	}
	if strings.HasPrefix(cleaned, "/dev/stdin/") || strings.HasPrefix(cleaned, "/dev/stdout/") || strings.HasPrefix(cleaned, "/dev/stderr/") {
		return streamPathFD
	}
	if fd, hasSubpath, ok := parseFDPrefix(cleaned); ok {
		if hasSubpath {
			return streamPathFD
		}
		switch fd {
		case 0:
			return streamPathStdin
		case 1:
			return streamPathStdout
		case 2:
			return streamPathStderr
		default:
			return streamPathFD
		}
	}
	return streamPathRegular
}

func inspectPath(value string, allowBareDash bool) (streamPathKind, error) {
	if value == "" {
		return streamPathRegular, nil
	}
	if kind := classifyLexicalStreamPath(value, allowBareDash); kind != streamPathRegular {
		return kind, nil
	}
	return inspectDiskPath(value)
}

// IsStdinPath reports whether value names standard input ("-", "/dev/stdin",
// "/dev/fd/0", or "/proc/self/fd/0").
func IsStdinPath(value string) bool {
	return classifyLexicalStreamPath(value, true) == streamPathStdin
}

// IsStdoutPath reports whether value resolves to standard output ("/dev/stdout",
// "/dev/fd/1", or "/proc/self/fd/1").
func IsStdoutPath(value string) bool {
	kind, err := inspectPath(value, false)
	return err == nil && kind == streamPathStdout
}

// IsStderrPath reports whether value names standard error ("/dev/stderr",
// "/dev/fd/2", or "/proc/self/fd/2").
func IsStderrPath(value string) bool {
	return classifyLexicalStreamPath(value, false) == streamPathStderr
}

// IsStreamInputPath reports whether value resolves to a standard stream, file
// descriptor path, or named pipe (FIFO).
func IsStreamInputPath(value string, allowBareDash bool) bool {
	kind, err := inspectPath(value, allowBareDash)
	return err != nil || kind != streamPathRegular
}

// ValidateNonStreamPath rejects standard streams, /dev/fd/N, /proc/.../fd/N,
// and named pipes (including via relative traversals or symlinks) for arguments
// requiring a regular filesystem path.
func ValidateNonStreamPath(ctx context.Context, value string) error {
	kind, err := inspectPath(value, true)
	if err != nil {
		return err
	}
	switch kind {
	case streamPathRegular:
		return nil
	case streamPathFD, streamPathFIFO:
		if IsHostBridge(ctx) {
			return &os.PathError{Op: "open", Path: value, Err: errHostStreamUnsupported}
		}
		return &os.PathError{Op: "open", Path: value, Err: errDirectOSStream}
	default:
		return &os.PathError{Op: "open", Path: value, Err: errDirectOSStream}
	}
}

// ValidateOutputPath verifies that path is allowed for OpenOutput: empty, "-",
// stdout/stderr, and regular files are permitted. In host-bridge mode, /dev/fd/N
// (N >= 3), /proc/.../fd/N, and named FIFOs are rejected; in shim-local mode,
// native process substitution >(cmd) and FIFOs are allowed.
func ValidateOutputPath(ctx context.Context, value string) error {
	if value == "" || value == "-" {
		return nil
	}
	kind, err := inspectPath(value, false)
	if err != nil {
		return err
	}
	switch kind {
	case streamPathStdin:
		return &os.PathError{Op: "open", Path: value, Err: errors.New("cannot write to stdin")}
	case streamPathFD, streamPathFIFO:
		if IsHostBridge(ctx) {
			return &os.PathError{Op: "open", Path: value, Err: errHostStreamUnsupported}
		}
		return nil
	default:
		return nil
	}
}

// ValidateHostFileFlags rejects direct OS streams, /dev/fd/N, and FIFOs on any
// flag listed in fileFlags when executing in host-bridge fallback mode.
func ValidateHostFileFlags(ctx context.Context, args []string, fileFlags, valueFlags map[string]bool, workDir string) error {
	if !IsHostBridge(ctx) {
		return nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if fileFlags[key] {
				if err := ValidateNonStreamPath(ctx, ResolvePath(val, workDir)); err != nil {
					return err
				}
			}
			continue
		}
		if fileFlags[arg] && i+1 < len(args) {
			i++
			if err := ValidateNonStreamPath(ctx, ResolvePath(args[i], workDir)); err != nil {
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
	rc := wrapCancelReader(ctx, s.src, nil)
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

func wrapCancelReader(ctx context.Context, r io.Reader, closer io.Closer) *ctxReadCloser {
	rc := &ctxReadCloser{ctx: ctx, r: r, closer: closer}
	if ctx != nil && ctx.Err() == nil {
		if _, isCtx := r.(contextReader); !isCtx {
			if rd, ok := r.(readDeadliner); ok {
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

// OpenInput opens path for reading. Stdin paths ("-", "/dev/stdin", "/dev/fd/0",
// "/proc/self/fd/0") read from stdin; stdout/stderr paths are rejected; host-
// bridge executions reject /dev/fd/N (N >= 3) and FIFOs; regular and shim-local
// paths open directly via os.Open.
func OpenInput(ctx context.Context, value string, stdin io.Reader) (io.ReadCloser, error) {
	kind, err := inspectPath(value, true)
	if err != nil {
		return nil, err
	}
	switch kind {
	case streamPathStdin:
		if stdin == nil {
			return nil, fmt.Errorf("stdin is unavailable for %q input", value)
		}
		if sc, ok := stdin.(*stdinCache); ok {
			data, err := sc.load(ctx)
			if err != nil {
				return nil, err
			}
			return &ctxReadCloser{ctx: ctx, r: bytes.NewReader(data)}, nil
		}
		return wrapCancelReader(ctx, stdin, nil), nil
	case streamPathStdout, streamPathStderr:
		return nil, &os.PathError{Op: "open", Path: value, Err: errors.New("cannot read from output stream")}
	case streamPathFD, streamPathFIFO:
		if IsHostBridge(ctx) {
			return nil, &os.PathError{Op: "open", Path: value, Err: errHostStreamUnsupported}
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f, err := openLocalStreamInput(value, kind == streamPathFD)
		if err != nil {
			return nil, err
		}
		return wrapCancelReader(ctx, f, f), nil
	default:
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return os.Open(value)
	}
}

// OpenOutput opens path for writing. "-" and stdout/stderr paths route to
// stdout/stderr without closing them; stdin paths are rejected; host-bridge
// executions reject /dev/fd/N (N >= 3) and FIFOs; regular and shim-local paths
// open directly on the OS filesystem (handling >(cmd) /dev/fd/N on Unix).
func OpenOutput(ctx context.Context, value string, appendMode bool, stdout, stderr io.Writer) (io.WriteCloser, error) {
	if value == "-" {
		if stdout == nil {
			return nil, fmt.Errorf("stdout is unavailable for %q output", value)
		}
		return nopWriteCloser{w: stdout}, nil
	}
	kind, err := inspectPath(value, false)
	if err != nil {
		return nil, err
	}
	switch kind {
	case streamPathStdout:
		if stdout == nil {
			return nil, fmt.Errorf("stdout is unavailable for %q output", value)
		}
		return nopWriteCloser{w: stdout}, nil
	case streamPathStderr:
		if stderr == nil {
			return nil, fmt.Errorf("stderr is unavailable for %q output", value)
		}
		return nopWriteCloser{w: stderr}, nil
	case streamPathStdin:
		return nil, &os.PathError{Op: "open", Path: value, Err: errors.New("cannot write to stdin")}
	case streamPathFD, streamPathFIFO:
		if IsHostBridge(ctx) {
			return nil, &os.PathError{Op: "open", Path: value, Err: errHostStreamUnsupported}
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f, err := openLocalStreamOutput(value, appendMode, kind == streamPathFD)
		if err != nil {
			return nil, err
		}
		return wrapCancelWriter(ctx, f, f), nil
	default:
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		if appendMode {
			flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
		}
		return os.OpenFile(value, flags, 0o644)
	}
}

// MaterializeInputFile reads path via OpenInput into a temporary regular file
// for tools that must scan the input across multiple passes. Callers must remove
// the returned path when done.
func MaterializeInputFile(ctx context.Context, value string, stdin io.Reader) (string, int64, error) {
	r, err := OpenInput(ctx, value, stdin)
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

// ReadInputBytes reads raw bytes from path while honoring ctx cancellation.
func ReadInputBytes(ctx context.Context, value string, stdin io.Reader) ([]byte, error) {
	r, err := OpenInput(ctx, value, stdin)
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

// ReadTargetLines reads non-empty, non-comment target lines from path while
// honoring ctx cancellation.
func ReadTargetLines(ctx context.Context, value string, stdin io.Reader) ([]string, error) {
	r, err := OpenInput(ctx, value, stdin)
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

// MaterializeDashStdin rewrites stdin path values ("-", "/dev/stdin",
// "/dev/fd/0", "/proc/self/fd/0") for flags in dashFlags to temporary files
// populated from stdin. Flags in lineFlags strip blank and #-comment lines;
// other flags preserve raw bytes verbatim. Real file paths and OS /dev/fd/N
// (N >= 3) paths are left untouched so shim-local tools open them natively.
func MaterializeDashStdin(
	ctx context.Context,
	args []string,
	dashFlags, lineFlags, targetFlags, valueFlags map[string]bool,
	stdin io.Reader,
) (rewritten []string, emptyTarget bool, cleanup func(), err error) {
	cleanup = func() {}
	if len(args) == 0 || len(dashFlags) == 0 {
		return args, false, cleanup, nil
	}

	var (
		rawData    []byte
		rawLoaded  bool
		rawPath    string
		linePath   string
		lineEmpty  bool
		rawEmpty   bool
		tmpFiles   []string
		usedTarget bool
		allEmpty   = true
	)
	cleanup = func() {
		for _, p := range tmpFiles {
			_ = os.Remove(p)
		}
	}

	loadStdin := func() ([]byte, error) {
		if rawLoaded {
			return rawData, nil
		}
		if stdin == nil {
			return nil, fmt.Errorf("stdin is unavailable for stdin input")
		}
		rc := wrapCancelReader(ctx, stdin, nil)
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, rerr
		}
		rawData = data
		rawLoaded = true
		rawEmpty = len(bytes.TrimSpace(data)) == 0
		return rawData, nil
	}

	writeTmp := func(content []byte) (string, error) {
		f, cerr := os.CreateTemp("", "cyber-stdin-*")
		if cerr != nil {
			return "", fmt.Errorf("create stdin temp file: %w", cerr)
		}
		if len(content) > 0 {
			if _, werr := f.Write(content); werr != nil {
				_ = f.Close()
				_ = os.Remove(f.Name())
				return "", fmt.Errorf("write stdin temp file: %w", werr)
			}
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(f.Name())
			return "", fmt.Errorf("close stdin temp file: %w", cerr)
		}
		tmpFiles = append(tmpFiles, f.Name())
		return f.Name(), nil
	}

	materializeFor := func(flag string) (string, bool, error) {
		data, lerr := loadStdin()
		if lerr != nil {
			return "", false, lerr
		}
		if lineFlags[flag] {
			if linePath != "" {
				return linePath, lineEmpty, nil
			}
			lines, serr := scanTargetLines(bytes.NewReader(data))
			if serr != nil {
				return "", false, serr
			}
			var content []byte
			if len(lines) > 0 {
				content = []byte(strings.Join(lines, "\n") + "\n")
			}
			p, werr := writeTmp(content)
			if werr != nil {
				return "", false, werr
			}
			linePath = p
			lineEmpty = len(lines) == 0
			return linePath, lineEmpty, nil
		}
		if rawPath != "" {
			return rawPath, rawEmpty, nil
		}
		p, werr := writeTmp(data)
		if werr != nil {
			return "", false, werr
		}
		rawPath = p
		return rawPath, rawEmpty, nil
	}

	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if dashFlags[key] && IsStdinPath(val) {
				p, isEmpty, merr := materializeFor(key)
				if merr != nil {
					cleanup()
					return nil, false, func() {}, merr
				}
				if targetFlags[key] {
					usedTarget = true
					if !isEmpty {
						allEmpty = false
					}
				}
				out = append(out, key+"="+p)
				continue
			}
			out = append(out, arg)
			continue
		}
		if dashFlags[arg] && i+1 < len(args) {
			val := args[i+1]
			i++
			if IsStdinPath(val) {
				p, isEmpty, merr := materializeFor(arg)
				if merr != nil {
					cleanup()
					return nil, false, func() {}, merr
				}
				if targetFlags[arg] {
					usedTarget = true
					if !isEmpty {
						allEmpty = false
					}
				}
				val = p
			}
			out = append(out, arg, val)
			continue
		}
		if valueFlags[arg] && i+1 < len(args) {
			out = append(out, arg, args[i+1])
			i++
			continue
		}
		out = append(out, arg)
	}
	return out, usedTarget && allEmpty, cleanup, nil
}

// HasNonDashFlag reports whether args sets any flag in targets to something
// other than a stdin path (or sets a boolean flag in targets).
func HasNonDashFlag(args []string, targets, valueFlags map[string]bool) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if targets[key] && !IsStdinPath(val) {
				return true
			}
			continue
		}
		if targets[arg] {
			if valueFlags[arg] {
				if i+1 < len(args) {
					i++
					if !IsStdinPath(args[i]) {
						return true
					}
				}
				continue
			}
			return true
		}
		if valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return false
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

func wrapCancelWriter(ctx context.Context, w io.Writer, closer io.Closer) *ctxWriteCloser {
	wc := &ctxWriteCloser{ctx: ctx, w: w, closer: closer}
	if ctx != nil && ctx.Err() == nil {
		if wd, ok := w.(writeDeadliner); ok {
			wc.stop = context.AfterFunc(ctx, func() {
				_ = wd.SetWriteDeadline(time.Unix(1, 0))
			})
		}
	}
	return wc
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

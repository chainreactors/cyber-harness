package terminal

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

const (
	bridgeAddrEnv   = "CYBER_CMD_ADDR"
	bridgeTokenEnv  = "CYBER_CMD_TOKEN"
	bridgeBinDirEnv = "CYBER_CMD_BIN_DIR"
	bridgeCtxEnv    = "CYBER_CMD_CTX"

	frameReq      byte = 1
	frameStdin    byte = 2
	frameStdinEOF byte = 3
	frameStdout   byte = 4
	frameStderr   byte = 5
	frameCancel   byte = 6
	frameExit     byte = 7

	bridgeChunkSize    = 32 << 10
	bridgeMaxFrameSize = 4 << 20
	shimStaleAge       = 7 * 24 * time.Hour
)

var (
	pruneShimsOnce     sync.Once
	reservedShellNames = map[string]struct{}{
		"sh": {}, "bash": {}, "dash": {}, "zsh": {}, "fish": {},
		"cmd": {}, "cmd.exe": {}, "pwsh": {}, "powershell": {},
	}
)

type bridgeRequest struct {
	Token     string   `json:"token"`
	Command   string   `json:"command"`
	Args      []string `json:"args,omitempty"`
	Dir       string   `json:"dir,omitempty"`
	Env       []string `json:"env,omitempty"`
	ContextID string   `json:"context_id,omitempty"`
}

// Automatically intercept shim link invocations before main() runs, so every
// host binary (cyber-scan, cyber-audit, agent, go test) exposes in-process
// registry commands through native OS shells with zero per-binary wiring.
func init() {
	if os.Getenv(bridgeAddrEnv) == "" || os.Getenv(bridgeTokenEnv) == "" {
		return
	}
	binDir := os.Getenv(bridgeBinDirEnv)
	if binDir == "" {
		return
	}
	if cmd, ok := isShimInvocation(binDir); ok {
		os.Exit(runShimClient(cmd))
	}
}

// ---------------------------------------------------------------------------
// Framing & stateless shim client
// ---------------------------------------------------------------------------

type lockedConn struct {
	mu   sync.Mutex
	conn net.Conn
}

func (c *lockedConn) send(kind byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var hdr [5]byte
	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := c.conn.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := c.conn.Write(payload)
		return err
	}
	return nil
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(hdr[1:])
	if size > bridgeMaxFrameSize {
		return 0, nil, fmt.Errorf("bridge frame too large: %d", size)
	}
	var payload []byte
	if size > 0 {
		payload = make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return hdr[0], payload, nil
}

func dialBridgeLoopback(addr string) (*net.TCPConn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid bridge address: %w", err)
	}
	if host != "127.0.0.1" {
		return nil, fmt.Errorf("bridge address must be loopback")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid bridge port")
	}
	return net.DialTCP("tcp", nil, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
}

func runShimClient(command string) int {
	conn, err := dialBridgeLoopback(os.Getenv(bridgeAddrEnv))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cyber command bridge dial: %v\n", err)
		return 125
	}
	defer conn.Close()

	lc := &lockedConn{conn: conn}
	cwd, _ := os.Getwd()
	reqBytes, err := json.Marshal(bridgeRequest{
		Token:     os.Getenv(bridgeTokenEnv),
		Command:   command,
		Args:      append([]string(nil), os.Args[1:]...),
		Dir:       cwd,
		Env:       os.Environ(),
		ContextID: os.Getenv(bridgeCtxEnv),
	})
	if err != nil || lc.send(frameReq, reqBytes) != nil {
		fmt.Fprintf(os.Stderr, "cyber command bridge request failed\n")
		return 125
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		if _, ok := <-sigCh; ok {
			_ = lc.send(frameCancel, nil)
			_ = conn.Close()
		}
	}()
	go streamShimStdin(lc)

	reader := bufio.NewReader(conn)
	for {
		kind, payload, err := readFrame(reader)
		if err != nil {
			return 125
		}
		switch kind {
		case frameStdout:
			if _, werr := os.Stdout.Write(payload); werr != nil {
				// Downstream closed the pipe (e.g. `head -n 5` / `Select-Object -First 3`).
				_ = lc.send(frameCancel, nil)
				return 141
			}
		case frameStderr:
			_, _ = os.Stderr.Write(payload)
		case frameExit:
			_ = os.Stdout.Sync()
			_ = os.Stderr.Sync()
			if len(payload) == 1 {
				return int(payload[0])
			}
			return 0
		}
	}
}

func streamShimStdin(lc *lockedConn) {
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		_ = lc.send(frameStdinEOF, nil)
		return
	}
	buf := make([]byte, bridgeChunkSize)
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 && lc.send(frameStdin, buf[:n]) != nil {
			return
		}
		if err != nil {
			_ = lc.send(frameStdinEOF, nil)
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Host-side CommandBridge server & persistent shim link directory
// ---------------------------------------------------------------------------

type bridgeContext struct {
	ctx       context.Context
	cancel    context.CancelFunc
	execution *coretool.Execution
	mu        sync.Mutex
	active    int
	closed    bool
	wg        sync.WaitGroup
}

// CommandBridge exposes in-process CommandRegistry entries to real OS shells
// and child processes via a persistent loopback TCP server and a reusable
// on-disk shim link directory.
type CommandBridge struct {
	workDir  string
	registry coretool.CommandExecutor
	exePath  string
	exeFP    string
	listener net.Listener
	addr     string
	token    string

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	wg        sync.WaitGroup

	connMu sync.Mutex
	conns  map[net.Conn]struct{}

	ctxMu    sync.RWMutex
	nextCtx  atomic.Uint64
	contexts map[string]*bridgeContext

	syncMu    sync.Mutex
	syncedKey string
	binDir    string
}

func NewCommandBridge(workDir string, registry coretool.CommandExecutor) (*CommandBridge, error) {
	if registry == nil {
		return nil, fmt.Errorf("command bridge requires a registry")
	}
	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable for command bridge: %w", err)
	}
	if exePath, err = filepath.Abs(exePath); err != nil {
		return nil, fmt.Errorf("resolve executable path: %w", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen command bridge: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	b := &CommandBridge{
		workDir:  workDir,
		registry: registry,
		exePath:  exePath,
		exeFP:    executableFingerprint(exePath),
		listener: listener,
		addr:     listener.Addr().String(),
		token:    randomHex(16),
		ctx:      ctx,
		cancel:   cancel,
		conns:    make(map[net.Conn]struct{}),
		contexts: make(map[string]*bridgeContext),
	}
	b.wg.Add(1)
	go b.serve()
	return b, nil
}

// Sync ensures the persistent shim directory matches the given visible command
// names. If the executable and command set are unchanged across invocations or
// process restarts, existing links on disk are reused with zero writes.
func (b *CommandBridge) Sync(names []string) (string, error) {
	if b == nil {
		return "", nil
	}
	filtered := filterBridgeCommandNames(names)
	key := commandSetHash(filtered)

	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	if b.binDir != "" && b.syncedKey == key {
		return b.binDir, nil
	}

	base := persistentShimBase(b.workDir, b.exePath)
	dir := filepath.Join(base, b.exeFP+"-"+key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create persistent shim dir: %w", err)
	}
	for _, name := range filtered {
		if err := linkShim(b.exePath, dir, name); err != nil {
			return "", fmt.Errorf("link shim %s: %w", name, err)
		}
	}
	now := time.Now()
	_ = os.Chtimes(dir, now, now)

	b.binDir = dir
	b.syncedKey = key
	pruneShimsOnce.Do(func() { go pruneStaleShimDirs(base, filepath.Base(dir)) })
	return dir, nil
}

// BinDir returns the currently synced persistent shim directory, if any.
func (b *CommandBridge) BinDir() string {
	if b == nil {
		return ""
	}
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	return b.binDir
}

// RegisterContext binds a managed execution's processCtx so shims invoked
// inside its shell inherit invocation metadata, hooks, and cancellation.
func (b *CommandBridge) RegisterContext(ctx context.Context, execution *coretool.Execution) string {
	if b == nil || ctx == nil {
		return ""
	}
	bctx, cancel := context.WithCancel(ctx)
	entry := &bridgeContext{ctx: bctx, cancel: cancel, execution: execution}
	id := strconv.FormatUint(b.nextCtx.Add(1), 10)
	b.ctxMu.Lock()
	b.contexts[id] = entry
	b.ctxMu.Unlock()
	context.AfterFunc(ctx, func() {
		cancel()
		b.ctxMu.Lock()
		delete(b.contexts, id)
		b.ctxMu.Unlock()
	})
	return id
}

// DrainContext closes admission for ctxID, waits briefly for in-flight bridge
// calls (e.g. broken-pipe stages) to finish, then cancels and drains any
// abandoned background commands still running under it.
func (b *CommandBridge) DrainContext(id string) bool {
	if b == nil || id == "" {
		return false
	}
	b.ctxMu.Lock()
	entry := b.contexts[id]
	delete(b.contexts, id)
	b.ctxMu.Unlock()
	if entry == nil {
		return false
	}
	entry.mu.Lock()
	entry.closed = true
	active := entry.active
	entry.mu.Unlock()
	if active == 0 {
		entry.cancel()
		return false
	}
	done := make(chan struct{})
	go func() {
		entry.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		entry.cancel()
		return false
	case <-time.After(50 * time.Millisecond):
		entry.cancel()
		<-done
		return true
	}
}

// Env returns environment overrides that prepend the persistent shim directory
// to PATH and inject bridge connection variables.
func (b *CommandBridge) Env(base []string, ctxID string) []string {
	if b == nil {
		return base
	}
	binDir := b.BinDir()
	overrides := []string{
		bridgeAddrEnv + "=" + b.addr,
		bridgeTokenEnv + "=" + b.token,
		bridgeBinDirEnv + "=" + binDir,
	}
	if ctxID != "" {
		overrides = append(overrides, bridgeCtxEnv+"="+ctxID)
	}
	merged := mergeEnv(base, overrides)
	if ctxID == "" {
		merged = deleteEnv(merged, bridgeCtxEnv)
	}
	if binDir != "" {
		merged = prependPathEnv(merged, binDir)
	}
	// Avoid Go's -race runtime 1s default atexit sleep on every short-lived shim
	// process exit while keeping full race detection enabled.
	if gorace := lookupEnvValue(merged, "GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace == "" {
			merged = mergeEnv(merged, []string{"GORACE=atexit_sleep_ms=0"})
		} else {
			merged = mergeEnv(merged, []string{"GORACE=" + gorace + " atexit_sleep_ms=0"})
		}
	}
	return merged
}

// Close shuts down the loopback server and active connections while leaving the
// persistent shim directory on disk for instant reuse on next startup.
func (b *CommandBridge) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.cancel()
		_ = b.listener.Close()
		b.connMu.Lock()
		for conn := range b.conns {
			_ = conn.Close()
		}
		b.connMu.Unlock()
		b.wg.Wait()
	})
}

func (b *CommandBridge) serve() {
	defer b.wg.Done()
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			return
		}
		b.connMu.Lock()
		b.conns[conn] = struct{}{}
		b.connMu.Unlock()
		b.wg.Add(1)
		go func(c net.Conn) {
			defer b.wg.Done()
			defer func() {
				b.connMu.Lock()
				delete(b.conns, c)
				b.connMu.Unlock()
				_ = c.Close()
			}()
			b.handle(c)
		}(conn)
	}
}

func (b *CommandBridge) acquireContext(id string) (context.Context, *coretool.Execution, func(), bool) {
	if id != "" {
		b.ctxMu.RLock()
		entry := b.contexts[id]
		b.ctxMu.RUnlock()
		if entry != nil {
			entry.mu.Lock()
			if entry.closed {
				entry.mu.Unlock()
				return nil, nil, nil, false
			}
			entry.active++
			entry.wg.Add(1)
			entry.mu.Unlock()
			release := func() {
				entry.mu.Lock()
				entry.active--
				entry.mu.Unlock()
				entry.wg.Done()
			}
			return entry.ctx, entry.execution, release, true
		}
	}
	return b.ctx, nil, func() {}, true
}

func (b *CommandBridge) handle(conn net.Conn) {
	reader := bufio.NewReader(conn)
	kind, payload, err := readFrame(reader)
	if err != nil || kind != frameReq {
		return
	}
	var req bridgeRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(b.token)) != 1 {
		return
	}

	lc := &lockedConn{conn: conn}
	if !validBridgeCommandName(req.Command) {
		_ = lc.send(frameStderr, []byte("invalid command name\n"))
		_ = lc.send(frameExit, []byte{126})
		halfCloseConn(conn, nil)
		return
	}

	baseCtx, parentExec, releaseCtx, admitted := b.acquireContext(req.ContextID)
	if !admitted {
		_ = lc.send(frameExit, []byte{130})
		halfCloseConn(conn, nil)
		return
	}
	defer releaseCtx()
	callCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	pr, pw := io.Pipe()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer pw.Close()
		for {
			k, data, rerr := readFrame(reader)
			if rerr != nil {
				cancel()
				return
			}
			switch k {
			case frameStdin:
				_, _ = pw.Write(data) // keep draining even if command closed stdin early
			case frameStdinEOF:
				_ = pw.Close()
			case frameCancel:
				cancel()
				return
			}
		}
	}()

	var sessionID string
	if parentExec != nil {
		sessionID, _ = parentExec.WaitID(callCtx)
	}
	dir := req.Dir
	if dir == "" {
		dir = b.workDir
	}
	stdout := &bridgeStreamWriter{lc: lc, kind: frameStdout}
	stderr := &bridgeStreamWriter{lc: lc, kind: frameStderr}
	child := &coretool.Execution{
		ID: sessionID, Dir: dir, Env: req.Env, EnvComplete: true,
		Stdin: pr, Stdout: stdout, Stderr: stderr,
	}
	if parentExec != nil {
		child.Route = parentExec.Route
		child.OnBackground = parentExec.OnBackground
	}

	_, runErr := coretool.RunCommand(callCtx, b.registry, append([]string{req.Command}, req.Args...), child)
	_ = pr.Close()

	code := bridgeExitCode(runErr, callCtx, stderr)
	_ = lc.send(frameExit, []byte{byte(code)})
	halfCloseConn(conn, readDone)
}

func halfCloseConn(conn net.Conn, readDone <-chan struct{}) {
	// Graceful TCP half-close sends FIN and lets the client drain stdout+exit
	// before closing, preventing Windows Winsock TCP RST when client frames
	// remain unread in the kernel buffer.
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
		_ = tc.SetReadDeadline(time.Now().Add(2 * time.Second))
		if readDone != nil {
			<-readDone
		}
	}
}

type bridgeStreamWriter struct {
	lc   *lockedConn
	kind byte
}

func (w *bridgeStreamWriter) Write(data []byte) (int, error) {
	total := 0
	for len(data) > 0 {
		n := min(len(data), bridgeChunkSize)
		if err := w.lc.send(w.kind, data[:n]); err != nil {
			return total, err
		}
		total += n
		data = data[n:]
	}
	return total, nil
}

func bridgeExitCode(err error, ctx context.Context, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return clampExitCode(exitErr.ExitCode())
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return clampExitCode(coded.ExitCode())
	}
	if errors.Is(err, exec.ErrNotFound) {
		_, _ = fmt.Fprintln(stderr, err)
		return 127
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil) {
		return 130
	}
	_, _ = fmt.Fprintln(stderr, err)
	return 1
}

func clampExitCode(code int) int {
	if code < 0 || code > 255 {
		return 1
	}
	return code
}

func filterBridgeCommandNames(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if !validBridgeCommandName(name) {
			continue
		}
		if _, reserved := reservedShellNames[strings.ToLower(name)]; reserved {
			continue
		}
		key := envKey(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func validBridgeCommandName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func executableFingerprint(exePath string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, exePath)
	if info, err := os.Stat(exePath); err == nil {
		_, _ = fmt.Fprintf(h, "|%d|%d", info.Size(), info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func commandSetHash(sortedNames []string) string {
	h := sha256.New()
	for _, name := range sortedNames {
		_, _ = io.WriteString(h, name)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func isEphemeralTestBinary(exePath string) bool {
	lower := strings.ToLower(filepath.ToSlash(exePath))
	base := filepath.Base(lower)
	return strings.Contains(lower, "/go-build") || strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")
}

func userCacheOrTemp() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return dir
	}
	return os.TempDir()
}

func pruneStaleShimDirs(base, keep string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-shimStaleAge)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == keep {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(base, entry.Name()))
		}
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// Environment helpers
// ---------------------------------------------------------------------------

func envKey(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func mergeEnv(base, overrides []string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	index := make(map[string]int, len(base)+len(overrides))
	for _, list := range [][]string{base, overrides} {
		for _, kv := range list {
			k, _, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			ek := envKey(k)
			if i, exists := index[ek]; exists {
				out[i] = kv
				continue
			}
			index[ek] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func deleteEnv(env []string, key string) []string {
	target := envKey(key)
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && envKey(k) == target {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func lookupEnvValue(env []string, key string) string {
	target := envKey(key)
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && envKey(k) == target {
			return v
		}
	}
	return ""
}

func prependPathEnv(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	sep := string(os.PathListSeparator)
	for i, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.EqualFold(k, "PATH") {
			continue
		}
		if v == dir || strings.HasPrefix(v, dir+sep) {
			return env
		}
		if v == "" {
			env[i] = k + "=" + dir
		} else {
			env[i] = k + "=" + dir + sep + v
		}
		return env
	}
	if current := os.Getenv("PATH"); current != "" {
		return append(env, "PATH="+dir+sep+current)
	}
	return append(env, "PATH="+dir)
}

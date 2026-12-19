package terminal

import (
	"bufio"
	"context"
	"crypto/hmac"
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
	"github.com/chainreactors/cyber/tools/toolargs"
)

const (
	bridgeAddrEnv   = "CYBER_CMD_ADDR"
	bridgeTokenEnv  = "CYBER_CMD_TOKEN"
	bridgeBinDirEnv = "CYBER_CMD_BIN_DIR"
	bridgeCtxEnv    = "CYBER_CMD_CTX"

	frameReq        byte = 1
	frameStdin      byte = 2
	frameStdinEOF   byte = 3
	frameStdout     byte = 4
	frameStderr     byte = 5
	frameCancel     byte = 6
	frameExit       byte = 7
	frameStdinPull  byte = 8
	framePipeClosed byte = 10

	bridgeChunkSize       = 32 << 10
	bridgeStdinWindow     = 256 << 10
	bridgeMaxFrameSize    = 64 << 20
	maxRetainedShimDirs   = 32
	staleShimDirMinAge    = 10 * time.Minute
	shimTargetFile        = ".target"
	bridgeHandshakeBudget = 5 * time.Second
)

var reservedShellNames = map[string]struct{}{
	"sh": {}, "bash": {}, "dash": {}, "zsh": {}, "fish": {},
	"cmd": {}, "pwsh": {}, "powershell": {},
}

func isReservedShellName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	lower = strings.TrimSuffix(lower, ".exe")
	_, reserved := reservedShellNames[lower]
	return reserved
}

type bridgeRequest struct {
	Token         string   `json:"token"`
	Command       string   `json:"command"`
	Args          []string `json:"args,omitempty"`
	Dir           string   `json:"dir,omitempty"`
	Env           []string `json:"env,omitempty"`
	ContextID     string   `json:"context_id,omitempty"`
	LocalCommands []string `json:"local_commands,omitempty"`
}

// Intercept shim link invocations before main() runs so every host binary
// exposes its CommandRegistry to native OS shells, tmux PTYs, and subprocesses.
// Binaries that register local runners via HandleShim in main() set
// CYBER_CMD_SHIM_MODE=main so init() defers to main().
func init() {
	if os.Getenv(bridgeShimModeEnv) == bridgeShimModeMain {
		return
	}
	if os.Getenv(bridgeAddrEnv) == "" || os.Getenv(bridgeTokenEnv) == "" {
		return
	}
	if binDir := os.Getenv(bridgeBinDirEnv); binDir != "" {
		if cmd, ok := isShimInvocation(binDir); ok {
			os.Exit(runShimClient(cmd, nil))
		}
	}
}

type frameConn struct {
	mu   sync.Mutex
	conn net.Conn
}

func (c *frameConn) send(kind byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var hdr [5]byte
	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := c.conn.Write(hdr[:]); err != nil {
		_ = c.conn.Close()
		return err
	}
	if len(payload) > 0 {
		if _, err := c.conn.Write(payload); err != nil {
			_ = c.conn.Close()
			return err
		}
	}
	return nil
}

func (c *frameConn) sendCredit(credit uint32) error {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], credit)
	return c.send(frameStdinPull, buf[:])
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
	if size == 0 {
		return hdr[0], nil, nil
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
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

func runShimClient(command string, runners map[string]coretool.LocalRunner) int {
	cwd, _ := os.Getwd()
	args := append([]string(nil), os.Args[1:]...)

	conn, err := dialBridge(os.Getenv(bridgeAddrEnv))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cyber command bridge dial: %v\n", err)
		return 125
	}
	defer conn.Close()

	fc := &frameConn{conn: conn}
	reqBytes, err := json.Marshal(bridgeRequest{
		Token:         os.Getenv(bridgeTokenEnv),
		Command:       command,
		Args:          args,
		Dir:           cwd,
		Env:           os.Environ(),
		ContextID:     os.Getenv(bridgeCtxEnv),
		LocalCommands: sortedRunnerNames(runners),
	})
	if err != nil || fc.send(frameReq, reqBytes) != nil {
		fmt.Fprintf(os.Stderr, "cyber command bridge request failed\n")
		return 125
	}

	reader := bufio.NewReader(conn)

	pumper := newShimStdinPumper(fc)
	defer pumper.Close()

	stopPipeWatch := watchStdoutPipeClose(func() {
		go func() { _ = fc.send(framePipeClosed, nil) }()
	})
	defer stopPipeWatch()

	connClosed := make(chan struct{})
	var closeConnChOnce sync.Once
	markConnClosed := func() {
		closeConnChOnce.Do(func() { close(connClosed) })
	}
	defer markConnClosed()

	var (
		localMu      sync.Mutex
		activeClient *shimLocalClient
		activeCancel context.CancelFunc
		localDone    chan struct{}
	)
	cancelLocal := func() {
		localMu.Lock()
		cancelFn := activeCancel
		localMu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	cancelDone := make(chan struct{})
	defer close(cancelDone)
	var signalExit atomic.Int32
	var hostCancelExit atomic.Int32
	go func() {
		first, ok := <-sigCh
		if !ok {
			return
		}
		code := int32(130)
		grace := 2 * time.Second
		if first == syscall.SIGTERM {
			code = 143
			grace = 300 * time.Millisecond
		}
		signalExit.Store(code)
		cancelLocal()
		pumper.Close()
		// Bound any in-flight pumper write and dispatch frameCancel off-goroutine
		// so fc.mu contention can never delay grace escalation or a second signal.
		_ = conn.SetWriteDeadline(time.Now().Add(grace))
		go func() { _ = fc.send(frameCancel, []byte{byte(code)}) }()
		// Let cooperative commands flush final output and return frameExit.
		// Escalate to connection close + forced process exit on a second signal
		// or grace expiry so a blocked write or unresponsive runner can never
		// leave a zombie shim behind.
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-cancelDone:
			return
		case <-sigCh:
			_ = conn.Close()
			os.Exit(int(code))
		case <-timer.C:
			_ = conn.Close()
			os.Exit(int(code))
		}
	}()

	for {
		kind, payload, err := readFrame(reader)
		if err != nil {
			markConnClosed()
			cancelLocal()
			if code := signalExit.Load(); code != 0 {
				return int(code)
			}
			if code := hostCancelExit.Load(); code != 0 {
				return int(code)
			}
			return 125
		}
		switch kind {
		case frameStdinPull:
			credit := int64(bridgeStdinWindow)
			if len(payload) == 4 {
				credit = int64(binary.BigEndian.Uint32(payload))
			}
			// Pull stdin only when the host command reads from it, paced by
			// server credit so commands inside `while read` never steal lines
			// and backpressure never wedges frameCancel.
			pumper.AddCredit(credit)
		case frameStdout:
			if _, werr := os.Stdout.Write(payload); werr != nil {
				pumper.Close()
				_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
				if isBrokenPipeErr(werr) {
					_ = fc.send(frameCancel, []byte{141})
					return 141
				}
				_ = fc.send(frameCancel, []byte{1})
				fmt.Fprintf(os.Stderr, "%s: write stdout: %v\n", command, werr)
				return 1
			}
		case frameStderr:
			_, _ = os.Stderr.Write(payload)
		case frameLocalStart:
			var start localStartPayload
			if uerr := json.Unmarshal(payload, &start); uerr != nil {
				fmt.Fprintf(os.Stderr, "%s: invalid local start payload: %v\n", command, uerr)
				_ = fc.send(frameLocalDone, encodeLocalDone(125, uerr.Error()))
				continue
			}
			pumper.Close()
			runner := runners[start.Command]
			if runner == nil {
				msg := fmt.Sprintf("%s: local runner not registered", start.Command)
				fmt.Fprintln(os.Stderr, msg)
				_ = fc.send(frameLocalDone, encodeLocalDone(127, msg))
				continue
			}
			localCtx, lcancel := context.WithCancel(context.Background())
			client := newShimLocalClient(fc, start, connClosed)
			done := make(chan struct{})
			localMu.Lock()
			activeClient = client
			activeCancel = lcancel
			localDone = done
			alreadySignaled := signalExit.Load() != 0 || hostCancelExit.Load() != 0
			localMu.Unlock()
			if alreadySignaled {
				lcancel()
			}
			go func() {
				defer close(done)
				defer lcancel()
				runErr := runLocalWithRecover(localCtx, runner, client.rt)
				code, errMsg := finishLocalRun(localCtx, runErr, int(signalExit.Load()))
				_ = os.Stdout.Sync()
				_ = os.Stderr.Sync()
				localMu.Lock()
				if activeClient == client {
					activeClient = nil
					activeCancel = nil
				}
				localMu.Unlock()
				client.closePending()
				_ = fc.send(frameLocalDone, encodeLocalDone(code, errMsg))
			}()
		case frameResourceResp:
			localMu.Lock()
			client := activeClient
			localMu.Unlock()
			if client != nil {
				client.deliverResourceResp(payload)
			}
		case frameCancel:
			code := int32(130)
			if len(payload) == 1 && payload[0] != 0 {
				code = int32(payload[0])
			}
			hostCancelExit.Store(code)
			cancelLocal()
			localMu.Lock()
			done := localDone
			localMu.Unlock()
			if done != nil {
				go func(doneCh <-chan struct{}, exitCode int32) {
					timer := time.NewTimer(500 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-cancelDone:
					case <-doneCh:
					case <-timer.C:
						_ = conn.Close()
						os.Exit(int(exitCode))
					}
				}(done, code)
			}
		case frameExit:
			pumper.Close()
			localMu.Lock()
			done := localDone
			localMu.Unlock()
			if done != nil {
				select {
				case <-done:
				case <-time.After(200 * time.Millisecond):
				}
			}
			_ = os.Stdout.Sync()
			_ = os.Stderr.Sync()
			if len(payload) == 1 {
				return int(payload[0])
			}
			return 0
		}
	}
}

type shimStdinPumper struct {
	fc     *frameConn
	mu     sync.Mutex
	cond   *sync.Cond
	credit int64
	closed bool
	once   sync.Once
}

func newShimStdinPumper(fc *frameConn) *shimStdinPumper {
	p := &shimStdinPumper{fc: fc}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *shimStdinPumper) AddCredit(n int64) {
	if n <= 0 {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.credit += n
	p.once.Do(func() { go p.run() })
	p.cond.Signal()
	p.mu.Unlock()
}

func (p *shimStdinPumper) Close() {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *shimStdinPumper) run() {
	buf := make([]byte, bridgeChunkSize)
	for {
		p.mu.Lock()
		for p.credit <= 0 && !p.closed {
			p.cond.Wait()
		}
		if p.closed {
			p.mu.Unlock()
			return
		}
		toRead := int64(len(buf))
		if p.credit < toRead {
			toRead = p.credit
		}
		p.mu.Unlock()

		n, err := os.Stdin.Read(buf[:toRead])
		if n > 0 {
			p.mu.Lock()
			p.credit -= int64(n)
			closed := p.closed
			p.mu.Unlock()
			if closed || p.fc.send(frameStdin, buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			p.mu.Lock()
			closed := p.closed
			p.mu.Unlock()
			if !closed {
				_ = p.fc.send(frameStdinEOF, nil)
			}
			return
		}
	}
}

// bridgeStdinBuffer is a credit-paced, context-cancelable stdin queue.
// Push never blocks the server frame reader, guaranteeing prompt frameCancel
// handling even when a command stops draining stdin while an upstream pipe writes.
type bridgeStdinBuffer struct {
	mu          sync.Mutex
	cond        *sync.Cond
	chunks      [][]byte
	buffered    int
	consumed    int
	unpulled    bool
	eof         bool
	closed      bool
	err         error
	requestMore func(credit uint32)
}

func newBridgeStdinBuffer(requestMore func(credit uint32)) *bridgeStdinBuffer {
	b := &bridgeStdinBuffer{unpulled: true, requestMore: requestMore}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *bridgeStdinBuffer) Read(p []byte) (int, error) {
	return b.ReadContext(context.Background(), p)
}

func (b *bridgeStdinBuffer) ReadContext(ctx context.Context, p []byte) (int, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	if b.unpulled && !b.eof && !b.closed && b.err == nil {
		b.unpulled = false
		b.mu.Unlock()
		b.requestMore(bridgeStdinWindow)
		b.mu.Lock()
	}
	var stop func() bool
	for len(b.chunks) == 0 {
		if ctx != nil && ctx.Err() != nil {
			b.mu.Unlock()
			if stop != nil {
				stop()
			}
			return 0, ctx.Err()
		}
		if b.err != nil {
			err := b.err
			b.mu.Unlock()
			if stop != nil {
				stop()
			}
			return 0, err
		}
		if b.eof || b.closed {
			b.mu.Unlock()
			if stop != nil {
				stop()
			}
			return 0, io.EOF
		}
		if stop == nil && ctx != nil && ctx.Done() != nil {
			stop = context.AfterFunc(ctx, func() {
				b.mu.Lock()
				b.cond.Broadcast()
				b.mu.Unlock()
			})
		}
		b.cond.Wait()
	}

	n := copy(p, b.chunks[0])
	if n == len(b.chunks[0]) {
		b.chunks[0] = nil
		b.chunks = b.chunks[1:]
		if len(b.chunks) == 0 {
			b.chunks = nil
		}
	} else {
		b.chunks[0] = b.chunks[0][n:]
	}
	b.buffered -= n
	b.consumed += n
	var credit uint32
	if b.consumed >= bridgeStdinWindow/2 && !b.eof && !b.closed && b.err == nil {
		credit = uint32(b.consumed)
		b.consumed = 0
	}
	b.mu.Unlock()
	if stop != nil {
		stop()
	}
	if credit > 0 {
		b.requestMore(credit)
	}
	return n, nil
}

func (b *bridgeStdinBuffer) Push(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.eof || b.err != nil {
		return nil
	}
	if b.buffered+len(data) > 2*bridgeStdinWindow {
		b.err = fmt.Errorf("bridge stdin window exceeded")
		b.closed = true
		b.chunks = nil
		b.buffered = 0
		b.cond.Broadcast()
		return b.err
	}
	b.chunks = append(b.chunks, data)
	b.buffered += len(data)
	b.cond.Broadcast()
	return nil
}

func (b *bridgeStdinBuffer) CloseEOF() {
	b.mu.Lock()
	b.eof = true
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *bridgeStdinBuffer) CloseWithError(err error) {
	b.mu.Lock()
	if b.err == nil {
		if err == nil {
			err = io.ErrClosedPipe
		}
		b.err = err
	}
	b.closed = true
	b.chunks = nil
	b.buffered = 0
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *bridgeStdinBuffer) Close() {
	b.mu.Lock()
	b.closed = true
	b.chunks = nil
	b.buffered = 0
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *bridgeStdinBuffer) Pulled() bool {
	b.mu.Lock()
	pulled := !b.unpulled
	b.mu.Unlock()
	return pulled
}

type bridgeContext struct {
	ctx               context.Context
	cancel            context.CancelFunc
	execution         *coretool.Execution
	mu                sync.Mutex
	active            int
	live              int
	closed            bool
	liveZeroCh        chan struct{}
	pipeClosedCancels []context.CancelFunc
	wg                sync.WaitGroup
}

// CommandBridge exposes in-process CommandRegistry entries to real OS shells
// and child processes via a local IPC server and reusable shim links on PATH.
type CommandBridge struct {
	workDir    string
	regMu      sync.RWMutex
	registry   coretool.CommandExecutor
	allow      func(string) bool
	exePath    string
	listener   net.Listener
	cleanupIPC func()
	addr       string
	secret     []byte
	token      string

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	wg        sync.WaitGroup

	connMu     sync.Mutex
	connClosed bool
	conns      map[net.Conn]struct{}

	ctxMu    sync.RWMutex
	nextCtx  atomic.Uint64
	contexts map[string]*bridgeContext

	syncMu    sync.Mutex
	syncedKey string
	binDir    string
}

func NewCommandBridge(workDir string, registry coretool.CommandExecutor) (*CommandBridge, error) {
	return newCommandBridge(workDir, registry, nil)
}

func newCommandBridge(workDir string, registry coretool.CommandExecutor, allow func(string) bool) (*CommandBridge, error) {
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
	listener, addr, cleanupIPC, err := listenBridge()
	if err != nil {
		return nil, fmt.Errorf("listen command bridge: %w", err)
	}

	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	ctx, cancel := context.WithCancel(context.Background())
	b := &CommandBridge{
		workDir:    workDir,
		registry:   registry,
		allow:      allow,
		exePath:    exePath,
		listener:   listener,
		cleanupIPC: cleanupIPC,
		addr:       addr,
		secret:     secret,
		ctx:        ctx,
		cancel:     cancel,
		conns:      make(map[net.Conn]struct{}),
		contexts:   make(map[string]*bridgeContext),
	}
	b.token = b.contextToken("")
	b.wg.Add(1)
	go b.serve()
	return b, nil
}

// contextToken derives a per-context HMAC authentication token so a shim inside
// a managed execution cannot clear CYBER_CMD_CTX to downgrade to the unscoped
// bridge context or forge another concurrent execution's context ID.
func (b *CommandBridge) contextToken(ctxID string) string {
	mac := hmac.New(sha256.New, b.secret)
	if ctxID == "" {
		_, _ = io.WriteString(mac, "unscoped")
	} else {
		_, _ = io.WriteString(mac, "ctx:")
		_, _ = io.WriteString(mac, ctxID)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// SetRegistry swaps the backing CommandExecutor on an existing bridge.
func (b *CommandBridge) SetRegistry(registry coretool.CommandExecutor) {
	if b == nil {
		return
	}
	b.regMu.Lock()
	b.registry = registry
	b.regMu.Unlock()
}

func (b *CommandBridge) currentRegistry() coretool.CommandExecutor {
	b.regMu.RLock()
	defer b.regMu.RUnlock()
	return b.registry
}

func (b *CommandBridge) resolveAllowedCommand(reg coretool.CommandExecutor, name string) (string, bool) {
	if reg == nil || isReservedShellName(name) {
		return "", false
	}
	if reg.Has(name) {
		if b.allow != nil && !b.allow(name) {
			return "", false
		}
		return name, true
	}
	if runtime.GOOS == "windows" {
		for _, registered := range reg.Names() {
			if strings.EqualFold(registered, name) {
				if isReservedShellName(registered) || (b.allow != nil && !b.allow(registered)) {
					return "", false
				}
				return registered, true
			}
		}
	}
	return "", false
}

// Sync ensures the reusable shim directory on disk matches names.
func (b *CommandBridge) Sync(names []string) (string, error) {
	if b == nil {
		return "", nil
	}
	filtered := filterBridgeCommandNames(names)
	key := shimDirKey(b.exePath, filtered)

	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	if b.binDir != "" && b.syncedKey == key {
		if shimsPresent(b.binDir, filtered) {
			now := time.Now()
			_ = os.Chtimes(b.binDir, now, now)
			return b.binDir, nil
		}
		// Directory or links were cleaned externally (e.g. tmp reaper); recreate below.
		b.binDir = ""
		b.syncedKey = ""
	}

	base, err := ensureShimBase(b.workDir, b.exePath)
	if err != nil {
		return "", fmt.Errorf("create shim base dir: %w", err)
	}
	dir := filepath.Join(base, key)
	if err := ensureSecureDir(dir); err != nil {
		return "", fmt.Errorf("create shim dir: %w", err)
	}
	if err := writeShimTarget(dir, b.exePath); err != nil {
		return "", fmt.Errorf("record shim target: %w", err)
	}
	for _, name := range filtered {
		if err := linkShim(b.exePath, dir, name); err != nil {
			return "", fmt.Errorf("link shim %s: %w", name, err)
		}
	}
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	pruneOldDirs(base, key, isStaleShimDir)
	b.binDir = dir
	b.syncedKey = key
	return dir, nil
}

// BinDir returns the currently synced shim directory, if any.
func (b *CommandBridge) BinDir() string {
	if b == nil {
		return ""
	}
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	return b.binDir
}

// RegisterContext binds one managed shell execution so shim calls inherit its
// context, hooks, session ID, and egress route. Callers must pair every
// RegisterContext with DrainContext.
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
	return id
}

// DrainContext closes admission for id, waits briefly for any still-live shim
// to settle (e.g. a broken-pipe FIN racing shell exit), cancels genuinely
// abandoned live commands via onAbandoned, and waits for all in-flight host
// commands to finish unwinding before returning.
// Returns true only when commands were still live and abandoned by an
// uncanceled shell exit; commands already canceled by their own shim (such as
// a broken-pipe upstream stage finishing cleanup) wait cleanly without
// reporting abandonment.
func (b *CommandBridge) DrainContext(id string, onAbandoned func()) bool {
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
	pipeClosed := entry.pipeClosedCancels
	entry.pipeClosedCancels = nil
	var liveZeroCh chan struct{}
	if entry.live > 0 {
		liveZeroCh = make(chan struct{})
		entry.liveZeroCh = liveZeroCh
	}
	entry.mu.Unlock()
	for _, cancelFn := range pipeClosed {
		cancelFn()
	}
	if active == 0 {
		entry.cancel()
		return false
	}
	done := make(chan struct{})
	go func() {
		entry.wg.Wait()
		close(done)
	}()
	// Parent cancellation/timeout: skip the grace period, cancel and wait for
	// all in-flight host commands to unwind before reporting completion.
	if entry.ctx.Err() != nil {
		entry.cancel()
		if onAbandoned != nil {
			onAbandoned()
		}
		<-done
		return false
	}
	if liveZeroCh != nil {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-done:
			entry.cancel()
			return false
		case <-liveZeroCh:
			// Every active host command already settled (completed or received
			// shim cancel/disconnect); wait for post-cancellation cleanup below.
		case <-entry.ctx.Done():
			entry.cancel()
			if onAbandoned != nil {
				onAbandoned()
			}
			<-done
			return false
		case <-timer.C:
			entry.cancel()
			if onAbandoned != nil {
				onAbandoned()
			}
			<-done
			return true
		}
	}
	select {
	case <-done:
	case <-entry.ctx.Done():
		entry.cancel()
		if onAbandoned != nil {
			onAbandoned()
		}
		<-done
	}
	entry.cancel()
	return false
}

// Env prepends the shim directory to PATH and injects bridge IPC variables.
// When ctxID is empty, CYBER_CMD_CTX is explicitly set to "" so EnvInherit
// overrides any ambient context ID from an enclosing host process.
func (b *CommandBridge) Env(base []string, ctxID string) []string {
	if b == nil {
		return base
	}
	binDir := b.BinDir()
	shimMode := ""
	if mainShimEnabled.Load() {
		shimMode = bridgeShimModeMain
	}
	overrides := []string{
		bridgeAddrEnv + "=" + b.addr,
		bridgeTokenEnv + "=" + b.contextToken(ctxID),
		bridgeBinDirEnv + "=" + binDir,
		bridgeCtxEnv + "=" + ctxID,
		bridgeShimModeEnv + "=" + shimMode,
	}
	merged := coretool.MergeEnv(base, overrides)
	if binDir != "" {
		merged = prependPathEnv(merged, binDir)
	}
	// Avoid Go's -race runtime 1s default atexit sleep on short-lived shim exits
	// while preserving any caller- or host-configured GORACE options.
	gorace, _ := coretool.LookupEnv(merged, "GORACE")
	if gorace == "" {
		gorace = os.Getenv("GORACE")
	}
	if !strings.Contains(gorace, "atexit_sleep_ms") {
		val := "atexit_sleep_ms=0"
		if gorace != "" {
			val = gorace + " " + val
		}
		merged = coretool.MergeEnv(merged, []string{"GORACE=" + val})
	}
	return merged
}

// Close shuts down the bridge server, cancels active contexts, and closes
// active connections while leaving the reusable shim directory on disk.
func (b *CommandBridge) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.cancel()
		b.ctxMu.Lock()
		for id, entry := range b.contexts {
			entry.mu.Lock()
			entry.closed = true
			entry.mu.Unlock()
			entry.cancel()
			delete(b.contexts, id)
		}
		b.ctxMu.Unlock()
		_ = b.listener.Close()
		if b.cleanupIPC != nil {
			b.cleanupIPC()
		}
		b.connMu.Lock()
		b.connClosed = true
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
		if b.connClosed {
			b.connMu.Unlock()
			_ = conn.Close()
			return
		}
		b.conns[conn] = struct{}{}
		b.wg.Add(1)
		b.connMu.Unlock()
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

func (b *CommandBridge) acquireContext(id string) (context.Context, *coretool.Execution, func(), func(context.CancelFunc), func(), bool) {
	if id == "" {
		if b.ctx.Err() != nil {
			return nil, nil, nil, nil, nil, false
		}
		return b.ctx, nil, func() {}, func(context.CancelFunc) {}, func() {}, true
	}
	b.ctxMu.RLock()
	entry := b.contexts[id]
	b.ctxMu.RUnlock()
	// A non-empty ContextID that is no longer registered was already drained or
	// canceled; reject it instead of falling back to the unscoped bridge context.
	if entry == nil {
		return nil, nil, nil, nil, nil, false
	}
	entry.mu.Lock()
	if entry.closed || entry.ctx.Err() != nil {
		entry.mu.Unlock()
		return nil, nil, nil, nil, nil, false
	}
	entry.active++
	entry.live++
	entry.wg.Add(1)
	entry.mu.Unlock()
	var settleOnce sync.Once
	markSettled := func() {
		settleOnce.Do(func() {
			entry.mu.Lock()
			entry.live--
			if entry.closed && entry.live == 0 && entry.liveZeroCh != nil {
				close(entry.liveZeroCh)
			}
			entry.mu.Unlock()
		})
	}
	var pipeCloseOnce sync.Once
	markPipeClosed := func(cancelFn context.CancelFunc) {
		pipeCloseOnce.Do(func() {
			markSettled()
			if cancelFn == nil {
				return
			}
			entry.mu.Lock()
			closed := entry.closed
			if !closed {
				entry.pipeClosedCancels = append(entry.pipeClosedCancels, cancelFn)
			}
			entry.mu.Unlock()
			if closed {
				cancelFn()
			}
		})
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			markSettled()
			entry.mu.Lock()
			entry.active--
			entry.mu.Unlock()
			entry.wg.Done()
		})
	}
	return entry.ctx, entry.execution, markSettled, markPipeClosed, release, true
}

func (b *CommandBridge) handle(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(bridgeHandshakeBudget))
	kind, payload, err := readFrame(conn)
	if err != nil || kind != frameReq {
		return
	}
	var req bridgeRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return
	}
	expectedToken := b.contextToken(req.ContextID)
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(expectedToken)) != 1 {
		return
	}

	fc := &frameConn{conn: conn}
	if !validBridgeCommandName(req.Command) {
		_ = fc.send(frameStderr, []byte("invalid command name\n"))
		_ = fc.send(frameExit, []byte{126})
		halfCloseConn(conn, nil)
		return
	}

	baseCtx, parentExec, markSettled, markPipeClosed, releaseCtx, admitted := b.acquireContext(req.ContextID)
	if !admitted {
		_ = fc.send(frameExit, []byte{130})
		halfCloseConn(conn, nil)
		return
	}
	defer releaseCtx()
	_ = conn.SetReadDeadline(time.Time{})

	callCtx, cancel := context.WithCancel(toolargs.WithHostBridge(baseCtx))
	defer cancel()

	stdinBuf := newBridgeStdinBuffer(func(credit uint32) { _ = fc.sendCredit(credit) })
	defer stdinBuf.Close()

	var cancelExitCode atomic.Int32
	var shimCanceled atomic.Bool
	localSess := newBridgeLocalSession(fc, conn, req.LocalCommands, stdinBuf, baseCtx, &shimCanceled)
	if localSess != nil {
		callCtx = coretool.WithLocalSession(callCtx, localSess)
	}

	stopCancel := context.AfterFunc(callCtx, func() {
		stdinBuf.CloseWithError(callCtx.Err())
		// Bound any stalled socket write so the host command observes
		// cancellation promptly instead of deadlocking DrainContext. Keep the
		// write deadline at least as long as RunLocal's shim cancel grace so an
		// in-flight resource response does not sever the socket before frameExit.
		grace := 150 * time.Millisecond
		if baseCtx.Err() == nil {
			grace = 1500 * time.Millisecond
		} else if localSess.isActive() {
			grace = 500 * time.Millisecond
		}
		_ = conn.SetWriteDeadline(time.Now().Add(grace))
	})
	defer stopCancel()

	reader := bufio.NewReader(conn)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer stdinBuf.CloseEOF()
		for {
			k, data, rerr := readFrame(reader)
			if rerr != nil {
				localSess.onDisconnect()
				markSettled()
				cancel()
				return
			}
			switch k {
			case frameStdin:
				if err := stdinBuf.Push(data); err != nil {
					markSettled()
					cancel()
					return
				}
			case frameStdinEOF:
				stdinBuf.CloseEOF()
			case frameCancel:
				shimCanceled.Store(true)
				if len(data) == 1 && data[0] != 0 {
					cancelExitCode.Store(int32(data[0]))
				}
				markSettled()
				cancel()
				stdinBuf.CloseWithError(context.Canceled)
				// Keep reading until peer EOF so halfCloseConn waits for the shim
				// to receive any final output and frameExit cleanly.
			case framePipeClosed:
				markPipeClosed(cancel)
			case frameResourceReq:
				localSess.handleResourceReq(data)
			case frameArtifact:
				localSess.handleArtifact(data)
			case frameLoot:
				localSess.handleLoot(data)
			case frameLocalDone:
				localSess.handleLocalDone(data)
			}
		}
	}()

	var sessionID string
	if parentExec != nil {
		sessionID, _ = parentExec.WaitID(callCtx)
	}
	dir := req.Dir
	if dir == "" && parentExec != nil {
		dir = parentExec.Dir
	}
	if dir == "" {
		dir = b.workDir
	}
	stdout := &bridgeStreamWriter{fc: fc, kind: frameStdout}
	stderr := &bridgeStreamWriter{fc: fc, kind: frameStderr}
	child := &coretool.Execution{
		ID: sessionID, Dir: dir, Env: req.Env, EnvComplete: true,
		Stdin: stdinBuf, Stdout: stdout, Stderr: stderr,
	}
	if parentExec != nil {
		child.Route = parentExec.Route
		child.OnBackground = parentExec.OnBackground
	}

	var runErr error
	reg := b.currentRegistry()
	if resolvedCmd, ok := b.resolveAllowedCommand(reg, req.Command); ok {
		_, runErr = reg.Run(callCtx, append([]string{resolvedCmd}, req.Args...), child)
	} else {
		runErr = fmt.Errorf("%s: %w", req.Command, exec.ErrNotFound)
	}
	markSettled()
	stdinBuf.Close()
	stopCancel()

	if callCtx.Err() != nil {
		_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	} else {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	}
	_ = fc.send(frameExit, []byte{byte(bridgeExitCode(runErr, callCtx, int(cancelExitCode.Load()), stderr))})
	halfCloseConn(conn, readDone)
}

type closeWriter interface {
	CloseWrite() error
}

func halfCloseConn(conn net.Conn, readDone <-chan struct{}) {
	// Half-close write side so the shim drains stdout+exit cleanly before close
	// (critical on Windows Winsock and clean on Unix domain sockets).
	if cw, ok := conn.(closeWriter); ok {
		_ = cw.CloseWrite()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if readDone != nil {
			<-readDone
		} else {
			_, _ = io.Copy(io.Discard, conn)
		}
	}
}

type bridgeStreamWriter struct {
	fc   *frameConn
	kind byte
}

func (w *bridgeStreamWriter) Write(data []byte) (int, error) {
	total := 0
	for len(data) > 0 {
		n := min(len(data), bridgeChunkSize)
		if err := w.fc.send(w.kind, data[:n]); err != nil {
			return total, err
		}
		total += n
		data = data[n:]
	}
	return total, nil
}

func bridgeExitCode(err error, ctx context.Context, cancelCode int, stderr io.Writer) int {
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
	if ctx != nil && ctx.Err() != nil {
		if cancelCode > 0 {
			return clampExitCode(cancelCode)
		}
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
		if isReservedShellName(name) {
			continue
		}
		key := coretool.EnvKey(name)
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

func shimDirKey(exePath string, sortedNames []string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, exePath)
	if info, err := os.Stat(exePath); err == nil {
		_, _ = fmt.Fprintf(h, "|%d|%d", info.Size(), info.ModTime().UnixNano())
	}
	for _, name := range sortedNames {
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, name)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func isEphemeralTestBinary(exePath string) bool {
	lower := strings.ToLower(filepath.ToSlash(exePath))
	base := filepath.Base(lower)
	return strings.Contains(lower, "/go-build") || strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func prependPathEnv(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	sep := string(os.PathListSeparator)
	pathKey := coretool.EnvKey("PATH")
	for i, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || coretool.EnvKey(k) != pathKey {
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
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && coretool.EnvKey(k) == pathKey {
			if v != "" {
				return append(env, k+"="+dir+sep+v)
			}
			return append(env, k+"="+dir)
		}
	}
	return append(env, "PATH="+dir)
}

func shimsPresent(dir string, names []string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, shimTargetFile)); err != nil {
		return false
	}
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(dir, shimFileName(name))); err != nil {
			return false
		}
	}
	return true
}

func writeShimTarget(dir, exePath string) error {
	targetPath := filepath.Join(dir, shimTargetFile)
	if existing, err := os.ReadFile(targetPath); err == nil && string(existing) == exePath {
		return nil
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".target.%d.%s.tmp", os.Getpid(), randomHex(4)))
	if err := os.WriteFile(tmp, []byte(exePath), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, targetPath); err != nil {
		_ = os.Remove(tmp)
		if existing, rerr := os.ReadFile(targetPath); rerr == nil && string(existing) == exePath {
			return nil
		}
		return err
	}
	return nil
}

// isStaleShimDir reports whether dir belongs to an executable that has been
// deleted or replaced, or is a legacy shim directory without a target marker
// older than staleShimDirMinAge.
func isStaleShimDir(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, shimTargetFile))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		info, serr := os.Stat(dir)
		return serr == nil && time.Since(info.ModTime()) >= staleShimDirMinAge
	}
	exePath := string(raw)
	if exePath == "" {
		return false
	}
	exeInfo, err := os.Stat(exePath)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		shimInfo, serr := os.Stat(filepath.Join(dir, entry.Name()))
		if serr != nil {
			return errors.Is(serr, os.ErrNotExist)
		}
		return !os.SameFile(exeInfo, shimInfo)
	}
	return false
}

func sameFilePath(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

func pruneOldDirs(base, keepKey string, removeIf func(dir string) bool) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	type dirEntry struct {
		path  string
		mtime time.Time
	}
	var kept []dirEntry
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == keepKey {
			continue
		}
		full := filepath.Join(base, entry.Name())
		if removeIf != nil && removeIf(full) {
			_ = os.RemoveAll(full)
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		kept = append(kept, dirEntry{path: full, mtime: info.ModTime()})
	}
	if len(kept) <= maxRetainedShimDirs-1 {
		return
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].mtime.After(kept[j].mtime) })
	now := time.Now()
	for _, stale := range kept[maxRetainedShimDirs-1:] {
		if now.Sub(stale.mtime) >= staleShimDirMinAge {
			_ = os.RemoveAll(stale.path)
		}
	}
}

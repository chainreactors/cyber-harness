package terminal

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

const (
	bridgeShimModeEnv  = "CYBER_CMD_SHIM_MODE"
	bridgeShimModeMain = "main"

	frameLocalStart   byte = 11
	frameResourceReq  byte = 12
	frameResourceResp byte = 13
	frameArtifact     byte = 14
	frameLoot         byte = 15
	frameLocalDone    byte = 16

	resourceStatusOK       byte = 0
	resourceStatusNotFound byte = 1
	resourceStatusError    byte = 2
)

// mainShimEnabled records that this binary explicitly invokes HandleShim in
// main(), so CommandBridge injects CYBER_CMD_SHIM_MODE=main into child shells
// and lets tools/terminal.init() defer interception until main() passes the
// compiled-in local runners.
var mainShimEnabled atomic.Bool

// HandleShim registers main()-time shim interception with local runners.
// Binaries that support shim-local CLI execution call HandleShim at the start
// of main(). In parent processes it enables main-mode dispatch and returns
// immediately; in child shim processes it runs the shim and exits.
func HandleShim(runners map[string]coretool.LocalRunner) {
	mainShimEnabled.Store(true)
	if os.Getenv(bridgeAddrEnv) == "" || os.Getenv(bridgeTokenEnv) == "" {
		return
	}
	if binDir := os.Getenv(bridgeBinDirEnv); binDir != "" {
		if cmd, ok := isShimInvocation(binDir); ok {
			os.Exit(runShimClient(cmd, runners))
		}
	}
}

type localStartPayload struct {
	Command      string   `json:"command"`
	Args         []string `json:"args,omitempty"`
	ProxyURL     string   `json:"proxy_url,omitempty"`
	CAPath       string   `json:"ca_path,omitempty"`
	ExcludePaths []string `json:"exclude_paths,omitempty"`
}

type localResourceResult struct {
	data  []byte
	found bool
	err   error
}

type cachedResource struct {
	data  []byte
	found bool
}

type shimLocalClient struct {
	rt     *coretool.LocalRuntime
	fc     *frameConn
	closed <-chan struct{}

	nextID atomic.Uint64

	pendMu     sync.Mutex
	pendClosed bool
	pending    map[uint64]chan localResourceResult

	cacheMu sync.RWMutex
	cache   map[string]cachedResource
}

func newShimLocalClient(fc *frameConn, start localStartPayload, closed <-chan struct{}) *shimLocalClient {
	c := &shimLocalClient{
		fc:      fc,
		closed:  closed,
		pending: make(map[uint64]chan localResourceResult),
		cache:   make(map[string]cachedResource),
	}
	c.rt = coretool.NewLocalRuntime(
		start.Command,
		start.Args,
		start.ProxyURL,
		start.CAPath,
		start.ExcludePaths,
		c.resource,
		c.emitArtifact,
		c.emitLoot,
	)
	return c
}

func (c *shimLocalClient) resource(ctx context.Context, name string) ([]byte, error) {
	c.cacheMu.RLock()
	if entry, ok := c.cache[name]; ok {
		c.cacheMu.RUnlock()
		if !entry.found {
			return nil, coretool.ErrLocalResourceNotFound
		}
		return entry.data, nil
	}
	c.cacheMu.RUnlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := c.nextID.Add(1)
	ch := make(chan localResourceResult, 1)
	c.pendMu.Lock()
	if c.pendClosed {
		c.pendMu.Unlock()
		return nil, fmt.Errorf("bridge closed")
	}
	c.pending[id] = ch
	c.pendMu.Unlock()

	defer func() {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
	}()

	if err := c.fc.send(frameResourceReq, encodeResourceReq(id, name)); err != nil {
		return nil, err
	}

	select {
	case res, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("bridge closed")
		}
		if res.err != nil {
			return nil, res.err
		}
		c.cacheMu.Lock()
		c.cache[name] = cachedResource{data: res.data, found: res.found}
		c.cacheMu.Unlock()
		if !res.found {
			return nil, coretool.ErrLocalResourceNotFound
		}
		return res.data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, fmt.Errorf("bridge closed")
	}
}

func (c *shimLocalClient) emitArtifact(artifact coretool.LocalArtifact) error {
	payload, err := encodeArtifact(artifact)
	if err != nil {
		return err
	}
	return c.fc.send(frameArtifact, payload)
}

func (c *shimLocalClient) emitLoot(loot coretool.LocalLoot) error {
	payload, err := json.Marshal(loot)
	if err != nil {
		return err
	}
	return c.fc.send(frameLoot, payload)
}

func (c *shimLocalClient) deliverResourceResp(payload []byte) {
	id, status, body, ok := decodeResourceResp(payload)
	if !ok {
		return
	}
	c.pendMu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.pendMu.Unlock()
	if ch == nil {
		return
	}
	switch status {
	case resourceStatusOK:
		ch <- localResourceResult{data: body, found: true}
	case resourceStatusNotFound:
		ch <- localResourceResult{found: false}
	default:
		msg := string(body)
		if msg == "" {
			msg = "host resource error"
		}
		ch <- localResourceResult{err: errors.New(msg)}
	}
}

func (c *shimLocalClient) closePending() {
	c.pendMu.Lock()
	if c.pendClosed {
		c.pendMu.Unlock()
		return
	}
	c.pendClosed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.pendMu.Unlock()
}

type localDoneResult struct {
	code         int
	err          error
	disconnected bool
}

type activeLocalRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	spec     coretool.LocalSpec
	doneCh   chan localDoneResult
	doneOnce sync.Once
	resWG    sync.WaitGroup
}

func (r *activeLocalRun) finish(res localDoneResult) {
	r.doneOnce.Do(func() {
		r.doneCh <- res
	})
}

type bridgeLocalSession struct {
	fc           *frameConn
	conn         net.Conn
	supported    map[string]struct{}
	stdinBuf     *bridgeStdinBuffer
	baseCtx      context.Context
	shimCanceled *atomic.Bool

	mu     sync.Mutex
	active *activeLocalRun
}

func newBridgeLocalSession(fc *frameConn, conn net.Conn, commands []string, stdinBuf *bridgeStdinBuffer, baseCtx context.Context, shimCanceled *atomic.Bool) *bridgeLocalSession {
	if len(commands) == 0 {
		return nil
	}
	supported := make(map[string]struct{}, len(commands))
	for _, name := range commands {
		if validBridgeCommandName(name) {
			supported[name] = struct{}{}
		}
	}
	if len(supported) == 0 {
		return nil
	}
	return &bridgeLocalSession{
		fc:           fc,
		conn:         conn,
		supported:    supported,
		stdinBuf:     stdinBuf,
		baseCtx:      baseCtx,
		shimCanceled: shimCanceled,
	}
}

func (s *bridgeLocalSession) isActive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	active := s.active != nil
	s.mu.Unlock()
	return active
}

func (s *bridgeLocalSession) Supports(command string) bool {
	if s == nil || len(s.supported) == 0 {
		return false
	}
	if _, ok := s.supported[command]; !ok {
		return false
	}
	if s.stdinBuf != nil && s.stdinBuf.Pulled() {
		return false
	}
	return true
}

func (s *bridgeLocalSession) RunLocal(ctx context.Context, spec coretool.LocalSpec) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.Supports(spec.Command) {
		return fmt.Errorf("shim does not support local execution for %s", spec.Command)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	run := &activeLocalRun{
		ctx:    runCtx,
		cancel: runCancel,
		spec:   spec,
		doneCh: make(chan localDoneResult, 1),
	}

	s.mu.Lock()
	if s.active != nil {
		s.mu.Unlock()
		runCancel()
		return fmt.Errorf("concurrent local execution on one shim session is not supported")
	}
	s.active = run
	s.mu.Unlock()

	defer func() {
		runCancel()
		s.mu.Lock()
		if s.active == run {
			s.active = nil
		}
		s.mu.Unlock()
		run.resWG.Wait()
	}()

	startBytes, err := json.Marshal(localStartPayload{
		Command:      spec.Command,
		Args:         spec.Args,
		ProxyURL:     spec.ProxyURL,
		CAPath:       spec.CAPath,
		ExcludePaths: spec.ExcludePaths,
	})
	if err != nil {
		return err
	}
	if err := s.fc.send(frameLocalStart, startBytes); err != nil {
		return err
	}

	select {
	case res := <-run.doneCh:
		return localResultToError(res, runCtx)
	case <-runCtx.Done():
		if s.shimCanceled == nil || !s.shimCanceled.Load() {
			go func() { _ = s.fc.send(frameCancel, []byte{130}) }()
		}
		grace := 1500 * time.Millisecond
		if s.baseCtx != nil && s.baseCtx.Err() != nil {
			grace = 500 * time.Millisecond
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case res := <-run.doneCh:
			if !res.disconnected {
				return localResultToError(res, runCtx)
			}
			return runCtx.Err()
		case <-timer.C:
			_ = s.conn.Close()
			return runCtx.Err()
		}
	}
}

func localResultToError(res localDoneResult, ctx context.Context) error {
	if res.disconnected {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	if ctx != nil && ctx.Err() != nil && res.code != 0 {
		return &coretool.LocalExitError{Code: res.code, Err: ctx.Err()}
	}
	if res.err != nil {
		return res.err
	}
	if res.code != 0 {
		return &coretool.LocalExitError{Code: res.code}
	}
	return nil
}

func (s *bridgeLocalSession) handleResourceReq(data []byte) {
	if s == nil {
		return
	}
	id, name, ok := decodeResourceReq(data)
	if !ok {
		return
	}
	s.mu.Lock()
	run := s.active
	if run == nil {
		s.mu.Unlock()
		return
	}
	run.resWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer run.resWG.Done()
		if run.spec.Resource == nil {
			_ = s.fc.send(frameResourceResp, encodeResourceResp(id, resourceStatusNotFound, nil))
			return
		}
		blob, err := run.spec.Resource(run.ctx, name)
		switch {
		case err == nil:
			_ = s.fc.send(frameResourceResp, encodeResourceResp(id, resourceStatusOK, blob))
		case errors.Is(err, coretool.ErrLocalResourceNotFound):
			_ = s.fc.send(frameResourceResp, encodeResourceResp(id, resourceStatusNotFound, nil))
		default:
			_ = s.fc.send(frameResourceResp, encodeResourceResp(id, resourceStatusError, []byte(err.Error())))
		}
	}()
}

func (s *bridgeLocalSession) handleArtifact(data []byte) {
	if s == nil {
		return
	}
	art, ok := decodeArtifact(data)
	if !ok {
		return
	}
	s.mu.Lock()
	run := s.active
	s.mu.Unlock()
	if run != nil && run.spec.OnArtifact != nil {
		_ = run.spec.OnArtifact(run.ctx, art)
	}
}

func (s *bridgeLocalSession) handleLoot(data []byte) {
	if s == nil {
		return
	}
	var loot coretool.LocalLoot
	if err := json.Unmarshal(data, &loot); err != nil {
		return
	}
	s.mu.Lock()
	run := s.active
	s.mu.Unlock()
	if run != nil && run.spec.OnLoot != nil {
		_ = run.spec.OnLoot(run.ctx, loot)
	}
}

func (s *bridgeLocalSession) handleLocalDone(data []byte) {
	if s == nil {
		return
	}
	code, errMsg, ok := decodeLocalDone(data)
	if !ok {
		return
	}
	s.mu.Lock()
	run := s.active
	s.mu.Unlock()
	if run == nil {
		return
	}
	var err error
	if code != 0 || errMsg != "" {
		if code == 0 {
			code = 1
		}
		var inner error
		if errMsg != "" {
			inner = errors.New(errMsg)
		}
		err = &coretool.LocalExitError{Code: clampExitCode(code), Err: inner}
	}
	run.finish(localDoneResult{code: clampExitCode(code), err: err})
}

func (s *bridgeLocalSession) onDisconnect() {
	if s == nil {
		return
	}
	s.mu.Lock()
	run := s.active
	s.mu.Unlock()
	if run != nil {
		run.finish(localDoneResult{disconnected: true})
	}
}

func sortedRunnerNames(runners map[string]coretool.LocalRunner) []string {
	if len(runners) == 0 {
		return nil
	}
	names := make([]string, 0, len(runners))
	for name, fn := range runners {
		if fn != nil && validBridgeCommandName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func runLocalWithRecover(ctx context.Context, runner coretool.LocalRunner, rt *coretool.LocalRuntime) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%s panicked: %v", rt.Command, recovered)
		}
	}()
	return runner(ctx, rt)
}

func finishLocalRun(ctx context.Context, err error, sigCode int) (int, string) {
	if err == nil {
		if sigCode != 0 {
			return clampExitCode(sigCode), ""
		}
		return 0, ""
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return clampExitCode(exitErr.ExitCode()), err.Error()
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return clampExitCode(coded.ExitCode()), err.Error()
	}
	if ctx != nil && ctx.Err() != nil {
		if sigCode != 0 {
			return clampExitCode(sigCode), err.Error()
		}
		return 130, err.Error()
	}
	_, _ = fmt.Fprintln(os.Stderr, err)
	return 1, err.Error()
}

func encodeResourceReq(id uint64, name string) []byte {
	buf := make([]byte, 8+len(name))
	binary.BigEndian.PutUint64(buf[:8], id)
	copy(buf[8:], name)
	return buf
}

func decodeResourceReq(data []byte) (uint64, string, bool) {
	if len(data) < 8 {
		return 0, "", false
	}
	return binary.BigEndian.Uint64(data[:8]), string(data[8:]), true
}

func encodeResourceResp(id uint64, status byte, body []byte) []byte {
	buf := make([]byte, 9+len(body))
	binary.BigEndian.PutUint64(buf[:8], id)
	buf[8] = status
	copy(buf[9:], body)
	return buf
}

func decodeResourceResp(data []byte) (uint64, byte, []byte, bool) {
	if len(data) < 9 {
		return 0, 0, nil, false
	}
	return binary.BigEndian.Uint64(data[:8]), data[8], data[9:], true
}

func encodeArtifact(art coretool.LocalArtifact) ([]byte, error) {
	meta, err := json.Marshal(art)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 4+len(meta)+len(art.Data))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(meta)))
	copy(buf[4:4+len(meta)], meta)
	copy(buf[4+len(meta):], art.Data)
	return buf, nil
}

func decodeArtifact(data []byte) (coretool.LocalArtifact, bool) {
	var art coretool.LocalArtifact
	if len(data) < 4 {
		return art, false
	}
	metaLen := int(binary.BigEndian.Uint32(data[:4]))
	if metaLen <= 0 || 4+metaLen > len(data) {
		return art, false
	}
	if err := json.Unmarshal(data[4:4+metaLen], &art); err != nil {
		return art, false
	}
	raw := make([]byte, len(data)-(4+metaLen))
	copy(raw, data[4+metaLen:])
	art.Data = raw
	return art, true
}

func encodeLocalDone(code int, errMsg string) []byte {
	buf := make([]byte, 1+len(errMsg))
	buf[0] = byte(clampExitCode(code))
	copy(buf[1:], errMsg)
	return buf
}

func decodeLocalDone(data []byte) (int, string, bool) {
	if len(data) < 1 {
		return 0, "", false
	}
	return int(data[0]), string(data[1:]), true
}

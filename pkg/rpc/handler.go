package rpc

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/image"
	"github.com/jingkaihe/matchlock/pkg/sandbox"
	"github.com/jingkaihe/matchlock/pkg/state"
)

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	ID      *uint64         `json:"id,omitempty"`
}

type Response struct {
	JSONRPC string      `json:"jsonrpc"`
	Result  interface{} `json:"result,omitempty"`
	Error   *Error      `json:"error,omitempty"`
	ID      *uint64     `json:"id,omitempty"`
}

type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	ErrCodeParse          = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternal       = -32603
	ErrCodeVMFailed       = -32000
	ErrCodeExecFailed     = -32001
	ErrCodeFileFailed     = -32002
	ErrCodeCancelled      = -32003
)

type VM interface {
	ID() string
	Config() *api.Config
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Exec(ctx context.Context, command string, opts *api.ExecOptions) (*api.ExecResult, error)
	WriteFile(ctx context.Context, path string, content []byte, mode uint32) error
	ReadFile(ctx context.Context, path string) ([]byte, error)
	ListFiles(ctx context.Context, path string) ([]api.FileInfo, error)
	AddAllowedHosts(ctx context.Context, hosts []string) ([]string, error)
	RemoveAllowedHosts(ctx context.Context, hosts []string) ([]string, error)
	AllowedHosts(ctx context.Context) ([]string, error)
	Events() <-chan api.Event
	Close(ctx context.Context) error
}

type VMFactory func(ctx context.Context, config *api.Config) (VM, error)

type portForwardVM interface {
	StartPortForwards(ctx context.Context, addresses []string, forwards []api.PortForward) (*sandbox.PortForwardManager, error)
}

// execRelayVM is implemented by VM backends whose sandboxes can serve
// `matchlock exec` over a Unix socket. Concrete sandboxes (*sandbox.Sandbox)
// satisfy it; mocks and backends that do not simply skip the relay, preserving
// their previous behaviour.
type execRelayVM interface {
	StartExecRelay(socketPath string) (*sandbox.ExecRelay, error)
}

type interactiveExecVM interface {
	ExecInteractive(ctx context.Context, command string, opts *api.ExecOptions, rows, cols uint16, stdin io.Reader, stdout io.Writer, resizeCh <-chan [2]uint16) (int, error)
}

type execInputChunk struct {
	Data []byte
	EOF  bool
}

type execInputReader struct {
	ctx context.Context
	ch  <-chan execInputChunk
	buf []byte
}

func (r *execInputReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		select {
		case <-r.ctx.Done():
			return 0, io.EOF
		case chunk, ok := <-r.ch:
			if !ok || chunk.EOF {
				return 0, io.EOF
			}
			r.buf = chunk.Data
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// ImageResolver resolves a stored image tag to its stable identity. It is
// used by the "resolve_image" RPC method. When nil, that method returns an
// error indicating the resolver is not configured.
type ImageResolver func(ctx context.Context, tag string) (*image.Identity, error)

type Handler struct {
	factory   VMFactory
	imageRes  ImageResolver
	vm        VM
	lastVMID  string
	pfManager *sandbox.PortForwardManager
	pfMu      sync.Mutex   // serializes port-forward manager replacement
	vmMu      sync.RWMutex // protects vm field
	events    chan api.Event
	stdin     io.Reader
	stdout    io.Writer
	mu        sync.Mutex // protects stdout writes
	closed    atomic.Bool
	wg        sync.WaitGroup // tracks in-flight requests
	cancelsMu sync.Mutex
	cancels   map[uint64]context.CancelFunc // per-request cancel funcs
	execMu    sync.RWMutex
	execPipes map[uint64]chan execInputChunk
	execTTYs  map[uint64]execTTYSession
	runMu     sync.Mutex
	runCancel context.CancelFunc
	// entryCancel stops a launch-started image ENTRYPOINT/CMD exec when VM closes.
	entryCancel  context.CancelFunc
	logPathForVM func(string) string
	// execRelay serves `matchlock exec` for the current VM. It is nil for VMs
	// whose backend does not implement execRelayVM and is guarded by vmMu.
	execRelay *sandbox.ExecRelay
	// dumpSink is the host event sink of the most recently created VM, used by
	// the additive SIGUSR1 session dump when no VM is currently attached. It is
	// written by cacheSessionDumpSink and read by sessionDumpFallbackSink.
	dumpSink atomic.Pointer[observe.Sink]
}

// HandlerOption configures a Handler.
type HandlerOption func(*Handler)

// WithImageResolver sets the resolver used by the "resolve_image" RPC method.
func WithImageResolver(r ImageResolver) HandlerOption {
	return func(h *Handler) { h.imageRes = r }
}

type execTTYSession struct {
	stdin  chan execInputChunk
	resize chan [2]uint16
}

func NewHandler(factory VMFactory, stdin io.Reader, stdout io.Writer, opts ...HandlerOption) *Handler {
	h := &Handler{
		factory:   factory,
		events:    make(chan api.Event, 100),
		stdin:     stdin,
		stdout:    stdout,
		cancels:   make(map[uint64]context.CancelFunc),
		execPipes: make(map[uint64]chan execInputChunk),
		execTTYs:  make(map[uint64]execTTYSession),
		logPathForVM: func(vmID string) string {
			return state.NewManager().ConsoleLogPath(vmID)
		},
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

func (h *Handler) Run(ctx context.Context) error {
	runCtx, runCancel := context.WithCancel(ctx)
	h.runMu.Lock()
	h.runCancel = runCancel
	h.runMu.Unlock()
	defer func() {
		runCancel()
		h.runMu.Lock()
		h.runCancel = nil
		h.runMu.Unlock()
	}()

	go h.eventLoop(runCtx)

	// Additive diagnostic surface: SIGUSR1 dumps the live host VFS sessions.
	// It uses its own channel, so the SIGINT/SIGTERM handling elsewhere is
	// unchanged, and it is detached (and awaited) when Run returns.
	stopSessionDump := h.startSessionDumpSignal(runCtx, os.Stderr)
	defer stopSessionDump()

	scanner := bufio.NewScanner(h.stdin)
	scanner.Buffer(make([]byte, 1024*1024), 10*1024*1024)

	for scanner.Scan() {
		if h.closed.Load() {
			break
		}

		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			h.sendError(nil, ErrCodeParse, "Parse error")
			continue
		}

		// Handle cancel requests immediately (no goroutine, no wg)
		if req.Method == "cancel" {
			resp := h.handleCancel(&req)
			if resp != nil {
				h.sendResponse(resp)
			}
			continue
		}

		// Create and close run synchronously to avoid races
		if req.Method == "create" || req.Method == "close" {
			h.wg.Wait()
			resp := h.handleRequest(runCtx, &req)
			if resp != nil {
				h.sendResponse(resp)
			}
			continue
		}

		// Keep stdin and stdin EOF notifications in transport order.
		// These methods share per-request channels and can race if handled
		// in separate goroutines.
		if isExecInputMethod(req.Method) {
			resp := h.handleRequest(runCtx, &req)
			if resp != nil {
				h.sendResponse(resp)
			}
			continue
		}

		h.wg.Add(1)
		go func(r Request) {
			defer h.wg.Done()

			reqCtx, cancel := context.WithCancel(runCtx)
			defer cancel()

			if r.ID != nil {
				h.cancelsMu.Lock()
				h.cancels[*r.ID] = cancel
				h.cancelsMu.Unlock()

				defer func() {
					h.cancelsMu.Lock()
					delete(h.cancels, *r.ID)
					h.cancelsMu.Unlock()
				}()
			}

			handleCtx := reqCtx
			if r.Method == "port_forward" {
				// Port-forward listeners should outlive the request lifetime.
				// They are explicitly closed by a subsequent port_forward call
				// or during close, but they should still stop when the RPC
				// transport goes away.
				handleCtx = runCtx
			}

			resp := h.handleRequest(handleCtx, &r)
			if resp != nil {
				h.sendResponse(resp)
			}
		}(req)
	}

	h.stopRun()
	h.wg.Wait()
	return scanner.Err()
}

func isExecInputMethod(method string) bool {
	switch method {
	case "exec_pipe.stdin", "exec_pipe.stdin_eof", "exec_tty.stdin", "exec_tty.stdin_eof":
		return true
	default:
		return false
	}
}

func (h *Handler) handleRequest(ctx context.Context, req *Request) *Response {
	switch req.Method {
	case "create":
		return h.handleCreate(ctx, req)
	case "resolve_image":
		return h.handleResolveImage(ctx, req)
	case "exec":
		return h.handleExec(ctx, req)
	case "exec_stream":
		return h.handleExecStream(ctx, req)
	case "exec_pipe":
		return h.handleExecPipe(ctx, req)
	case "exec_tty":
		return h.handleExecTTY(ctx, req)
	case "exec_pipe.stdin":
		return h.handleExecPipeStdin(req)
	case "exec_pipe.stdin_eof":
		return h.handleExecPipeStdinEOF(req)
	case "exec_tty.stdin":
		return h.handleExecTTYStdin(req)
	case "exec_tty.stdin_eof":
		return h.handleExecTTYStdinEOF(req)
	case "exec_tty.resize":
		return h.handleExecTTYResize(req)
	case "write_file":
		return h.handleWriteFile(ctx, req)
	case "read_file":
		return h.handleReadFile(ctx, req)
	case "list_files":
		return h.handleListFiles(ctx, req)
	case "log":
		return h.handleLog(req)
	case "log_stream":
		return h.handleLogStream(ctx, req)
	case "allow_list_add":
		return h.handleAllowListAdd(ctx, req)
	case "allow_list_delete":
		return h.handleAllowListDelete(ctx, req)
	case "port_forward":
		return h.handlePortForward(ctx, req)
	case "vfs_stats":
		return h.handleVFSStats(req)
	case "vfs_drop_session":
		return h.handleVFSDropSession(req)
	case "close":
		return h.handleClose(ctx, req)
	default:
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeMethodNotFound, Message: "Method not found"},
			ID:      req.ID,
		}
	}
}

func (h *Handler) getVM() VM {
	h.vmMu.RLock()
	defer h.vmMu.RUnlock()
	return h.vm
}

func (h *Handler) currentVMID() string {
	h.vmMu.RLock()
	defer h.vmMu.RUnlock()
	if h.vm != nil {
		return h.vm.ID()
	}
	return h.lastVMID
}

func (h *Handler) handleCreate(ctx context.Context, req *Request) *Response {
	var params api.Config
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
				ID:      req.ID,
			}
		}
	}

	if params.Image == "" {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "image is required (e.g., alpine:latest)"},
			ID:      req.ID,
		}
	}
	if params.ID != "" {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "id is internal-only and cannot be set"},
			ID:      req.ID,
		}
	}

	// Validate the raw, unmerged params at the boundary. Merge only overrides
	// non-zero fields, so a malformed request (for example swap_mb: -1) must be
	// rejected here rather than relying solely on post-merge validation, which
	// would otherwise normalize the bad value against the defaults first.
	if err := params.Validate(); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	config := api.DefaultConfig().Merge(&params)
	if err := config.Validate(); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	vm, err := h.factory(ctx, config)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	if err := vm.Start(ctx); err != nil {
		vm.Close(ctx)
		state.NewManager().Remove(vm.ID())
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}
	entryCancel, err := startImageEntrypoint(ctx, vm)
	if err != nil {
		vm.Close(ctx)
		state.NewManager().Remove(vm.ID())
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	// Expose the same exec socket a `run`-created VM gets so a separate
	// `matchlock exec` process can inspect an RPC-created VM. Fail closed:
	// without the socket the VM is unreachable from the CLI.
	relay, err := h.startVMExecRelay(vm)
	if err != nil {
		if entryCancel != nil {
			entryCancel()
		}
		vm.Close(ctx)
		state.NewManager().Remove(vm.ID())
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	h.vmMu.Lock()
	oldRelay := h.execRelay
	h.execRelay = relay
	if h.pfManager != nil {
		_ = h.pfManager.Close()
		h.pfManager = nil
	}
	if h.entryCancel != nil {
		h.entryCancel()
		h.entryCancel = nil
	}
	h.entryCancel = entryCancel
	h.vm = vm
	h.lastVMID = vm.ID()
	h.vmMu.Unlock()

	// Remember the host event sink so a SIGUSR1 dump still records into this
	// VM's timeline after it is closed.
	h.cacheSessionDumpSink(vm)

	// Stop the replaced VM's relay outside the lock; its VM record is left to
	// the caller (the pre-existing create-replacement behaviour).
	if oldRelay != nil {
		oldRelay.Stop()
	}

	go func() {
		for event := range vm.Events() {
			h.events <- event
		}
	}()

	result := map[string]interface{}{
		"id": vm.ID(),
	}

	return &Response{
		JSONRPC: "2.0",
		Result:  result,
		ID:      req.ID,
	}
}

// startVMExecRelay starts the exec relay for a VM whose backend implements
// execRelayVM, listening at the state manager's per-VM exec socket path. It
// returns (nil, nil) for backends without relay support (for example mocks and
// non-sandbox implementations), preserving their previous behaviour.
func (h *Handler) startVMExecRelay(vm VM) (*sandbox.ExecRelay, error) {
	relayVM, ok := vm.(execRelayVM)
	if !ok {
		return nil, nil
	}

	socketPath := state.NewManager().ExecSocketPath(vm.ID())
	relay, err := relayVM.StartExecRelay(socketPath)
	if err != nil {
		return nil, fmt.Errorf("start exec relay at %s: %s", socketPath, err)
	}
	return relay, nil
}

func (h *Handler) handleResolveImage(ctx context.Context, req *Request) *Response {
	if h.imageRes == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidRequest, Message: "resolve_image is not supported by this RPC server"},
			ID:      req.ID,
		}
	}

	var params struct {
		Tag string `json:"tag"`
	}
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
				ID:      req.ID,
			}
		}
	}
	if params.Tag == "" {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "tag is required (e.g., igorhvr/bedlam-ubuntu)"},
			ID:      req.ID,
		}
	}

	identity, err := h.imageRes(ctx, params.Tag)
	if err != nil {
		code := ErrCodeInternal
		if errors.Is(err, image.ErrImageNotFound) || image.IsIdentityMismatch(err) {
			code = ErrCodeInvalidParams
		}
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: code, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result:  identity,
		ID:      req.ID,
	}
}

func startImageEntrypoint(
	ctx context.Context, vm VM,
) (context.CancelFunc, error) {
	cfg := vm.Config()
	if cfg == nil || !cfg.LaunchEntrypoint || cfg.ImageCfg == nil {
		return nil, nil
	}

	commandArgs := cfg.ImageCfg.ComposeCommand(nil)
	if len(commandArgs) == 0 {
		return nil, nil
	}

	command := api.ShellQuoteArgs(commandArgs)
	entryCtx, cancel := context.WithCancel(context.Background())
	logWriter, err := openVMLogAppender(state.NewManager().ConsoleLogPath(vm.ID()))
	if err != nil {
		logWriter = nil
	}
	type runResult struct {
		result *api.ExecResult
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		stdout := io.Discard
		stderr := io.Discard
		if logWriter != nil {
			stdout = logWriter
			stderr = logWriter
		}
		// Force pipe-mode execution so detached startup never buffers unbounded
		// stdout/stderr in host memory.
		result, err := vm.Exec(entryCtx, command, &api.ExecOptions{
			Stdin:  strings.NewReader(""),
			Stdout: stdout,
			Stderr: stderr,
		})
		if logWriter != nil {
			_ = logWriter.Close()
		}
		done <- runResult{result: result, err: err}
	}()

	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()

	select {
	case rr := <-done:
		cancel()
		if logWriter != nil {
			_ = logWriter.Close()
		}
		if rr.err != nil {
			return nil, fmt.Errorf("start image entrypoint: %s", rr.err)
		}
		if rr.result != nil && rr.result.ExitCode != 0 {
			return nil, fmt.Errorf("start image entrypoint: exit code %d", rr.result.ExitCode)
		}
		return nil, nil
	case <-timer.C:
		return cancel, nil
	case <-ctx.Done():
		cancel()
		if logWriter != nil {
			_ = logWriter.Close()
		}
		return nil, ctx.Err()
	}
}

func openVMLogAppender(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
}

func (h *Handler) handleExec(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Command    string `json:"command"`
		WorkingDir string `json:"working_dir,omitempty"`
		User       string `json:"user,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	opts := &api.ExecOptions{
		WorkingDir: params.WorkingDir,
		User:       params.User,
	}

	result, err := vm.Exec(ctx, params.Command, opts)
	if err != nil {
		code := ErrCodeExecFailed
		if ctx.Err() != nil {
			code = ErrCodeCancelled
		}
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: code, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"exit_code":   result.ExitCode,
			"stdout":      base64.StdEncoding.EncodeToString(result.Stdout),
			"stderr":      base64.StdEncoding.EncodeToString(result.Stderr),
			"duration_ms": result.DurationMS,
		},
		ID: req.ID,
	}
}

// handleExecStream executes a command and streams stdout/stderr as JSON-RPC
// notifications before sending the final response with the exit code.
//
// Notifications:
//
//	{"jsonrpc":"2.0","method":"exec_stream.stdout","params":{"id":<req_id>,"data":"<base64>"}}
//	{"jsonrpc":"2.0","method":"exec_stream.stderr","params":{"id":<req_id>,"data":"<base64>"}}
//
// Final response:
//
//	{"jsonrpc":"2.0","id":<req_id>,"result":{"exit_code":0,"duration_ms":123}}
func (h *Handler) handleExecStream(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Command    string `json:"command"`
		WorkingDir string `json:"working_dir,omitempty"`
		User       string `json:"user,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	reqID := req.ID
	stdoutWriter := &streamWriter{handler: h, reqID: reqID, method: "exec_stream.stdout"}
	stderrWriter := &streamWriter{handler: h, reqID: reqID, method: "exec_stream.stderr"}

	opts := &api.ExecOptions{
		WorkingDir: params.WorkingDir,
		User:       params.User,
		Stdout:     stdoutWriter,
		Stderr:     stderrWriter,
	}

	result, err := vm.Exec(ctx, params.Command, opts)
	if err != nil {
		code := ErrCodeExecFailed
		if ctx.Err() != nil {
			code = ErrCodeCancelled
		}
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: code, Message: err.Error()},
			ID:      req.ID,
		}
	}

	// For streaming, stdout/stderr were already sent as notifications.
	// If the VM backend didn't use the writers (fell back to buffered), send them now.
	if !stdoutWriter.used && len(result.Stdout) > 0 {
		h.sendStreamData(reqID, "exec_stream.stdout", result.Stdout)
	}
	if !stderrWriter.used && len(result.Stderr) > 0 {
		h.sendStreamData(reqID, "exec_stream.stderr", result.Stderr)
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"exit_code":   result.ExitCode,
			"duration_ms": result.DurationMS,
		},
		ID: req.ID,
	}
}

func (h *Handler) handleExecPipe(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	if req.ID == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidRequest, Message: "exec_pipe requires request id"},
		}
	}

	var params struct {
		Command    string `json:"command"`
		WorkingDir string `json:"working_dir,omitempty"`
		User       string `json:"user,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	stdinCh := make(chan execInputChunk, 64)
	h.execMu.Lock()
	h.execPipes[*req.ID] = stdinCh
	h.execMu.Unlock()
	defer func() {
		h.execMu.Lock()
		delete(h.execPipes, *req.ID)
		h.execMu.Unlock()
		close(stdinCh)
	}()

	h.sendRequestNotification(req.ID, "exec_pipe.ready", nil)

	reqID := req.ID
	stdoutWriter := &streamWriter{handler: h, reqID: reqID, method: "exec_pipe.stdout"}
	stderrWriter := &streamWriter{handler: h, reqID: reqID, method: "exec_pipe.stderr"}
	stdinReader := &execInputReader{ctx: ctx, ch: stdinCh}

	opts := &api.ExecOptions{
		WorkingDir: params.WorkingDir,
		User:       params.User,
		Stdin:      stdinReader,
		Stdout:     stdoutWriter,
		Stderr:     stderrWriter,
	}

	result, err := vm.Exec(ctx, params.Command, opts)
	if err != nil {
		code := ErrCodeExecFailed
		if ctx.Err() != nil {
			code = ErrCodeCancelled
		}
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: code, Message: err.Error()},
			ID:      req.ID,
		}
	}

	if !stdoutWriter.used && len(result.Stdout) > 0 {
		h.sendStreamData(reqID, "exec_pipe.stdout", result.Stdout)
	}
	if !stderrWriter.used && len(result.Stderr) > 0 {
		h.sendStreamData(reqID, "exec_pipe.stderr", result.Stderr)
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"exit_code":   result.ExitCode,
			"duration_ms": result.DurationMS,
		},
		ID: req.ID,
	}
}

func (h *Handler) handleExecTTY(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	if req.ID == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidRequest, Message: "exec_tty requires request id"},
		}
	}

	interactiveVM, ok := vm.(interactiveExecVM)
	if !ok {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM backend does not support interactive exec"},
			ID:      req.ID,
		}
	}

	var params struct {
		Command    string `json:"command"`
		WorkingDir string `json:"working_dir,omitempty"`
		User       string `json:"user,omitempty"`
		Rows       uint16 `json:"rows,omitempty"`
		Cols       uint16 `json:"cols,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}
	if params.Rows == 0 {
		params.Rows = 24
	}
	if params.Cols == 0 {
		params.Cols = 80
	}

	stdinCh := make(chan execInputChunk, 64)
	resizeCh := make(chan [2]uint16, 16)
	h.execMu.Lock()
	h.execTTYs[*req.ID] = execTTYSession{
		stdin:  stdinCh,
		resize: resizeCh,
	}
	h.execMu.Unlock()
	defer func() {
		h.execMu.Lock()
		delete(h.execTTYs, *req.ID)
		h.execMu.Unlock()
		close(stdinCh)
		close(resizeCh)
	}()

	h.sendRequestNotification(req.ID, "exec_tty.ready", nil)

	stdinReader := &execInputReader{ctx: ctx, ch: stdinCh}
	stdoutWriter := &streamWriter{handler: h, reqID: req.ID, method: "exec_tty.stdout"}
	opts := &api.ExecOptions{
		WorkingDir: params.WorkingDir,
		User:       params.User,
	}

	start := time.Now()
	exitCode, err := interactiveVM.ExecInteractive(ctx, params.Command, opts, params.Rows, params.Cols, stdinReader, stdoutWriter, resizeCh)
	if err != nil {
		code := ErrCodeExecFailed
		if ctx.Err() != nil {
			code = ErrCodeCancelled
		}
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: code, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"exit_code":   exitCode,
			"duration_ms": time.Since(start).Milliseconds(),
		},
		ID: req.ID,
	}
}

func (h *Handler) handleExecPipeStdin(req *Request) *Response {
	var params struct {
		ID   *uint64 `json:"id"`
		Data string  `json:"data"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == nil {
		return nil
	}

	data, err := base64.StdEncoding.DecodeString(params.Data)
	if err != nil {
		return nil
	}

	h.execMu.RLock()
	stdinCh, ok := h.execPipes[*params.ID]
	h.execMu.RUnlock()
	if !ok {
		return nil
	}

	safeSendExecInput(stdinCh, execInputChunk{Data: data})
	return nil
}

func (h *Handler) handleExecPipeStdinEOF(req *Request) *Response {
	var params struct {
		ID *uint64 `json:"id"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == nil {
		return nil
	}

	h.execMu.RLock()
	stdinCh, ok := h.execPipes[*params.ID]
	h.execMu.RUnlock()
	if !ok {
		return nil
	}

	safeSendExecInput(stdinCh, execInputChunk{EOF: true})
	return nil
}

func (h *Handler) handleExecTTYStdin(req *Request) *Response {
	var params struct {
		ID   *uint64 `json:"id"`
		Data string  `json:"data"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == nil {
		return nil
	}

	data, err := base64.StdEncoding.DecodeString(params.Data)
	if err != nil {
		return nil
	}

	h.execMu.RLock()
	session, ok := h.execTTYs[*params.ID]
	h.execMu.RUnlock()
	if !ok {
		return nil
	}

	safeSendExecInput(session.stdin, execInputChunk{Data: data})
	return nil
}

func (h *Handler) handleExecTTYStdinEOF(req *Request) *Response {
	var params struct {
		ID *uint64 `json:"id"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == nil {
		return nil
	}

	h.execMu.RLock()
	session, ok := h.execTTYs[*params.ID]
	h.execMu.RUnlock()
	if !ok {
		return nil
	}

	safeSendExecInput(session.stdin, execInputChunk{EOF: true})
	return nil
}

func (h *Handler) handleExecTTYResize(req *Request) *Response {
	var params struct {
		ID   *uint64 `json:"id"`
		Rows uint16  `json:"rows"`
		Cols uint16  `json:"cols"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == nil {
		return nil
	}

	h.execMu.RLock()
	session, ok := h.execTTYs[*params.ID]
	h.execMu.RUnlock()
	if !ok {
		return nil
	}

	safeSendTTYResize(session.resize, [2]uint16{params.Rows, params.Cols})
	return nil
}

func safeSendExecInput(ch chan execInputChunk, chunk execInputChunk) {
	defer func() { _ = recover() }()
	ch <- chunk
}

func safeSendTTYResize(ch chan [2]uint16, size [2]uint16) {
	defer func() { _ = recover() }()
	ch <- size
}

// streamWriter implements io.Writer and sends each Write as a JSON-RPC notification.
type streamWriter struct {
	handler *Handler
	reqID   *uint64
	method  string
	used    bool
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.used = true
	if err := w.handler.sendStreamData(w.reqID, w.method, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (h *Handler) sendStreamData(reqID *uint64, method string, data []byte) error {
	return h.sendRequestNotification(reqID, method, map[string]interface{}{
		"data": base64.StdEncoding.EncodeToString(data),
	})
}

func (h *Handler) sendRequestNotification(reqID *uint64, method string, extraParams map[string]interface{}) error {
	h.mu.Lock()
	params := map[string]interface{}{
		"id": reqID,
	}
	for k, v := range extraParams {
		params[k] = v
	}

	notification := map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	encoded, _ := json.Marshal(notification)
	_, err := fmt.Fprintln(h.stdout, string(encoded))
	h.mu.Unlock()
	if err != nil {
		h.stopRun()
	}
	return err
}

func (h *Handler) handleWriteFile(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Mode    uint32 `json:"mode,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	content, err := base64.StdEncoding.DecodeString(params.Content)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "invalid base64 content"},
			ID:      req.ID,
		}
	}

	mode := params.Mode
	if mode == 0 {
		mode = 0644
	}

	if err := vm.WriteFile(ctx, params.Path, content, mode); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeFileFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result:  map[string]interface{}{},
		ID:      req.ID,
	}
}

func (h *Handler) handleReadFile(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	content, err := vm.ReadFile(ctx, params.Path)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeFileFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"content": base64.StdEncoding.EncodeToString(content),
		},
		ID: req.ID,
	}
}

func (h *Handler) handleListFiles(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}

	files, err := vm.ListFiles(ctx, params.Path)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeFileFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"files": files,
		},
		ID: req.ID,
	}
}

func (h *Handler) handleLog(req *Request) *Response {
	vmID := h.currentVMID()
	if vmID == "" {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	data, err := state.ReadLogFile(h.logPathForVM(vmID))
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeFileFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"content": base64.StdEncoding.EncodeToString(data),
		},
		ID: req.ID,
	}
}

func (h *Handler) handleLogStream(ctx context.Context, req *Request) *Response {
	vmID := h.currentVMID()
	if vmID == "" {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	if req.ID == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidRequest, Message: "log_stream requires request id"},
		}
	}

	writer := &streamWriter{handler: h, reqID: req.ID, method: "log_stream.data"}
	if err := state.CopyLogFile(ctx, h.logPathForVM(vmID), writer, true); err != nil {
		code := ErrCodeFileFailed
		if ctx.Err() != nil {
			code = ErrCodeCancelled
		}
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: code, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result:  map[string]interface{}{},
		ID:      req.ID,
	}
}

func (h *Handler) handleAllowListAdd(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Hosts []string `json:"hosts"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}
	if len(params.Hosts) == 0 {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "hosts is required"},
			ID:      req.ID,
		}
	}

	added, err := vm.AddAllowedHosts(ctx, params.Hosts)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}
	allowedHosts, err := vm.AllowedHosts(ctx)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"added":         added,
			"allowed_hosts": allowedHosts,
		},
		ID: req.ID,
	}
}

func (h *Handler) handleAllowListDelete(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	var params struct {
		Hosts []string `json:"hosts"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}
	if len(params.Hosts) == 0 {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "hosts is required"},
			ID:      req.ID,
		}
	}

	removed, err := vm.RemoveAllowedHosts(ctx, params.Hosts)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}
	allowedHosts, err := vm.AllowedHosts(ctx)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"removed":       removed,
			"allowed_hosts": allowedHosts,
		},
		ID: req.ID,
	}
}

func (h *Handler) handleClose(ctx context.Context, req *Request) *Response {
	h.closed.Store(true)

	var params struct {
		TimeoutSeconds float64 `json:"timeout_seconds"`
	}
	if req.Params != nil {
		json.Unmarshal(req.Params, &params)
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(params.TimeoutSeconds*float64(time.Second)))
	defer cancel()

	h.vmMu.Lock()
	vm := h.vm
	h.vm = nil
	pfManager := h.pfManager
	h.pfManager = nil
	entryCancel := h.entryCancel
	h.entryCancel = nil
	relay := h.execRelay
	h.execRelay = nil
	h.vmMu.Unlock()
	if entryCancel != nil {
		entryCancel()
	}
	// Stop accepting exec connections before tearing the VM down so a
	// concurrent `matchlock exec` fails fast instead of racing machine.Close.
	if relay != nil {
		relay.Stop()
	}

	if pfManager != nil {
		if err := pfManager.Close(); err != nil {
			return &Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
				ID:      req.ID,
			}
		}
	}

	if vm != nil {
		if err := vm.Close(ctx); err != nil {
			code := ErrCodeVMFailed
			if ctx.Err() != nil {
				code = ErrCodeCancelled
			}
			return &Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: code, Message: err.Error()},
				ID:      req.ID,
			}
		}
	}

	return &Response{
		JSONRPC: "2.0",
		Result:  map[string]interface{}{},
		ID:      req.ID,
	}
}

func (h *Handler) handlePortForward(ctx context.Context, req *Request) *Response {
	vm := h.getVM()
	if vm == nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM not created"},
			ID:      req.ID,
		}
	}

	pfvm, ok := vm.(portForwardVM)
	if !ok {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: "VM backend does not support port-forward"},
			ID:      req.ID,
		}
	}

	var params struct {
		Forwards  []api.PortForward `json:"forwards"`
		Addresses []string          `json:"addresses,omitempty"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
			ID:      req.ID,
		}
	}
	if len(params.Forwards) == 0 {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeInvalidParams, Message: "forwards is required"},
			ID:      req.ID,
		}
	}
	if len(params.Addresses) == 0 {
		params.Addresses = []string{"127.0.0.1"}
	}

	h.pfMu.Lock()
	defer h.pfMu.Unlock()

	h.vmMu.Lock()
	old := h.pfManager
	h.pfManager = nil
	h.vmMu.Unlock()
	if old != nil {
		_ = old.Close()
	}

	manager, err := pfvm.StartPortForwards(ctx, params.Addresses, params.Forwards)
	if err != nil {
		return &Response{
			JSONRPC: "2.0",
			Error:   &Error{Code: ErrCodeVMFailed, Message: err.Error()},
			ID:      req.ID,
		}
	}

	h.vmMu.Lock()
	h.pfManager = manager
	h.vmMu.Unlock()

	return &Response{
		JSONRPC: "2.0",
		Result: map[string]interface{}{
			"bindings": manager.Bindings(),
		},
		ID: req.ID,
	}
}

func (h *Handler) handleCancel(req *Request) *Response {
	var params struct {
		ID uint64 `json:"id"`
	}
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &Response{
				JSONRPC: "2.0",
				Error:   &Error{Code: ErrCodeInvalidParams, Message: err.Error()},
				ID:      req.ID,
			}
		}
	}

	h.cancelsMu.Lock()
	cancel, ok := h.cancels[params.ID]
	h.cancelsMu.Unlock()

	if ok {
		cancel()
	}

	return &Response{
		JSONRPC: "2.0",
		Result:  map[string]interface{}{"cancelled": ok},
		ID:      req.ID,
	}
}

func (h *Handler) eventLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-h.events:
			if !ok {
				return
			}
			h.sendEvent(event)
		}
	}
}

func (h *Handler) sendResponse(resp *Response) {
	h.mu.Lock()
	data, _ := json.Marshal(resp)
	_, err := fmt.Fprintln(h.stdout, string(data))
	h.mu.Unlock()
	if err != nil {
		h.stopRun()
	}
}

func (h *Handler) sendError(id *uint64, code int, message string) {
	h.sendResponse(&Response{
		JSONRPC: "2.0",
		Error:   &Error{Code: code, Message: message},
		ID:      id,
	})
}

func (h *Handler) sendEvent(event api.Event) {
	h.mu.Lock()
	notification := map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "event",
		"params":  event,
	}
	data, _ := json.Marshal(notification)
	_, err := fmt.Fprintln(h.stdout, string(data))
	h.mu.Unlock()
	if err != nil {
		h.stopRun()
	}
}

func (h *Handler) stopRun() {
	h.closed.Store(true)

	if closer, ok := h.stdin.(io.Closer); ok {
		_ = closer.Close()
	}

	h.runMu.Lock()
	cancel := h.runCancel
	h.runMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func RunRPC(ctx context.Context, factory VMFactory, opts ...HandlerOption) error {
	handler := NewHandler(factory, os.Stdin, os.Stdout, opts...)
	return handler.Run(ctx)
}

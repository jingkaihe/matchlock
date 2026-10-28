//go:build linux

// Guest agent runs inside the Firecracker VM and handles:
// 1. Command execution requests from the host
// 2. Ready signal to indicate VM is ready
// 3. VFS client connection to host for FUSE
package guestagent

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/creack/pty"
	"github.com/jingkaihe/matchlock/internal/errx"
	"golang.org/x/sys/unix"
)

const (
	cancelGracePeriod = 5 * time.Second
	maxReadFileBytes  = 16 * 1024 * 1024

	// cancelPollInterval bounds how long the cancellation watcher blocks in one
	// unix.Poll call before re-checking its stop channel. It is short because a
	// normal exec completion must wait for the watcher to exit before the caller
	// closes the fd (so the watcher can never observe a recycled fd number).
	cancelPollInterval = 25 * time.Millisecond

	// soVMSocketsBufferSize is the AF_VSOCK-level setsockopt (optname 0) that
	// sizes a socket's virtio-vsock receive buffer. Enlarging it gives the guest
	// more headroom to drain the virtqueue while a workload is thrashing swap
	// under TCG, which reduces the chance the transport resets an idle but live
	// exec connection.
	soVMSocketsBufferSize = 0

	// vsockReceiveBufferBytes is the best-effort per-socket vsock receive budget.
	vsockReceiveBufferBytes = 1 << 20

	AF_VSOCK        = 40
	VMADDR_CID_HOST = 2

	VsockPortExec  = 5000
	VsockPortVFS   = 5001
	VsockPortReady = 5002

	MsgTypeExec        uint8 = 1
	MsgTypeExecResult  uint8 = 2
	MsgTypeStdout      uint8 = 3
	MsgTypeStderr      uint8 = 4
	MsgTypeSignal      uint8 = 5
	MsgTypeReady       uint8 = 6
	MsgTypeStdin       uint8 = 7
	MsgTypeResize      uint8 = 8
	MsgTypeExecTTY     uint8 = 9
	MsgTypeExit        uint8 = 10
	MsgTypeExecStream  uint8 = 11
	MsgTypeExecPipe    uint8 = 12
	MsgTypePortForward uint8 = 13
	MsgTypeWriteFile   uint8 = 14
	MsgTypeReadFile    uint8 = 15
	MsgTypeListFiles   uint8 = 16
	MsgTypeFileResult  uint8 = 17
)

type sockaddrVM struct {
	Family    uint16
	Reserved1 uint16
	Port      uint32
	CID       uint32
	Zero      [4]byte
}

type ExecRequest struct {
	Command    string            `json:"command"`
	Args       []string          `json:"args"`
	WorkingDir string            `json:"working_dir"`
	Env        map[string]string `json:"env"`
	Stdin      []byte            `json:"stdin"`
	User       string            `json:"user,omitempty"`
}

type ExecTTYRequest struct {
	Command    string            `json:"command"`
	Args       []string          `json:"args"`
	WorkingDir string            `json:"working_dir"`
	Env        map[string]string `json:"env"`
	Rows       uint16            `json:"rows"`
	Cols       uint16            `json:"cols"`
	User       string            `json:"user,omitempty"`
}

type ExecResponse struct {
	ExitCode int    `json:"exit_code"`
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
	Error    string `json:"error"`
}

type PortForwardRequest struct {
	Host string `json:"host,omitempty"`
	Port uint16 `json:"port"`
}

type WriteFileRequest struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
	Mode    uint32 `json:"mode"`
}

type ReadFileRequest struct {
	Path string `json:"path"`
}

type ListFilesRequest struct {
	Path string `json:"path"`
}

type FileResponse struct {
	Content []byte     `json:"content,omitempty"`
	Files   []FileInfo `json:"files,omitempty"`
	Error   string     `json:"error,omitempty"`
}

type FileInfo struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Mode  uint32 `json:"mode"`
	IsDir bool   `json:"is_dir"`
}

func Run() {
	// If re-execed as sandbox launcher, apply seccomp + drop caps + exec real command
	if isSandboxLauncher() {
		runSandboxLauncher()
		return
	}

	fmt.Println("Guest agent starting...")

	// Guest lifecycle records go to the console (already captured into
	// <vm state dir>/logs/vm.log). The recorder is asynchronous and
	// failure-isolated, so it can never delay or fail agent startup.
	startAgentEventRecorder()

	// Mount /proc inside new PID namespace (children need it)
	ensureProcMounted()

	// Bind the exec service listener SYNCHRONOUSLY before any ready signal.
	// The host's waitReady (port 5002) dials and returns the moment the ready
	// listener accepts, then immediately dials the exec service (port 5000) via
	// startImageEntrypoint -> Exec. If the exec listener is not yet bound when
	// that dial lands, the kernel answers with ECONNRESET ("connection reset by
	// peer"), and a cold sandbox Launch fails intermittently. By binding 5000
	// before we ever accept on 5002, we close that race window deterministically.
	runServices(startupListenFn, acceptVsock, serveReady, nil)
}

// startupListenFn is how the agent acquires a listening socket for a vsock
// port. It is a variable so tests can observe the bind ordering without
// requiring a real vsock device (AF_VSOCK is unavailable in unit-test sandboxes).
var startupListenFn = listenVsock

// runServices starts the agent's listener services. It binds the exec service
// (port 5000) synchronously first, and only then runs the ready signal loop
// (port 5002) and the exec accept loop. listenFn and acceptFn are injected so
// tests can observe the bind ordering and drive the accept loops without a real
// AF_VSOCK device. readyFn runs the ready-signal loop; it is called in a
// goroutine AFTER the exec listener is bound. stop, when non-nil, is closed to
// make both accept loops return (used by tests). Production passes nil so the
// loops run for the guest's lifetime and Run() never returns.
func runServices(listenFn func(uint32) (int, error), acceptFn func(int) (int, error), readyFn func(func(uint32) (int, error), func(int) (int, error), <-chan struct{}), stop <-chan struct{}) {
	execFd, err := listenFn(VsockPortExec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to listen on exec port: %v\n", err)
		os.Exit(1)
	}

	// Exec listener is bound; only now it is safe to advertise readiness.
	go readyFn(listenFn, acceptFn, stop)
	serveExecWithListener(execFd, acceptFn, stop)
}

// ensureProcMounted ensures /proc is mounted. When child processes run in a new
// PID namespace, they need a fresh /proc mount to see their own PID space.
func ensureProcMounted() {
	os.MkdirAll("/proc", 0555)
	syscall.Mount("proc", "/proc", "proc", 0, "")
}

// serveReady listens on the ready port and accepts+closes each connection (a
// successful accept is how the host learns the VM is ready). It returns when a
// closed stop channel is delivered (tests) or the listener fails to bind.
func serveReady(listenFn func(uint32) (int, error), acceptFn func(int) (int, error), stop <-chan struct{}) {
	listener, err := listenFn(VsockPortReady)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to listen on ready port: %v\n", err)
		return
	}
	defer syscall.Close(listener)

	fmt.Println("Ready signal listener started on port", VsockPortReady)

	for {
		select {
		case <-stop:
			return
		default:
		}
		conn, err := acceptFn(listener)
		if err != nil {
			continue
		}
		peer := emitVsockAccept(VsockPortReady, conn)
		// Just accept and close - connection success means ready
		syscall.Close(conn)
		emitVsockClose(VsockPortReady, peer, nil)
	}
}

// serveExecWithListener accepts and dispatches exec-service connections on the
// already-bound listener fd. It runs for the guest's lifetime in production; in
// tests a closed stop channel makes it return.
func serveExecWithListener(listener int, acceptFn func(int) (int, error), stop <-chan struct{}) {
	defer syscall.Close(listener)

	fmt.Println("Exec service started on port", VsockPortExec)

	for {
		select {
		case <-stop:
			return
		default:
		}
		conn, err := acceptFn(listener)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Accept error: %v\n", err)
			continue
		}
		peer := emitVsockAccept(VsockPortExec, conn)
		go func(fd int, peer vsockPeer) {
			err := handleExec(fd)
			emitVsockClose(VsockPortExec, peer, err)
		}(conn, peer)
	}
}

// monitorVsockCancel monitors the vsock fd for EOF (host closed the connection
// due to cancellation) and gracefully terminates the child process using
// process-group kill: SIGTERM → cancelGracePeriod → SIGKILL.
//
// The watcher uses a bounded unix.Poll, so it never blocks forever on an idle
// connection. Callers MUST call Stop before syscall.Close(fd): Stop requests the
// watcher to exit and blocks until the watcher goroutine has actually returned.
// That ordering is what prevents the watcher from reading a fd number that the
// caller closed and the kernel recycled for a different connection.
type vsockCancelWatch struct {
	waitDone chan struct{}
	exited   chan struct{}
}

func monitorVsockCancel(fd int, cmd *exec.Cmd) *vsockCancelWatch {
	w := &vsockCancelWatch{
		waitDone: make(chan struct{}),
		exited:   make(chan struct{}),
	}
	go func() {
		defer close(w.exited)

		pollFds := []unix.PollFd{{
			Fd:     int32(fd),
			Events: unix.POLLIN | unix.POLLRDHUP | unix.POLLHUP | unix.POLLERR,
		}}

		// Wait until the host closes/sends on the connection, or until Stop is
		// called. Polling (instead of a blocking read) means the watcher wakes up
		// on its own even when the connection stays idle, so Stop always
		// terminates it promptly.
		watching := true
		for watching {
			select {
			case <-w.waitDone:
				return
			default:
			}
			n, err := unix.Poll(pollFds, int(cancelPollInterval/time.Millisecond))
			if err != nil {
				if err == unix.EINTR {
					continue
				}
				return
			}
			if n > 0 && pollFds[0].Revents&(unix.POLLIN|unix.POLLRDHUP|unix.POLLHUP|unix.POLLERR) != 0 {
				watching = false
			}
		}

		select {
		case <-w.waitDone:
			return
		default:
		}
		pid := cmd.Process.Pid
		syscall.Kill(-pid, syscall.SIGTERM)
		timer := time.AfterFunc(cancelGracePeriod, func() {
			select {
			case <-w.waitDone:
				return
			default:
			}
			syscall.Kill(-pid, syscall.SIGKILL)
		})
		<-w.waitDone
		timer.Stop()
	}()
	return w
}

// Stop requests the cancellation watcher to exit and blocks until it has. Call
// it after cmd.Wait() and before closing the connection fd. It is idempotent.
func (w *vsockCancelWatch) Stop() {
	if w == nil {
		return
	}
	select {
	case <-w.waitDone:
	default:
		close(w.waitDone)
	}
	<-w.exited
}

// handleExec serves exec-service requests on one accepted connection until the
// peer closes it or a read fails. It returns the terminating read error (nil
// when the connection ended on a dispatcher-owned path) for the close record;
// the error is informational and does not change the close behaviour.
func handleExec(fd int) error {
	for {
		// Read message header (type + length)
		header := make([]byte, 5)
		if _, err := readFull(fd, header); err != nil {
			syscall.Close(fd)
			return err
		}

		msgType := header[0]
		length := uint32(header[1])<<24 | uint32(header[2])<<16 | uint32(header[3])<<8 | uint32(header[4])

		// Read request data
		data := make([]byte, length)
		if _, err := readFull(fd, data); err != nil {
			syscall.Close(fd)
			return err
		}

		if !serveExecMessage(fd, msgType, data) {
			return nil
		}
	}
}

// serveExecMessage dispatches one request frame read from an exec-service
// connection. It reports whether the connection is still usable for another
// sequential request.
//
// Batch and file operations leave the fd open and return true, so a host that
// pools/reuses an exec connection can issue multiple requests without dialing a
// fresh vsock connection per request (the churn that manufactures RST storms
// under memory pressure). Pipe, TTY and port-forward are one-shot: they own and
// close (or take over) the fd, so the serve loop must not read from it again.
func serveExecMessage(fd int, msgType uint8, data []byte) bool {
	switch msgType {
	case MsgTypeExec:
		handleExecBatch(fd, data)
		return true
	case MsgTypeExecStream:
		handleExecStreamBatch(fd, data)
		return true
	case MsgTypeWriteFile:
		handleWriteFile(fd, data)
		return true
	case MsgTypeReadFile:
		handleReadFile(fd, data)
		return true
	case MsgTypeListFiles:
		handleListFile(fd, data)
		return true
	case MsgTypeExecPipe:
		handleExecPipe(fd, data)
		return false
	case MsgTypeExecTTY:
		handleExecTTY(fd, data)
		return false
	case MsgTypePortForward:
		handlePortForward(fd, data)
		return false
	default:
		syscall.Close(fd)
		return false
	}
}

func handlePortForward(fd int, data []byte) {
	var req PortForwardRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("invalid port-forward request: %v", err)))
		syscall.Close(fd)
		return
	}

	host := req.Host
	if host == "" {
		host = "127.0.0.1"
	}
	if req.Port == 0 {
		sendMessage(fd, MsgTypeStderr, []byte("invalid remote port 0"))
		syscall.Close(fd)
		return
	}

	target, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(req.Port))))
	if err != nil {
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("connect %s:%d failed: %v", host, req.Port, err)))
		syscall.Close(fd)
		return
	}
	defer target.Close()

	sendMessage(fd, MsgTypeReady, nil)

	done := make(chan struct{}, 2)
	go func() {
		copyFDToConn(fd, target)
		if cw, ok := target.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		copyConnToFD(target, fd)
		done <- struct{}{}
	}()

	<-done
	<-done
	syscall.Close(fd)
}

func copyFDToConn(fd int, dst net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := syscall.Read(fd, buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return
			}
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func copyConnToFD(src net.Conn, fd int) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, writeErr := syscall.Write(fd, buf[:n]); writeErr != nil {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				return
			}
			return
		}
	}
}

func handleExecBatch(fd int, data []byte) {
	var req ExecRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendExecResponse(fd, &ExecResponse{Error: err.Error()})
		return
	}

	session := startExecSession(MsgTypeExec, req.Command)
	exitCode := 1
	var sessionErr error
	defer func() { session.finish(exitCode, sessionErr) }()

	wipeBytes(data)

	var stdout, stderr bytes.Buffer
	cmd := exec.Command("sh", "-c", req.Command)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if req.WorkingDir != "" {
		cmd.Dir = req.WorkingDir
	}

	applyUserEnv(cmd, req.User, req.Env)
	applySandboxSysProcAttrBatch(cmd)
	wrapCommandForSandbox(cmd)
	wipeMap(req.Env)

	if err := cmd.Start(); err != nil {
		sessionErr = err
		sendExecResponse(fd, &ExecResponse{ExitCode: 1, Error: err.Error()})
		return
	}

	waitDone := monitorVsockCancel(fd, cmd)

	err := cmd.Wait()
	waitDone.Stop()

	resp := &ExecResponse{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}

	if err != nil {
		sessionErr = err
		if exitErr, ok := err.(*exec.ExitError); ok {
			resp.ExitCode = exitErr.ExitCode()
		} else {
			resp.Error = err.Error()
			resp.ExitCode = 1
		}
	}

	exitCode = resp.ExitCode
	sendExecResponse(fd, resp)
}

// handleExecStreamBatch streams stdout/stderr as MsgTypeStdout/MsgTypeStderr
// chunks in real-time, then sends MsgTypeExecResult with just the exit code.
func handleExecStreamBatch(fd int, data []byte) {
	var req ExecRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendExecResponse(fd, &ExecResponse{Error: err.Error()})
		return
	}

	session := startExecSession(MsgTypeExecStream, req.Command)
	exitCode := 1
	var sessionErr error
	defer func() { session.finish(exitCode, sessionErr) }()

	wipeBytes(data)

	cmd := exec.Command("sh", "-c", req.Command)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		sessionErr = err
		sendExecResponse(fd, &ExecResponse{Error: err.Error()})
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		sessionErr = err
		sendExecResponse(fd, &ExecResponse{Error: err.Error()})
		return
	}

	if req.WorkingDir != "" {
		cmd.Dir = req.WorkingDir
	}

	applyUserEnv(cmd, req.User, req.Env)

	applySandboxSysProcAttrBatch(cmd)
	wrapCommandForSandbox(cmd)
	wipeMap(req.Env)

	if err := cmd.Start(); err != nil {
		sessionErr = err
		sendExecResponse(fd, &ExecResponse{ExitCode: 1, Error: err.Error()})
		return
	}

	waitDone := monitorVsockCancel(fd, cmd)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := stdoutPipe.Read(buf)
			if n > 0 {
				sendMessage(fd, MsgTypeStdout, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := stderrPipe.Read(buf)
			if n > 0 {
				sendMessage(fd, MsgTypeStderr, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	wg.Wait()
	cmdErr := cmd.Wait()
	waitDone.Stop()

	resp := &ExecResponse{}
	if cmdErr != nil {
		sessionErr = cmdErr
		if exitErr, ok := cmdErr.(*exec.ExitError); ok {
			resp.ExitCode = exitErr.ExitCode()
		} else {
			resp.Error = cmdErr.Error()
			resp.ExitCode = 1
		}
	}

	exitCode = resp.ExitCode
	sendExecResponse(fd, resp)
}

// handleExecPipe is like handleExecStreamBatch but also accepts MsgTypeStdin
// frames from the host and pipes them into cmd.Stdin. This enables bidirectional
// stdio communication without a PTY — suitable for JSON-RPC and similar protocols.
func handleExecPipe(fd int, data []byte) {
	var req ExecRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("failed to decode exec request: %v\n", err)))
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}

	session := startExecSession(MsgTypeExecPipe, req.Command)
	exitCode := 1
	var sessionErr error
	defer func() { session.finish(exitCode, sessionErr) }()

	wipeBytes(data)

	cmd := exec.Command("sh", "-c", req.Command)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		sessionErr = err
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("failed to create stdin pipe: %v\n", err)))
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		sessionErr = err
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("failed to create stdout pipe: %v\n", err)))
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		sessionErr = err
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("failed to create stderr pipe: %v\n", err)))
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}

	if req.WorkingDir != "" {
		cmd.Dir = req.WorkingDir
	}

	applyUserEnv(cmd, req.User, req.Env)
	applySandboxSysProcAttrBatch(cmd)
	wrapCommandForSandbox(cmd)
	wipeMap(req.Env)

	if err := cmd.Start(); err != nil {
		sessionErr = err
		sendMessage(fd, MsgTypeStderr, []byte(fmt.Sprintf("failed to start command: %v\n", err)))
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}

	// waitDone is closed after cmd.Wait() returns. Goroutines must not send
	// signals to cmd.Process after this because the PID may be recycled.
	waitDone := make(chan struct{})

	// Read MsgTypeStdin from host and write to cmd stdin.
	// On EOF or error from the vsock (host closed connection due to context
	// cancellation), close the stdin pipe and SIGTERM→SIGKILL the child process.
	// This replaces monitorVsockCancel for pipe mode since the stdin goroutine
	// already owns the read side of the vsock fd.
	go func() {
		for {
			msgType, msgData, err := readMessage(fd)
			if err != nil {
				stdinPipe.Close()
				// Host closed connection — gracefully terminate the child
				select {
				case <-waitDone:
					return
				default:
				}
				pid := cmd.Process.Pid
				syscall.Kill(-pid, syscall.SIGTERM)
				timer := time.AfterFunc(cancelGracePeriod, func() {
					select {
					case <-waitDone:
						return
					default:
					}
					syscall.Kill(-pid, syscall.SIGKILL)
				})
				go func() {
					<-waitDone
					timer.Stop()
				}()
				return
			}
			switch msgType {
			case MsgTypeStdin:
				if len(msgData) == 0 {
					stdinPipe.Close()
					return
				}
				stdinPipe.Write(msgData)
			case MsgTypeSignal:
				if len(msgData) >= 1 && cmd.Process != nil {
					syscall.Kill(-cmd.Process.Pid, syscall.Signal(msgData[0]))
				}
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := stdoutPipe.Read(buf)
			if n > 0 {
				sendMessage(fd, MsgTypeStdout, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := stderrPipe.Read(buf)
			if n > 0 {
				sendMessage(fd, MsgTypeStderr, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	wg.Wait()
	cmd.Wait()
	close(waitDone)

	exitCode = 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	sendExitCode(fd, exitCode)

	// Small delay to ensure exit code message is flushed before closing fd
	time.Sleep(100 * time.Millisecond)
	syscall.Close(fd)
}

func handleExecTTY(fd int, data []byte) {
	var req ExecTTYRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}

	session := startExecSession(MsgTypeExecTTY, req.Command)
	exitCode := 1
	var sessionErr error
	defer func() { session.finish(exitCode, sessionErr) }()

	// Wipe the raw request data from memory
	wipeBytes(data)

	cmd := exec.Command("sh", "-c", req.Command)

	if req.WorkingDir != "" {
		cmd.Dir = req.WorkingDir
	}

	applyUserEnv(cmd, req.User, req.Env)

	// Apply sandbox isolation: PID namespace + seccomp + cap drop via re-exec
	applySandboxSysProcAttr(cmd)
	wrapCommandForSandbox(cmd)

	// Wipe the request's env map from memory before running
	wipeMap(req.Env)

	// Start command with PTY
	ptmx, err := pty.Start(cmd)
	if err != nil {
		sessionErr = err
		sendExitCode(fd, 1)
		syscall.Close(fd)
		return
	}
	defer ptmx.Close()

	// Set initial window size
	if req.Rows > 0 && req.Cols > 0 {
		pty.Setsize(ptmx, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	}

	// Handle SIGCHLD to know when process exits
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGCHLD)
	defer signal.Stop(sigCh)

	done := make(chan struct{})

	// Copy PTY output to vsock (stdout)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				sendMessage(fd, MsgTypeStdout, buf[:n])
			}
			if err != nil {
				break
			}
		}
	}()

	// Read messages from vsock (stdin, resize, signal)
	go func() {
		for {
			msgType, msgData, err := readMessage(fd)
			if err != nil {
				break
			}

			switch msgType {
			case MsgTypeStdin:
				ptmx.Write(msgData)
			case MsgTypeResize:
				if len(msgData) >= 4 {
					rows := binary.BigEndian.Uint16(msgData[0:2])
					cols := binary.BigEndian.Uint16(msgData[2:4])
					pty.Setsize(ptmx, &pty.Winsize{Rows: rows, Cols: cols})
				}
			case MsgTypeSignal:
				if len(msgData) >= 1 {
					sig := syscall.Signal(msgData[0])
					cmd.Process.Signal(sig)
				}
			}
		}
	}()

	// Wait for process to exit
	go func() {
		cmd.Wait()
		close(done)
	}()

	<-done

	exitCode = 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	sendExitCode(fd, exitCode)

	// Small delay to ensure exit code is transmitted before closing
	time.Sleep(100 * time.Millisecond)
	syscall.Close(fd)
}

// applyUserEnv assembles the child environment for an exec/run. It starts from
// cmd.Env (or the agent's inherited environment when unset), merges in the
// HOME/USER/LOGNAME/SHELL defaults resolved from the effective user's
// /etc/passwd entry (only for keys requestEnv does not define), lets requestEnv
// win, and exports MATCHLOCK_USER so the sandbox launcher still drops
// privileges for the requested user.
func applyUserEnv(cmd *exec.Cmd, user string, requestEnv map[string]string) {
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	defaults := resolveUserEnvDefaultsFrom(user, "/etc/passwd")
	cmd.Env = mergeExecEnv(cmd.Env, defaults, requestEnv)
	if user != "" {
		cmd.Env = append(cmd.Env, "MATCHLOCK_USER="+user)
	}
}

func sendMessage(fd int, msgType uint8, data []byte) {
	header := make([]byte, 5)
	header[0] = msgType
	binary.BigEndian.PutUint32(header[1:], uint32(len(data)))
	// Write errors are deliberately ignored (the protocol semantics must not
	// change); they are counted so a lost stream is visible in the records.
	if _, err := syscall.Write(fd, header); err != nil {
		countRelayWriteError()
	}
	if len(data) > 0 {
		if _, err := syscall.Write(fd, data); err != nil {
			countRelayWriteError()
		}
	}
}

func sendExitCode(fd int, code int) {
	data := make([]byte, 4)
	binary.BigEndian.PutUint32(data, uint32(code))
	sendMessage(fd, MsgTypeExit, data)
}

func readMessage(fd int) (uint8, []byte, error) {
	header := make([]byte, 5)
	if _, err := readFull(fd, header); err != nil {
		return 0, nil, err
	}

	msgType := header[0]
	length := binary.BigEndian.Uint32(header[1:])

	if length == 0 {
		return msgType, nil, nil
	}

	data := make([]byte, length)
	if _, err := readFull(fd, data); err != nil {
		return 0, nil, err
	}

	return msgType, data, nil
}

func sendExecResponse(fd int, resp *ExecResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}

	header := make([]byte, 5)
	header[0] = MsgTypeExecResult
	header[1] = byte(len(data) >> 24)
	header[2] = byte(len(data) >> 16)
	header[3] = byte(len(data) >> 8)
	header[4] = byte(len(data))

	syscall.Write(fd, header)
	syscall.Write(fd, data)
}

func sendFileResponse(fd int, resp *FileResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	sendMessage(fd, MsgTypeFileResult, data)
}

func handleWriteFile(fd int, data []byte) {
	var req WriteFileRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}

	mode := os.FileMode(req.Mode)
	if mode == 0 {
		mode = 0644
	}

	dir := filepath.Dir(req.Path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}

	if err := os.WriteFile(req.Path, req.Content, mode); err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}

	sendFileResponse(fd, &FileResponse{})
}

func handleReadFile(fd int, data []byte) {
	var req ReadFileRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}

	file, err := os.Open(req.Path)
	if err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}
	if !info.Mode().IsRegular() {
		sendFileResponse(fd, &FileResponse{Error: fmt.Sprintf("read_file only supports regular files: %s", req.Path)})
		return
	}
	if info.Size() > maxReadFileBytes {
		sendFileResponse(fd, &FileResponse{Error: fmt.Sprintf("read_file exceeds %d bytes: %s", maxReadFileBytes, req.Path)})
		return
	}

	content, err := io.ReadAll(io.LimitReader(file, maxReadFileBytes+1))
	if err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}
	if int64(len(content)) > maxReadFileBytes {
		sendFileResponse(fd, &FileResponse{Error: fmt.Sprintf("read_file exceeds %d bytes: %s", maxReadFileBytes, req.Path)})
		return
	}

	sendFileResponse(fd, &FileResponse{Content: content})
}

func handleListFile(fd int, data []byte) {
	var req ListFilesRequest
	if err := json.Unmarshal(data, &req); err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}

	entries, err := os.ReadDir(req.Path)
	if err != nil {
		sendFileResponse(fd, &FileResponse{Error: err.Error()})
		return
	}

	files := make([]FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, FileInfo{
			Name:  e.Name(),
			Size:  info.Size(),
			Mode:  uint32(info.Mode()),
			IsDir: e.IsDir(),
		})
	}

	sendFileResponse(fd, &FileResponse{Files: files})
}

// newStreamSocket creates a stream socket with FD_CLOEXEC set atomically.
//
// Raw syscall.Socket is used because AF_VSOCK is not reachable through net's
// socket helpers. The CLOEXEC flag is essential, not hygiene: every workload
// child is forked from the agent, and without it the child inherits the exec
// listener and every live exec connection fd. The agent's close would then not
// release a socket while a child still holds a dup, so the kernel's
// SHUTDOWN/RST/close-timeout for one exec could fire later and overlap a
// different connection's lifetime.
func newStreamSocket(family int) (int, error) {
	fd, err := syscall.Socket(family, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, errx.Wrap(ErrSocket, err)
	}
	return fd, nil
}

// enlargeVsockReceiveBuffer best-effort enlarges a socket's virtio-vsock receive
// budget. A kernel that rejects the value (or a non-vsock socket) leaves the
// default in place; the call never fails the connection.
func enlargeVsockReceiveBuffer(fd int) {
	val := uint64(vsockReceiveBufferBytes)
	_, _, _ = syscall.Syscall6(
		syscall.SYS_SETSOCKOPT,
		uintptr(fd),
		uintptr(AF_VSOCK),
		uintptr(soVMSocketsBufferSize),
		uintptr(unsafe.Pointer(&val)),
		unsafe.Sizeof(val),
		0,
	)
}

func listenVsock(port uint32) (int, error) {
	fd, err := newStreamSocket(AF_VSOCK)
	if err != nil {
		return -1, err
	}
	enlargeVsockReceiveBuffer(fd)

	addr := sockaddrVM{
		Family: AF_VSOCK,
		CID:    0xFFFFFFFF, // VMADDR_CID_ANY
		Port:   port,
	}

	_, _, errno := syscall.Syscall(
		syscall.SYS_BIND,
		uintptr(fd),
		uintptr(unsafe.Pointer(&addr)),
		unsafe.Sizeof(addr),
	)
	if errno != 0 {
		syscall.Close(fd)
		return -1, errx.Wrap(ErrBind, errno)
	}

	if err := syscall.Listen(fd, syscall.SOMAXCONN); err != nil {
		syscall.Close(fd)
		return -1, errx.Wrap(ErrListen, err)
	}

	return fd, nil
}

// acceptVsock accepts a connection with FD_CLOEXEC set atomically via accept4,
// so a workload child can never inherit another exec's connection. See
// newStreamSocket for why that matters.
func acceptVsock(listenFd int) (int, error) {
	var addr sockaddrVM
	addrLen := uint32(unsafe.Sizeof(addr))

	nfd, _, errno := syscall.Syscall6(
		syscall.SYS_ACCEPT4,
		uintptr(listenFd),
		uintptr(unsafe.Pointer(&addr)),
		uintptr(unsafe.Pointer(&addrLen)),
		uintptr(syscall.SOCK_CLOEXEC),
		0,
		0,
	)
	if errno != 0 {
		return -1, errno
	}

	fd := int(nfd)
	enlargeVsockReceiveBuffer(fd)
	return fd, nil
}

func dialVsock(cid, port uint32) (int, error) {
	fd, err := newStreamSocket(AF_VSOCK)
	if err != nil {
		return -1, err
	}
	enlargeVsockReceiveBuffer(fd)

	addr := sockaddrVM{
		Family: AF_VSOCK,
		CID:    cid,
		Port:   port,
	}

	_, _, errno := syscall.Syscall(
		syscall.SYS_CONNECT,
		uintptr(fd),
		uintptr(unsafe.Pointer(&addr)),
		unsafe.Sizeof(addr),
	)
	if errno != 0 {
		syscall.Close(fd)
		return -1, errx.Wrap(ErrConnect, errno)
	}

	return fd, nil
}

func readFull(fd int, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := syscall.Read(fd, buf[total:])
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, ErrEOF
		}
		total += n
	}
	return total, nil
}

// VFS client for FUSE daemon (placeholder - would need full FUSE implementation)
type VFSClient struct {
	fd int
}

func NewVFSClient() (*VFSClient, error) {
	fd, err := dialVsock(VMADDR_CID_HOST, VsockPortVFS)
	if err != nil {
		return nil, err
	}
	return &VFSClient{fd: fd}, nil
}

func (c *VFSClient) Close() error {
	return syscall.Close(c.fd)
}

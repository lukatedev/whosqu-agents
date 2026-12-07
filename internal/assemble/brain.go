package assemble

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// BrainConfig configures the on-demand Python brain supervisor.
type BrainConfig struct {
	Home        config.Home
	Dir         string        // brain directory (default $WHOSQU_BRAIN_DIR or <home>/brain)
	Socket      string        // 0600 Unix socket (default <home>/run/brain.sock)
	IdleTimeout time.Duration // stops brain after idle period; default 10m
	Timeout     time.Duration // per-request timeout; default 2m
	LlamaServer string
	GemmaModel  string
	NomicModel  string
	Log         *slog.Logger
}

// BrainSupervisor manages the stateless on-demand Python brain subprocess with
// idle-timeout shutdown and a 32-byte per-process HMAC key.
type BrainSupervisor struct {
	cfg    BrainConfig
	broker *brainclient.CallbackBroker

	mu     sync.Mutex
	proc   *brainProcess
	closed bool
}

type brainProcess struct {
	cmd     *exec.Cmd
	key     []byte
	output  *brainOutput
	ready   chan struct{}
	exited  chan struct{}
	stopped chan struct{}
	stop    chan struct{}

	// The supervisor mutex guards these fields.
	startErr  error
	stopping  bool
	active    int
	lastUsed  time.Time
	idleTimer *time.Timer

	// Published when exited closes.
	exitErr error
}

func (p *brainProcess) hasExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// NewBrainSupervisor creates a BrainSupervisor without starting the subprocess.
func NewBrainSupervisor(cfg BrainConfig) (*BrainSupervisor, error) {
	if cfg.Dir == "" {
		cfg.Dir = os.Getenv("WHOSQU_BRAIN_DIR")
	}
	if cfg.Dir == "" && cfg.Home != "" {
		cfg.Dir = filepath.Join(string(cfg.Home), "brain")
	}
	if cfg.Socket == "" && cfg.Home != "" {
		cfg.Socket = filepath.Join(cfg.Home.RunDir(), "brain.sock")
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 10 * time.Minute
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2 * time.Minute
	}
	if cfg.LlamaServer == "" {
		cfg.LlamaServer = os.Getenv("WHOSQU_LLAMA_SERVER")
	}
	if cfg.GemmaModel == "" {
		cfg.GemmaModel = os.Getenv("WHOSQU_EMBEDDINGGEMMA_MODEL")
	}
	if cfg.NomicModel == "" {
		cfg.NomicModel = os.Getenv("WHOSQU_NOMIC_MODEL")
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &BrainSupervisor{cfg: cfg, broker: brainclient.NewCallbackBroker()}, nil
}

// Config returns the resolved BrainConfig (for doctor/health).
func (b *BrainSupervisor) Config() BrainConfig { return b.cfg }

// Python returns the expected venv python executable path.
func (b *BrainSupervisor) Python() string {
	if b.cfg.Dir == "" {
		return ""
	}
	return filepath.Join(b.cfg.Dir, ".venv", "bin", "python")
}

// Running reports whether the supervisor's own subprocess is ready.
func (b *BrainSupervisor) Running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.proc
	if p == nil || p.stopping {
		return false
	}
	select {
	case <-p.exited:
		return false
	case <-p.ready:
		return p.startErr == nil
	default:
		return false
	}
}

// State names the lifecycle of the lazy brain: "running", "starting", "idle"
// (not started yet or stopped after the idle timeout; the next request starts
// it), "failed" (the last start failed) or "stopped" (supervisor closed).
func (b *BrainSupervisor) State() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "stopped"
	}
	p := b.proc
	if p == nil || p.stopping {
		return "idle"
	}
	select {
	case <-p.exited:
		if p.startErr != nil {
			return "failed"
		}
		return "idle"
	case <-p.ready:
		if p.startErr != nil {
			return "failed"
		}
		return "running"
	default:
		return "starting"
	}
}

// SocketReachable probes a running daemon's brain socket for standalone health
// checks. The supervisor uses only its own process state to authorize requests.
func (b *BrainSupervisor) SocketReachable() bool {
	return b.cfg.Socket != "" && probeBrainSocket(b.cfg.Socket) == nil
}

// Client binds a tenant gateway to a lazy client. Each request acquires the
// current subprocess, starting it again if it exited or timed out while idle.
func (b *BrainSupervisor) Client(ctx context.Context, gw ext.Gateway, models []string) (*brainclient.UnixClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("assemble: brain supervisor closed")
	}
	if gw == nil && len(models) != 0 {
		return nil, errors.New("assemble: brain callback models require a gateway")
	}
	return brainclient.New(brainclient.Config{
		Socket:    b.cfg.Socket,
		Acquire:   b.acquire,
		Callbacks: b.broker.Bind(gw, models),
		Timeout:   b.cfg.Timeout,
	})
}

func (b *BrainSupervisor) acquire(ctx context.Context) ([]byte, func(), error) {
	for ctx.Err() == nil {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil, nil, errors.New("assemble: brain supervisor closed")
		}
		p := b.proc
		if p == nil {
			var err error
			p, err = b.startLocked()
			if err != nil {
				b.mu.Unlock()
				return nil, nil, err
			}
			b.proc = p
		}
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-p.ready:
		}

		b.mu.Lock()
		err := p.startErr
		if err == nil && ctx.Err() == nil && !p.stopping && b.proc == p && !p.hasExited() {
			p.active++
			if p.idleTimer != nil {
				p.idleTimer.Stop()
			}
			b.mu.Unlock()
			return p.key, func() {
				b.mu.Lock()
				p.active--
				if p.active == 0 && !p.stopping && b.proc == p {
					b.armIdleLocked(p)
				}
				b.mu.Unlock()
			}, nil
		}
		b.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-p.stopped:
		}
	}
	return nil, nil, ctx.Err()
}

func (b *BrainSupervisor) armIdleLocked(p *brainProcess) {
	p.lastUsed = time.Now()
	if p.idleTimer == nil {
		p.idleTimer = time.AfterFunc(b.cfg.IdleTimeout, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if p.active > 0 || p.stopping || b.proc != p {
				return
			}
			if remaining := b.cfg.IdleTimeout - time.Since(p.lastUsed); remaining > 0 {
				p.idleTimer.Reset(remaining)
				return
			}
			b.cfg.Log.Info("brain: idle timeout reached, stopping subprocess", "idle", b.cfg.IdleTimeout)
			b.stopLocked(p)
		})
	} else {
		p.idleTimer.Reset(b.cfg.IdleTimeout)
	}
}

func (b *BrainSupervisor) stopLocked(p *brainProcess) {
	if p.stopping {
		return
	}
	p.stopping = true
	if p.idleTimer != nil {
		p.idleTimer.Stop()
	}
	close(p.stop)
}

func (b *BrainSupervisor) startLocked() (*brainProcess, error) {
	py := b.Python()
	if py == "" {
		return nil, errors.New("assemble: brain directory not configured")
	}
	if _, err := os.Stat(py); err != nil {
		return nil, fmt.Errorf("assemble: brain python not installed at %s: %w", py, err)
	}
	runDir := filepath.Dir(b.cfg.Socket)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, fmt.Errorf("assemble: brain run dir: %w", err)
	}
	for _, path := range []string{b.cfg.Socket, b.cfg.Socket + ".callback"} {
		if err := removeStaleBrainSocket(path); err != nil {
			return nil, err
		}
	}
	callbackSocket := b.cfg.Socket + ".callback"
	listener, err := b.broker.Listen(callbackSocket)
	if err != nil {
		return nil, fmt.Errorf("assemble: brain callbacks: %w", err)
	}
	server := &http.Server{
		Handler: b.broker, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
	}

	p := &brainProcess{
		key: make([]byte, 32), output: new(brainOutput),
		ready: make(chan struct{}), exited: make(chan struct{}),
		stopped: make(chan struct{}), stop: make(chan struct{}),
	}
	cmd, err := b.command(py, callbackSocket, p)
	if err != nil {
		listener.Close()
		return nil, err
	}
	p.cmd = cmd
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			b.cfg.Log.Error("brain: callback server failed", "error", err)
			b.mu.Lock()
			b.stopLocked(p)
			b.mu.Unlock()
		}
	}()
	go func() {
		p.exitErr = cmd.Wait()
		close(p.exited)
	}()
	go b.supervise(p, server)
	return p, nil
}

func (b *BrainSupervisor) command(py, callbackSocket string, p *brainProcess) (*exec.Cmd, error) {
	if _, err := rand.Read(p.key); err != nil {
		return nil, fmt.Errorf("assemble: brain key: %w", err)
	}
	// Pass the HMAC key in an inherited pipe, where it is available as FD 3.
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("assemble: brain key pipe: %w", err)
	}
	defer reader.Close()
	_, writeErr := writer.Write(p.key)
	if err := errors.Join(writeErr, writer.Close()); err != nil {
		return nil, fmt.Errorf("assemble: write brain key: %w", err)
	}

	cmd := exec.Command(py, "-m", "whosqu_brain", "--socket", b.cfg.Socket, "--key-fd", "3")
	cmd.Dir = b.cfg.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{reader}
	cmd.Stdout, cmd.Stderr = p.output, p.output
	cmd.WaitDelay = time.Second
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"WHOSQU_ENGINE_SOCKET=" + callbackSocket,
		"WHOSQU_LLAMA_SERVER=" + b.cfg.LlamaServer,
		"WHOSQU_EMBEDDINGGEMMA_MODEL=" + b.cfg.GemmaModel,
		"WHOSQU_NOMIC_MODEL=" + b.cfg.NomicModel,
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("assemble: start brain: %w", err)
	}
	return cmd, nil
}

func (b *BrainSupervisor) supervise(p *brainProcess, server *http.Server) {
	startErr := b.awaitReady(p)
	b.mu.Lock()
	p.startErr = startErr
	if startErr == nil && !p.stopping {
		b.armIdleLocked(p)
		b.cfg.Log.Info("brain: subprocess started", "pid", p.cmd.Process.Pid)
	}
	close(p.ready)
	b.mu.Unlock()

	switch {
	case startErr != nil:
		b.cfg.Log.Warn("brain: startup failed", "error", startErr)
	default:
		select {
		case <-p.stop:
		case <-p.exited:
		}
	}

	b.mu.Lock()
	expected := p.stopping
	b.stopLocked(p)
	b.mu.Unlock()

	if !expected && startErr == nil {
		b.cfg.Log.Warn("brain: subprocess exited", "error", p.exitErr, "output", p.output.String())
	}
	b.terminate(p)
	if err := server.Close(); err != nil {
		b.cfg.Log.Warn("brain: close callback server", "error", err)
	}

	b.mu.Lock()
	b.proc = nil
	close(p.stopped)
	b.mu.Unlock()
}

func (b *BrainSupervisor) awaitReady(p *brainProcess) error {
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return errors.New("assemble: brain startup stopped")
		case <-p.exited:
			return fmt.Errorf("assemble: brain exited during startup (%v): %s", p.exitErr, p.output.String())
		case <-deadline.C:
			return fmt.Errorf("assemble: brain did not start within 10s: %s", p.output.String())
		case <-ticker.C:
			if probeBrainSocket(b.cfg.Socket) == nil {
				return nil
			}
		}
	}
}

func (b *BrainSupervisor) terminate(p *brainProcess) {
	if err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		b.cfg.Log.Warn("brain: terminate subprocess", "error", err)
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-p.exited:
		return
	case <-timer.C:
	}
	if err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		b.cfg.Log.Error("brain: kill subprocess", "error", err)
	}
	<-p.exited
}

func probeBrainSocket(path string) error {
	conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
	if err != nil {
		return err
	}
	return conn.Close()
}

func removeStaleBrainSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("assemble: brain path is not a socket: %s", path)
	}
	if err := probeBrainSocket(path); !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("assemble: brain socket already in use or inaccessible: %s", path)
	}
	return os.Remove(path)
}

// Close stops any managed brain subprocess and timer.
func (b *BrainSupervisor) Close() error {
	b.mu.Lock()
	b.closed = true
	p := b.proc
	if p != nil {
		b.stopLocked(p)
	}
	b.mu.Unlock()
	if p != nil {
		<-p.stopped
	}
	return nil
}

// brainOutput keeps the last 4 KiB of child output for startup and crash logs.
type brainOutput struct {
	mu  sync.Mutex
	buf []byte
}

func (o *brainOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	const limit = 4096
	if len(data) >= limit {
		o.buf = append(o.buf[:0], data[len(data)-limit:]...)
	} else {
		if extra := len(o.buf) + len(data) - limit; extra > 0 {
			o.buf = o.buf[:copy(o.buf, o.buf[extra:])]
		}
		o.buf = append(o.buf, data...)
	}
	return len(data), nil
}

func (o *brainOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(bytes.TrimSpace(o.buf))
}

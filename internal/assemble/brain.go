package assemble

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	cfg BrainConfig
	key []byte

	mu        sync.Mutex
	cmd       *exec.Cmd
	client    *brainclient.UnixClient
	callbacks *brainclient.Callbacks
	idleTimer *time.Timer
	lastUsed  time.Time
	closed    bool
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
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("assemble: brain key: %w", err)
	}
	return &BrainSupervisor{cfg: cfg, key: key}, nil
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

// Running reports whether a brain socket is currently reachable.
func (b *BrainSupervisor) Running() bool {
	if b.cfg.Socket == "" {
		return false
	}
	c, err := net.DialTimeout("unix", b.cfg.Socket, 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Client returns a UnixClient bound to the brain socket, starting the brain on
// demand if needed and resetting its idle timer.
func (b *BrainSupervisor) Client(ctx context.Context, gw ext.Gateway, models []string) (*brainclient.UnixClient, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("assemble: brain supervisor closed")
	}
	if b.cfg.Socket == "" {
		return nil, errors.New("assemble: brain socket is not configured")
	}
	if b.client == nil {
		var cb *brainclient.Callbacks
		if gw != nil && len(models) > 0 {
			var err error
			cb, err = brainclient.NewCallbacks(gw, models)
			if err != nil {
				return nil, err
			}
			b.callbacks = cb
		}
		c, err := brainclient.New(brainclient.Config{
			Socket:    b.cfg.Socket,
			Key:       b.key,
			Callbacks: cb,
			Timeout:   b.cfg.Timeout,
		})
		if err != nil {
			return nil, err
		}
		b.client = c
	}
	if err := b.ensureRunningLocked(ctx); err != nil {
		return nil, err
	}
	b.touchLocked()
	return b.client, nil
}

// Touch resets the idle shutdown timer after brain activity.
func (b *BrainSupervisor) Touch() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.touchLocked()
}

func (b *BrainSupervisor) touchLocked() {
	b.lastUsed = time.Now()
	if b.closed || b.cmd == nil {
		return
	}
	if b.idleTimer == nil {
		b.idleTimer = time.AfterFunc(b.cfg.IdleTimeout, b.stopIfIdle)
	} else {
		b.idleTimer.Reset(b.cfg.IdleTimeout)
	}
}

func (b *BrainSupervisor) stopIfIdle() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.cmd == nil {
		return
	}
	if time.Since(b.lastUsed) < b.cfg.IdleTimeout {
		b.idleTimer.Reset(b.cfg.IdleTimeout - time.Since(b.lastUsed))
		return
	}
	b.cfg.Log.Info("brain: idle timeout reached, stopping subprocess", "idle", b.cfg.IdleTimeout)
	b.stopProcessLocked()
}

func (b *BrainSupervisor) ensureRunningLocked(ctx context.Context) error {
	if b.Running() {
		return nil
	}
	py := b.Python()
	if py == "" {
		return errors.New("assemble: brain directory not configured")
	}
	if _, err := os.Stat(py); err != nil {
		return fmt.Errorf("assemble: brain python not installed at %s: %w", py, err)
	}
	runDir := filepath.Dir(b.cfg.Socket)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return fmt.Errorf("assemble: brain run dir: %w", err)
	}
	if err := os.Chmod(runDir, 0o700); err != nil {
		return fmt.Errorf("assemble: brain run dir mode: %w", err)
	}
	_ = os.Remove(b.cfg.Socket)

	// Pass the 32-byte HMAC key via an inherited pipe FD (never via env or disk).
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("assemble: brain key pipe: %w", err)
	}
	if _, err := wPipe.Write(b.key); err != nil {
		rPipe.Close()
		wPipe.Close()
		return err
	}
	wPipe.Close()

	cmd := exec.Command(py, "-m", "whosqu_brain", "--socket", b.cfg.Socket)
	cmd.Dir = b.cfg.Dir
	cmd.ExtraFiles = []*os.File{rPipe} // FD 3 in child
	// Minimal clean environment — never inherit operator API keys or secrets.
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"WHOSQU_BRAIN_KEY_FD=3",
	}
	if b.cfg.LlamaServer != "" {
		env = append(env, "WHOSQU_LLAMA_SERVER="+b.cfg.LlamaServer)
	}
	if b.cfg.GemmaModel != "" {
		env = append(env, "WHOSQU_EMBEDDINGGEMMA_MODEL="+b.cfg.GemmaModel)
	}
	if b.cfg.NomicModel != "" {
		env = append(env, "WHOSQU_NOMIC_MODEL="+b.cfg.NomicModel)
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		rPipe.Close()
		return fmt.Errorf("assemble: start brain: %w", err)
	}
	rPipe.Close()
	b.cmd = cmd
	go func(c *exec.Cmd) {
		_ = c.Wait()
		b.mu.Lock()
		if b.cmd == c {
			b.cmd = nil
		}
		b.mu.Unlock()
	}(cmd)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b.Running() {
			return nil
		}
		select {
		case <-ctx.Done():
			b.stopProcessLocked()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	b.stopProcessLocked()
	return errors.New("assemble: brain did not start within 10s")
}

func (b *BrainSupervisor) stopProcessLocked() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Signal(syscall.SIGTERM)
		b.cmd = nil
	}
}

// Close stops any managed brain subprocess and timer.
func (b *BrainSupervisor) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.stopProcessLocked()
	return nil
}

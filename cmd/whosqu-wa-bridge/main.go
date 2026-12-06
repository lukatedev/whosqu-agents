// Command whosqu-wa-bridge keeps WhatsApp linked-device sessions (go.mau.fi/whatsmeow)
// outside the engine. The engine talks to it over a Unix socket with mode 0600;
// the bridge is the only process that links whatsmeow and its GPL-3.0 libsignal.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// version is overridden at build time via -ldflags="-X main.version=...".
var version = "dev"

func main() {
	dir := flag.String("dir", "", "state directory holding wa-session-<account>.db (mode 0700)")
	sock := flag.String("socket", "", "Unix socket path (mode 0600)")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println("whosqu-wa-bridge", version)
		return
	}
	if err := run(*dir, *sock); err != nil {
		fmt.Fprintln(os.Stderr, "whosqu-wa-bridge:", err)
		os.Exit(1)
	}
}

func run(dir, sock string) error {
	if dir == "" || sock == "" {
		return errors.New("--dir and --socket are required")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm()&0o077 != 0 {
		return errors.New("the state directory must not be accessible to group or others (chmod 700)")
	}
	ln, err := listen(sock)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	s := newServer(ctx, dir)
	go func() { <-ctx.Done(); ln.Close() }()
	slog.Info("bridge: listening", "socket", sock)
	err = s.serve(ln)
	stop()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		slog.Warn("bridge: shutdown timed out; connections were still open")
	}
	_ = os.Remove(sock)
	return err
}

// listen creates the socket with mode 0600 from the start (a restrictive umask
// while binding) and removes only a stale socket nobody listens on.
func listen(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != fs.ModeSocket {
			return nil, errors.New("the socket path exists and is not a socket")
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, errors.New("another bridge is listening on the socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

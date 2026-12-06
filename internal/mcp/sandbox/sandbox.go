// Package sandbox launches untrusted helpers in isolated Linux namespaces.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const launcher = "/usr/bin/bwrap"

// ErrUnavailable means no isolated process can be launched.
var ErrUnavailable = errors.New("bubblewrap is unavailable")

// Options describes explicit host paths visible to the child.
type Options struct {
	ReadOnlyFiles []string
	WritableDirs  []string
	JSONStatus    *os.File // optional bubblewrap status stream
}

// Command constructs an isolated process. The caller owns its lifecycle.
func Command(ctx context.Context, executable string, args []string, options Options) (*exec.Cmd, error) {
	prefix, err := baseArgs(ctx)
	if err != nil {
		return nil, err
	}
	paths := append([]string{executable}, options.ReadOnlyFiles...)
	for _, path := range paths {
		if err := checkPath(path, false); err != nil {
			return nil, err
		}
		prefix = append(prefix, "--ro-bind", path, path)
	}
	for _, path := range options.WritableDirs {
		if err := checkPath(path, true); err != nil {
			return nil, err
		}
		prefix = append(prefix, "--bind", path, path)
	}
	if options.JSONStatus == nil {
		return command(ctx, prefix, executable, args), nil
	}
	cmd := command(ctx, append(prefix, "--json-status-fd", "3"), executable, args)
	cmd.ExtraFiles = []*os.File{options.JSONStatus}
	return cmd, nil
}

var (
	probeOnce sync.Once
	probeErr  error
)

// Probe runs the documented check, "bwrap --ro-bind / / true", once and caches
// the result: a bwrap that is present but cannot create namespaces is told
// apart from a missing one. It returns nil or an error wrapping ErrUnavailable.
func Probe(ctx context.Context) error {
	probeOnce.Do(func() {
		if info, err := os.Stat(launcher); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			probeErr = ErrUnavailable
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, launcher, "--ro-bind", "/", "/", "true").CombinedOutput(); err != nil {
			probeErr = fmt.Errorf("%w: probe failed: %v: %s", ErrUnavailable, err, strings.TrimSpace(string(out)))
		}
	})
	return probeErr
}

func baseArgs(ctx context.Context) ([]string, error) {
	if err := Probe(ctx); err != nil {
		return nil, err
	}
	return buildArgs()
}

// buildArgs lists the isolation flags; it never touches the launcher.
func buildArgs() ([]string, error) {
	args := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session",
		"--cap-drop", "ALL",
		"--clearenv", "--setenv", "PATH", "/usr/bin:/bin", "--setenv", "HOME", "/tmp",
		"--setenv", "TMPDIR", "/tmp",
		"--dev", "/dev", "--proc", "/proc", "--size", "67108864", "--tmpfs", "/tmp",
	}
	// Expose only the system runtime and executable files explicitly granted by
	// the caller. Recreate merged-/usr aliases without mounting the host root.
	for _, path := range []string{"/usr/lib", "/usr/lib64", "/lib", "/lib64", "/bin"} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return nil, err
			}
			args = append(args, "--symlink", target, path)
		} else if path != "/bin" {
			args = append(args, "--ro-bind", path, path)
		}
	}
	return args, nil
}

func command(ctx context.Context, prefix []string, executable string, args []string) *exec.Cmd {
	all := append(prefix, "--chdir", "/tmp", "--", executable)
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, launcher, all...)
	cmd.Env = []string{}
	return cmd
}

func checkPath(path string, dir bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return fmt.Errorf("sandbox path must be absolute and clean: %q", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if (dir && !info.IsDir()) || (!dir && !info.Mode().IsRegular()) {
		return fmt.Errorf("sandbox path has an unsupported file type: %q", path)
	}
	return nil
}

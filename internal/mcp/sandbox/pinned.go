package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const maxPinnedBytes = 256 << 20

// ErrPinMismatch indicates that an approved file no longer matches its digest.
var ErrPinMismatch = errors.New("sandbox file pin mismatch")

// PinnedCommand runs a snapshot of each approved file. It passes explicit
// variables via a descriptor so secret values do not appear in bwrap's args.
// Call release after starting or discarding the returned command.
func PinnedCommand(executable string, args []string, pins, variables map[string]string) (*exec.Cmd, func(), error) {
	return PinnedCommandNet(executable, args, pins, variables, false)
}

// PinnedCommandNet is PinnedCommand with an explicit per-server network
// opt-in; false keeps the helper without any network.
func PinnedCommandNet(executable string, args []string, pins, variables map[string]string, network bool) (_ *exec.Cmd, release func(), err error) {
	prefix, err := baseArgs(context.Background(), network)
	if err != nil {
		return nil, nil, err
	}
	if pins[executable] == "" {
		return nil, nil, ErrPinMismatch
	}
	argFile, err := memfile()
	if err != nil {
		return nil, nil, err
	}
	files := []*os.File{argFile}
	release = func() {
		for _, file := range files {
			_ = file.Close()
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	remaining := int64(maxPinnedBytes)
	for _, path := range slices.Sorted(maps.Keys(pins)) {
		file, size, err := snapshot(path, pins[path], remaining)
		if err != nil {
			return nil, release, err
		}
		remaining -= size
		fd := 3 + len(files)
		files = append(files, file)
		mode := "0400"
		if path == executable {
			mode = "0500"
		}
		prefix = append(prefix, "--perms", mode, "--ro-bind-data", strconv.Itoa(fd), path)
	}
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		if strings.ContainsRune(variables[name], 0) {
			return nil, release, errors.New("invalid sandbox variable value")
		}
		prefix = append(prefix, "--setenv", name, variables[name])
	}
	if _, err := io.WriteString(argFile, strings.Join(prefix, "\x00")+"\x00"); err != nil {
		return nil, release, err
	}
	if _, err := argFile.Seek(0, io.SeekStart); err != nil {
		return nil, release, err
	}
	cmd := command(context.Background(), []string{"--args", "3"}, executable, args)
	cmd.ExtraFiles = files
	return cmd, release, nil
}

// HashFile reports a regular executable or dependency's SHA-256 for review.
func HashFile(path string) (string, error) {
	f, err := openPinned(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxPinnedBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxPinnedBytes {
		return "", errors.New("sandbox file exceeds pin size limit")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openPinned(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("sandbox pin path must be absolute and clean")
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("sandbox pin must be a regular file")
	}
	return f, nil
}

func snapshot(path, pin string, remaining int64) (*os.File, int64, error) {
	src, err := openPinned(path)
	if err != nil {
		return nil, 0, err
	}
	defer src.Close()
	file, err := memfile()
	if err != nil {
		return nil, 0, err
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, h), io.LimitReader(src, remaining+1))
	switch {
	case err != nil:
	case size > remaining:
		err = errors.New("sandbox pin set exceeds size limit")
	case !strings.EqualFold(pin, hex.EncodeToString(h.Sum(nil))):
		err = fmt.Errorf("%w: %s", ErrPinMismatch, path)
	default:
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, size, nil
}

func memfile() (*os.File, error) {
	fd, err := unix.MemfdCreate("whosqu-sandbox", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "whosqu-sandbox"), nil
}

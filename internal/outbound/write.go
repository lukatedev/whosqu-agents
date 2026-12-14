package outbound

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// WriteTenantFile writes data to a file confined under the tenant's "files"
// directory (never outside it, never through symlinks), verifies its sniffed
// MIME type is an allowed outbound type, and seals the resulting Attachment
// with guard.
func WriteTenantFile(home Home, tenant core.TenantID, guard AttachmentGuard, subDir, name string, data []byte) (core.Attachment, error) {
	return writeTenantFile(home, tenant, guard, subDir, name, data, unix.O_TRUNC)
}

// WriteUniqueTenantFile is WriteTenantFile with a collision-free name: prefix
// (which must be a plain file-name stem) plus a random hex suffix plus ext,
// created with O_EXCL so an earlier file that a queued attachment may still
// read is never truncated or replaced.
func WriteUniqueTenantFile(home Home, tenant core.TenantID, guard AttachmentGuard, subDir, prefix, ext string, data []byte) (core.Attachment, error) {
	if prefix == "" || filepath.Base(prefix) != prefix || filepath.Base(ext) != ext {
		return core.Attachment{}, ErrDenied
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return core.Attachment{}, ErrDenied
	}
	return writeTenantFile(home, tenant, guard, subDir, prefix+"-"+hex.EncodeToString(b[:])+ext, data, unix.O_EXCL)
}

func writeTenantFile(home Home, tenant core.TenantID, guard AttachmentGuard, subDir, name string, data []byte, extra int) (core.Attachment, error) {
	if home == nil || guard == nil || !core.ValidTenantID(tenant) {
		return core.Attachment{}, ErrDenied
	}
	if !local(subDir) || !local(name) || filepath.Base(name) != name {
		return core.Attachment{}, ErrDenied
	}
	cleanSub := filepath.ToSlash(filepath.Clean(subDir))
	if cleanSub != "files" && !strings.HasPrefix(cleanSub, "files/") {
		return core.Attachment{}, ErrDenied
	}
	if len(data) == 0 || int64(len(data)) > maxAttachment {
		return core.Attachment{}, ErrTooLarge
	}
	mime := http.DetectContentType(data[:min(512, len(data))])
	if _, ok := extensions[mime]; !ok {
		return core.Attachment{}, ErrType
	}
	base, err := home.TenantDir(tenant)
	if err != nil {
		return core.Attachment{}, ErrDenied
	}
	base, err = filepath.Abs(base)
	if err != nil {
		return core.Attachment{}, ErrDenied
	}

	root, err := home.TenantSubRoot(tenant, ".")
	if err != nil {
		return core.Attachment{}, ErrDenied
	}
	defer root.Close()

	// Walk/create each directory component below tenant root, refusing any symlink.
	parts := strings.Split(cleanSub, "/")
	for i := range parts {
		relDir := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(relDir)
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := root.Mkdir(relDir, 0o700); mkErr != nil {
				return core.Attachment{}, ErrDenied
			}
			continue
		}
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return core.Attachment{}, ErrDenied
		}
	}

	// Open the parent directory with O_NOFOLLOW|O_DIRECTORY and create the target
	// file with O_NOFOLLOW so a symlink at the final path is refused.
	dir, err := root.Open(".")
	if err != nil {
		return core.Attachment{}, ErrDenied
	}
	defer func() { dir.Close() }()
	for _, part := range parts {
		fd, err := unix.Openat(int(dir.Fd()), part, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return core.Attachment{}, ErrDenied
		}
		next := os.NewFile(uintptr(fd), part)
		dir.Close()
		dir = next
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|extra|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return core.Attachment{}, ErrDenied
	}
	f := os.NewFile(uintptr(fd), name)
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		return core.Attachment{}, ErrDenied
	}

	fullPath := filepath.Join(base, filepath.FromSlash(cleanSub), name)
	return Seal(guard, core.Attachment{
		Path: fullPath,
		Name: name,
		MIME: mime,
		Size: int64(len(data)),
	})
}

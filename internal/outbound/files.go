// Package outbound confines the files a tool can choose for outbound delivery.
package outbound

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var (
	ErrDenied   = errors.New("outbound: file is outside the allowed directories")
	ErrNotFound = errors.New("outbound: no such file")
	ErrTooLarge = errors.New("outbound: file is empty or over the size limit")
	ErrType     = errors.New("outbound: only PDF, PNG, JPEG and WebP files can be sent")
	ErrSender   = errors.New("outbound: file is outside the caller's allowed scope")
)

const maxAttachment = 50 << 20

// Home is the tenant-root portion of config.Home.
type Home interface {
	TenantDir(core.TenantID) (string, error)
	TenantSubRoot(core.TenantID, string) (*os.Root, error)
}

// AttachmentGuard is implemented by channels.OutboundGuard.
type AttachmentGuard interface {
	Sign(core.Attachment) (string, error)
	OpenOutbound(core.Attachment) (*os.File, error)
}

type Files struct {
	home   Home
	tenant core.TenantID
	base   string
	dirs   []string
	max    int64
	guard  AttachmentGuard
}

// NewFiles accepts only relative directories under the tenant root.
func NewFiles(home Home, tenant core.TenantID, dirs []string, maxBytes int64, guard AttachmentGuard) (*Files, error) {
	if home == nil || guard == nil || !core.ValidTenantID(tenant) || maxBytes <= 0 || maxBytes > maxAttachment {
		return nil, ErrDenied
	}
	base, err := home.TenantDir(tenant)
	if err != nil {
		return nil, err
	}
	base, err = filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	f := &Files{home: home, tenant: tenant, base: base, max: maxBytes, guard: guard}
	for _, dir := range dirs {
		if !local(dir) {
			return nil, ErrDenied
		}
		f.dirs = append(f.dirs, filepath.Clean(dir))
	}
	return f, nil
}

func (f *Files) Enabled() bool { return f != nil && len(f.dirs) > 0 }

func local(name string) bool {
	return filepath.IsLocal(name) && filepath.Clean(name) != "." &&
		!strings.ContainsRune(name, 0) && !slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..")
}

func below(dir, name string) (string, bool) {
	rel, err := filepath.Rel(dir, name)
	return rel, err == nil && local(rel)
}

// Resolve selects within the configured directories for an owner.
func (f *Files) Resolve(name string) (core.Attachment, error) {
	if !f.Enabled() {
		return core.Attachment{}, ErrDenied
	}
	return f.resolve(f.dirs, name, ErrDenied, false)
}

// ResolveIn confines a caller to a single sender directory before inspecting files.
func (f *Files) ResolveIn(sub, name string) (core.Attachment, error) {
	if !f.Enabled() || !local(sub) || filepath.Base(sub) != sub {
		return core.Attachment{}, ErrSender
	}
	prefix := sub + string(filepath.Separator)
	if !filepath.IsAbs(name) {
		if !local(name) {
			return core.Attachment{}, ErrSender
		}
		name = strings.TrimPrefix(filepath.Clean(name), prefix)
		if containsSenderDir(name) {
			return core.Attachment{}, ErrSender
		}
	}
	dirs := make([]string, len(f.dirs))
	for i, dir := range f.dirs {
		dirs[i] = filepath.Join(dir, sub)
	}
	return f.resolve(dirs, name, ErrSender, false)
}

// ResolveJob intersects the job's explicit directories with the tenant's
// outbound directories. Sender folders are reserved even under broad job paths.
func (f *Files) ResolveJob(allowed []string, name string) (core.Attachment, error) {
	if !f.Enabled() {
		return core.Attachment{}, ErrSender
	}
	var dirs []string
	for _, dir := range allowed {
		if !local(dir) {
			return core.Attachment{}, ErrSender
		}
		dir = filepath.Clean(dir)
		for _, configured := range f.dirs {
			if _, ok := below(configured, dir); ok || dir == configured {
				dirs = append(dirs, dir)
				break
			}
		}
	}
	return f.resolve(dirs, name, ErrSender, true)
}

func containsSenderDir(file string) bool {
	parts := strings.Split(filepath.ToSlash(file), "/")
	for _, part := range parts[:len(parts)-1] {
		if len(part) == 32 {
			if _, err := hex.DecodeString(part); err == nil {
				return true
			}
		}
	}
	return false
}

func (f *Files) resolve(dirs []string, name string, forbidden error, job bool) (core.Attachment, error) {
	if name == "" || strings.ContainsRune(name, 0) ||
		slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..") {
		return core.Attachment{}, forbidden
	}
	result := forbidden
	for _, dir := range dirs {
		rel := name
		if filepath.IsAbs(name) {
			var ok bool
			rel, ok = below(filepath.Join(f.base, dir), name)
			if !ok {
				continue
			}
		} else if !local(name) {
			return core.Attachment{}, forbidden
		}
		file := filepath.Join(dir, rel)
		if job && containsSenderDir(file) {
			continue
		}
		att, err := f.inspect(file)
		switch {
		case err == nil:
			return att, nil
		case errors.Is(err, ErrNotFound):
			result = ErrNotFound
		case errors.Is(err, ErrDenied):
			return core.Attachment{}, forbidden
		default:
			return core.Attachment{}, err
		}
	}
	return core.Attachment{}, result
}

func (f *Files) inspect(name string) (core.Attachment, error) {
	root, err := f.home.TenantSubRoot(f.tenant, ".")
	if err != nil {
		return core.Attachment{}, ErrDenied
	}
	defer root.Close()
	file, err := openRegular(root, name)
	if err != nil {
		return core.Attachment{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return core.Attachment{}, ErrDenied
	}
	if info.Size() <= 0 || info.Size() > f.max {
		return core.Attachment{}, ErrTooLarge
	}
	var head [512]byte
	n, err := io.ReadFull(file, head[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return core.Attachment{}, ErrType
	}
	mime := http.DetectContentType(head[:n])
	ext, ok := extensions[mime]
	if !ok {
		return core.Attachment{}, ErrType
	}
	base := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	if len(base) > 80 {
		base = base[:80]
	}
	base = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, base)
	if base == "" {
		base = "file"
	}
	return Seal(f.guard, core.Attachment{Path: filepath.Join(f.base, name), Name: base + ext, MIME: mime, Size: info.Size()})
}

var extensions = map[string]string{"application/pdf": ".pdf", "image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}

// openRegular refuses links in every component, including in-tenant links that
// could otherwise move a lookup into a different sender's directory.
func openRegular(root *os.Root, name string) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, ErrDenied
	}
	defer func() { dir.Close() }()
	parts := strings.Split(filepath.ToSlash(name), "/")
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(int(dir.Fd()), part, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, ErrDenied
		}
		file := os.NewFile(uintptr(fd), part)
		if i == len(parts)-1 {
			return file, nil
		}
		dir.Close()
		dir = file
	}
	return nil, ErrDenied
}

// Seal validates an attachment through the same guard the channel uses for
// delivery and carries the signed token into the queue.
func Seal(guard AttachmentGuard, att core.Attachment) (core.Attachment, error) {
	if guard == nil {
		return core.Attachment{}, ErrDenied
	}
	token, err := guard.Sign(att)
	if err != nil {
		return core.Attachment{}, fmt.Errorf("%w: attachment rejected", ErrDenied)
	}
	att.HandleToken = token
	file, err := guard.OpenOutbound(att)
	if err != nil {
		return core.Attachment{}, fmt.Errorf("%w: attachment rejected", ErrDenied)
	}
	if err := file.Close(); err != nil {
		return core.Attachment{}, err
	}
	return att, nil
}

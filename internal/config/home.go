// Package config reads the operator files under $WHOSQU_HOME: the disk layout, per-tenant
// agent.yaml, rule and persona files, and hot-reloads them atomically. Every tenant file
// is read through an os.Root so symlinks and ".." cannot lead out of the tenant directory.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Errors returned by path handling.
var (
	// ErrInvalidID means a tenant or profile id cannot be used as a directory name.
	ErrInvalidID = errors.New("config: invalid id (lowercase letters, digits and hyphens, at most 64)")
	// ErrPathEscape means a relative path is absolute, contains "..", or leaves the tenant root.
	ErrPathEscape = errors.New("config: path escapes the tenant directory")
	// ErrBusiness means a tenant's business.json exists and could not be read or validated.
	ErrBusiness = errors.New("config: invalid business profile")
)

// ValidID reports whether id is safe to use as a tenant or profile id.
func ValidID(id string) bool { return core.ValidTenantID(core.TenantID(id)) }

// Home is the absolute path of $WHOSQU_HOME.
type Home string

// DefaultHome returns $WHOSQU_HOME, or ~/.local/share/whosqu-agents.
func DefaultHome() (Home, error) {
	dir := os.Getenv("WHOSQU_HOME")
	if dir == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: home: %w", err)
		}
		dir = filepath.Join(user, ".local", "share", "whosqu-agents")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("config: home: %w", err)
	}
	return Home(abs), nil
}

// EngineDB is the path of engine.db.
func (h Home) EngineDB() string { return filepath.Join(string(h), "engine.db") }

// PlansFile is the optional host plan catalog.
func (h Home) PlansFile() string { return filepath.Join(string(h), "plans.yaml") }

// RunDir holds the Unix sockets.
func (h Home) RunDir() string { return filepath.Join(string(h), "run") }

// OperatorVault is the operator-level age vault (provider keys valid only for built-in providers).
func (h Home) OperatorVault() string { return filepath.Join(string(h), "operator-secrets.age") }

// TenantDir returns the directory of a tenant. It rejects unsafe ids.
func (h Home) TenantDir(id core.TenantID) (string, error) {
	if !core.ValidTenantID(id) {
		return "", fmt.Errorf("%w: tenant", ErrInvalidID)
	}
	return filepath.Join(string(h), "agents", string(id)), nil
}

// TenantDB is the path of a tenant's agent.db.
func (h Home) TenantDB(id core.TenantID) (string, error) {
	dir, err := h.TenantDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agent.db"), nil
}

// TenantVault is the path of a tenant's secrets.age.
func (h Home) TenantVault(id core.TenantID) (string, error) {
	dir, err := h.TenantDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "secrets.age"), nil
}

// ProfileDir returns the directory of a profile. It rejects unsafe ids.
func (h Home) ProfileDir(t core.TenantID, p core.ProfileID) (string, error) {
	dir, err := h.TenantDir(t)
	if err != nil {
		return "", err
	}
	if !ValidID(string(p)) {
		return "", fmt.Errorf("%w: profile", ErrInvalidID)
	}
	return filepath.Join(dir, "profiles", string(p)), nil
}

// Init creates the shared directories with mode 0700.
func (h Home) Init() error {
	for _, d := range []string{"global", "run", "agents"} {
		if err := os.MkdirAll(filepath.Join(string(h), d), 0o700); err != nil {
			return fmt.Errorf("config: init: %w", err)
		}
	}
	return nil
}

// InitTenant creates the directories of a tenant and its profiles.
func (h Home) InitTenant(id core.TenantID, profiles ...core.ProfileID) error {
	dir, err := h.TenantDir(id)
	if err != nil {
		return err
	}
	dirs := []string{filepath.Join(dir, "files"), filepath.Join(dir, "inbox")}
	for _, p := range profiles {
		pd, err := h.ProfileDir(id, p)
		if err != nil {
			return err
		}
		dirs = append(dirs, filepath.Join(pd, "skills"))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("config: init tenant: %w", err)
		}
	}
	return nil
}

// OpenTenantRoot opens the tenant directory as an os.Root. The directory itself must be a
// real directory: a symlinked tenant directory is refused. Callers close the root.
func (h Home) OpenTenantRoot(id core.TenantID) (*os.Root, error) {
	dir, err := h.TenantDir(id)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{filepath.Join(string(h), "agents"), dir} {
		info, err := os.Lstat(d)
		if err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: %s is not a real directory", ErrPathEscape, filepath.Base(d))
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return root, nil
}

// CleanRel validates a path that must stay below a root: not empty, relative, no ".."
// element and no NUL byte. It returns the cleaned slash-free OS path.
func CleanRel(rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") {
		return "", ErrPathEscape
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == ".." {
			return "", ErrPathEscape
		}
	}
	return filepath.Clean(rel), nil
}

// TenantSubRoot opens a directory below the tenant directory as an os.Root. Absolute paths,
// "..", and symlinks that leave the tenant directory fail closed. Callers close the root.
func (h Home) TenantSubRoot(id core.TenantID, rel string) (*os.Root, error) {
	clean, err := CleanRel(rel)
	if err != nil {
		return nil, err
	}
	root, err := h.OpenTenantRoot(id)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	sub, err := root.OpenRoot(clean)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPathEscape, err)
	}
	return sub, nil
}

// MaxFileSize bounds every configuration file read through the tenant root.
const MaxFileSize = 256 << 10

// ReadTenantFile reads a regular file below the tenant directory. A missing file returns an
// error wrapping fs.ErrNotExist.
func (h Home) ReadTenantFile(id core.TenantID, rel string) ([]byte, error) {
	clean, err := CleanRel(rel)
	if err != nil {
		return nil, err
	}
	root, err := h.OpenTenantRoot(id)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readInRoot(root, clean)
}

func readInRoot(root *os.Root, rel string) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("config: %s: %w", rel, fs.ErrNotExist)
		}
		return nil, fmt.Errorf("%w: %s: %v", ErrPathEscape, rel, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("config: %s: not a regular file", rel)
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", rel, err)
	}
	if len(b) > MaxFileSize {
		return nil, fmt.Errorf("config: %s: larger than %d bytes", rel, MaxFileSize)
	}
	return b, nil
}

// readGlobal reads a file below the home directory (for example global/rules.md).
func (h Home) readGlobal(rel string) ([]byte, error) {
	clean, err := CleanRel(rel)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(string(h))
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	defer root.Close()
	return readInRoot(root, clean)
}

// LoadPolicy reads and validates profiles/<profile>/policy.yaml through the tenant root. An
// absent file returns (nil, nil): the defaults of today's behaviour. Any other failure is an
// error and the caller must treat the profile as deny-all.
func (h Home) LoadPolicy(t core.TenantID, p core.ProfileID) (*policy.Spec, error) {
	if _, err := h.ProfileDir(t, p); err != nil {
		return nil, err
	}
	b, err := h.ReadTenantFile(t, filepath.Join("profiles", string(p), "policy.yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := CheckText(string(b)); err != nil {
		return nil, fmt.Errorf("policy.yaml: %w", err)
	}
	return policy.ParseSpec(b)
}

// Instructions are the operator files that open the system prompt, in order.
// A missing file is an empty string.
type Instructions struct {
	GlobalRules  string // global/rules.md
	TenantRules  string // agents/<id>/rules.md
	Persona      string // profiles/<p>/persona.md
	ProfileRules string // profiles/<p>/rules.md
	Tone         string // fixed text from agents/<id>/business.json tone enum
}

// Instructions reads the rule and persona files of a profile through the tenant root.
func (h Home) Instructions(t core.TenantID, p core.ProfileID) (Instructions, error) {
	var in Instructions
	if _, err := h.ProfileDir(t, p); err != nil {
		return in, err
	}
	root, err := h.OpenTenantRoot(t)
	if err != nil {
		return in, err
	}
	defer root.Close()
	read := func(dst *string, get func() ([]byte, error)) error {
		b, err := get()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := CheckText(string(b)); err != nil {
			return err
		}
		*dst = string(b)
		return nil
	}
	pdir := filepath.Join("profiles", string(p))
	for _, f := range []struct {
		dst *string
		get func() ([]byte, error)
	}{
		{&in.GlobalRules, func() ([]byte, error) { return h.readGlobal(filepath.Join("global", "rules.md")) }},
		{&in.TenantRules, func() ([]byte, error) { return readInRoot(root, "rules.md") }},
		{&in.Persona, func() ([]byte, error) { return readInRoot(root, filepath.Join(pdir, "persona.md")) }},
		{&in.ProfileRules, func() ([]byte, error) { return readInRoot(root, filepath.Join(pdir, "rules.md")) }},
	} {
		if err := read(f.dst, f.get); err != nil {
			return Instructions{}, err
		}
	}
	if biz, err := h.Business(t); err == nil {
		in.Tone, _ = ToneText(biz.Tone)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return in, fmt.Errorf("%w: %w", ErrBusiness, err)
	}
	return in, nil
}

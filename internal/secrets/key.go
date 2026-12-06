// Package secrets implements ext.TenantSecretResolver over per-tenant age vaults.
//
// Each tenant has agents/<tenant>/secrets.age, encrypted with an age scrypt recipient whose
// passphrase is HKDF-SHA256(master key, info = "whosqu secrets v1 tenant:<id>"). The scope
// is also stored inside the ciphertext and verified after decryption, so a vault moved into
// another tenant's directory fails to open. The master key (KEK) lives outside $WHOSQU_HOME
// (WHOSQU_MASTER_KEY_FILE or the systemd credential whosqu-master-key). Operator secrets
// live in their own vault and are only ever released for built-in provider calls. Nothing
// here reads secrets from the process environment or from shared env files.
package secrets

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

// Errors returned by this package. None of them ever contains secret material.
var (
	ErrNotFound   = errors.New("secrets: not found")
	ErrForbidden  = errors.New("secrets: forbidden")
	ErrVault      = errors.New("secrets: cannot open vault")
	ErrInvalidKey = errors.New("secrets: invalid master key")
)

const keyBytes = 32

// MasterKey is the key-encryption key from which every vault key is derived.
type MasterKey struct{ b [keyBytes]byte }

// LoadMasterKey reads a master key file: a regular file with mode 0600 holding 64 hex
// characters. When home is not empty the file must not live inside it, so a backup of
// $WHOSQU_HOME never contains its own decryption key.
func LoadMasterKey(path string, home config.Home) (*MasterKey, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: no key file configured", ErrInvalidKey)
	}
	if home != "" && insideHome(path, string(home)) {
		return nil, fmt.Errorf("%w: key file must be outside the home directory", ErrInvalidKey)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidKey, cause(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidKey, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: key file must be a regular file with mode 0600", ErrInvalidKey)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidKey, err)
	}
	dec, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(dec) != keyBytes {
		return nil, fmt.Errorf("%w: expected %d hex characters", ErrInvalidKey, keyBytes*2)
	}
	var k MasterKey
	copy(k.b[:], dec)
	return &k, nil
}

// MasterKeyPath returns the configured key file: $WHOSQU_MASTER_KEY_FILE, else the systemd
// credential $CREDENTIALS_DIRECTORY/whosqu-master-key. It is the only place the process
// environment is consulted, and it yields a path, never a secret.
func MasterKeyPath() string {
	if p := os.Getenv("WHOSQU_MASTER_KEY_FILE"); p != "" {
		return p
	}
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
		return filepath.Join(d, "whosqu-master-key")
	}
	return ""
}

// GenerateMasterKeyFile creates a new random master key file with mode 0600. It refuses to
// overwrite an existing file.
func GenerateMasterKeyFile(path string) error {
	var b [keyBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("secrets: %w", cause(err))
	}
	_, err = f.WriteString(hex.EncodeToString(b[:]) + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		// Never leave a truncated key file behind: it was created by this call (O_EXCL).
		_ = os.Remove(path)
		return fmt.Errorf("secrets: write key file: %w", err)
	}
	return nil
}

func insideHome(path, home string) bool {
	abs := resolve(path)
	h := resolve(home)
	rel, err := filepath.Rel(h, abs)
	if err != nil {
		return true // cannot prove it is outside: fail closed
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// resolve returns an absolute path with symlinks resolved as far as the path exists.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(dir, filepath.Base(abs))
	}
	return abs
}

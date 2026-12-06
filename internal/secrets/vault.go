package secrets

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"filippo.io/age"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const (
	vaultName    = "secrets.age"
	maxVaultSize = 1 << 20
	maxValueSize = 64 << 10
	maxRefs      = 1024
	// The derived passphrase already has 256 bits of entropy, so the scrypt work factor only
	// needs to keep age happy and cheap; the cap stops a crafted file from demanding more.
	workFactor    = 8
	operatorScope = "operator"
)

var refPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// vaultDoc is the plaintext inside secrets.age.
type vaultDoc struct {
	Version int               `json:"v"`
	Scope   string            `json:"scope"`
	Secrets map[string]string `json:"secrets"`
}

// Vaults reads and writes the tenant and operator vaults and resolves secrets.
type Vaults struct {
	home config.Home
	key  *MasterKey

	mu   sync.Mutex
	used map[core.TenantID]map[string]struct{} // values handed out per tenant, for redaction
	// fallback holds read-only operator secrets (see SetOperatorFallback), consulted last.
	fallback map[string]string
}

var _ ext.TenantSecretResolver = (*Vaults)(nil)

// New returns the vault manager of a home.
func New(home config.Home, key *MasterKey) (*Vaults, error) {
	if home == "" || key == nil {
		return nil, errors.New("secrets: home and master key are required")
	}
	return &Vaults{home: home, key: key, used: map[core.TenantID]map[string]struct{}{}}, nil
}

func tenantScope(t core.TenantID) string { return "tenant:" + string(t) }

func (v *Vaults) passphrase(scope string) (string, error) {
	k, err := hkdf.Key(sha256.New, v.key.b[:], nil, "whosqu secrets v1 "+scope, 32)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(k), nil
}

// location opens the directory that holds a vault and returns it with the scope.
func (v *Vaults) location(tenant core.TenantID) (root *os.Root, scope string, err error) {
	if tenant == "" { // operator
		r, err := os.OpenRoot(string(v.home))
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrVault, err)
		}
		return r, operatorScope, nil
	}
	r, err := v.home.OpenTenantRoot(tenant)
	if err != nil {
		return nil, "", err
	}
	return r, tenantScope(tenant), nil
}

func fileFor(tenant core.TenantID) string {
	if tenant == "" {
		return "operator-secrets.age"
	}
	return vaultName
}

// load decrypts and verifies the vault of a scope. A missing vault is an empty one.
func (v *Vaults) load(root *os.Root, name, scope string) (map[string]string, error) {
	f, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrVault, cause(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: stat", ErrVault)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxVaultSize {
		return nil, fmt.Errorf("%w: vault must be a regular file with mode 0600", ErrVault)
	}
	pass, err := v.passphrase(scope)
	if err != nil {
		return nil, fmt.Errorf("%w: key derivation", ErrVault)
	}
	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		return nil, fmt.Errorf("%w: key derivation", ErrVault)
	}
	id.SetMaxWorkFactor(workFactor)
	plain, err := age.Decrypt(f, id)
	if err != nil {
		// A wrong key, a vault of another tenant and a corrupt file are indistinguishable.
		return nil, fmt.Errorf("%w: decryption failed", ErrVault)
	}
	b, err := io.ReadAll(io.LimitReader(plain, maxVaultSize))
	if err != nil {
		return nil, fmt.Errorf("%w: decryption failed", ErrVault)
	}
	var doc vaultDoc
	if err := json.Unmarshal(b, &doc); err != nil || doc.Version != 1 || doc.Scope != scope {
		return nil, fmt.Errorf("%w: scope verification failed", ErrVault)
	}
	if doc.Secrets == nil {
		doc.Secrets = map[string]string{}
	}
	return doc.Secrets, nil
}

// store encrypts and atomically replaces the vault file with mode 0600.
func (v *Vaults) store(root *os.Root, name, scope string, secrets map[string]string) error {
	pass, err := v.passphrase(scope)
	if err != nil {
		return fmt.Errorf("%w: key derivation", ErrVault)
	}
	rec, err := age.NewScryptRecipient(pass)
	if err != nil {
		return fmt.Errorf("%w: key derivation", ErrVault)
	}
	rec.SetWorkFactor(workFactor)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rec)
	if err != nil {
		return fmt.Errorf("%w: encryption failed", ErrVault)
	}
	if err := json.NewEncoder(w).Encode(vaultDoc{Version: 1, Scope: scope, Secrets: secrets}); err != nil {
		return fmt.Errorf("%w: encryption failed", ErrVault)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("%w: encryption failed", ErrVault)
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".%s.%s.tmp", name, hex.EncodeToString(nonce[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrVault, cause(err))
	}
	_, err = f.Write(buf.Bytes())
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("%w: write failed: %v", ErrVault, cause(err))
	}
	return nil
}

// lock takes an exclusive advisory lock for a vault; it also serializes goroutines because
// every call uses its own open file description.
func lock(ctx context.Context, root *os.Root, name string) (func(), error) {
	f, err := root.OpenFile("."+name+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: lock: %v", ErrVault, cause(err))
	}
	// A non-blocking attempt in a loop, so a stuck holder cannot block past ctx.
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("%w: lock: %v", ErrVault, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("%w: lock: %w", ErrVault, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// mutate runs fn on the decrypted vault under the file lock and stores the result.
func (v *Vaults) mutate(ctx context.Context, tenant core.TenantID, fn func(map[string]string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, scope, err := v.location(tenant)
	if err != nil {
		return err
	}
	defer root.Close()
	name := fileFor(tenant)
	unlock, err := lock(ctx, root, name)
	if err != nil {
		return err
	}
	defer unlock()
	m, err := v.load(root, name, scope)
	if err != nil {
		return err
	}
	if err := fn(m); err != nil {
		return err
	}
	return v.store(root, name, scope, m)
}

func checkRef(ref string) error {
	if !refPattern.MatchString(ref) {
		return fmt.Errorf("%w: invalid reference name", ErrNotFound)
	}
	return nil
}

func (v *Vaults) set(ctx context.Context, tenant core.TenantID, ref, value string) error {
	if err := checkRef(ref); err != nil {
		return err
	}
	if value == "" || len(value) > maxValueSize {
		return errors.New("secrets: value must be 1 byte to 64 KiB")
	}
	return v.mutate(ctx, tenant, func(m map[string]string) error {
		if _, exists := m[ref]; !exists && len(m) >= maxRefs {
			return errors.New("secrets: too many secrets in the vault")
		}
		m[ref] = value
		return nil
	})
}

// Set stores a secret in a tenant's vault and registers it for that tenant's redactor.
func (v *Vaults) Set(ctx context.Context, tenant core.TenantID, ref, value string) error {
	if !core.ValidTenantID(tenant) {
		return core.ErrInvalidTenantID
	}
	if err := v.set(ctx, tenant, ref, value); err != nil {
		return err
	}
	v.register(tenant, value)
	return nil
}

// SetOperator stores an operator secret, usable only for built-in provider calls.
func (v *Vaults) SetOperator(ctx context.Context, ref, value string) error {
	return v.set(ctx, "", ref, value)
}

// Delete removes a secret from a tenant's vault. Deleting a missing ref is not an error.
func (v *Vaults) Delete(ctx context.Context, tenant core.TenantID, ref string) error {
	if !core.ValidTenantID(tenant) {
		return core.ErrInvalidTenantID
	}
	if err := checkRef(ref); err != nil {
		return err
	}
	return v.mutate(ctx, tenant, func(m map[string]string) error { delete(m, ref); return nil })
}

// Refs lists the secret names (never the values) of a tenant's vault.
func (v *Vaults) Refs(ctx context.Context, tenant core.TenantID) ([]string, error) {
	if !core.ValidTenantID(tenant) {
		return nil, core.ErrInvalidTenantID
	}
	m, err := v.read(ctx, tenant)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(m))
	for r := range m {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	return refs, nil
}

func (v *Vaults) read(ctx context.Context, tenant core.TenantID) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, scope, err := v.location(tenant)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return v.load(root, fileFor(tenant), scope)
}

// SecretFor implements ext.TenantSecretResolver. A tenant ref resolves from the tenant's own
// vault only. Operator secrets are consulted, after the tenant vault, exclusively for
// PurposeProviderBuiltin. Every miss is ErrNotFound, whether or not the name exists
// elsewhere, so a tenant cannot probe other vaults.
func (v *Vaults) SecretFor(ctx context.Context, tenant core.TenantID, purpose ext.SecretPurpose, ref string) (string, error) {
	if !core.ValidTenantID(tenant) {
		return "", core.ErrInvalidTenantID
	}
	if !purpose.Valid() {
		return "", fmt.Errorf("%w: unknown purpose", ErrForbidden)
	}
	if err := checkRef(ref); err != nil {
		return "", err
	}
	own, err := v.read(ctx, tenant)
	if err != nil {
		return "", err
	}
	if val, ok := own[ref]; ok && val != "" {
		v.register(tenant, val)
		return val, nil
	}
	if purpose == ext.PurposeProviderBuiltin {
		op, err := v.read(ctx, "")
		if err != nil {
			return "", err
		}
		if val, ok := op[ref]; ok && val != "" {
			v.register(tenant, val)
			return val, nil
		}
		if val := v.operatorFallback(ref); val != "" {
			v.register(tenant, val)
			return val, nil
		}
	}
	return "", fmt.Errorf("%w: %q", ErrNotFound, ref)
}

func (v *Vaults) register(tenant core.TenantID, value string) {
	if len(value) < 6 { // shorter values would destroy ordinary text
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	set := v.used[tenant]
	if set == nil {
		set = map[string]struct{}{}
		v.used[tenant] = set
	}
	set[value] = struct{}{}
}

// Redactor returns a function that replaces every secret value this process has verified
// and handed out for the tenant (and only that tenant) with [REDACTED]. Pass it to
// audit.New.
func (v *Vaults) Redactor(tenant core.TenantID) func(string) string {
	return func(s string) string {
		v.mu.Lock()
		vals := make([]string, 0, len(v.used[tenant]))
		for val := range v.used[tenant] {
			vals = append(vals, val)
		}
		v.mu.Unlock()
		slices.SortFunc(vals, func(a, b string) int { return len(b) - len(a) })
		for _, val := range vals {
			s = strings.ReplaceAll(s, val, "[REDACTED]")
		}
		return s
	}
}

// cause returns the errno-level error of a *fs.PathError (without the path) or err itself.
// Unlike errors.Unwrap it never returns nil.
func cause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return pe.Err
	}
	return err
}

package secrets

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// EnvFileVar names the optional operator env file ($WHOSQU_ENV_FILE).
const EnvFileVar = "WHOSQU_ENV_FILE"

// EnvFileAllowlist maps the variable names an operator env file may define (the names the
// legacy engine read) to the operator-vault reference they stand in for. Nothing else in the
// file is ever exposed. When several names map to the same reference the first wins.
var EnvFileAllowlist = []struct{ Name, Ref string }{
	{"GEMINI_API_KEY", "OPERATOR_GEMINI"},
	{"GOOGLE_API_KEY", "OPERATOR_GEMINI"},
}

const maxEnvFile = 64 << 10

// LoadEnvFile reads a KEY=VALUE file and returns the allowlisted entries keyed by operator
// reference. The file must be a regular file (never a symlink), owned by the current user,
// with no group or other permission bits. Errors never contain file contents.
func LoadEnvFile(path string) (map[string]string, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("secrets: env file %s must not be a symlink", path)
		}
		return nil, fmt.Errorf("secrets: env file %s: %v", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("secrets: env file %s: %v", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("secrets: env file %s must be a regular file", path)
	}
	if st.Mode&0o177 != 0 {
		return nil, fmt.Errorf("secrets: env file %s must have mode 0600", path)
	}
	if int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("secrets: env file %s must be owned by the current user", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxEnvFile+1))
	if err != nil {
		return nil, fmt.Errorf("secrets: env file %s: %v", path, err)
	}
	if len(raw) > maxEnvFile {
		return nil, fmt.Errorf("secrets: env file %s is larger than %d bytes", path, maxEnvFile)
	}
	vars := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || !refPattern.MatchString(k) {
			return nil, fmt.Errorf("secrets: env file %s line %d: expected KEY=VALUE", path, n)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		vars[k] = v
	}
	out := map[string]string{}
	for _, a := range EnvFileAllowlist {
		if v := vars[a.Name]; v != "" && out[a.Ref] == "" {
			out[a.Ref] = v
		}
	}
	return out, nil
}

// SetOperatorFallback installs read-only operator secrets (for example from LoadEnvFile). They
// are consulted only for PurposeProviderBuiltin, after the tenant and operator vaults, and are
// never written to disk or exported to the process environment. The map is copied.
func (v *Vaults) SetOperatorFallback(m map[string]string) {
	cp := make(map[string]string, len(m))
	for k, val := range m {
		cp[k] = val
	}
	v.mu.Lock()
	v.fallback = cp
	v.mu.Unlock()
}

func (v *Vaults) operatorFallback(ref string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.fallback[ref]
}

// OperatorRefs lists the names (never the values) in the operator vault.
func (v *Vaults) OperatorRefs(ctx context.Context) ([]string, error) {
	m, err := v.read(ctx, "")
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

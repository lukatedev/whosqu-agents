package secrets

import (
	"context"
	"errors"
)

// EnsureOperatorSecret returns the operator-vault secret ref, creating it with
// gen when absent. The read-or-create runs under the vault file lock, so two
// processes never end up with different values. The value is never registered
// for redaction or exported: callers keep it in memory only.
func (v *Vaults) EnsureOperatorSecret(ctx context.Context, ref string, gen func() (string, error)) (string, error) {
	if err := checkRef(ref); err != nil {
		return "", err
	}
	var out string
	err := v.mutate(ctx, "", func(m map[string]string) error {
		if cur := m[ref]; cur != "" {
			out = cur
			return nil
		}
		val, err := gen()
		if err != nil {
			return err
		}
		if val == "" || len(val) > maxValueSize {
			return errors.New("secrets: generated value must be 1 byte to 64 KiB")
		}
		if len(m) >= maxRefs {
			return errors.New("secrets: too many secrets in the vault")
		}
		m[ref] = val
		out = val
		return nil
	})
	return out, err
}

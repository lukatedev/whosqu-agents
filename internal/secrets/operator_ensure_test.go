package secrets

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestEnsureOperatorSecret_CreatesOnceAndReturnsTheSameValue(t *testing.T) {
	v, _ := newVaults(t)
	calls := 0
	gen := func() (string, error) { calls++; return strings.Repeat("ab", 32), nil }
	a, err := v.EnsureOperatorSecret(t.Context(), "WHOSQU_TEST_MASTER", gen)
	if err != nil {
		t.Fatal(err)
	}
	b, err := v.EnsureOperatorSecret(t.Context(), "WHOSQU_TEST_MASTER", func() (string, error) {
		t.Error("generator must not run when the secret exists")
		return "other", nil
	})
	if err != nil || a != b || calls != 1 {
		t.Fatalf("a=%q b=%q calls=%d err=%v", a, b, calls, err)
	}
	refs, _ := v.OperatorRefs(t.Context())
	if len(refs) != 1 || refs[0] != "WHOSQU_TEST_MASTER" {
		t.Fatalf("operator refs = %v", refs)
	}
}

func TestEnsureOperatorSecret_RejectsBadRefAndGeneratorFailure(t *testing.T) {
	v, _ := newVaults(t)
	if _, err := v.EnsureOperatorSecret(t.Context(), "bad ref", func() (string, error) { return "x", nil }); err == nil {
		t.Fatal("invalid ref accepted")
	}
	boom := errors.New("boom")
	if _, err := v.EnsureOperatorSecret(context.Background(), "OK_REF", func() (string, error) { return "", boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if refs, _ := v.OperatorRefs(t.Context()); len(refs) != 0 {
		t.Fatalf("failed generation stored %v", refs)
	}
}

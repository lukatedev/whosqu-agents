package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func deviceRun(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := execute(t.Context(), append([]string{"--home", home, "device"}, args...), strings.NewReader(""), &out)
	return out.String(), err
}

func TestDevice_PairValidation(t *testing.T) {
	home := t.TempDir()
	out, err := deviceRun(t, home, "pair", "--role", "studio")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "role=studio\ntenant=\nscopes=events,read,handoff,push\n") {
		t.Fatalf("output: %q", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "expires=") {
			expiry, err := time.Parse(time.RFC3339, strings.TrimPrefix(line, "expires="))
			if err != nil || time.Until(expiry) < 4*time.Minute || time.Until(expiry) > devices.CodeTTL {
				t.Fatalf("expiry %q: %v", line, err)
			}
		}
	}
	for _, args := range [][]string{{"pair", "--role", "client"}, {"pair", "--role", "client", "--tenant", "unknown"}, {"pair", "--role", "bad"}, {"pair", "--role", "studio", "--scopes", "bad"}, {"pair", "--role", "studio", "--bad"}} {
		if _, err := deviceRun(t, home, args...); err == nil {
			t.Errorf("%v succeeded", args)
		}
	}
}

func TestDevice_PairListAndRevoke(t *testing.T) {
	home := t.TempDir()
	if _, err := deviceRun(t, home, "list"); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), filepath.Join(home, "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), "INSERT INTO tenants (id,name,created_at) VALUES (?,?,1)", "acme", "Acme"); err != nil {
		t.Fatal(err)
	}
	ds, err := devices.New(db, devices.Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := deviceRun(t, home, "pair", "--role", "client", "--tenant", "acme", "--scopes", "read,events")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "role=client\ntenant=acme\nscopes=events,read\n") {
		t.Fatalf("output: %q", out)
	}
	code := strings.TrimPrefix(strings.Split(out, "\n")[0], "code=")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	msg := "whosqu-device-pair-v1\n" + strings.ToUpper(strings.ReplaceAll(code, "-", "")) + "\n" + base64.RawURLEncoding.EncodeToString(pub)
	sig := ed25519.Sign(priv, []byte(msg))
	d, err := ds.Pair(t.Context(), code, "phone", pub, sig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Pair(t.Context(), code, "phone", pub, sig); err == nil {
		t.Fatal("code reused")
	}
	out, err = deviceRun(t, home, "list", "--tenant", "acme")
	if err != nil || !strings.Contains(out, d.ID+"\tphone\tclient\tacme\tevents,read\t") || !strings.HasSuffix(out, "\t-\tno\n") {
		t.Fatalf("list %q: %v", out, err)
	}
	out, err = deviceRun(t, home, "list", "--tenant", "other")
	if err != nil || out != "" {
		t.Fatalf("filtered list %q: %v", out, err)
	}
	if _, err := deviceRun(t, home, "revoke", d.ID); err != nil {
		t.Fatal(err)
	}
	out, err = deviceRun(t, home, "list")
	if err != nil || out != "" {
		t.Fatalf("list %q: %v", out, err)
	}
	out, err = deviceRun(t, home, "list", "--all")
	if err != nil || !strings.Contains(out, d.ID) || !strings.HasSuffix(out, "\t-\tyes\n") {
		t.Fatalf("list all %q: %v", out, err)
	}
	if _, err := deviceRun(t, home, "revoke", "unknown"); err == nil || !strings.Contains(err.Error(), "device not found") {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := deviceRun(t, home, "revoke"); !errors.Is(err, errUsage) {
		t.Fatalf("missing: %v", err)
	}
}

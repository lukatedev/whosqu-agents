package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/engine"
)

func TestKBEmbeddingsSet_KeepsTheConfigWhenTheModelDoesNotAnswer(t *testing.T) {
	t.Setenv("WHOSQU_ENV_FILE", "")
	home := setupHardenedHome(t, "name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n")
	dir, _ := home.TenantDir("shop")
	path := filepath.Join(dir, "runtime.yaml")
	// The secret does not exist, so the probe fails before any network call.
	const before = "# keep me\nproviders:\n  gemini: {kind: gemini, secretref: MISSING}\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := cliApp{home: home, out: &out}
	for _, args := range [][]string{
		{"embeddings", "set", "--agent", "shop", "gemini/gemini-embedding-2"},
		{"embeddings", "set", "--agent", "shop", "--dim", "-1", "gemini/gemini-embedding-2"},
	} {
		if err := c.cmdKB(t.Context(), args); err == nil {
			t.Fatalf("%v succeeded", args)
		}
		if b, _ := os.ReadFile(path); string(b) != before {
			t.Fatalf("%v changed runtime.yaml:\n%s", args, b)
		}
	}
}

func TestSaveEmbeddings_SetsOnlyItsBlock(t *testing.T) {
	home := setupHardenedHome(t, "name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n")
	dir, _ := home.TenantDir("shop")
	path := filepath.Join(dir, "runtime.yaml")
	const before = "# keep me\nretention_days: 7\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	restore, err := admin.SaveEmbeddings(home, "shop", engine.EmbeddingsSpec{Kind: "hosted", Model: "gemini/gemini-embedding-2", Dim: 768})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	rc, err := engine.ParseRuntime(b)
	if err != nil || rc.RetentionDays != 7 || rc.Embeddings.Model != "gemini/gemini-embedding-2" || rc.Embeddings.Dim != 768 || !strings.Contains(string(b), "# keep me") {
		t.Fatalf("saved %v:\n%s", err, b)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != before {
		t.Fatalf("restored:\n%s", b)
	}
}

func TestDoctor_DefaultEmbeddingsNeedTheirProvider(t *testing.T) {
	home := setupHardenedHome(t, "name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer: {kind: public}\n")
	if RunDoctor(t.Context(), home, true).HasFailures() {
		t.Fatal("embeddings must stay optional without a default")
	}
	t.Setenv(engine.DefaultEmbeddingsEnv, "gemini/gemini-embedding-2:768")
	if !RunDoctor(t.Context(), home, false).HasFailures() {
		t.Fatal("a missing embedding provider was accepted")
	}
	dir, _ := home.TenantDir("shop")
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("providers:\n  gemini: {kind: gemini, secretref: OPERATOR_GEMINI}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rep := RunDoctor(t.Context(), home, true); rep.HasFailures() {
		t.Fatalf("doctor = %+v", rep.Findings)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("embeddings: {kind: local, model: embeddinggemma-2}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !RunDoctor(t.Context(), home, false).HasFailures() {
		t.Fatal("an incomplete embeddings block was accepted")
	}
}

func TestKBEmbeddingsSet_KeepsTheModelWhenTheProviderLimitsTheBackfill(t *testing.T) {
	home := setupHardenedHome(t, "name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n")
	var out bytes.Buffer
	c := cliApp{home: home, out: &out}
	err := c.applyEmbeddings("shop", "gemini/gemini-embedding-2", 768, func() (int, error) {
		return 32, fmt.Errorf("%w: rate limited", engine.ErrBackfillIncomplete)
	})
	if err != nil || !strings.Contains(out.String(), "32 texts embedded") || !strings.Contains(out.String(), "stopped early") {
		t.Fatalf("limited backfill = %v\n%s", err, out.String())
	}
	if rc, err := engine.LoadRuntime(home, "shop"); err != nil || rc.Embeddings.Dim != 768 {
		t.Fatalf("the model was not kept: %+v, %v", rc.Embeddings, err)
	}
}

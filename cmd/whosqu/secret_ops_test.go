package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
)

func TestSecretOperatorCLI_ReadsStdinAndNeverPrintsValue(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.Home(home).Init(); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "master.key")
	if err := secrets.GenerateMasterKeyFile(key); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHOSQU_MASTER_KEY_FILE", key)
	value := "cli-fixture-secret-value"
	var out bytes.Buffer
	if err := execute(context.Background(), []string{"--home", home, "secret", "set-operator", "OPERATOR_GEMINI"}, strings.NewReader(value+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), value) {
		t.Fatal("value printed by set-operator")
	}
	out.Reset()
	if err := execute(context.Background(), []string{"--home", home, "secret", "list-operator"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "OPERATOR_GEMINI" {
		t.Fatalf("list-operator = %q", out.String())
	}
	mk, _ := secrets.LoadMasterKey(key, config.Home(home))
	v, _ := secrets.New(config.Home(home), mk)
	refs, _ := v.OperatorRefs(context.Background())
	if len(refs) != 1 {
		t.Fatalf("refs %v", refs)
	}
	for _, args := range [][]string{
		{"secret", "set-operator"}, {"secret", "set-operator", "A", "B"}, {"secret", "bogus"}, {"secret"},
	} {
		if err := execute(context.Background(), append([]string{"--home", home}, args...), strings.NewReader(value), &out); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	if err := execute(context.Background(), []string{"--home", home, "secret", "set-operator", "OPERATOR_X"}, strings.NewReader("\n"), &out); err == nil {
		t.Fatal("empty value accepted")
	}
}

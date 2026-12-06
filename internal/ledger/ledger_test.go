package ledger

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

// F-094: the ledger keeps no plain identifiers, matches a contact by id or identity, merges
// without repeats and refuses a damaged file.
func TestF094Ledger(t *testing.T) {
	home := config.Home(t.TempDir())
	ids := []Identity{{"whatsapp", "phone", "573000000001"}}
	first := New(Erase, "shop", "contact-synthetic", ids, time.UnixMilli(2000))
	second := New(OptOut, "shop", "contact-synthetic", ids, time.UnixMilli(1000))
	if first.Contact == second.Contact || first.Salt == second.Salt {
		t.Fatal("entries of one contact are linkable without hashing again")
	}
	if err := Append(home, first); err != nil {
		t.Fatal(err)
	}
	got, err := Merge(home, []Entry{first, second, second})
	if err != nil || len(got) != 2 || got[0].Kind != OptOut || got[1].Kind != Erase {
		t.Fatal(got, err)
	}
	raw, err := os.ReadFile(Path(home))
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{"573000000001", "contact-synthetic"} {
		if strings.Contains(string(raw), plain) {
			t.Error("plain identifier in the ledger", plain)
		}
	}
	if info, err := os.Stat(Path(home)); err != nil || info.Mode().Perm() != 0o600 {
		t.Error(info.Mode(), err)
	}
	read, err := Read(Path(home))
	if err != nil || len(read) != 2 {
		t.Fatal(read, err)
	}
	e := read[1]
	if !e.Matches("contact-synthetic", nil) || !e.Matches("other", ids) ||
		e.Matches("other", []Identity{{"whatsapp", "phone", "573000000002"}}) {
		t.Error("wrong match")
	}
	if err := os.WriteFile(Path(home), append(raw, "{broken\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(Path(home)); err == nil {
		t.Error("a damaged ledger was accepted")
	}
	if err := Append(home, Entry{}); err == nil {
		t.Error("an empty entry was accepted")
	}
}

func TestLedger_TornFinalLineDoesNotCorruptNextAppend(t *testing.T) {
	home := config.Home(t.TempDir())
	ids := []Identity{{"whatsapp", "phone", "573000000001"}}
	a := New(Erase, "shop", "c1", ids, time.UnixMilli(1000))
	b := New(OptOut, "shop", "c1", ids, time.UnixMilli(2000))
	if err := Append(home, a); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(Path(home), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"v":1,"at":5,"kind":"er`) // torn write, no newline
	f.Close()
	// Read tolerates the torn final line only.
	got, err := Read(Path(home))
	if err != nil || len(got) != 1 {
		t.Fatalf("read with torn tail: %v %v", got, err)
	}
	if err := Append(home, b); err != nil {
		t.Fatal(err)
	}
	got, err = Read(Path(home))
	if err != nil || len(got) != 2 || got[1].Kind != OptOut {
		t.Fatalf("append after torn line: %v %v", got, err)
	}
	torn, err := os.ReadFile(Path(home) + ".torn")
	if err != nil || !strings.Contains(string(torn), `"kind":"er`) {
		t.Fatalf("fragment not quarantined: %q %v", torn, err)
	}
}

func TestLedger_CompleteLineMissingNewlineIsKept(t *testing.T) {
	home := config.Home(t.TempDir())
	a := New(Erase, "shop", "c1", nil, time.UnixMilli(1000))
	b := New(OptIn, "shop", "c1", nil, time.UnixMilli(2000))
	line, _ := json.Marshal(a)
	if err := os.WriteFile(Path(home), line, 0o600); err != nil { // no trailing newline
		t.Fatal(err)
	}
	if err := Append(home, b); err != nil {
		t.Fatal(err)
	}
	got, err := Read(Path(home))
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestLedger_LongLineAndMidFileDamage(t *testing.T) {
	home := config.Home(t.TempDir())
	ids := make([]Identity, 3000) // an entry far above the old 64 KiB scanner limit
	for i := range ids {
		ids[i] = Identity{"whatsapp", "phone", fmt.Sprint(5730000000000 + i)}
	}
	e := New(Erase, "shop", "c1", ids, time.UnixMilli(1000))
	if err := Append(home, e); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(Path(home)); err != nil || len(got) != 1 || len(got[0].Identities) != 3000 {
		t.Fatalf("long line: %v", err)
	}
	raw, _ := os.ReadFile(Path(home))
	if err := os.WriteFile(Path(home), append([]byte("{broken\n"), raw...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(Path(home)); err == nil {
		t.Fatal("damage in the middle accepted")
	}
}

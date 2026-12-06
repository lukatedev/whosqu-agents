package ledger

import (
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

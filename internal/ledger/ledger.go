// Package ledger is the durable record of erasures and opt-outs (Ley 1581)
// that outlives restoring an older snapshot (F-094). It holds no plain personal
// data: the contact id and identities of an entry are SHA-256 hashes salted per
// entry. That is pseudonymisation, not anonymisation: someone who holds the file
// can test a guessed phone number against it. Restore merges the ledgers it can
// find and re-applies them before the restored home serves.
package ledger

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Name is the file name of the ledger in the home.
const Name = "privacy-ledger.jsonl"

// Kind is what happened to a contact.
type Kind string

// Kinds.
const (
	Erase  Kind = "erase"
	OptOut Kind = "opt_out"
	OptIn  Kind = "opt_in"
)

// Entry is one line of the ledger.
type Entry struct {
	Version    int           `json:"v"`
	At         int64         `json:"at"` // Unix milliseconds
	Kind       Kind          `json:"kind"`
	Tenant     core.TenantID `json:"tenant"`
	Salt       string        `json:"salt"`
	Contact    string        `json:"contact"`
	Identities []string      `json:"identities,omitempty"`
}

// Identity is one platform address of a contact.
type Identity struct{ Platform, Kind, Value string }

func hash(salt []byte, parts ...string) string {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h.Sum(nil))
}

// New returns the entry of a contact with the given identities.
//
// It panics if the system random source fails (an unrecoverable condition: an entry with a
// predictable salt would be linkable); callers that prefer an error use NewE.
func New(kind Kind, tenant core.TenantID, p core.PrincipalID, ids []Identity, at time.Time) Entry {
	e, err := NewE(kind, tenant, p, ids, at)
	if err != nil {
		panic(err)
	}
	return e
}

// NewE is New that returns the error of the random source instead of panicking.
func NewE(kind Kind, tenant core.TenantID, p core.PrincipalID, ids []Identity, at time.Time) (Entry, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return Entry{}, fmt.Errorf("ledger: salt: %w", err)
	}
	e := Entry{Version: 1, At: at.UnixMilli(), Kind: kind, Tenant: tenant, Salt: hex.EncodeToString(salt),
		Contact: hash(salt, "contact", string(p))}
	for _, id := range ids {
		e.Identities = append(e.Identities, hash(salt, "identity", id.Platform, id.Kind, id.Value))
	}
	slices.Sort(e.Identities)
	return e, nil
}

// Matches reports whether the entry is about the contact p or one of its
// identities.
func (e Entry) Matches(p core.PrincipalID, ids []Identity) bool {
	salt, err := hex.DecodeString(e.Salt)
	if err != nil {
		return false
	}
	if hash(salt, "contact", string(p)) == e.Contact {
		return true
	}
	for _, id := range ids {
		if slices.Contains(e.Identities, hash(salt, "identity", id.Platform, id.Kind, id.Value)) {
			return true
		}
	}
	return false
}

func (e Entry) valid() bool {
	return e.Version == 1 && e.At > 0 && slices.Contains([]Kind{Erase, OptOut, OptIn}, e.Kind) &&
		core.ValidTenantID(e.Tenant) && e.Salt != "" && e.Contact != ""
}

// Pending is the file whose presence in a home means that a restore has not yet
// re-applied the ledger: the engine does not start on such a home.
const Pending = ".restore-pending"

// Merge adds entries to the ledger of a home, dropping repeats, and returns all
// of them, oldest first. The file is replaced atomically.
func Merge(home config.Home, add []Entry) ([]Entry, error) {
	mu.Lock()
	defer mu.Unlock()
	held, err := Read(Path(home))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []Entry
	var data []byte
	all := append(held, add...)
	slices.SortStableFunc(all, byTime)
	for _, e := range all {
		if !e.valid() {
			return nil, errors.New("ledger: invalid entry")
		}
		key := fmt.Sprint(e.At, e.Kind, e.Tenant, e.Salt, e.Contact)
		if seen[key] {
			continue
		}
		seen[key] = true
		line, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		out, data = append(out, e), append(append(data, line...), '\n')
	}
	if len(out) == 0 {
		return nil, nil
	}
	f, err := os.CreateTemp(string(home), ".ledger-*") // mode 0600
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = os.Rename(f.Name(), Path(home))
	}
	if err = errors.Join(err, syncDir(string(home))); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	return out, nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func byTime(a, b Entry) int { return cmp.Compare(a.At, b.At) }

// Path is the ledger of a home.
func Path(home config.Home) string { return filepath.Join(string(home), Name) }

var mu sync.Mutex

// Append adds an entry to the ledger of a home and syncs it to disk.
func Append(home config.Home, e Entry) error {
	if !e.valid() {
		return errors.New("ledger: invalid entry")
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	path := Path(home)
	_, statErr := os.Stat(path)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("ledger: %w", statErr)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("ledger: %w", err)
	}
	if err := repairTail(f, path); err != nil {
		f.Close()
		return fmt.Errorf("ledger: %w", err)
	}
	_, err = f.Write(append(line, '\n'))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("ledger: %w", err)
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		if err := syncDir(string(home)); err != nil {
			return fmt.Errorf("ledger: %w", err)
		}
	}
	return nil
}

// repairTail makes sure the file ends with a newline before an append. A final line without
// one is a torn write: if it is a complete valid entry the newline is added; otherwise the
// fragment is copied to <path>.torn (mode 0600) and cut off, so the next entry never glues
// onto it and the fragment is not lost silently.
func repairTail(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	data := make([]byte, size)
	if _, err := f.ReadAt(data, 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	cut := int64(bytes.LastIndexByte(data, '\n') + 1)
	frag := data[cut:]
	var e Entry
	if json.Unmarshal(frag, &e) == nil && e.valid() {
		_, err := f.Write([]byte{'\n'})
		return err
	}
	q, err := os.OpenFile(path+".torn", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = q.Write(append(append([]byte{}, frag...), '\n'))
	if err = errors.Join(err, q.Sync(), q.Close()); err != nil {
		return err
	}
	slog.Warn("ledger: torn final line moved aside", "file", path+".torn", "bytes", len(frag))
	return f.Truncate(cut)
}

// Read returns the entries of a ledger file, oldest first. A missing file is
// an empty ledger; a malformed line is an error.
func Read(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	defer f.Close()
	var out []Entry
	rd := bufio.NewReaderSize(f, 1<<20)
	for n := 1; ; n++ {
		line, rerr := rd.ReadBytes('\n')
		complete := rerr == nil
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, fmt.Errorf("ledger: %w", rerr)
		}
		if strings.TrimSpace(string(line)) != "" {
			var e Entry
			if err := json.Unmarshal(line, &e); err != nil || !e.valid() {
				if !complete {
					// A torn final write (no newline). Append moves it aside.
					slog.Warn("ledger: ignoring torn final line", "file", path, "line", n)
					break
				}
				return nil, fmt.Errorf("ledger: line %d is not a valid entry", n)
			}
			out = append(out, e)
		}
		if !complete {
			break
		}
	}
	slices.SortStableFunc(out, byTime)
	return out, nil
}

// Identities returns the identities of a contact. db is the agent database.
func Identities(ctx context.Context, db *sql.DB, p core.PrincipalID) ([]Identity, error) {
	res, err := db.QueryContext(ctx, "SELECT platform, kind, value FROM contact_identities WHERE contact_id = ? ORDER BY platform, kind, value", p)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	defer res.Close()
	var out []Identity
	for res.Next() {
		var id Identity
		if err := res.Scan(&id.Platform, &id.Kind, &id.Value); err != nil {
			return nil, fmt.Errorf("ledger: %w", err)
		}
		out = append(out, id)
	}
	return out, res.Err()
}

// Record appends what happened to a contact of a tenant, read from its
// database, to the ledger of the home.
func Record(ctx context.Context, home config.Home, db *sql.DB, tenant core.TenantID, p core.PrincipalID, kind Kind) error {
	ids, err := Identities(ctx, db, p)
	if err != nil {
		return err
	}
	e, err := NewE(kind, tenant, p, ids, time.Now())
	if err != nil {
		return err
	}
	return Append(home, e)
}

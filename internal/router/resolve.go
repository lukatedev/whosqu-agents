package router

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// identity is one normalized platform identifier of a contact.
type identity struct {
	platform string
	kind     string
	value    string
}

var (
	phonePattern = regexp.MustCompile(`^\+?[0-9][0-9 ()-]{5,22}$`)
	bsuidPattern = regexp.MustCompile(`^[A-Z]{2}\.[A-Za-z0-9.]{1,140}$`)
	nonDigits    = regexp.MustCompile(`[^0-9]`)
)

// ErrDropped means no profile accepts the sender.
var ErrDropped = errors.New("router: sender dropped")

// ErrInvalidConfig means the router configuration is missing required fields.
var ErrInvalidConfig = errors.New("router: invalid config")

func platformOf(channel string) string {
	switch channel {
	case "whatsmeow", "cloudapi", "wa-bridge":
		return "whatsapp"
	case "webrelay", "fake":
		return channel
	}
	return ""
}

// stripDevice removes the device part of a JID ("user:3@server").
func stripDevice(id string) string {
	user, server, ok := strings.Cut(strings.TrimSpace(id), "@")
	if !ok {
		return strings.TrimSpace(id)
	}
	user, _, _ = strings.Cut(user, ":")
	server = strings.ToLower(server)
	if server == "c.us" {
		server = "s.whatsapp.net"
	}
	return user + "@" + server
}

// normalize turns one raw id into the identities it proves on platform.
// A WhatsApp phone JID also proves the phone number; a LID proves only itself.
func normalize(platform, raw string) []identity {
	raw = strings.TrimSpace(raw)
	if platform == "" || raw == "" {
		return nil
	}
	if platform != "whatsapp" {
		return []identity{{platform: platform, kind: "user_id", value: raw}}
	}
	id := stripDevice(raw)
	if user, server, ok := strings.Cut(id, "@"); ok {
		switch {
		case user == "":
		case server == "lid":
			return []identity{{platform: platform, kind: "lid", value: id}}
		case server == "s.whatsapp.net" && !nonDigits.MatchString(user):
			return []identity{
				{platform: platform, kind: "jid", value: id},
				{platform: platform, kind: "phone", value: user},
			}
		}
		return nil
	}
	if bsuidPattern.MatchString(id) {
		return []identity{{platform: platform, kind: "bsuid", value: id}}
	}
	if phonePattern.MatchString(id) {
		return []identity{{platform: platform, kind: "phone", value: nonDigits.ReplaceAllString(id, "")}}
	}
	return nil
}

// DB is the Router of one tenant, backed by its contacts tables.
type DB struct {
	db  *sql.DB
	cfg *Config
	now func() time.Time
}

var _ Router = (*DB)(nil)

// New returns the router of the tenant that owns db.
func New(db *sql.DB, cfg *Config) (*DB, error) {
	if db == nil || cfg == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, ErrInvalidConfig
	}
	for id, p := range cfg.Profiles {
		if p.ID == "" || p.ID != id || p.TenantID != cfg.Tenant || !p.Kind.Valid() {
			return nil, fmt.Errorf("%w: profile %q", ErrInvalidConfig, id)
		}
	}
	return &DB{db: db, cfg: cfg, now: time.Now}, nil
}

// Resolve routes msg. Dropped senders leave no trace in the database. Any
// internal failure drops the message.
func (r *DB) Resolve(msg core.InboundMessage) (Match, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
	defer cancel()
	m, err := r.Route(ctx, msg)
	if err != nil && !errors.Is(err, ErrDropped) {
		// An internal failure (busy or closed database, timeout) is not a policy
		// drop: make it visible. Inbound callers that can retry should use Route.
		slog.Error("router: resolve failed; message dropped", "channel", msg.Channel, "class", fmt.Sprintf("%T", err))
	}
	return m, err == nil
}

// resolveTimeout bounds Resolve so a stuck database cannot block a channel goroutine.
const resolveTimeout = 5 * time.Second

// Route is Resolve with a context and the failure reason.
// Dropped senders leave zero rows in the database.
func (r *DB) Route(ctx context.Context, msg core.InboundMessage) (Match, error) {
	platform := platformOf(msg.Channel)
	if platform == "" || len(normalize(platform, msg.SenderID)) == 0 {
		return Match{}, ErrDropped
	}
	var ids []identity
	for _, raw := range append([]string{msg.SenderID}, msg.SenderAliases...) {
		for _, id := range normalize(platform, raw) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	// One immediate transaction: concurrent first messages create one contact.
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Match{}, fmt.Errorf("router: %w", err)
	}
	defer tx.Rollback()

	contacts, all, err := lookup(ctx, tx, platform, ids)
	if err != nil {
		return Match{}, fmt.Errorf("router: %w", err)
	}

	consented, err := hasConsent(ctx, tx, contacts)
	if err != nil {
		return Match{}, fmt.Errorf("router: %w", err)
	}

	rawTrust := r.rawTrust(platform, all, consented)
	prof, matchedKind, ok := r.profile(msg, platform, all, rawTrust)
	if !ok {
		return Match{}, ErrDropped
	}

	// An explicit MatchSender route to a non-public customer profile allowlists the sender.
	if rawTrust == core.TrustUntrusted && matchedKind == MatchSender && prof.Kind == core.ProfileCustomer {
		rawTrust = core.TrustCustomer
	}

	// Clamp effective trust strictly to the profile's ProfileKind ceiling.
	effectiveTrust := min(rawTrust, core.ProfileMaxTrust(prof.Kind))

	origin := core.OriginDirect
	if msg.GroupID != "" {
		origin = core.OriginGroup
	}

	principal, err := r.unify(ctx, tx, platform, msg.SenderName, ids, contacts, rawTrust)
	if err != nil {
		return Match{}, fmt.Errorf("router: contact: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Match{}, fmt.Errorf("router: %w", err)
	}
	return Match{
		Tenant:      r.cfg.Tenant,
		Profile:     prof.ID,
		ProfileKind: prof.Kind,
		Trust:       effectiveTrust,
		RawTrust:    rawTrust,
		Principal:   principal,
		Origin:      origin,
	}, nil
}

// rawTrust determines a sender's unclamped trust strictly from operator config
// and verified consent state — never from an untrusted DB trust column.
func (r *DB) rawTrust(platform string, ids []identity, consented bool) core.Trust {
	if matches(r.cfg.Owners, platform, ids) {
		return core.TrustOwner
	}
	if matches(r.cfg.Staff, platform, ids) {
		return core.TrustStaff
	}
	if matches(r.cfg.Customers, platform, ids) || consented {
		return core.TrustCustomer
	}
	return core.TrustUntrusted
}

// profile applies precedence chat > group > sender > channel > default.
//
// Security invariants:
//   - Denied private routes NEVER fall through to another route or to a public profile.
//   - MatchChat and MatchGroup NEVER admit unknown/under-trusted senders to private profiles.
//   - ProfileOwner admits only TrustOwner; ProfileStaff admits TrustStaff+;
//     ProfileCustomer admits TrustCustomer+ (or an explicit MatchSender allowlist);
//     ProfilePublic admits everyone (unknown strangers remain TrustUntrusted).
func (r *DB) profile(msg core.InboundMessage, platform string, ids []identity, rawTrust core.Trust) (core.Profile, MatchKind, bool) {
	for _, kind := range []MatchKind{MatchChat, MatchGroup, MatchSender, MatchChannel, MatchDefault} {
		var found *Route
		for i := range r.cfg.Routes {
			route := &r.cfg.Routes[i]
			if route.Kind != kind ||
				(route.Channel != "" && route.Channel != msg.Channel) ||
				(route.Account != "" && route.Account != msg.Account) {
				continue
			}
			var hit bool
			switch kind {
			case MatchChat:
				hit = sameID(platform, route.Value, msg.ChatID)
			case MatchGroup:
				hit = sameID(platform, route.Value, msg.GroupID)
			case MatchSender:
				hit = matches([]ContactRef{{Platform: platform, ID: route.Value}}, platform, ids)
			case MatchChannel, MatchDefault:
				hit = true
			}
			if hit && (found == nil || specificity(*route) > specificity(*found)) {
				found = route
			}
		}
		if found == nil {
			continue
		}
		p, ok := r.cfg.Profiles[found.Profile]
		if !ok {
			return core.Profile{}, "", false
		}
		if allowsSender(p, kind, rawTrust) {
			return p, kind, true
		}
		// A route matched a profile that denies this sender: fail closed, NO fallthrough.
		return core.Profile{}, "", false
	}

	// No route matched: fall back to the sole public profile only if configured.
	var pub core.Profile
	pubCount := 0
	// Iterate deterministically over sorted keys.
	keys := make([]core.ProfileID, 0, len(r.cfg.Profiles))
	for id := range r.cfg.Profiles {
		keys = append(keys, id)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, id := range keys {
		p := r.cfg.Profiles[id]
		if p.Kind == core.ProfilePublic {
			pub = p
			pubCount++
		}
	}
	if pubCount == 1 {
		return pub, MatchDefault, true
	}
	return core.Profile{}, "", false
}

func allowsSender(p core.Profile, kind MatchKind, rawTrust core.Trust) bool {
	switch p.Kind {
	case core.ProfileOwner:
		return rawTrust >= core.TrustOwner
	case core.ProfileStaff:
		return rawTrust >= core.TrustStaff
	case core.ProfileCustomer:
		return rawTrust >= core.TrustCustomer || kind == MatchSender
	case core.ProfilePublic:
		return true
	default:
		return false
	}
}

func specificity(r Route) int {
	n := 0
	if r.Account != "" {
		n += 2
	}
	if r.Channel != "" {
		n++
	}
	return n
}

func sameID(platform, want, got string) bool {
	if got == "" || want == "" {
		return false
	}
	if platform == "whatsapp" {
		return stripDevice(want) == stripDevice(got)
	}
	return want == got
}

// matches reports whether any identity on platform matches a ContactRef.
func matches(refs []ContactRef, platform string, ids []identity) bool {
	for _, ref := range refs {
		if ref.Platform != platform {
			continue
		}
		for _, want := range normalize(platform, ref.ID) {
			if slices.Contains(ids, want) {
				return true
			}
		}
	}
	return false
}

// matchesAnyPlatform reports whether any identity across any platform matches refs.
func matchesAnyPlatform(refs []ContactRef, ids []identity) bool {
	for _, ref := range refs {
		for _, want := range normalize(ref.Platform, ref.ID) {
			if slices.Contains(ids, want) {
				return true
			}
		}
	}
	return false
}

// lookup returns the contacts that own any of ids on platform and ids extended
// with every identity of those contacts on platform.
func lookup(ctx context.Context, tx *sql.Tx, platform string, ids []identity) ([]string, []identity, error) {
	var contacts []string
	for _, id := range ids {
		var c string
		err := tx.QueryRowContext(ctx, `SELECT contact_id FROM contact_identities
			WHERE platform = ? AND kind = ? AND value = ?`, platform, id.kind, id.value).Scan(&c)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !slices.Contains(contacts, c) {
			contacts = append(contacts, c)
		}
	}
	all := slices.Clone(ids)
	for _, c := range contacts {
		more, err := identitiesOfPlatform(ctx, tx, c, platform)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range more {
			if !slices.Contains(all, m) {
				all = append(all, m)
			}
		}
	}
	return contacts, all, nil
}

func hasConsent(ctx context.Context, tx *sql.Tx, contacts []string) (bool, error) {
	for _, c := range contacts {
		var consented bool
		err := tx.QueryRowContext(ctx, `SELECT consent_at IS NOT NULL AND opt_out_at IS NULL FROM contacts WHERE id = ?`, c).Scan(&consented)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if consented {
			return true, nil
		}
	}
	return false, nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func identitiesOfPlatform(ctx context.Context, q querier, contact, platform string) ([]identity, error) {
	rows, err := q.QueryContext(ctx, `SELECT kind, value FROM contact_identities
		WHERE contact_id = ? AND platform = ?`, contact, platform)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []identity
	for rows.Next() {
		id := identity{platform: platform}
		if err := rows.Scan(&id.kind, &id.value); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func identitiesOfAll(ctx context.Context, q querier, contact string) ([]identity, error) {
	rows, err := q.QueryContext(ctx, `SELECT platform, kind, value FROM contact_identities
		WHERE contact_id = ?`, contact)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []identity
	for rows.Next() {
		var id identity
		if err := rows.Scan(&id.platform, &id.kind, &id.value); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// references are the columns that point at a contact. They move when two
// contacts turn out to be the same person.
var references = []struct{ table, column string }{
	{"contact_identities", "contact_id"},
	{"conversations", "principal_id"},
	{"messages", "contact_id"},
	{"memories", "contact_id"},
	{"episodes", "contact_id"},
	{"memory_proposals", "proposer_contact"},
	{"jobs", "contact_id"},
	{"changes", "actor_contact"},
	{"proactive_sends", "principal_id"},
	{"approvals", "principal_id"},
	{"approvals", "requested_by"},
	{"approvals", "decided_by"},
	{"usage", "principal_id"},
	{"audit_log", "principal_id"},
}

func (r *DB) unify(ctx context.Context, tx *sql.Tx, platform, name string, ids []identity, contacts []string, rawTrust core.Trust) (core.PrincipalID, error) {
	var keep string
	if len(contacts) == 0 {
		keep = rand.Text()
		if _, err := tx.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at)
			VALUES (?, ?, ?, ?)`, keep, name, rawTrust.String(), r.now().UnixMilli()); err != nil {
			return "", err
		}
	} else {
		// Keep an owner contact, else the oldest, so approver ids stay stable.
		args := make([]any, len(contacts))
		for i, c := range contacts {
			args[i] = c
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(contacts)), ",")
		if err := tx.QueryRowContext(ctx, `SELECT id FROM contacts WHERE id IN (`+marks+`)
			ORDER BY trust = 'owner' DESC, created_at, rowid LIMIT 1`, args...).Scan(&keep); err != nil {
			return "", err
		}
		for _, old := range contacts {
			if old == keep {
				continue
			}
			if err := merge(ctx, tx, old, keep); err != nil {
				return "", err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE contacts SET trust = ?1,
			display_name = CASE WHEN ?2 = '' OR name_corrected_at IS NOT NULL THEN display_name ELSE ?2 END WHERE id = ?3`,
			rawTrust.String(), name, keep); err != nil {
			return "", err
		}
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO contact_identities (platform, kind, value, contact_id)
			VALUES (?, ?, ?, ?)`, platform, id.kind, id.value, keep); err != nil {
			return "", err
		}
	}
	return core.PrincipalID(keep), nil
}

func merge(ctx context.Context, tx *sql.Tx, old, keep string) error {
	// Consent given under either id still counts, and so does an opt-out.
	if _, err := tx.ExecContext(ctx, `UPDATE contacts SET
		consent_at = COALESCE(contacts.consent_at, o.consent_at),
		consent_version = COALESCE(contacts.consent_version, o.consent_version),
		intl_consent_at = COALESCE(contacts.intl_consent_at, o.intl_consent_at),
		opt_out_at = COALESCE(contacts.opt_out_at, o.opt_out_at)
		FROM (SELECT * FROM contacts WHERE id = ?) AS o WHERE contacts.id = ?`, old, keep); err != nil {
		return err
	}
	for _, ref := range references {
		// Table and column names come from the constant allowlist above.
		if _, err := tx.ExecContext(ctx, "UPDATE "+ref.table+" SET "+ref.column+" = ? WHERE "+ref.column+" = ?", keep, old); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM contacts WHERE id = ?", old)
	return err
}

// IsApprover reports whether principal p is an allowed approver across ANY platform
// (channel-agnostic). If profile is non-empty and declares explicit Profile.Approvers,
// membership in Profile.Approvers is checked first; otherwise tenant Approvers (or Owners
// when Approvers is empty) are checked across all stored contact_identities.
func (r *DB) IsApprover(ctx context.Context, profile core.ProfileID, p core.PrincipalID) (bool, error) {
	if p == "" {
		return false, nil
	}
	if prof, ok := r.cfg.Profiles[profile]; ok && len(prof.Approvers) > 0 {
		if slices.Contains(prof.Approvers, p) {
			return true, nil
		}
		ids, err := identitiesOfAll(ctx, r.db, string(p))
		if err != nil {
			return false, fmt.Errorf("router: %w", err)
		}
		for _, a := range prof.Approvers {
			for _, id := range ids {
				for _, want := range normalize(id.platform, string(a)) {
					if id == want {
						return true, nil
					}
				}
			}
		}
		return false, nil
	}
	refs := r.cfg.Approvers
	if len(refs) == 0 {
		refs = r.cfg.Owners
	}
	ids, err := identitiesOfAll(ctx, r.db, string(p))
	if err != nil {
		return false, fmt.Errorf("router: %w", err)
	}
	return matchesAnyPlatform(refs, ids), nil
}

// IsOwner performs a live check of whether principal p matches any configured owner
// identity across any platform.
func (r *DB) IsOwner(ctx context.Context, p core.PrincipalID) (bool, error) {
	if p == "" {
		return false, nil
	}
	ids, err := identitiesOfAll(ctx, r.db, string(p))
	if err != nil {
		return false, fmt.Errorf("router: %w", err)
	}
	return matchesAnyPlatform(r.cfg.Owners, ids), nil
}

package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ProfileConfig is one profile together with the prompt files that belong to it.
type ProfileConfig struct {
	Profile      core.Profile
	Instructions Instructions
	// Policy is the validated profiles/<p>/policy.yaml, nil when the file is absent or invalid.
	Policy *policy.Spec
	// PolicyErr is set when policy.yaml exists but is invalid. The profile must then deny every
	// tool (fail closed); the error is also joined into the Reload error.
	PolicyErr string
}

// TenantConfig is the validated configuration of one tenant.
type TenantConfig struct {
	Tenant   core.Tenant
	Profiles map[core.ProfileID]ProfileConfig
	// Stale is true when the last reload of this tenant failed and the previous
	// configuration is still being served; LoadErr holds that failure.
	Stale   bool
	LoadErr string
	// Payments is nil when the agent takes no payments.
	Payments *Payments
	// Urgency is the urgent-message detector of the agent.
	Urgency Urgency
	// FollowUp configures automatic silent-conversation follow-ups; disabled by default.
	FollowUp FollowUp
	// Briefing is the daily owner briefing; disabled by default.
	Briefing Briefing
	// Reviews is the post-sale review request; disabled by default.
	Reviews Reviews
	// Analyst is the daily background sales report; disabled by default.
	Analyst Analyst
	// CatalogAutotag is the model tagging of catalog images; disabled by default.
	CatalogAutotag CatalogAutotag
	// VoiceReplies answers voice notes with voice notes; disabled by default.
	VoiceReplies VoiceReplies
	// Language and ReplyInCustomerLanguage drive the reply-language prompt line.
	Language                string
	ReplyInCustomerLanguage bool
}

// Snapshot is an immutable view of every tenant's configuration. Profiles and prompts of a
// tenant always come from the same load, so readers never see a mix of two reloads.
type Snapshot struct {
	Version  uint64
	LoadedAt time.Time
	Tenants  map[core.TenantID]TenantConfig
}

// Profile returns a deep copy of a profile and its instructions.
func (s *Snapshot) Profile(t core.TenantID, p core.ProfileID) (ProfileConfig, bool) {
	tc, ok := s.Tenants[t]
	if !ok {
		return ProfileConfig{}, false
	}
	pc, ok := tc.Profiles[p]
	if !ok {
		return ProfileConfig{}, false
	}
	return cloneProfileConfig(pc), true
}

// TenantIDs returns the sorted tenant ids of the snapshot.
func (s *Snapshot) TenantIDs() []core.TenantID {
	ids := make([]core.TenantID, 0, len(s.Tenants))
	for id := range s.Tenants {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func cloneProfileConfig(pc ProfileConfig) ProfileConfig {
	p := pc.Profile
	p.Tools, p.Collections = slices.Clone(p.Tools), slices.Clone(p.Collections)
	p.Channels, p.Models, p.Approvers = slices.Clone(p.Channels), slices.Clone(p.Models), slices.Clone(p.Approvers)
	pc.Profile = p
	return pc
}

// Loader keeps the current Snapshot and swaps it atomically on Reload or SIGHUP.
type Loader struct {
	home Home
	cur  atomic.Pointer[Snapshot]
	mu   sync.Mutex // serializes reloads
	ver  uint64
	// loaded is true once the agents directory was read successfully at least once.
	loaded bool
	// OnReload, if set before Run, is called after every signalled reload.
	OnReload func(*Snapshot, error)
}

// NewLoader performs the first load. The returned Loader is always usable; a non-nil error
// lists the tenants that failed to load and are absent from the first snapshot.
func NewLoader(h Home) (*Loader, error) {
	l := &Loader{home: h}
	l.cur.Store(&Snapshot{Tenants: map[core.TenantID]TenantConfig{}})
	_, err := l.Reload(context.Background())
	return l, err
}

// Current returns the active snapshot. It is never nil and must not be modified.
func (l *Loader) Current() *Snapshot { return l.cur.Load() }

// Reload re-reads every tenant. A tenant whose files are invalid keeps its previous
// configuration (so one client's bad YAML cannot affect others) and its error is returned,
// joined with the others. The new snapshot replaces the old one in a single atomic swap.
func (l *Loader) Reload(ctx context.Context) (*Snapshot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	old := l.cur.Load()
	entries, err := os.ReadDir(string(l.home) + "/agents")
	if err != nil {
		// Before the first good read a missing agents directory is an empty fleet; afterwards
		// it is an error and the previous snapshot stays in place.
		if !errors.Is(err, os.ErrNotExist) || l.loaded {
			return old, fmt.Errorf("config: reload: %w", err)
		}
		entries = nil
	}
	l.loaded = true
	next := &Snapshot{Tenants: map[core.TenantID]TenantConfig{}, LoadedAt: time.Now()}
	var errs []error
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return old, err
		}
		id := core.TenantID(e.Name())
		if !e.IsDir() || !core.ValidTenantID(id) {
			continue
		}
		tc, err := l.loadTenant(id)
		if err == nil {
			for _, pid := range sortedProfileIDs(tc) {
				if msg := tc.Profiles[pid].PolicyErr; msg != "" {
					errs = append(errs, fmt.Errorf("tenant %s: profile %s: %s (profile denies all tools)", id, pid, msg))
				}
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", id, err))
			if prev, ok := old.Tenants[id]; ok {
				prev.Stale, prev.LoadErr = true, err.Error()
				next.Tenants[id] = prev
			}
			continue
		}
		next.Tenants[id] = tc
	}
	l.ver++
	next.Version = l.ver
	l.cur.Store(next)
	return next, errors.Join(errs...)
}

// tenantConfigOf copies the tenant-level settings of a; profiles are added by the loader.
func tenantConfigOf(a Agent) TenantConfig {
	return TenantConfig{Tenant: a.Tenant, Payments: a.Payments, Urgency: a.Urgency, FollowUp: a.FollowUp, Briefing: a.Briefing,
		Reviews: a.Reviews, Analyst: a.Analyst, CatalogAutotag: a.CatalogAutotag, VoiceReplies: a.VoiceReplies, Language: a.Language,
		ReplyInCustomerLanguage: a.ReplyInCustomerLanguage, Profiles: make(map[core.ProfileID]ProfileConfig, len(a.Profiles))}
}

func (l *Loader) loadTenant(id core.TenantID) (TenantConfig, error) {
	a, err := l.home.LoadAgent(id)
	if err != nil {
		return TenantConfig{}, err
	}
	tc := tenantConfigOf(a)
	for _, p := range a.Profiles {
		in, err := l.home.Instructions(id, p.ID)
		if err != nil {
			return TenantConfig{}, fmt.Errorf("profile %s: %w", p.ID, err)
		}
		pc := ProfileConfig{Profile: p, Instructions: in}
		pc.Policy, err = l.home.LoadPolicy(id, p.ID)
		if err != nil {
			pc.Policy, pc.PolicyErr = nil, err.Error()
		}
		tc.Profiles[p.ID] = pc
	}
	return tc, nil
}

func sortedProfileIDs(tc TenantConfig) []core.ProfileID {
	ids := make([]core.ProfileID, 0, len(tc.Profiles))
	for id := range tc.Profiles {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Watch registers the SIGHUP handler synchronously and then reloads in a goroutine until
// ctx ends. Once Watch returns, a SIGHUP is guaranteed to be handled by the Loader. Reload
// errors are logged and also passed to OnReload (which must be set before Watch).
func (l *Loader) Watch(ctx context.Context) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				snap, err := l.Reload(ctx)
				if err != nil {
					slog.Error("config reload failed; keeping previous configuration where needed", "err", err)
				}
				if l.OnReload != nil {
					l.OnReload(snap, err)
				}
			}
		}
	}()
}

// Run is Watch followed by a wait for ctx.
func (l *Loader) Run(ctx context.Context) {
	l.Watch(ctx)
	<-ctx.Done()
}

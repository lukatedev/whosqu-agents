package templates

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Registry holds the validated templates and swaps them atomically on reload.
// Readers never block and never see a half-loaded set.
type Registry struct {
	catalog ext.ToolCatalog
	sources []ext.TemplateSource

	mu   sync.Mutex // serialises reloads
	snap atomic.Pointer[snapshot]
}

type snapshot struct {
	byID map[string]*Template
	gen  uint64
}

// ReloadReport says what one reload changed.
type ReloadReport struct {
	Generation uint64
	Added      []string
	Updated    []string
	Removed    []string
	// Rejected maps a template id to why its new version was refused. A
	// previously loaded valid version of that template keeps serving.
	Rejected map[string]error
}

// NewRegistry builds an empty registry; call Reload to load the sources.
// Later sources override earlier ones for the same template id.
func NewRegistry(catalog ext.ToolCatalog, sources ...ext.TemplateSource) *Registry {
	r := &Registry{catalog: catalog, sources: sources}
	r.snap.Store(&snapshot{byID: map[string]*Template{}})
	return r
}

// Get returns the current version of a template.
func (r *Registry) Get(id string) (*Template, bool) {
	t, ok := r.snap.Load().byID[id]
	return t, ok
}

// List returns the current templates sorted by id. They are shared and read-only.
func (r *Registry) List() []*Template {
	s := r.snap.Load()
	out := make([]*Template, 0, len(s.byID))
	for _, id := range sortedIDs(s.byID) {
		out = append(out, s.byID[id])
	}
	return out
}

// Generation increases each time a reload changes the template set.
func (r *Registry) Generation() uint64 { return r.snap.Load().gen }

// Reload re-reads every source and validates every template. If a source cannot
// be read, nothing changes. A template that fails validation is rejected on its
// own: its previous valid version (if any) stays, and the error is returned
// together with the report so the caller can alert.
func (r *Registry) Reload(ctx context.Context) (ReloadReport, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	old := r.snap.Load()
	rep := ReloadReport{Generation: old.gen, Rejected: map[string]error{}}

	var manifests []ext.TemplateManifest
	for _, src := range r.sources {
		ms, err := src.LoadAll(ctx)
		if err != nil {
			return rep, fmt.Errorf("templates: reload aborted, previous set kept: %w", err)
		}
		manifests = append(manifests, ms...)
	}

	next := map[string]*Template{}
	for i, m := range manifests {
		key := m.ID
		if key == "" {
			key = fmt.Sprintf("<unnamed-%d>", i)
		}
		t, err := Parse(m, r.catalog)
		if err != nil {
			rep.Rejected[key] = err
			// A later source's broken copy must not hide an earlier valid copy.
			if _, ok := next[key]; !ok {
				if prev, ok := old.byID[key]; ok {
					next[key] = prev
				}
			}
			continue
		}
		next[t.ID()] = t
	}
	// A rejected template that never loaded before has no previous version.
	for id := range old.byID {
		if _, ok := next[id]; !ok {
			if _, rejected := rep.Rejected[id]; !rejected {
				rep.Removed = append(rep.Removed, id)
			}
		}
	}
	for id, t := range next {
		prev, ok := old.byID[id]
		switch {
		case !ok:
			rep.Added = append(rep.Added, id)
		case prev.Digest != t.Digest:
			rep.Updated = append(rep.Updated, id)
		}
	}
	slices.Sort(rep.Added)
	slices.Sort(rep.Updated)
	slices.Sort(rep.Removed)

	gen := old.gen
	if len(rep.Added)+len(rep.Updated)+len(rep.Removed) > 0 {
		gen++
		r.snap.Store(&snapshot{byID: next, gen: gen})
	}
	rep.Generation = gen

	var errs []error
	for _, id := range slices.Sorted(maps.Keys(rep.Rejected)) {
		errs = append(errs, fmt.Errorf("template %s rejected: %w", id, rep.Rejected[id]))
	}
	return rep, errors.Join(errs...)
}

// WatchSignals reloads the registry for every value received on sigs (wire it to
// signal.Notify(ch, syscall.SIGHUP), or to an admin reload channel) until ctx ends.
// notify, if set, receives the outcome of each reload.
func (r *Registry) WatchSignals(ctx context.Context, sigs <-chan os.Signal, notify func(ReloadReport, error)) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-sigs:
			if !ok {
				return
			}
			rep, err := r.Reload(ctx)
			if notify != nil {
				notify(rep, err)
			}
		}
	}
}

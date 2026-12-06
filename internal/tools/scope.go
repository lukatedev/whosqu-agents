package tools

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type allowedDirsKey struct{}
type taintKey struct{}

// WithAllowedDirs passes trusted job configuration to file tools.
func WithAllowedDirs(ctx context.Context, dirs []string) context.Context {
	return context.WithValue(ctx, allowedDirsKey{}, slices.Clone(dirs))
}

func AllowedDirs(ctx context.Context) []string {
	dirs, _ := ctx.Value(allowedDirsKey{}).([]string)
	return slices.Clone(dirs)
}

// WithTaint carries inherited taint without allowing a child to clear it.
func WithTaint(ctx context.Context, tainted bool) context.Context {
	if tainted {
		return context.WithValue(ctx, taintKey{}, true)
	}
	return ctx
}

func IsTainted(ctx context.Context) bool {
	tainted, _ := ctx.Value(taintKey{}).(bool)
	return tainted
}

// CopyGuard shares untrusted excerpts between a delegated turn and its parent.
type CopyGuard struct {
	mu     sync.Mutex
	scopes map[copyScope]*excerptScope
}

type copyScope struct {
	tenant       core.TenantID
	profile      core.ProfileID
	principal    core.PrincipalID
	conversation core.ConversationID
	turn         core.TurnID
}

type excerptScope struct {
	phrases map[string]struct{}
	expires time.Time
}

func scope(id core.Identity) copyScope {
	key := copyScope{tenant: id.Tenant, profile: id.Profile, principal: id.Principal, conversation: id.Conversation}
	if key.conversation == "" {
		key.turn = id.Turn
	}
	return key
}

const VerbatimWords = 8

func shingles(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	phrases := make([]string, 0, max(0, len(words)-VerbatimWords+1))
	for i := 0; i+VerbatimWords <= len(words); i++ {
		phrases = append(phrases, strings.Join(words[i:i+VerbatimWords], " "))
	}
	return phrases
}

// Copies reports whether candidate repeats eight consecutive words of source.
func Copies(source, candidate string) bool {
	phrases := make(map[string]bool)
	for _, phrase := range shingles(candidate) {
		phrases[phrase] = true
	}
	for _, phrase := range shingles(source) {
		if phrases[phrase] {
			return true
		}
	}
	return false
}

func (g *CopyGuard) Record(id core.Identity, text string) {
	if g == nil || !id.Valid() {
		return
	}
	now := time.Now()
	key := scope(id)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.scopes == nil {
		g.scopes = make(map[copyScope]*excerptScope)
	}
	for k, e := range g.scopes {
		if now.After(e.expires) {
			delete(g.scopes, k)
		}
	}
	e := g.scopes[key]
	if e == nil {
		e = &excerptScope{phrases: make(map[string]struct{})}
		g.scopes[key] = e
	}
	e.expires = now.Add(24 * time.Hour)
	for _, phrase := range shingles(text) {
		e.phrases[phrase] = struct{}{}
	}
}

func (g *CopyGuard) Copied(id core.Identity, candidate string) bool {
	if g == nil || !id.Valid() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.scopes[scope(id)]
	if e == nil || time.Now().After(e.expires) {
		return false
	}
	for _, phrase := range shingles(candidate) {
		if _, found := e.phrases[phrase]; found {
			return true
		}
	}
	return false
}

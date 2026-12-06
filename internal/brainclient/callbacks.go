package brainclient

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type grant struct {
	ctx     context.Context
	gateway ext.Gateway
	models  []string
	id      core.Identity
	purpose string
	left    int
	expires time.Time
}

// Callbacks delegates narrowly scoped model calls back to the engine gateway.
type Callbacks struct {
	gateway ext.Gateway
	models  []string
	broker  *CallbackBroker
}

// CallbackBroker serves grants issued by clients with different tenant gateways.
type CallbackBroker struct {
	mu     sync.Mutex
	grants map[string]grant
}

func NewCallbackBroker() *CallbackBroker {
	return &CallbackBroker{grants: make(map[string]grant)}
}

// Bind grants access to a gateway using the selected models, or the caller's
// profile defaults when models is empty.
func (b *CallbackBroker) Bind(gateway ext.Gateway, models []string) *Callbacks {
	if gateway == nil {
		return nil
	}
	return &Callbacks{gateway: gateway, models: slices.Clone(models), broker: b}
}

func NewCallbacks(gateway ext.Gateway, models []string) (*Callbacks, error) {
	if gateway == nil || len(models) == 0 {
		return nil, errors.New("brain: callback gateway and models required")
	}
	return NewCallbackBroker().Bind(gateway, models), nil
}

func (c *Callbacks) issue(ctx context.Context, id core.Identity, purpose string, count int) (string, func(), error) {
	if c == nil {
		return "", nil, errors.New("brain: gateway callbacks unavailable")
	}
	if !id.Valid() {
		return "", nil, core.ErrInvalidIdentity
	}
	token := rand.Text()
	b := c.broker
	b.mu.Lock()
	b.grants[token] = grant{ctx, c.gateway, c.models, id, purpose, count, time.Now().Add(time.Duration(count) * 2 * time.Minute)}
	b.mu.Unlock()
	return token, func() {
		b.mu.Lock()
		delete(b.grants, token)
		b.mu.Unlock()
	}, nil
}

// Listen creates the callback socket in a caller-owned private directory.
func (c *Callbacks) Listen(path string) (*net.UnixListener, error) { return c.broker.Listen(path) }

func (b *CallbackBroker) Listen(path string) (*net.UnixListener, error) {
	if !filepath.IsAbs(path) {
		return nil, core.ErrInvalidArgs
	}
	if err := checkPrivateDir(path); err != nil {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (c *Callbacks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.broker.ServeHTTP(w, r)
}

func (b *CallbackBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/generate" {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Token  string `json:"call_token"`
		System string `json:"system"`
		Input  string `json:"input"`
	}
	if err := readJSON(r.Body, 512<<10, &req); err != nil {
		http.Error(w, "invalid callback", http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	g, ok := b.grants[req.Token]
	if ok && g.left > 0 && g.ctx.Err() == nil && time.Now().Before(g.expires) {
		g.left--
		b.grants[req.Token] = g
	} else {
		ok = false
	}
	b.mu.Unlock()
	if !ok {
		http.Error(w, "callback denied", http.StatusUnauthorized)
		return
	}
	ctx, cancel := context.WithDeadline(g.ctx, g.expires)
	defer cancel()
	result, err := g.gateway.Generate(ctx, ext.ModelRequest{
		Identity: g.id, Purpose: g.purpose, Models: slices.Clone(g.models),
		SystemStatic: req.System, MaxOutputTokens: 4096,
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: req.Input, Trust: core.TrustUntrusted}}}},
	})
	if err != nil || result.Truncated {
		http.Error(w, "generation failed", http.StatusBadGateway)
		return
	}
	var output strings.Builder
	for _, p := range result.Message.Parts {
		output.WriteString(p.Text)
	}
	if output.Len() > MaxBytes {
		http.Error(w, "generation exceeded 10 MiB", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"text": output.String()})
}

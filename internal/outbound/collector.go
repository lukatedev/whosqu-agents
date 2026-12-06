package outbound

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// MaxCollected is the number of files one scheduled turn can hand over.
const MaxCollected = 5

// Collector gathers the files a turn without a chat produced, so that the job
// delivers them to its targets.
type Collector struct {
	mu    sync.Mutex
	files []core.Attachment
}

type collectorKey struct{}

// WithCollector returns a context whose send_file calls add to c.
func WithCollector(ctx context.Context, c *Collector) context.Context {
	return context.WithValue(ctx, collectorKey{}, c)
}

// CollectorFrom returns the collector of ctx, if any.
func CollectorFrom(ctx context.Context) *Collector {
	c, _ := ctx.Value(collectorKey{}).(*Collector)
	return c
}

// Add records a file once. It fails after MaxCollected files.
func (c *Collector) Add(att core.Attachment) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.ContainsFunc(c.files, func(a core.Attachment) bool { return a.Path == att.Path }) {
		return nil
	}
	if len(c.files) >= MaxCollected {
		return fmt.Errorf("outbound: a scheduled turn can send at most %d files", MaxCollected)
	}
	c.files = append(c.files, att)
	return nil
}

// Files returns what was collected.
func (c *Collector) Files() []core.Attachment {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.files)
}

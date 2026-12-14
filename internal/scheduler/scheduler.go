// Package scheduler runs persisted recurring (cron) and one-shot jobs with
// time zones, jitter, single catch-up of missed runs, global pause, and
// resilient cron rescheduling that never kills recurring jobs on transient errors.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Job kinds used by the engine.
const (
	KindReminder         = "reminder"
	KindConsolidation    = "consolidation"     // one conversation, after it goes idle
	KindConsolidationAll = "consolidation_all" // schedule mode
	KindRetention        = "retention"
	KindAgentPrompt      = "agent_prompt"      // configured job running an agent turn
	KindFollowUp         = "follow_up"         // automatic follow-up of silent conversations
	KindTakeoverLearning = "takeover_learning" // extract knowledge drafts from a released handoff
	KindBriefing         = "briefing"          // daily owner briefing
	KindReviewRequest    = "review_request"    // post-sale review requests
	KindSalesAnalyst     = "sales_analyst"     // daily deterministic sales report
	KindCatalogTag       = "catalog_tag"       // model tags for untagged catalog images
)

var (
	// ErrRecursive means a running job attempted to schedule another job.
	ErrRecursive = errors.New("scheduler: a running job cannot create jobs")
	// ErrInvalid means the job specification or identity is malformed.
	ErrInvalid = errors.New("scheduler: invalid job")
	// ErrNotFound covers jobs that do not exist and jobs owned by another caller.
	ErrNotFound = errors.New("scheduler: no such job")
)

// Job is a recurring or one-shot scheduled task.
type Job struct {
	ID       string
	Kind     string
	Profile  core.ProfileID
	Payload  json.RawMessage
	Cron     string // empty for a one-shot job
	Timezone string // empty defaults to tenant timezone
	NextRun  time.Time
	// Tainted must be true when the job is created from a turn that saw untrusted
	// content. Such a job later runs fully untrusted. Callers (the schedule tool)
	// must set it; schedule tools should also be classified as sensitive writes.
	Tainted bool
}

// Handler runs a job of one kind. Handlers cannot create new jobs (ErrRecursive).
type Handler func(ctx context.Context, id core.Identity, job Job) error

// Scheduler manages the jobs of one tenant.
type Scheduler interface {
	Add(ctx context.Context, id core.Identity, job Job) (string, error)
	List(ctx context.Context, id core.Identity) ([]Job, error)
	Cancel(ctx context.Context, id core.Identity, jobID string) error
}

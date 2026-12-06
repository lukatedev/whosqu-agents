// Package hooks runs fail-closed 6-stage policy hooks over deep-copied ext.Events.
package hooks

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Runner executes every hook registered for ev.Stage and returns the most
// restrictive verdict (Deny > HITL > Allow). An error, panic, timeout, nil
// hook, unknown stage, or unknown decision fails closed to Deny. HITL is only
// meaningful at ext.StagePreTool; at any other stage it fails closed to Deny.
// Taint is propagated monotonically across hooks.
type Runner interface {
	Run(ctx context.Context, ev ext.Event) ext.Verdict
}

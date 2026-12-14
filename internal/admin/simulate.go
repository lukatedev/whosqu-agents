package admin

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// simulatorAPI is implemented by *engine.Engine. It is optional so that engine
// stubs of the Admin server keep compiling; without it the route answers 503.
type simulatorAPI interface {
	Simulate(ctx context.Context, tenant core.TenantID, req engine.SimRequest) (engine.SimResult, error)
}

// simulateBody is the body of POST /v1/agents/{agent}/simulate. The caller's
// identity never comes from it: the engine mints a synthetic principal.
type simulateBody struct {
	Messages []struct {
		Text string `json:"text"`
	} `json:"messages"`
	Profile string `json:"profile"`
	Model   string `json:"model"`
}

// handleSimulate runs a sandboxed conversation: no real sends, no writes to the
// agent's conversations, contacts, memory, payments or handoffs. The real model
// is for studio tokens only and is billed to the agent budget by the gateway.
func (s *Server) handleSimulate(r *http.Request) (any, error) {
	sim, ok := s.opts.Engine.(simulatorAPI)
	if s.opts.Engine == nil || !ok {
		return nil, errStatus(http.StatusServiceUnavailable, "simulator unavailable")
	}
	var body simulateBody
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	var real bool
	switch body.Model {
	case "", "fake":
	case "real":
		if principalFrom(r).Role != RoleStudio {
			return nil, errStatus(http.StatusForbidden, "the real model is available to studio tokens only")
		}
		real = true
	default:
		return nil, errStatus(http.StatusBadRequest, "model must be \"fake\" or \"real\"")
	}
	if len(body.Messages) == 0 || len(body.Messages) > engine.SimMaxMessages {
		return nil, errStatus(http.StatusBadRequest, "between 1 and 10 messages are required")
	}
	req := engine.SimRequest{Profile: core.ProfileID(body.Profile), Real: real}
	for _, m := range body.Messages {
		req.Messages = append(req.Messages, m.Text)
	}
	res, err := sim.Simulate(r.Context(), core.TenantID(r.PathValue("agent")), req)
	if errors.Is(err, engine.ErrSimulationRateLimited) {
		return nil, errStatus(http.StatusTooManyRequests, err.Error())
	}
	return res, err
}

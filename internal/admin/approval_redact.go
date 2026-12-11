package admin

import (
	"encoding/json"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
)

// redactApprovalForClient strips credentials from the stored tool arguments before a
// client token sees them. Redacted arguments that stop being JSON are returned as a
// JSON string so the listing stays valid.
func redactApprovalForClient(a hitl.Approval) hitl.Approval {
	a.ArgsSummaryRedacted = audit.RedactSecrets(a.ArgsSummaryRedacted)
	args := a.Request.Call.Args
	if len(args) == 0 {
		return a
	}
	red := audit.RedactSecrets(string(args))
	if json.Valid([]byte(red)) {
		a.Request.Call.Args = json.RawMessage(red)
	} else {
		q, _ := json.Marshal(red)
		a.Request.Call.Args = q
	}
	return a
}

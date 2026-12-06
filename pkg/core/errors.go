package core

import "errors"

// Core sentinel errors shared across whosqu-agents and external extensions.
var (
	ErrInvalidIdentity    = errors.New("core: invalid identity")
	ErrInvalidTenantID    = errors.New("core: invalid tenant id")
	ErrInvalidTrust       = errors.New("core: invalid trust tier")
	ErrInvalidProfileKind = errors.New("core: invalid profile kind")
	ErrInvalidEffect      = errors.New("core: invalid tool effect")
	ErrInvalidDecision    = errors.New("core: invalid policy decision")
	ErrInvalidApproval    = errors.New("core: invalid approval receipt")
	ErrPermissionDenied   = errors.New("core: permission denied")
	ErrApprovalRequired   = errors.New("core: human approval required")
	ErrNotFound           = errors.New("core: not found")
	ErrConflict           = errors.New("core: conflict")
	ErrBudgetExceeded     = errors.New("core: budget exceeded")
	ErrQuotaExceeded      = errors.New("core: quota exceeded")
	ErrRateLimited        = errors.New("core: rate limited")
	ErrTainted            = errors.New("core: turn is tainted")
	ErrInvalidArgs        = errors.New("core: invalid tool arguments")
	ErrTruncated          = errors.New("core: model response truncated")
	ErrFeatureDisabled    = errors.New("core: feature disabled")
)

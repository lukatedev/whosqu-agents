package core

import "time"

// Attachment describes an inbound or outbound media or file attachment.
type Attachment struct {
	Ref, Name, MIME, Path, Caption string
	Size                           int64
	Seconds, Width, Height         uint32
	HandleToken                    string `json:",omitempty"` // signed SHA-256 token verified on outbox send
}

// Poll represents an outbound interactive poll.
type Poll struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	SelectableMax int      `json:"selectable_max,omitempty"`
}

// PollVote represents an inbound vote on a previously sent poll.
type PollVote struct {
	PollMessageID string   `json:"poll_message_id"`
	Selected      []string `json:"selected"`
}

// Template represents a pre-approved outbound messaging template (e.g. Cloud API).
type Template struct {
	Name       string   `json:"name"`
	Language   string   `json:"language"`
	Parameters []string `json:"parameters,omitempty"`
}

// InboundMessage is a normalized message received from a channel.
type InboundMessage struct {
	PlatformID, Channel, Account, ChatID, GroupID, SenderID, SenderName, Text, ReplyTo string
	SenderAliases                                                                      []string
	Attachments                                                                        []Attachment
	Vote                                                                               *PollVote `json:",omitempty"`
	SentAt                                                                             time.Time
}

// ApprovalReceipt proves that a human approval was issued and bound to a specific
// tenant, profile, principal, turn, tool call, and argument hash.
// A zero-value or unsealed struct literal is invalid.
type ApprovalReceipt struct {
	ApprovalID string
	Tenant     TenantID
	Profile    ProfileID
	Principal  PrincipalID
	Turn       TurnID
	CallID     string
	ArgsHash   string
	Approver   PrincipalID
	ApprovedAt time.Time
	sealed     bool // unexported: only NewApprovalReceipt sets this
}

// NewApprovalReceipt constructs a sealed ApprovalReceipt after validating all origin bindings.
func NewApprovalReceipt(approvalID string, id Identity, callID, argsHash string, approver PrincipalID, approvedAt time.Time) (ApprovalReceipt, error) {
	if approvalID == "" || !id.Valid() || id.Turn == "" || callID == "" || argsHash == "" || approver == "" || approvedAt.IsZero() {
		return ApprovalReceipt{}, ErrInvalidApproval
	}
	return ApprovalReceipt{
		ApprovalID: approvalID,
		Tenant:     id.Tenant,
		Profile:    id.Profile,
		Principal:  id.Principal,
		Turn:       id.Turn,
		CallID:     callID,
		ArgsHash:   argsHash,
		Approver:   approver,
		ApprovedAt: approvedAt,
		sealed:     true,
	}, nil
}

// Valid reports whether r is a sealed receipt with all required fields populated.
func (r ApprovalReceipt) Valid() bool {
	return r.sealed &&
		r.ApprovalID != "" &&
		ValidTenantID(r.Tenant) &&
		r.Profile != "" &&
		r.Principal != "" &&
		r.Turn != "" &&
		r.CallID != "" &&
		r.ArgsHash != "" &&
		r.Approver != "" &&
		!r.ApprovedAt.IsZero()
}

// OutboundMessage is a normalized message queued for channel delivery.
// Its approved flag is unexported and may only be set through SealApproved with a valid receipt.
type OutboundMessage struct {
	IdempotencyKey, Channel, Account, ChatID, ReplyTo, Text string
	TenantID                                                TenantID
	Attachments                                             []Attachment
	Poll                                                    *Poll     `json:",omitempty"`
	Template                                                *Template `json:",omitempty"`
	approved                                                bool      // unexported: set only via SealApproved
}

// IsApproved reports whether m carries a verified approval seal.
func (m OutboundMessage) IsApproved() bool {
	return m.approved
}

// SealApproved returns a copy of m whose approval flag reflects proof.Valid()
// and tenant match (when m.TenantID is set). An invalid or mismatched receipt fails closed to false.
func SealApproved(m OutboundMessage, proof ApprovalReceipt) OutboundMessage {
	if !proof.Valid() {
		m.approved = false
		return m
	}
	if m.TenantID != "" && m.TenantID != proof.Tenant {
		m.approved = false
		return m
	}
	m.approved = true
	return m
}

// Role identifies the speaker of a conversation message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Valid reports whether r is a known conversation role.
func (r Role) Valid() bool {
	switch r {
	case RoleUser, RoleAssistant, RoleTool:
		return true
	default:
		return false
	}
}

// Message is a structured turn item in a conversation transcript.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// Part is a single typed element within a Message.
type Part struct {
	Text       string      `json:"text,omitempty"`
	Attachment *Attachment `json:"attachment,omitempty"`
	ToolCall   *ToolCall   `json:"tool_call,omitempty"`
	ToolResult *ToolResult `json:"tool_result,omitempty"`
	Trust      Trust       `json:"trust"`
	Signature  []byte      `json:"signature,omitempty"` // provider-prefixed ("gemini:", "openai:", "anthropic:")
}

// Usage records token consumption for a model call.
// OutputTokens excludes ThinkingTokens.
type Usage struct {
	InputTokens    int `json:"input_tokens"`
	CachedTokens   int `json:"cached_tokens,omitempty"`
	OutputTokens   int `json:"output_tokens"`
	ThinkingTokens int `json:"thinking_tokens,omitempty"`
}

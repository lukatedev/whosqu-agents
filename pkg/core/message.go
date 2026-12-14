package core

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"time"
)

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

// InteractiveButton is one reply button in an interactive message.
type InteractiveButton struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// InteractiveRow is one selectable row in a list interactive message.
type InteractiveRow struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

// InteractiveSection groups rows in a list interactive message.
type InteractiveSection struct {
	Title string           `json:"title,omitempty"`
	Rows  []InteractiveRow `json:"rows"`
}

// Interactive represents an outbound WhatsApp interactive message: reply buttons,
// a list menu, or a CTA URL button. Channels without native support fall back to
// plain numbered text.
type Interactive struct {
	Kind       string               `json:"kind"` // "buttons", "list", "cta_url"
	Header     string               `json:"header,omitempty"`
	Body       string               `json:"body"`
	Footer     string               `json:"footer,omitempty"`
	Buttons    []InteractiveButton  `json:"buttons,omitempty"`
	ButtonText string               `json:"button_text,omitempty"`
	Sections   []InteractiveSection `json:"sections,omitempty"`
	URL        string               `json:"url,omitempty"`
}

// InboundMessage is a normalized message received from a channel.
type InboundMessage struct {
	PlatformID, Channel, Account, ChatID, GroupID, SenderID, SenderName, Text, ReplyTo string
	SenderAliases                                                                      []string
	Attachments                                                                        []Attachment
	Vote                                                                               *PollVote `json:",omitempty"`
	SentAt                                                                             time.Time
}

// receiptKey is a per-process random key that authenticates receipts, so a copied
// receipt whose fields were altered in-package no longer verifies.
var receiptKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("core: cannot seed approval receipt key: " + err.Error())
	}
	return k
}()

// ApprovalReceipt proves that a human approval was issued and bound to a specific
// tenant, profile, principal, turn, tool call, and argument hash.
// Fields are unexported and authenticated by a MAC; a zero-value receipt is invalid.
type ApprovalReceipt struct {
	approvalID string
	tenant     TenantID
	profile    ProfileID
	principal  PrincipalID
	turn       TurnID
	callID     string
	argsHash   string
	approver   PrincipalID
	approvedAt time.Time
	mac        []byte // set only by NewApprovalReceipt
}

func (r ApprovalReceipt) computeMAC() []byte {
	h := hmac.New(sha256.New, receiptKey)
	for _, f := range []string{
		r.approvalID, string(r.tenant), string(r.profile), string(r.principal), string(r.turn),
		r.callID, r.argsHash, string(r.approver), r.approvedAt.UTC().Format(time.RFC3339Nano),
	} {
		writeLenPrefixed(h, f)
	}
	return h.Sum(nil)
}

// NewApprovalReceipt constructs a sealed ApprovalReceipt after validating all origin bindings.
func NewApprovalReceipt(approvalID string, id Identity, callID, argsHash string, approver PrincipalID, approvedAt time.Time) (ApprovalReceipt, error) {
	if approvalID == "" || !id.Valid() || id.Turn == "" || callID == "" || argsHash == "" || approver == "" || approvedAt.IsZero() {
		return ApprovalReceipt{}, ErrInvalidApproval
	}
	r := ApprovalReceipt{
		approvalID: approvalID,
		tenant:     id.Tenant,
		profile:    id.Profile,
		principal:  id.Principal,
		turn:       id.Turn,
		callID:     callID,
		argsHash:   argsHash,
		approver:   approver,
		approvedAt: approvedAt,
	}
	r.mac = r.computeMAC()
	return r, nil
}

// ApprovalID returns the approval identifier.
func (r ApprovalReceipt) ApprovalID() string { return r.approvalID }

// Tenant returns the tenant the approval is bound to.
func (r ApprovalReceipt) Tenant() TenantID { return r.tenant }

// Profile returns the profile the approval is bound to.
func (r ApprovalReceipt) Profile() ProfileID { return r.profile }

// Principal returns the principal whose turn was approved.
func (r ApprovalReceipt) Principal() PrincipalID { return r.principal }

// Turn returns the turn the approval is bound to.
func (r ApprovalReceipt) Turn() TurnID { return r.turn }

// CallID returns the tool call the approval is bound to.
func (r ApprovalReceipt) CallID() string { return r.callID }

// ArgsHash returns the hash of the approved tool arguments.
func (r ApprovalReceipt) ArgsHash() string { return r.argsHash }

// Approver returns the principal who granted the approval.
func (r ApprovalReceipt) Approver() PrincipalID { return r.approver }

// ApprovedAt returns when the approval was granted.
func (r ApprovalReceipt) ApprovedAt() time.Time { return r.approvedAt }

// Valid reports whether r was issued by NewApprovalReceipt, is unaltered, and has all fields populated.
func (r ApprovalReceipt) Valid() bool {
	if len(r.mac) == 0 || !hmac.Equal(r.mac, r.computeMAC()) {
		return false
	}
	return r.approvalID != "" &&
		ValidTenantID(r.tenant) &&
		r.profile != "" &&
		r.principal != "" &&
		r.turn != "" &&
		r.callID != "" &&
		r.argsHash != "" &&
		r.approver != "" &&
		!r.approvedAt.IsZero()
}

// OutboundMessage is a normalized message queued for channel delivery.
// Its approved flag is unexported and may only be set through SealApproved with a valid receipt.
type OutboundMessage struct {
	IdempotencyKey, Channel, Account, ChatID, ReplyTo, Text string
	TenantID                                                TenantID
	Attachments                                             []Attachment
	Poll                                                    *Poll        `json:",omitempty"`
	Template                                                *Template    `json:",omitempty"`
	Interactive                                             *Interactive `json:",omitempty"`
	approved                                                bool         // unexported: set only via SealApproved
}

// IsApproved reports whether m carries a verified approval seal.
func (m OutboundMessage) IsApproved() bool {
	return m.approved
}

// SealApproved returns a copy of m whose approval flag is true only when proof is a valid,
// unaltered receipt bound to m's tenant (which must be set), to the given tool callID and to
// argsHash. Anything else fails closed to false.
func SealApproved(m OutboundMessage, proof ApprovalReceipt, callID, argsHash string) OutboundMessage {
	m.approved = proof.Valid() &&
		m.TenantID != "" && m.TenantID == proof.tenant &&
		callID != "" && callID == proof.callID &&
		argsHash != "" && argsHash == proof.argsHash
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

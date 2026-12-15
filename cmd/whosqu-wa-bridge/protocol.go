package main

import (
	"encoding/json"
	"time"
)

// The bridge speaks newline-delimited JSON over a 0600 Unix socket. A request
// carries an id and gets exactly one response with the same id. The bridge also
// pushes events (no id) to the connection that attached an account: "inbound"
// (needs an "ack" call), "echo" (params are an Inbound, no ack required),
// "read" (a person read messages on another device, no ack required),
// "qr" (while a "pair" call runs) and "state".
//
// The structs mirror pkg/core of the main module field for field (no JSON tags
// where core has none); the bridge is a separate module and does not import it.

// Request is one call of the core.
type Request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Message is a response (ID set) or a pushed event (Event set).
type Message struct {
	ID     int64           `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
	Event  string          `json:"event,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// RPCError reports a failed call. Permanent means retrying cannot help.
type RPCError struct {
	Message   string `json:"message"`
	Permanent bool   `json:"permanent,omitempty"`
}

func (e *RPCError) Error() string { return e.Message }

// Attachment mirrors core.Attachment.
type Attachment struct {
	Ref, Name, MIME, Path, Caption string
	Size                           int64
	Seconds, Width, Height         uint32
}

// PollVote mirrors core.PollVote. Selected holds the hex SHA-256 of each
// selected option name, as WhatsApp votes carry hashes.
type PollVote struct {
	PollMessageID string   `json:"poll_message_id"`
	Selected      []string `json:"selected"`
}

// Poll mirrors core.Poll.
type Poll struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	SelectableMax int      `json:"selectable_max,omitempty"`
}

// Inbound mirrors core.InboundMessage.
type Inbound struct {
	PlatformID, Channel, Account, ChatID, GroupID, SenderID, SenderName, Text, ReplyTo string
	SenderAliases                                                                      []string
	Attachments                                                                        []Attachment
	Vote                                                                               *PollVote `json:",omitempty"`
	SentAt                                                                             time.Time
}

// Parameters of the methods.

// AttachParams starts an account (if needed) and subscribes the connection to its events.
type AttachParams struct {
	Account        string   `json:"account"`
	GroupTrigger   string   `json:"group_trigger,omitempty"`
	RiskAcceptance string   `json:"risk_acceptance"`
	Allow          []string `json:"allow,omitempty"`
}

// AccountParams names an account.
type AccountParams struct {
	Account string `json:"account"`
}

// SendParams sends one piece of a message: text, a poll or one attachment.
type SendParams struct {
	Account        string      `json:"account"`
	ChatID         string      `json:"chat_id"`
	IdempotencyKey string      `json:"idempotency_key,omitempty"`
	Piece          int         `json:"piece"`
	Approved       bool        `json:"approved,omitempty"`
	Text           string      `json:"text,omitempty"`
	Poll           *Poll       `json:"poll,omitempty"`
	Attachment     *Attachment `json:"attachment,omitempty"`
	Data           []byte      `json:"data,omitempty"`
}

// SendResult is the platform id of the delivered piece.
type SendResult struct {
	PlatformID string `json:"platform_id"`
}

// FetchParams downloads an inbound attachment.
type FetchParams struct {
	Account string `json:"account"`
	Ref     string `json:"ref"`
}

// FetchResult holds the downloaded bytes.
type FetchResult struct {
	Data []byte `json:"data"`
}

// TypingParams shows or clears the typing indicator.
type TypingParams struct {
	Account string `json:"account"`
	ChatID  string `json:"chat_id"`
	Active  bool   `json:"active"`
}

// ForgetParams erases people from the session database (Ley 1581).
type ForgetParams struct {
	Account string   `json:"account"`
	JIDs    []string `json:"jids"`
}

// StatusResult is the live state of an account.
type StatusResult struct {
	State     string `json:"state"`
	Connected bool   `json:"connected"`
	Paired    bool   `json:"paired"`
}

// AckParams acknowledges (OK) or refuses an inbound event.
type AckParams struct {
	Account string `json:"account"`
	Seq     int64  `json:"seq"`
	OK      bool   `json:"ok"`
}

// InboundEvent is the "inbound" event.
type InboundEvent struct {
	Account string  `json:"account"`
	Seq     int64   `json:"seq"`
	Message Inbound `json:"message"`
}

// StateEvent reports an account state to the attached connection.
type StateEvent struct {
	Account string `json:"account"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
}

// ReadEvent lists messages a person read on another device of the account.
type ReadEvent struct {
	Account    string   `json:"account"`
	MessageIDs []string `json:"message_ids"`
}

// QREvent is the "qr" event during pairing.
type QREvent struct {
	Account string `json:"account"`
	Code    string `json:"code"`
}

// Acceptance is the sentence the operator writes to opt in to the unofficial client.
const Acceptance = "I accept that WhatsApp may ban this number for using an unofficial client"

// Version of the wire protocol.
const Version = 1

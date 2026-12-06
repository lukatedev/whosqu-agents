package core

import "fmt"

// Trust is a 5-tier lattice with a fail-closed zero value (TrustUntrusted).
type Trust uint8

const (
	TrustUntrusted Trust = iota // 0: external web/docs/MCP/forwarded/unknown public strangers
	TrustCustomer               // 1: consented/allowlisted customer on public/customer profile
	TrustStaff                  // 2: allowlisted staff on staff profile
	TrustOwner                  // 3: verified business owner on owner profile
	TrustSystem                 // 4: operator config/rules/deterministic engine output
)

// Valid reports whether t is a defined Trust tier.
func (t Trust) Valid() bool {
	return t <= TrustSystem
}

// String returns the canonical lowercase name of the trust tier.
// Out-of-range values fail closed to "untrusted".
func (t Trust) String() string {
	switch t {
	case TrustUntrusted:
		return "untrusted"
	case TrustCustomer:
		return "customer"
	case TrustStaff:
		return "staff"
	case TrustOwner:
		return "owner"
	case TrustSystem:
		return "system"
	default:
		return "untrusted"
	}
}

// ParseTrust parses a canonical 5-tier trust name, failing closed to TrustUntrusted on error.
func ParseTrust(s string) (Trust, error) {
	switch s {
	case "untrusted":
		return TrustUntrusted, nil
	case "customer":
		return TrustCustomer, nil
	case "staff":
		return TrustStaff, nil
	case "owner":
		return TrustOwner, nil
	case "system":
		return TrustSystem, nil
	default:
		return TrustUntrusted, fmt.Errorf("%w: %q", ErrInvalidTrust, s)
	}
}

// MarshalText implements encoding.TextMarshaler.
func (t Trust) MarshalText() ([]byte, error) {
	if !t.Valid() {
		return nil, fmt.Errorf("%w: %d", ErrInvalidTrust, t)
	}
	return []byte(t.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler, failing closed to TrustUntrusted on error.
func (t *Trust) UnmarshalText(b []byte) error {
	parsed, err := ParseTrust(string(b))
	*t = parsed
	return err
}

// ProfileKind classifies a profile's security boundary and effective trust ceiling.
type ProfileKind string

const (
	ProfilePublic   ProfileKind = "public"   // max effective trust = TrustCustomer; strangers = TrustUntrusted
	ProfileCustomer ProfileKind = "customer" // max effective trust = TrustCustomer
	ProfileStaff    ProfileKind = "staff"    // max effective trust = TrustStaff
	ProfileOwner    ProfileKind = "owner"    // max effective trust = TrustOwner
)

// Valid reports whether k is one of the defined ProfileKind values.
func (k ProfileKind) Valid() bool {
	switch k {
	case ProfilePublic, ProfileCustomer, ProfileStaff, ProfileOwner:
		return true
	default:
		return false
	}
}

// ParseProfileKind parses a ProfileKind string.
func ParseProfileKind(s string) (ProfileKind, error) {
	k := ProfileKind(s)
	if !k.Valid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidProfileKind, s)
	}
	return k, nil
}

// ProfileMaxTrust returns the highest Trust tier a turn on profile kind k may hold.
// Unknown or zero ProfileKind values fail closed to TrustUntrusted.
func ProfileMaxTrust(k ProfileKind) Trust {
	switch k {
	case ProfileOwner:
		return TrustOwner
	case ProfileStaff:
		return TrustStaff
	case ProfileCustomer:
		return TrustCustomer
	case ProfilePublic:
		return TrustCustomer
	default:
		return TrustUntrusted
	}
}

// TurnOrigin identifies how a turn entered the engine.
type TurnOrigin string

const (
	OriginDirect   TurnOrigin = "direct"
	OriginGroup    TurnOrigin = "group"
	OriginJob      TurnOrigin = "job"
	OriginSubagent TurnOrigin = "subagent"
	OriginAdmin    TurnOrigin = "admin"
)

// Valid reports whether o is a known TurnOrigin.
func (o TurnOrigin) Valid() bool {
	switch o {
	case OriginDirect, OriginGroup, OriginJob, OriginSubagent, OriginAdmin:
		return true
	default:
		return false
	}
}

// Decision is a policy or hook outcome. Its zero value is Deny (fail closed).
type Decision uint8

const (
	Deny Decision = iota
	HITL
	Allow
)

// Valid reports whether d is a defined Decision.
func (d Decision) Valid() bool {
	return d <= Allow
}

// Allowed reports whether d explicitly allows the action.
func (d Decision) Allowed() bool {
	return d == Allow
}

// String returns the canonical lowercase decision name.
// Out-of-range values fail closed to "deny".
func (d Decision) String() string {
	switch d {
	case Deny:
		return "deny"
	case HITL:
		return "hitl"
	case Allow:
		return "allow"
	default:
		return "deny"
	}
}

// ParseDecision parses a canonical decision name, failing closed to Deny on error.
func ParseDecision(s string) (Decision, error) {
	switch s {
	case "deny":
		return Deny, nil
	case "hitl":
		return HITL, nil
	case "allow":
		return Allow, nil
	default:
		return Deny, fmt.Errorf("%w: %q", ErrInvalidDecision, s)
	}
}

// MarshalText implements encoding.TextMarshaler.
func (d Decision) MarshalText() ([]byte, error) {
	if !d.Valid() {
		return nil, fmt.Errorf("%w: %d", ErrInvalidDecision, d)
	}
	return []byte(d.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler, failing closed to Deny on error.
func (d *Decision) UnmarshalText(b []byte) error {
	parsed, err := ParseDecision(string(b))
	*d = parsed
	return err
}

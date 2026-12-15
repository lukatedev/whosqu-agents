package engine

import (
	"fmt"
	"strings"
)

// Topology values of the whatsapp block in runtime.yaml.
const (
	TopologyWABridge = "wabridge"
	TopologyCloudAPI = "cloudapi"
	TopologyHybrid   = "hybrid"
)

const (
	channelKindWABridge = "wa-bridge"
	channelKindCloudAPI = "cloudapi"
)

// WhatsAppSpec declares how the agent and the human takeover reach WhatsApp.
// An absent block keeps the legacy behaviour.
type WhatsAppSpec struct {
	Topology             string `yaml:"topology" json:"topology"`
	AgentOutboundChannel string `yaml:"agent_outbound_channel,omitempty" json:"agent_outbound_channel,omitempty"` // "type:account"
	HumanTakeoverChannel string `yaml:"human_takeover_channel,omitempty" json:"human_takeover_channel,omitempty"` // "type:account"
	EchoHandoff          *bool  `yaml:"echo_handoff,omitempty" json:"echo_handoff,omitempty"`                     // default true
	ReadHandoff          *bool  `yaml:"read_handoff,omitempty" json:"read_handoff,omitempty"`                     // default true
}

func topologyKinds(topology string) []string {
	switch topology {
	case TopologyWABridge:
		return []string{channelKindWABridge}
	case TopologyCloudAPI:
		return []string{channelKindCloudAPI}
	case TopologyHybrid:
		return []string{channelKindWABridge, channelKindCloudAPI}
	}
	return nil
}

// findChannelRef resolves a "type:account" reference against Channels.
func (c RuntimeConfig) findChannelRef(ref string) (ChannelSpec, bool) {
	typ, account, ok := strings.Cut(ref, ":")
	if !ok || typ == "" || account == "" {
		return ChannelSpec{}, false
	}
	for _, ch := range c.Channels {
		if ch.Type == typ && ch.Account == account {
			return ch, true
		}
	}
	return ChannelSpec{}, false
}

func (c RuntimeConfig) validateWhatsApp() error {
	w := c.WhatsApp
	if w == nil {
		return nil
	}
	kinds := topologyKinds(w.Topology)
	if kinds == nil {
		return fmt.Errorf("runtime.yaml: whatsapp.topology %q must be wabridge, cloudapi or hybrid", w.Topology)
	}
	if w.Topology == TopologyHybrid && (w.AgentOutboundChannel == "" || w.HumanTakeoverChannel == "") {
		return fmt.Errorf("runtime.yaml: whatsapp.topology hybrid needs agent_outbound_channel and human_takeover_channel")
	}
	if w.AgentOutboundChannel != "" && w.AgentOutboundChannel == w.HumanTakeoverChannel {
		return fmt.Errorf("runtime.yaml: whatsapp: agent_outbound_channel and human_takeover_channel must differ")
	}
	var types []string
	for name, ref := range map[string]string{"agent_outbound_channel": w.AgentOutboundChannel, "human_takeover_channel": w.HumanTakeoverChannel} {
		if ref == "" {
			continue
		}
		ch, ok := c.findChannelRef(ref)
		if !ok {
			return fmt.Errorf("runtime.yaml: whatsapp.%s %q is not a declared channel (want type:account)", name, ref)
		}
		allowed := false
		for _, k := range kinds {
			allowed = allowed || ch.Type == k
		}
		if !allowed {
			return fmt.Errorf("runtime.yaml: whatsapp.%s %q has type %q, not allowed by topology %s", name, ref, ch.Type, w.Topology)
		}
		types = append(types, ch.Type)
	}
	if w.Topology == TopologyHybrid && types[0] == types[1] {
		return fmt.Errorf("runtime.yaml: whatsapp.topology hybrid needs one wa-bridge and one cloudapi channel")
	}
	return nil
}

// AgentOutbound returns the channel the agent replies through, if configured.
func (c RuntimeConfig) AgentOutbound() (ChannelSpec, bool) {
	if c.WhatsApp == nil {
		return ChannelSpec{}, false
	}
	return c.findChannelRef(c.WhatsApp.AgentOutboundChannel)
}

// HumanTakeover returns the channel humans use to take over, if configured.
func (c RuntimeConfig) HumanTakeover() (ChannelSpec, bool) {
	if c.WhatsApp == nil {
		return ChannelSpec{}, false
	}
	return c.findChannelRef(c.WhatsApp.HumanTakeoverChannel)
}

// EchoHandoff reports whether human echoes start a handoff; true unless the
// whatsapp block sets echo_handoff: false.
func (c RuntimeConfig) EchoHandoff() bool {
	return c.WhatsApp == nil || c.WhatsApp.EchoHandoff == nil || *c.WhatsApp.EchoHandoff
}

// ReadHandoff reports whether a chat read on the business phone is left to the
// person who read it; true unless the whatsapp block sets read_handoff: false.
func (c RuntimeConfig) ReadHandoff() bool {
	return c.WhatsApp == nil || c.WhatsApp.ReadHandoff == nil || *c.WhatsApp.ReadHandoff
}

package engine

import "testing"

const topoChannels = `channels:
  - {type: wa-bridge, account: ws}
  - {type: cloudapi, account: api}
  - {type: webrelay, account: web}
`

func topoParse(t *testing.T, wa string) (RuntimeConfig, error) {
	t.Helper()
	return ParseRuntime([]byte(topoChannels + wa))
}

func TestTopology_AbsentBlockIsLegacy(t *testing.T) {
	cfg, err := topoParse(t, "")
	if err != nil || cfg.WhatsApp != nil || !cfg.EchoHandoff() {
		t.Fatalf("cfg=%+v err=%v", cfg.WhatsApp, err)
	}
	if _, ok := cfg.AgentOutbound(); ok {
		t.Fatal("agent outbound without block")
	}
	if _, ok := cfg.HumanTakeover(); ok {
		t.Fatal("human takeover without block")
	}
}

func TestTopology_HybridResolvesChannelsAndEchoDefault(t *testing.T) {
	cfg, err := topoParse(t, "whatsapp: {topology: hybrid, agent_outbound_channel: 'cloudapi:api', human_takeover_channel: 'wa-bridge:ws'}\n")
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := cfg.AgentOutbound(); !ok || a.Type != "cloudapi" {
		t.Fatalf("AgentOutbound = %+v %v", a, ok)
	}
	if h, ok := cfg.HumanTakeover(); !ok || h.Account != "ws" {
		t.Fatalf("HumanTakeover = %+v %v", h, ok)
	}
	if !cfg.EchoHandoff() {
		t.Fatal("echo_handoff must default to true")
	}
	cfg, err = topoParse(t, "whatsapp: {topology: wabridge, echo_handoff: false}\n")
	if err != nil || cfg.EchoHandoff() {
		t.Fatalf("echo_handoff false: %v", err)
	}
}

func TestTopology_RejectsInvalid(t *testing.T) {
	cases := map[string]string{
		"unknown topology":       "whatsapp: {topology: mesh}\n",
		"empty topology":         "whatsapp: {echo_handoff: true}\n",
		"hybrid without both":    "whatsapp: {topology: hybrid, agent_outbound_channel: 'cloudapi:api'}\n",
		"ref not in channels":    "whatsapp: {topology: wabridge, agent_outbound_channel: 'wa-bridge:nope'}\n",
		"malformed ref":          "whatsapp: {topology: wabridge, agent_outbound_channel: 'wa-bridge'}\n",
		"wabridge with cloudapi": "whatsapp: {topology: wabridge, agent_outbound_channel: 'cloudapi:api'}\n",
		"cloudapi with wabridge": "whatsapp: {topology: cloudapi, human_takeover_channel: 'wa-bridge:ws'}\n",
		"non whatsapp channel":   "whatsapp: {topology: hybrid, agent_outbound_channel: 'webrelay:web', human_takeover_channel: 'wa-bridge:ws'}\n",
		"same channel both":      "whatsapp: {topology: wabridge, agent_outbound_channel: 'wa-bridge:ws', human_takeover_channel: 'wa-bridge:ws'}\n",
		"hybrid same type twice": "whatsapp: {topology: hybrid, agent_outbound_channel: 'wa-bridge:ws', human_takeover_channel: 'wa-bridge:ws2'}\n",
		"unknown whatsapp field": "whatsapp: {topology: wabridge, bogus: 1}\n",
	}
	for name, wa := range cases {
		t.Run(name, func(t *testing.T) {
			src := topoChannels + "  - {type: wa-bridge, account: ws2}\n" + wa
			if _, err := ParseRuntime([]byte(src)); err == nil {
				t.Fatalf("accepted: %s", wa)
			}
		})
	}
}

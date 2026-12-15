package admin

import (
	"errors"
	"io/fs"
	"net/http"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type whatsAppConfigJSON struct {
	Topology             string `json:"topology"`
	AgentOutboundChannel string `json:"agent_outbound_channel"`
	HumanTakeoverChannel string `json:"human_takeover_channel"`
}

func whatsAppView(rc engine.RuntimeConfig) map[string]any {
	type accountJSON struct {
		Type     string `json:"type"`
		Account  string `json:"account"`
		Disabled bool   `json:"disabled"`
	}
	accounts := []accountJSON{}
	for _, ch := range rc.Channels {
		switch ch.Type {
		case "wa-bridge", "cloudapi":
			accounts = append(accounts, accountJSON{ch.Type, ch.Account, ch.Disabled})
		}
	}
	var cfg engine.WhatsAppSpec
	if rc.WhatsApp != nil {
		cfg = *rc.WhatsApp
	}
	return map[string]any{
		"topology": cfg.Topology, "agent_outbound_channel": cfg.AgentOutboundChannel,
		"human_takeover_channel": cfg.HumanTakeoverChannel, "accounts": accounts,
	}
}

func (s *Server) handleGetWhatsApp(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	raw, err := readWhatsAppRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	rc, err := engine.ParseRuntime(raw)
	if err != nil {
		return nil, err
	}
	return whatsAppView(rc), nil
}

func (s *Server) handlePutWhatsApp(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var body whatsAppConfigJSON
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	raw, err := readWhatsAppRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	rc, err := engine.ParseRuntime(raw)
	if err != nil {
		return nil, err
	}
	if body.Topology == "" {
		rc.WhatsApp = nil
	} else {
		spec := engine.WhatsAppSpec{
			Topology: body.Topology, AgentOutboundChannel: body.AgentOutboundChannel,
			HumanTakeoverChannel: body.HumanTakeoverChannel,
		}
		if rc.WhatsApp != nil {
			spec.EchoHandoff, spec.ReadHandoff = rc.WhatsApp.EchoHandoff, rc.WhatsApp.ReadHandoff
		}
		rc.WhatsApp = &spec
	}
	var block any
	if rc.WhatsApp != nil {
		block = rc.WhatsApp
	}
	data, err := replaceRuntimeBlock(raw, "whatsapp", block)
	if err != nil {
		return nil, err
	}
	if err := saveValidatedRuntimeYAML(s.opts.Home, tid, data); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, whatsAppView(rc)), nil
}

func readWhatsAppRuntime(home config.Home, tid core.TenantID) ([]byte, error) {
	raw, err := home.ReadTenantFile(tid, "runtime.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		// LoadRuntime defaults a missing runtime file. Require the tenant directory.
		root, err := home.OpenTenantRoot(tid)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return nil, root.Close()
	}
	return raw, err
}

// SaveEmbeddings sets the embeddings block of runtime.yaml and returns a
// function that puts the previous file back.
func SaveEmbeddings(home config.Home, tid core.TenantID, spec engine.EmbeddingsSpec) (restore func() error, err error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	raw, err := readWhatsAppRuntime(home, tid)
	if err != nil {
		return nil, err
	}
	data, err := replaceRuntimeBlock(raw, "embeddings", spec)
	if err != nil {
		return nil, err
	}
	if err := saveValidatedRuntimeYAML(home, tid, data); err != nil {
		return nil, err
	}
	return func() error { return writeTenantFileAtomic(home, tid, "runtime.yaml", raw) }, nil
}

// replaceRuntimeBlock sets one top-level block of runtime.yaml; nil removes it.
func replaceRuntimeBlock(raw []byte, key string, spec any) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if len(doc.Content) != 0 && doc.Content[0].Kind == yaml.MappingNode {
		root = doc.Content[0]
	}
	// A null value shadows any block supplied by a YAML merge.
	override := spec != nil
	if !override {
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Tag == "!!merge" {
				override = true
				break
			}
		}
	}
	var value yaml.Node
	if override {
		if err := value.Encode(spec); err != nil {
			return nil, err
		}
	}
	for i := 0; i < len(root.Content); i += 2 {
		if root.Content[i].Value != key {
			continue
		}
		if !override {
			root.Content = slices.Delete(root.Content, i, i+2)
		} else {
			root.Content[i+1] = &value
		}
		return yaml.Marshal(root)
	}
	if override {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &value)
	}
	return yaml.Marshal(root)
}

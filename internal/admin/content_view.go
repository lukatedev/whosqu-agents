package admin

import (
	"encoding/json"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type attachmentJSON struct {
	Ref         string `json:"ref"`
	Name        string `json:"name"`
	MIME        string `json:"mime"`
	Path        string `json:"path"`
	Caption     string `json:"caption"`
	Size        int64  `json:"size"`
	Seconds     uint32 `json:"seconds"`
	Width       uint32 `json:"width"`
	Height      uint32 `json:"height"`
	HandleToken string `json:"handle_token,omitempty"`
}

// messagePartsJSON converts standard stored attachments while preserving other
// stored part fields as raw JSON, including fields added by newer writers.
func messagePartsJSON(raw json.RawMessage) (json.RawMessage, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || parts == nil {
		return raw, nil
	}
	changed := false
	for i, part := range parts {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(part, &fields); err != nil {
			continue
		}
		stored, ok := fields["attachment"]
		if !ok {
			continue
		}
		var attachment *core.Attachment
		if err := json.Unmarshal(stored, &attachment); err != nil || attachment == nil {
			continue
		}
		fields["attachment"], _ = json.Marshal(attachmentJSON(*attachment))
		updated, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		parts[i] = updated
		changed = true
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(parts)
}

type memoryItemJSON struct {
	ID         string            `json:"id"`
	Layer      memory.Layer      `json:"layer"`
	Title      string            `json:"title"`
	Content    string            `json:"content"`
	Tags       []string          `json:"tags"`
	Scope      brainclient.Scope `json:"scope"`
	Owner      core.ProfileID    `json:"owner"`
	Provenance core.Trust        `json:"provenance"`
	ValidFrom  time.Time         `json:"valid_from"`
	ValidTo    time.Time         `json:"valid_to"`
	Score      float64           `json:"score"`
}

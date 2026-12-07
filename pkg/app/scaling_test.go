package app

import (
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
)

func TestScalingOptionsEnvironmentAndOverrides(t *testing.T) {
	t.Setenv("WHOSQU_AGENT_IDLE", "30s")
	t.Setenv("WHOSQU_MAX_OPEN_TENANT_DBS", "24")
	t.Setenv("WHOSQU_LLM_SLOTS", "12")
	b := New()
	if err := b.loadScalingOptions(); err != nil {
		t.Fatal(err)
	}
	if b.agentIdle != 30*time.Second || b.maxOpenTenantDBs != 24 || b.llmSlots != 12 {
		t.Fatalf("environment config = %s, %d, %d", b.agentIdle, b.maxOpenTenantDBs, b.llmSlots)
	}
	b = New(WithAgentIdle(time.Second), WithMaxOpenTenantDBs(3), WithLLMSlots(4))
	if err := b.loadScalingOptions(); err != nil {
		t.Fatal(err)
	}
	if b.agentIdle != time.Second || b.maxOpenTenantDBs != 3 || b.llmSlots != 4 {
		t.Fatalf("explicit config = %s, %d, %d", b.agentIdle, b.maxOpenTenantDBs, b.llmSlots)
	}
}

func TestScalingOptionsRejectInvalidEnvironment(t *testing.T) {
	for name, value := range map[string]string{
		"WHOSQU_AGENT_IDLE":          "0s",
		"WHOSQU_MAX_OPEN_TENANT_DBS": "-1",
		"WHOSQU_LLM_SLOTS":           "many",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("WHOSQU_AGENT_IDLE", "")
			t.Setenv("WHOSQU_MAX_OPEN_TENANT_DBS", "")
			t.Setenv("WHOSQU_LLM_SLOTS", "")
			t.Setenv(name, value)
			err := New().loadScalingOptions()
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("invalid environment returned %v", err)
			}
		})
	}
}

func TestScalingOptionsUseResourceDefault(t *testing.T) {
	t.Setenv("WHOSQU_AGENT_IDLE", "")
	t.Setenv("WHOSQU_MAX_OPEN_TENANT_DBS", "")
	t.Setenv("WHOSQU_LLM_SLOTS", "")
	b := New()
	if err := b.loadScalingOptions(); err != nil {
		t.Fatal(err)
	}
	if b.maxOpenTenantDBs != store.SuggestedMaxOpen() {
		t.Fatalf("database cache default = %d", b.maxOpenTenantDBs)
	}
}

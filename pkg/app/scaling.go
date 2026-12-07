package app

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
)

func (b *Builder) loadScalingOptions() error {
	if b.agentIdle == 0 {
		if raw := os.Getenv("WHOSQU_AGENT_IDLE"); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return fmt.Errorf("app: WHOSQU_AGENT_IDLE must be a positive duration")
			}
			b.agentIdle = d
		}
	}
	if b.agentIdle < 0 {
		return fmt.Errorf("app: agent idle timeout must be positive")
	}
	for _, option := range []struct {
		name  string
		value *int
	}{
		{"WHOSQU_MAX_OPEN_TENANT_DBS", &b.maxOpenTenantDBs},
		{"WHOSQU_LLM_SLOTS", &b.llmSlots},
	} {
		if raw := os.Getenv(option.name); *option.value == 0 && raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				return fmt.Errorf("app: %s must be a positive integer", option.name)
			}
			*option.value = n
		}
		if *option.value < 0 {
			return fmt.Errorf("app: %s must be a positive integer", option.name)
		}
	}
	if b.maxOpenTenantDBs == 0 {
		b.maxOpenTenantDBs = store.SuggestedMaxOpen()
	}
	return nil
}

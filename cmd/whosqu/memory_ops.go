package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func (c *cliApp) cmdMemoryOperate(ctx context.Context, args []string) error {
	if len(args) < 3 {
		return fmt.Errorf("%w: memory search|pending|decide|delete|undo AGENT PROFILE ...", errUsage)
	}
	tenant, profile := core.TenantID(args[1]), core.ProfileID(args[2])
	agent, err := c.home.LoadAgent(tenant)
	if err != nil {
		return err
	}
	profiles := make(map[core.ProfileID]core.Profile, len(agent.Profiles))
	for _, p := range agent.Profiles {
		profiles[p.ID] = p
	}
	p, ok := profiles[profile]
	if !ok {
		return fmt.Errorf("unknown profile %q", profile)
	}
	id, err := core.NewIdentity(tenant, p, "operator", core.TrustOwner, core.OriginAdmin, "", "")
	if err != nil {
		return err
	}
	path, err := c.home.TenantDB(tenant)
	if err != nil {
		return err
	}
	db, err := store.Open(ctx, path, migrations.KindAgent)
	if err != nil {
		return err
	}
	defer db.Close()
	mem, err := memory.New(memory.Config{DB: db, Tenant: tenant, Profiles: profiles})
	if err != nil {
		return err
	}
	var result any
	switch args[0] {
	case "search":
		if len(args) < 4 {
			return errUsage
		}
		result, err = mem.Search(ctx, id, memory.Query{Text: strings.Join(args[3:], " ")})
	case "pending":
		result, err = mem.Pending(ctx, id)
	case "decide":
		if len(args) != 5 || (args[4] != "--approve" && args[4] != "--deny") {
			return fmt.Errorf("%w: memory decide AGENT PROFILE PROPOSAL --approve|--deny", errUsage)
		}
		result, err = mem.Decide(ctx, id, args[3], args[4] == "--approve", "operator decision")
	case "delete":
		if len(args) != 5 || args[4] != "--yes" {
			return fmt.Errorf("%w: memory delete AGENT PROFILE ITEM --yes", errUsage)
		}
		result, err = mem.Delete(ctx, id, args[3], "operator deletion")
	case "undo":
		if len(args) != 4 {
			return errUsage
		}
		return mem.Undo(ctx, id, args[3])
	default:
		return errUsage
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(c.out).Encode(result)
}

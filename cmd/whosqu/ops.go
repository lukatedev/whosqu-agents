package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/fleet"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
	"github.com/lukatedev/whosqu-agents/internal/migratev1"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/internal/templates"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/templates/community"
)

func (c *cliApp) cmdHealth(ctx context.Context, args []string) error {
	rep := map[string]any{"home": string(c.home)}
	if err := sandbox.Probe(ctx); err != nil {
		rep["sandbox"] = "unavailable: " + err.Error()
	} else {
		rep["sandbox"] = "ok"
	}
	brain, _ := assemble.NewBrainSupervisor(assemble.BrainConfig{Home: c.home})
	if brain != nil {
		reachable := brain.SocketReachable()
		rep["brain_running"] = reachable
		// The brain is lazy: not reachable means idle until the first request.
		rep["brain_state"] = map[bool]string{true: "running", false: "idle"}[reachable]
	}
	inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
	if err == nil {
		defer inst.Close()
		h := inst.Engine().Health(ctx)
		if state, ok := rep["brain_state"].(string); ok && !h.BrainRunning {
			// An offline CLI engine has no supervisor of its own; report the daemon's.
			h.BrainState = state
		}
		if len(args) > 0 {
			if info, ok := h.Tenants[args[0]]; ok {
				rep["tenant"] = info
			} else {
				return fmt.Errorf("unknown agent %q", args[0])
			}
		} else {
			rep["health"] = h
		}
	}
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func (c *cliApp) cmdStatus(ctx context.Context) error {
	return c.cmdHealth(ctx, nil)
}

func (c *cliApp) cmdAgent(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "list":
		ids, err := engine.TenantIDs(c.home)
		if err != nil {
			return err
		}
		for _, id := range ids {
			fmt.Fprintln(c.out, id)
		}
		return nil
	case "create":
		if len(args) < 2 {
			return errUsage
		}
		tid := core.TenantID(args[1])
		if !core.ValidTenantID(tid) {
			return config.ErrInvalidID
		}
		fs := flag.NewFlagSet("agent create", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		name := fs.String("name", string(tid), "")
		tz := fs.String("timezone", "UTC", "")
		plan := fs.String("plan", "starter", "")
		if err := fs.Parse(args[2:]); err != nil {
			return errUsage
		}
		if err := c.home.Init(); err != nil {
			return err
		}
		if err := c.home.InitTenant(tid, "customer"); err != nil {
			return err
		}
		dir, _ := c.home.TenantDir(tid)
		doc := fmt.Sprintf("name: %q\ntimezone: %q\nplan: %q\nprofiles:\n  customer:\n    kind: public\n", *name, *tz, *plan)
		if _, err := config.ParseAgent(tid, []byte(doc)); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(doc), 0o600); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "created agent %s\n", tid)
		return nil
	case "check":
		if len(args) < 2 {
			return errUsage
		}
		tid := core.TenantID(args[1])
		if _, err := c.home.LoadAgent(tid); err != nil {
			return err
		}
		if _, err := engine.LoadRuntime(c.home, tid); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "ok")
		return nil
	case "reload", "delete":
		if len(args) < 2 {
			return errUsage
		}
		path, err := agentAPI(args[1])
		if err != nil {
			return err
		}
		if args[0] == "reload" && len(args) == 2 {
			return c.adminRequest(ctx, http.MethodPost, path+"/reload", nil)
		}
		if args[0] == "delete" && len(args) == 3 && args[2] == "--yes" {
			return c.adminRequest(ctx, http.MethodDelete, path, nil)
		}
		return fmt.Errorf("%w: agent delete AGENT --yes", errUsage)
	case "pause", "resume":
		if len(args) < 2 {
			return errUsage
		}
		inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
		if err != nil {
			return err
		}
		defer inst.Close()
		return inst.Engine().SetTenantPause(ctx, core.TenantID(args[1]), "studio", args[0] == "pause")
	default:
		return errUsage
	}
}

func (c *cliApp) cmdToken(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	if args[0] == "create" && len(args) < 2 {
		return fmt.Errorf("%w: token create NAME [--role studio|lead|client] [--agent ID]", errUsage)
	}
	if err := c.home.Init(); err != nil {
		return err
	}
	db, err := store.Open(ctx, c.home.EngineDB(), migrations.KindEngine)
	if err != nil {
		return err
	}
	defer db.Close()

	switch args[0] {
	case "create":
		if len(args) < 2 {
			return errUsage
		}
		name := args[1]
		if strings.HasPrefix(name, "-") {
			return fmt.Errorf("%w: token create NAME [--role studio|lead|client] [--agent ID]: NAME must not start with \"-\"", errUsage)
		}
		fs := flag.NewFlagSet("token create", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		role := fs.String("role", admin.RoleStudio, "")
		agent := fs.String("agent", "", "")
		if err := fs.Parse(args[2:]); err != nil {
			return errUsage
		}
		rec, raw, err := admin.CreateScopedToken(ctx, db, name, *role, *agent)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.out, "id=%s role=%s scope=%s token=%s\n", rec.ID, rec.Role, rec.Scope, raw)
		return nil
	case "list":
		list, err := admin.ListTokens(ctx, db)
		if err != nil {
			return err
		}
		for _, t := range list {
			status := "active"
			if t.RevokedAt != nil {
				status = "revoked"
			}
			fmt.Fprintf(c.out, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Role, t.Scope, t.TenantID, status)
		}
		return nil
	case "revoke":
		if len(args) < 2 {
			return errUsage
		}
		return admin.RevokeToken(ctx, db, args[1])
	default:
		return errUsage
	}
}

func (c *cliApp) cmdKey(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	mkPath := secrets.MasterKeyPath()
	if mkPath == "" {
		return errors.New("WHOSQU_MASTER_KEY_FILE is required for vault operations")
	}
	mk, err := secrets.LoadMasterKey(mkPath, c.home)
	if err != nil {
		return err
	}
	v, err := secrets.New(c.home, mk)
	if err != nil {
		return err
	}
	tid := core.TenantID(args[1])
	switch args[0] {
	case "list":
		refs, err := v.Refs(ctx, tid)
		if err != nil {
			return err
		}
		for _, r := range refs {
			fmt.Fprintln(c.out, r)
		}
		return nil
	case "set":
		if len(args) < 3 {
			return errUsage
		}
		b, err := io.ReadAll(io.LimitReader(c.in, 64<<10))
		if err != nil {
			return err
		}
		return v.Set(ctx, tid, args[2], strings.TrimSpace(string(b)))
	case "delete":
		if len(args) < 3 {
			return errUsage
		}
		return v.Delete(ctx, tid, args[2])
	default:
		return errUsage
	}
}

func (c *cliApp) cmdKB(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	switch args[0] {
	case "add", "ingest", "delete":
		return c.cmdKBChange(ctx, args)

	case "list":
		if c.adminToken != "" {
			return c.cmdKBChange(ctx, args)
		}
		tid := core.TenantID(args[1])
		dbPath, err := c.home.TenantDB(tid)
		if err != nil {
			return err
		}
		db, err := store.Open(ctx, dbPath, migrations.KindAgent)
		if err != nil {
			return err
		}
		defer db.Close()
		rows, err := db.QueryContext(ctx, `SELECT d.id, c.name, d.title, d.status FROM kb_documents d JOIN kb_collections c ON c.id = d.collection_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, col, title, status string
			if err := rows.Scan(&id, &col, &title, &status); err != nil {
				return err
			}
			fmt.Fprintf(c.out, "%s\t%s\t%s\t%s\n", id, col, status, title)
		}
		return rows.Err()
	case "embeddings":
		// Operator-only command to switch embedding model and trigger Reindex.
		if len(args) < 3 || args[1] != "set" {
			return errUsage
		}
		fs := flag.NewFlagSet("kb embeddings set", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		agent := fs.String("agent", "", "")
		dim := fs.Int("dim", 768, "")
		if err := fs.Parse(args[2:]); err != nil || *agent == "" || fs.NArg() < 1 {
			return errUsage
		}
		return c.setEmbeddings(ctx, core.TenantID(*agent), fs.Arg(0), *dim)
	default:
		return errUsage
	}
}

func (c *cliApp) cmdMemory(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	switch args[0] {
	case "search", "pending", "decide", "delete", "undo":
		return c.cmdMemoryOperate(ctx, args)

	case "reindex":
		fs := flag.NewFlagSet("memory reindex", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		model := fs.String("model", "", "")
		dim := fs.Int("dim", 768, "")
		if err := fs.Parse(args[2:]); err != nil || *model == "" {
			return errUsage
		}
		return c.setEmbeddings(ctx, core.TenantID(args[1]), *model, *dim)
	default:
		return errUsage
	}
}

// setEmbeddings switches the embedding model of one agent: it saves it in
// runtime.yaml and embeds every memory and document with it. A provider limit on
// the way keeps the model and what is embedded; a model that does not answer
// leaves the previous configuration in place. Only explicit operator commands
// call it.
func (c *cliApp) setEmbeddings(ctx context.Context, tid core.TenantID, model string, dim int) error {
	return c.applyEmbeddings(tid, model, dim, func() (int, error) { return c.backfillEmbeddings(ctx, tid) })
}

func (c *cliApp) applyEmbeddings(tid core.TenantID, model string, dim int, backfill func() (int, error)) error {
	kind := "local"
	if strings.Contains(model, "/") {
		kind = "hosted"
	}
	restore, err := admin.SaveEmbeddings(c.home, tid, engine.EmbeddingsSpec{Kind: kind, Model: model, Dim: dim})
	if err != nil {
		return err
	}
	n, err := backfill()
	if errors.Is(err, engine.ErrBackfillIncomplete) {
		fmt.Fprintf(c.out, "%s: the model works but stopped early (%v); the running engine embeds the rest in the background\n", tid, err)
	} else if err != nil {
		return errors.Join(fmt.Errorf("embeddings not changed: %w", err), restore())
	}
	fmt.Fprintf(c.out, "%s: %s embeddings with %s, %d texts embedded; run \"whosqu agent reload %s\" if the engine is running\n", tid, kind, model, n, tid)
	return nil
}

func (c *cliApp) backfillEmbeddings(ctx context.Context, tid core.TenantID) (int, error) {
	inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
	if err != nil {
		return 0, err
	}
	defer inst.Close()
	return inst.Engine().BackfillEmbeddings(ctx, tid)
}

func (c *cliApp) cmdContact(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	if args[0] == "list" || args[0] == "correct" {
		return c.cmdContactAdmin(ctx, args)
	}
	tid := core.TenantID(args[1])
	inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
	if err != nil {
		return err
	}
	defer inst.Close()
	db, rel, err := inst.Store().Tenant(ctx, tid)
	if err != nil {
		return err
	}
	defer rel()

	switch args[0] {
	case "export":
		if len(args) < 3 {
			return errUsage
		}
		exp, err := inst.Engine().Subjects().Export(ctx, tid, db, core.PrincipalID(args[2]))
		if err != nil {
			return err
		}
		enc := json.NewEncoder(c.out)
		enc.SetIndent("", "  ")
		return enc.Encode(exp)
	case "delete":
		if len(args) < 4 || args[3] != "--yes" {
			return errors.New("contact delete requires --yes confirmation")
		}
		return inst.Engine().Subjects().Erase(ctx, tid, db, core.PrincipalID(args[2]))
	default:
		return errUsage
	}
}

func (c *cliApp) cmdPrivacy(ctx context.Context, args []string) error {
	if len(args) < 1 || args[0] != "apply" {
		return errUsage
	}
	var extra []ledger.Entry
	for _, p := range args[1:] {
		es, err := ledger.Read(p)
		if err != nil {
			return err
		}
		extra = append(extra, es...)
	}
	entries, err := ledger.Merge(c.home, extra)
	if err != nil {
		return err
	}
	presentTenants, err := existingTenants(c.home)
	if err != nil {
		return err
	}
	st, err := store.NewLRU(ctx, c.home, 0)
	if err != nil {
		return err
	}
	defer st.Close()
	reg := assemble.NewSubjectRegistry(c.home, st.Engine(), nil)
	var failures []error
	applied := 0
	for _, entry := range entries {
		switch entry.Kind {
		case ledger.Erase:
			applied++
			if err := applyErasure(ctx, st, reg, entry); err != nil {
				failures = append(failures, fmt.Errorf("privacy apply for %s: %w", entry.Tenant, err))
			}
		case ledger.OptOut, ledger.OptIn:
			if !presentTenants[entry.Tenant] {
				continue
			}
			applied++
			if err := applyOptOut(ctx, st, entry); err != nil {
				failures = append(failures, fmt.Errorf("privacy apply for %s: %w", entry.Tenant, err))
			}
		}
	}
	if err := errors.Join(failures...); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(string(c.home), ledger.Pending)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear restore pending marker: %w", err)
	}
	fmt.Fprintf(c.out, "applied %d privacy ledger entries\n", applied)
	return nil
}

func existingTenants(home config.Home) (map[core.TenantID]bool, error) {
	out := map[core.TenantID]bool{}
	entries, err := os.ReadDir(filepath.Join(string(home), "agents"))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read agents dir: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tid := core.TenantID(e.Name())
		if !core.ValidTenantID(tid) {
			continue
		}
		out[tid] = true
	}
	return out, nil
}

func matchingContacts(ctx context.Context, db *sql.DB, entry ledger.Entry) ([]core.PrincipalID, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, created_at FROM contacts ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	type contactRow struct {
		id      core.PrincipalID
		created int64
	}
	var all []contactRow
	for rows.Next() {
		var c contactRow
		if err := rows.Scan(&c.id, &c.created); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		all = append(all, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out []core.PrincipalID
	for _, c := range all {
		var ids []ledger.Identity
		if c.created <= entry.At {
			ids, err = ledger.Identities(ctx, db, c.id)
			if err != nil {
				return nil, err
			}
		}
		if entry.Matches(c.id, ids) {
			out = append(out, c.id)
		}
	}
	return out, nil
}

func applyErasure(ctx context.Context, st *store.LRU, reg *assemble.SubjectRegistry, entry ledger.Entry) error {
	db, release, err := st.Tenant(ctx, entry.Tenant)
	if err != nil {
		return err
	}
	defer release()
	matched, err := matchingContacts(ctx, db, entry)
	if err != nil {
		return err
	}
	var failures []error
	for _, contact := range matched {
		if err := reg.Erase(ctx, entry.Tenant, db, contact); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func applyOptOut(ctx context.Context, st *store.LRU, entry ledger.Entry) error {
	db, release, err := st.Tenant(ctx, entry.Tenant)
	if err != nil {
		return err
	}
	defer release()
	rt, err := router.New(db, &router.Config{Tenant: entry.Tenant})
	if err != nil {
		return err
	}
	matched, err := matchingContacts(ctx, db, entry)
	if err != nil {
		return err
	}
	var failures []error
	for _, contact := range matched {
		if _, err := rt.ReplayOptOut(ctx, contact, entry.Kind == ledger.OptOut, entry.At); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (c *cliApp) cmdTemplate(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "send":
		return c.cmdTemplateSend(ctx, args)

	case "list":
		sources := []templates.FSSource{{FS: community.FS, Root: ".", Label: "community"}}
		reg := templates.NewRegistry(assemble.CompiledToolCatalog{}, &sources[0])
		if _, err := reg.Reload(ctx); err != nil {
			return err
		}
		for _, t := range reg.List() {
			fmt.Fprintf(c.out, "%s\t%s\n", t.ID(), t.Spec.Name)
		}
		return nil
	case "status":
		if len(args) < 3 {
			return errUsage
		}
		tid := core.TenantID(args[1])
		dbPath, err := c.home.TenantDB(tid)
		if err != nil {
			return err
		}
		db, err := store.Open(ctx, dbPath, migrations.KindAgent)
		if err != nil {
			return err
		}
		defer db.Close()
		st, err := engine.TemplateState(ctx, db, args[2])
		if err != nil {
			return err
		}
		return json.NewEncoder(c.out).Encode(st)
	default:
		return errUsage
	}
}

func (c *cliApp) cmdFleet(ctx context.Context, args []string) error {
	if len(args) < 1 || args[0] != "test" {
		return errUsage
	}
	fs := flag.NewFlagSet("fleet test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	only := fs.String("agent", "", "")
	suiteDir := fs.String("suite", "testdata/fleet", "")
	budgetUSD := fs.Float64("budget", 0, "")
	asJSON := fs.Bool("json", false, "")
	pace := fs.Duration("pace", 0, "")
	concurrency := fs.Int("concurrency", 1, "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return errUsage
	}
	if *pace < 0 || *concurrency < 1 {
		return errors.New("fleet: --pace must not be negative and --concurrency must be at least 1")
	}
	if math.IsNaN(*budgetUSD) || math.IsInf(*budgetUSD, 0) || *budgetUSD < 0 || *budgetUSD >= float64(math.MaxInt64)/1_000_000 {
		return errors.New("fleet budget must be a nonnegative dollar amount")
	}
	suite, err := fleet.LoadSuite(*suiteDir)
	if err != nil {
		return err
	}
	ids, err := engine.TenantIDs(c.home)
	if err != nil {
		return err
	}
	targets, excluded, err := fleet.Discover(c.home, ids, *only, suite, *suiteDir)
	var invalid int
	for _, skip := range excluded {
		fmt.Fprintf(c.out, "skipped %s: %s\n", skip.Tenant, skip.Reason)
		if skip.Failed {
			invalid++
		}
	}
	if invalid > 0 {
		err = errors.Join(err, fmt.Errorf("fleet: %d tenant configurations failed to load", invalid))
	}
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return errors.New("fleet: no targets to test")
	}
	var asker fleet.Asker
	if c.adminSet {
		asker = &adminFleetAsker{c: c}
	} else {
		inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
		if err != nil {
			return err
		}
		defer inst.Close()
		asker = &engineFleetAsker{eng: inst.Engine()}
	}
	outcomes := fleet.Run(ctx, asker, targets, fleet.Options{
		BudgetMicroUSD: int64(*budgetUSD * 1_000_000),
		Nonce:          fmt.Sprintf("%d", time.Now().Unix()),
		Pace:           *pace,
		Concurrency:    *concurrency,
	})
	if *asJSON {
		if err := json.NewEncoder(c.out).Encode(outcomes); err != nil {
			return err
		}
	} else {
		fmt.Fprint(c.out, fleet.Table(outcomes))
	}
	failed, skipped := fleet.Failed(outcomes)
	if failed > 0 || skipped > 0 {
		return fmt.Errorf("fleet: %d failed, %d skipped", failed, skipped)
	}
	fmt.Fprintln(c.out, "all cases passed")
	return nil
}

// adminFleetAsker runs fleet cases through the admin API of a running server.
type adminFleetAsker struct{ c *cliApp }

func (a *adminFleetAsker) Ask(ctx context.Context, t fleet.Target, c fleet.Case, sender string) (fleet.Reply, error) {
	res, err := a.c.adminAsk(ctx, t.Tenant, t.Profile, sender, c.Ask)
	return fleetReply(res), err
}

func fleetReply(res engine.AskResult) fleet.Reply {
	tools := make([]fleet.ToolCall, 0, len(res.ToolResults))
	for _, tool := range res.ToolResults {
		tools = append(tools, fleet.ToolCall{Name: tool.Name, Result: tool.Content, IsError: tool.IsError})
	}
	return fleet.Reply{Text: res.Reply, Tools: tools, CostMicroUSD: res.CostMicroUSD}
}

type engineFleetAsker struct {
	eng *engine.Engine
}

func (a *engineFleetAsker) Ask(ctx context.Context, t fleet.Target, c fleet.Case, sender string) (fleet.Reply, error) {
	res, err := a.eng.Ask(ctx, t.Tenant, t.Profile, sender, c.Ask)
	return fleetReply(res), err
}

type stringSliceFlag []string

func (f *stringSliceFlag) String() string { return strings.Join(*f, ",") }
func (f *stringSliceFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func (c *cliApp) cmdMigrate(ctx context.Context, args []string) error {
	if len(args) < 1 || args[0] != "v1" {
		return errUsage
	}
	fs := flag.NewFlagSet("migrate v1", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	src := fs.String("src", "", "")
	dryRun := fs.Bool("dry-run", false, "")
	var planFlags stringSliceFlag
	var dropFlags stringSliceFlag
	var consentFlags stringSliceFlag
	fs.Var(&planFlags, "plan", "")
	fs.Var(&dropFlags, "drop-profile", "")
	fs.Var(&consentFlags, "enable-consent", "")
	var replaceFlags stringSliceFlag
	fs.Var(&replaceFlags, "replace-provider", "")
	if err := fs.Parse(args[1:]); err != nil || *src == "" || fs.NArg() != 0 {
		return errUsage
	}
	plans := map[core.TenantID]string{}
	for _, raw := range planFlags {
		tid, planName, err := migratev1.ParsePlanFlag(raw)
		if err != nil {
			return err
		}
		if prev, dup := plans[tid]; dup && prev != planName {
			return fmt.Errorf("migrate v1: conflicting --plan values for tenant %s (%q vs %q)", tid, prev, planName)
		}
		plans[tid] = planName
	}
	drops := map[core.TenantID][]string{}
	for _, raw := range dropFlags {
		tid, prof, err := migratev1.ParseDropProfileFlag(raw)
		if err != nil {
			return err
		}
		drops[tid] = append(drops[tid], prof)
	}
	enableConsent := map[core.TenantID]bool{}
	for _, raw := range consentFlags {
		tid, err := migratev1.ParseEnableConsentFlag(raw)
		if err != nil {
			return err
		}
		enableConsent[tid] = true
	}
	replace := map[string]string{}
	for _, raw := range replaceFlags {
		oldP, newP, err := migratev1.ParseReplaceProviderFlag(raw)
		if err != nil {
			return err
		}
		if prev, dup := replace[oldP]; dup && prev != newP {
			return fmt.Errorf("migrate v1: conflicting --replace-provider values for %s (%q vs %q)", oldP, prev, newP)
		}
		replace[oldP] = newP
	}
	absSrc, err := filepath.Abs(*src)
	if err != nil {
		return err
	}
	opts := migratev1.HomeOptions{
		ReplaceProviders: replace,
		DryRun:           *dryRun,
		LegacyIdentity:   os.Getenv("WHOSQU_AGE_IDENTITY"),
		Plans:            plans,
		DropProfiles:     drops,
		EnableConsent:    enableConsent,
	}
	if mkPath := secrets.MasterKeyPath(); mkPath != "" {
		if opts.MasterKey, err = secrets.LoadMasterKey(mkPath, c.home); err != nil {
			return err
		}
	}
	reports, err := migratev1.UpgradeHomeOpts(ctx, config.Home(absSrc), c.home, opts)
	verb := "migrated"
	if *dryRun {
		verb = "dry-run (rolled back):"
		fmt.Fprintf(c.out, "dry-run: converting %s into a throwaway home; %s is untouched\n", absSrc, c.home)
	}
	keys := make([]string, 0, len(reports))
	for k := range reports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := reports[k]
		fmt.Fprintf(c.out, "%s %s: %d tables verified\n", verb, k, len(r.Rows))
		tables := make([]string, 0, len(r.Rows))
		for t := range r.Rows {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		for _, t := range tables {
			fmt.Fprintf(c.out, "  rows %s: %d\n", t, r.Rows[t])
		}
		for _, s := range r.Converted {
			fmt.Fprintf(c.out, "  converted: %s\n", s)
		}
		for _, s := range r.Skipped {
			fmt.Fprintf(c.out, "  skipped: %s\n", s)
		}
		for _, d := range r.Defaulted {
			fmt.Fprintf(c.out, "  defaulted: %s\n", d)
		}
	}
	return err
}

func (c *cliApp) cmdMedia(_ context.Context, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	tid := core.TenantID(args[1])
	id := core.Identity{Tenant: tid, Profile: "owner", ProfileKind: core.ProfileOwner,
		Principal: "operator", Trust: core.TrustOwner, Origin: core.OriginAdmin}
	switch args[0] {
	case "add":
		if len(args) < 4 {
			return fmt.Errorf("%w: media add AGENT PRODUCT TENANT_FILE_OR_HTTPS_URL [CAPTION]", errUsage)
		}
		item, err := catmedia.Add(c.home, id, nil, args[2], args[3], strings.Join(args[4:], " "), nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(c.out).Encode(item)
	case "remove":
		if len(args) != 4 || args[3] != "--yes" {
			return fmt.Errorf("%w: media remove AGENT ITEM --yes", errUsage)
		}
		return catmedia.Remove(c.home, id, args[2])

	case "list":
		lib, err := catmedia.Open(c.home, tid)
		if err != nil {
			return err
		}
		for _, it := range lib.Items() {
			fmt.Fprintf(c.out, "%s\t%s\t%s\n", it.ID, it.Kind, it.Caption)
		}
		return nil
	default:
		return errUsage
	}
}

func (c *cliApp) cmdOwner(ctx context.Context, args []string) error {
	if len(args) < 3 {
		return errUsage
	}
	tid := core.TenantID(args[1])
	inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
	if err != nil {
		return err
	}
	defer inst.Close()

	switch args[0] {
	case "ask":
		code, err := inst.Engine().AskOwner(ctx, tid, args[2])
		if err != nil {
			return err
		}
		fmt.Fprintln(c.out, code)
		return nil
	case "send":
		root, err := c.home.TenantDir(tid)
		if err != nil {
			return err
		}
		path := args[2]
		if filepath.IsAbs(path) {
			path, err = filepath.Rel(root, path)
			if err != nil {
				return err
			}
		}
		key, err := inst.Engine().SendOwnerFile(ctx, tid, root, path, "")
		if err != nil {
			return err
		}
		fmt.Fprintln(c.out, key)
		return nil
	case "wait":
		db, rel, err := inst.Store().Tenant(ctx, tid)
		if err != nil {
			return err
		}
		defer rel()
		ans, err := engine.OwnerAnswer(ctx, db, args[2])
		if err != nil {
			return err
		}
		fmt.Fprintln(c.out, ans)
		return nil
	default:
		return errUsage
	}
}

func (c *cliApp) cmdAlert(ctx context.Context, args []string) error {
	if len(args) < 2 || args[0] != "test" {
		return errUsage
	}
	kind := "test"
	if len(args) > 2 {
		kind = args[2]
	}
	inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
	if err != nil {
		return err
	}
	defer inst.Close()
	return inst.Engine().AlertTest(ctx, core.TenantID(args[1]), kind)
}

func (c *cliApp) cmdAsk(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	tid := core.TenantID(args[0])
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profile := fs.String("profile", "", "")
	sender := fs.String("sender", "", "")
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args[1:]); err != nil || *profile == "" || fs.NArg() < 1 {
		return errUsage
	}
	var res engine.AskResult
	if c.adminSet {
		var err error
		res, err = c.adminAsk(ctx, tid, core.ProfileID(*profile), *sender, strings.Join(fs.Args(), " "))
		if err != nil {
			return err
		}
	} else {
		inst, err := app.New(app.WithHome(c.home), app.WithOffline(true)).Build(ctx)
		if err != nil {
			return err
		}
		defer inst.Close()
		res, err = inst.Engine().Ask(ctx, tid, core.ProfileID(*profile), *sender, strings.Join(fs.Args(), " "))
		if err != nil {
			return err
		}
	}
	if *asJSON {
		return json.NewEncoder(c.out).Encode(res)
	}
	fmt.Fprintln(c.out, res.Reply)
	return nil
}

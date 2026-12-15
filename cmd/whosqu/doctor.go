package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// DoctorFinding is one diagnostic line produced by whosqu doctor [--security].
type DoctorFinding struct {
	Level   string `json:"level"` // ok | info | warn | fail
	Area    string `json:"area"`
	Message string `json:"message"`
}

// DoctorReport aggregates all findings from a doctor audit.
type DoctorReport struct {
	Security bool            `json:"security"`
	Findings []DoctorFinding `json:"findings"`
}

// HasFailures reports whether any finding has level "fail".
func (r DoctorReport) HasFailures() bool {
	for _, f := range r.Findings {
		if f.Level == "fail" {
			return true
		}
	}
	return false
}

func (r *DoctorReport) add(level, area, format string, args ...any) {
	r.Findings = append(r.Findings, DoctorFinding{
		Level:   level,
		Area:    area,
		Message: fmt.Sprintf(format, args...),
	})
}

// unsafePublicTools are never allowed on a ProfilePublic profile.
var unsafePublicTools = []string{
	"pc_exec",
	"claude_code_task",
	"claude_message",
	"send_message",
	"send_file",
	"memory_save",
	"memory_decide",
	"memory_delete",
	"memory_undo",
	"owner_business_summary",
	"owner_pending_items",
	"owner_sales_report",
	"chat_import_read",
	"chat_import_mark",
	"history_recent",
	"web_fetch",
	"web_search",
	"schedule_task",
}

// sensitiveTools cannot be combined with UnattendedSearch on non-owner profiles (Rule of Two).
var sensitiveTools = []string{
	"memory_save",
	"memory_search",
	"memory_decide",
	"memory_propose",
	"send_file",
	"send_message",
	"escalate_human",
	"chat_import_read",
	"history_recent",
	"pc_exec",
	"claude_code_task",
	"claude_message",
}

func isUnsafePublicTool(name string) bool {
	if slices.Contains(unsafePublicTools, name) {
		return true
	}
	if strings.HasPrefix(name, "lead_") || strings.HasPrefix(name, "mcp:") {
		return true
	}
	return false
}

func isSensitiveTool(name string) bool {
	return slices.Contains(sensitiveTools, name) || strings.HasPrefix(name, "mcp:") || strings.HasPrefix(name, "lead_")
}

// RunDoctor inspects home for installation health and (when security is true)
// enforces all multi-tenant security invariants required by doctor --security.
func RunDoctor(ctx context.Context, home config.Home, security bool) DoctorReport {
	rep := DoctorReport{Security: security}
	defEmbed, err := engine.DefaultEmbeddings()
	if err != nil {
		rep.add("fail", "embeddings", "%v", err)
	}

	// 1. Home directory existence & 0700 permissions.
	hInfo, err := os.Lstat(string(home))
	if err != nil {
		rep.add("fail", "home", "home directory %s cannot be accessed: %v", home, err)
		return rep
	}
	if !hInfo.IsDir() || hInfo.Mode()&os.ModeSymlink != 0 {
		rep.add("fail", "home", "home %s must be a real directory (not a symlink)", home)
		return rep
	}
	if hInfo.Mode().Perm()&0o077 != 0 {
		lvl := "warn"
		if security {
			lvl = "fail"
		}
		rep.add(lvl, "perms", "home directory has loose permissions %04o (require 0700)", hInfo.Mode().Perm())
	} else {
		rep.add("ok", "perms", "home directory permissions %04o", hInfo.Mode().Perm())
	}

	// 2. Restore-pending privacy ledger check.
	if _, err := os.Lstat(filepath.Join(string(home), ledger.Pending)); !errors.Is(err, os.ErrNotExist) {
		rep.add("fail", "privacy", "restore pending: run 'whosqu privacy apply' before serving")
	}

	// 3. External master key check (must be 0600 and outside $WHOSQU_HOME).
	if mkPath := secrets.MasterKeyPath(); mkPath != "" {
		if _, err := secrets.LoadMasterKey(mkPath, home); err != nil {
			rep.add("fail", "secrets", "master key check failed: %v", err)
		} else {
			rep.add("ok", "secrets", "master key outside home with strict permissions")
		}
	} else if security {
		rep.add("warn", "secrets", "WHOSQU_MASTER_KEY_FILE not set; encrypted vaults will be unavailable")
	}

	// 4. engine.db permissions, integrity, and hash-chained admin_audit verification.
	engDBPath := home.EngineDB()
	if info, err := os.Lstat(engDBPath); err == nil {
		if info.Mode().Perm()&0o077 != 0 {
			lvl := "warn"
			if security {
				lvl = "fail"
			}
			rep.add(lvl, "perms", "engine.db has loose permissions %04o (require 0600)", info.Mode().Perm())
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if si, serr := os.Lstat(engDBPath + suffix); serr == nil && si.Mode().Perm()&0o077 != 0 {
				rep.add("fail", "perms", "engine.db%s has loose permissions %04o (require 0600)", suffix, si.Mode().Perm())
			}
		}
		if db, derr := store.Open(ctx, engDBPath, migrations.KindEngine); derr != nil {
			rep.add("fail", "store", "engine.db open failed: %v", derr)
		} else {
			if ierr := store.CheckIntegrityDB(ctx, db); ierr != nil {
				rep.add("fail", "store", "engine.db integrity failed: %v", ierr)
			} else {
				rep.add("ok", "store", "engine.db integrity ok")
			}
			if al, aerr := audit.NewAdmin(db, audit.Redact); aerr == nil {
				if _, verr := al.Verify(ctx); verr != nil {
					rep.add("fail", "audit", "engine.db admin_audit hash chain failed: %v", verr)
				} else {
					rep.add("ok", "audit", "engine.db admin_audit hash chain verified")
				}
			}
			_ = db.Close()
		}
	}

	// 5. Sandbox probe (bubblewrap).
	sandboxErr := sandbox.Probe(ctx)
	if sandboxErr == nil {
		rep.add("ok", "sandbox", "bubblewrap sandbox available")
	} else {
		rep.add("warn", "sandbox", "bubblewrap sandbox unavailable: %v", sandboxErr)
	}

	// 6. Plan catalog.
	plans, perr := assemble.LoadPlanCatalog(home)
	if perr != nil {
		rep.add("fail", "plans", "plans.yaml invalid: %v", perr)
	}

	// 7. Per-tenant checks.
	var exemptedOwnerProfiles []string
	agentsDir := filepath.Join(string(home), "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		rep.add("fail", "agents", "cannot read agents dir: %v", err)
		return rep
	}
	for _, en := range entries {
		name := en.Name()
		if !config.ValidID(name) {
			continue
		}
		tid := core.TenantID(name)
		tDir := filepath.Join(agentsDir, name)
		tInfo, lerr := os.Lstat(tDir)
		if lerr != nil || !tInfo.IsDir() || tInfo.Mode()&os.ModeSymlink != 0 {
			rep.add("fail", "perms", "tenant %s directory is invalid or a symlink", tid)
			continue
		}
		if tInfo.Mode().Perm()&0o077 != 0 {
			lvl := "warn"
			if security {
				lvl = "fail"
			}
			rep.add(lvl, "perms", "tenant %s dir has loose permissions %04o (require 0700)", tid, tInfo.Mode().Perm())
		}

		// Check agent.db & secrets.age permissions and DB integrity / audit chain.
		for _, fname := range []string{"agent.db", "agent.db-wal", "agent.db-shm", "secrets.age"} {
			fpath := filepath.Join(tDir, fname)
			if fi, serr := os.Lstat(fpath); serr == nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					rep.add("fail", "perms", "tenant %s %s is a symlink", tid, fname)
				} else if fi.Mode().Perm()&0o077 != 0 {
					lvl := "warn"
					if security {
						lvl = "fail"
					}
					rep.add(lvl, "perms", "tenant %s %s has loose permissions %04o (require 0600)", tid, fname, fi.Mode().Perm())
				}
			}
		}

		// Load agent.yaml via confined tenant root.
		ag, aerr := home.LoadAgent(tid)
		if aerr != nil {
			rep.add("fail", "config", "tenant %s agent.yaml invalid: %v", tid, aerr)
			continue
		}
		for _, p := range ag.Profiles {
			if _, perr := home.LoadPolicy(tid, p.ID); perr != nil {
				rep.add("fail", "policy", "tenant %s profile %s policy.yaml invalid (profile denies all tools): %v", tid, p.ID, perr)
			}
		}
		// Plan check (mandatory in security mode!).
		if strings.TrimSpace(ag.Tenant.Plan) == "" {
			lvl := "warn"
			if security {
				lvl = "fail"
			}
			rep.add(lvl, "plan", "tenant %s has no plan configured (quotas disabled)", tid)
		} else if plans != nil {
			if _, ok := plans.Get(ag.Tenant.Plan); !ok {
				rep.add("fail", "plan", "tenant %s references unknown plan %q", tid, ag.Tenant.Plan)
			} else {
				rep.add("ok", "plan", "tenant %s plan %q valid", tid, ag.Tenant.Plan)
			}
		}

		// Profile security audit (unsafe public tools, UnattendedSearch Rule-of-Two).
		for _, p := range ag.Profiles {
			if p.Kind == core.ProfilePublic {
				for _, tl := range p.Tools {
					if isUnsafePublicTool(tl) {
						rep.add("fail", "public_tools", "tenant %s public profile %s exposes unsafe tool %q", tid, p.ID, tl)
					}
				}
			}
			if p.UnattendedSearch {
				var sensitive []string
				for _, tl := range p.Tools {
					if isSensitiveTool(tl) {
						sensitive = append(sensitive, tl)
					}
				}
				if len(sensitive) > 0 {
					if p.Kind == core.ProfileOwner {
						exemptedOwnerProfiles = append(exemptedOwnerProfiles, fmt.Sprintf("%s/%s", tid, p.ID))
					} else {
						for _, tl := range sensitive {
							rep.add("fail", "rule_of_two", "tenant %s profile %s combines unattended_search with sensitive tool %q", tid, p.ID, tl)
						}
					}
				}
			}
		}

		// Runtime config & MCP/sandbox audit.
		rtCfg, rerr := engine.LoadRuntime(home, tid)
		if rerr != nil {
			rep.add("fail", "config", "tenant %s runtime.yaml invalid: %v", tid, rerr)
		} else {
			for mName, srv := range rtCfg.MCP {
				if srv.Manifest == "" {
					lvl := "warn"
					if security {
						lvl = "fail"
					}
					rep.add(lvl, "mcp", "tenant %s mcp %s has unpinned manifest", tid, mName)
				}
				if srv.Command != "" && sandboxErr != nil {
					rep.add("fail", "mcp", "tenant %s stdio mcp %s requires bubblewrap sandbox (unavailable)", tid, mName)
				}
			}
			for pName, spec := range rtCfg.Providers {
				if perr := gateway.ValidateProviderSpec(spec); perr != nil {
					rep.add("fail", "providers", "tenant %s provider %s is invalid (the engine would refuse to start): %v", tid, pName, perr)
				}
			}
			mergedPrices := rtCfg.MergedPrices()
			if defEmbed.Model != "" {
				embed := rtCfg.Embeddings.Or(defEmbed)
				provider, _, hosted := strings.Cut(embed.Model, "/")
				_, hasProvider := rtCfg.Providers[provider]
				_, hasPrice := mergedPrices[embed.Model]
				switch {
				case embed.Validate() != nil:
					rep.add("fail", "embeddings", "tenant %s: %v", tid, embed.Validate())
				case hosted && !hasProvider:
					rep.add("fail", "embeddings", "tenant %s uses %s but provider %q is not in runtime.yaml", tid, embed.Model, provider)
				case hosted && !hasPrice:
					rep.add("fail", "embeddings", "tenant %s uses %s, which has no price", tid, embed.Model)
				default:
					rep.add("ok", "embeddings", "tenant %s uses %s", tid, embed.Model)
				}
			}
			for _, p := range ag.Profiles {
				for _, model := range p.Models {
					if strings.HasPrefix(model, "fake/") {
						continue
					}
					if _, ok := mergedPrices[model]; !ok {
						lvl := "warn"
						if security {
							lvl = "fail"
						}
						rep.add(lvl, "prices", "tenant %s profile %s model %q has no price in default catalog or runtime.yaml prices", tid, p.ID, model)
					}
				}
			}
		}

		// Verify agent.db integrity and audit_log hash chain if DB exists.
		dbPath, _ := home.TenantDB(tid)
		if _, serr := os.Lstat(dbPath); serr == nil {
			if db, derr := store.Open(ctx, dbPath, migrations.KindAgent); derr != nil {
				rep.add("fail", "store", "tenant %s agent.db open failed: %v", tid, derr)
			} else {
				if ierr := store.CheckIntegrityDB(ctx, db); ierr != nil {
					rep.add("fail", "store", "tenant %s agent.db integrity failed: %v", tid, ierr)
				}
				if al, alerr := audit.New(db, tid, audit.Redact); alerr == nil {
					if _, verr := al.Verify(ctx); verr != nil {
						rep.add("fail", "audit", "tenant %s audit_log hash chain failed: %v", tid, verr)
					}
				}
				_ = db.Close()
			}
		}
	}

	if len(exemptedOwnerProfiles) > 0 {
		rep.add("info", "rule_of_two", "owner profiles exempted from unattended_search rule of two (owner accepted risk): %s", strings.Join(exemptedOwnerProfiles, ", "))
	}

	return rep
}

func (c *cliApp) cmdDoctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	security := fs.Bool("security", false, "enforce multi-tenant security audit")
	if err := fs.Parse(args); err != nil {
		return errUsage
	}
	rep := RunDoctor(ctx, c.home, *security)
	for _, f := range rep.Findings {
		fmt.Fprintf(c.out, "[%s] %s: %s\n", strings.ToUpper(f.Level), f.Area, f.Message)
	}
	if rep.HasFailures() {
		return errors.New("doctor checks failed")
	}
	return nil
}

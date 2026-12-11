// Command whosqu is the generic open-core whosqu-agents daemon and CLI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/pkg/app"
)

// version is overridden at build time via -ldflags="-X main.version=...".
var version = "dev"

var errUsage = errors.New("invalid command; run \"whosqu help\"")

const usageText = `usage: whosqu [--home DIR] [--admin LOOPBACK_URL] <command>

Admin API commands use WHOSQU_ADMIN_TOKEN. The default URL is http://127.0.0.1:7878.

  run [--admin ADDR|off] [--panel ADDR|off] [--allow-channel-errors]
                                   start the engine, loopback admin API, and panel
  doctor [--security]              check installation health and security invariants
  health [AGENT]                   report local DB, sandbox, MCP, and channel health
  agent create|list|reload|pause|resume|delete|check ...
  token create|list|revoke ...     manage loopback admin API tokens
  device pair|list|revoke ...      manage paired devices
  key list|set|delete ...          manage per-tenant encrypted BYOK secrets
  secret set-operator REF          store an operator (provider) secret read from stdin
  secret list-operator             list operator secret names (never values)
  kb add|ingest|list|delete|embeddings ...
  memory search|pending|decide|delete|undo|reindex ...
  contact list|export|delete|correct ...
  privacy apply [LEDGER...]        re-apply Ley 1581 erasures and opt-outs to a restored home
  handoff list|start|reply|release ...
  template list|send|status ...
  fleet test [--agent ID] [--suite DIR] [--budget USD] [--pace DURATION] [--concurrency N] [--json]
  migrate v1 --src DIR [--dry-run] [--plan T=P]... [--drop-profile T/P]... [--enable-consent T]... [--replace-provider OLD=NEW]...
                                   upgrade legacy v10/v4 home to rewrite v1
  media add|list|remove ...
  owner ask|send|wait ...
  alert test AGENT [KIND]
  approve AGENT [CODE [--deny]]
  ask AGENT --profile P [--sender S] MESSAGE
  status | logs | usage | report
  backup check FILE...
  version | help
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "whosqu:", err)
		stop()
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func execute(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	var homeDir string
	global := flag.NewFlagSet("whosqu", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	global.StringVar(&homeDir, "home", "", "")
	adminURL := global.String("admin", "http://127.0.0.1:7878", "")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(out, usageText)
			return nil
		}
		return errUsage
	}
	args = global.Args()
	if len(args) == 0 {
		return errUsage
	}
	for _, a := range args[1:min(len(args), 3)] {
		if a == "-h" || a == "--help" {
			fmt.Fprint(out, usageText)
			return nil
		}
	}
	switch args[0] {
	case "help":
		fmt.Fprint(out, usageText)
		return nil
	case "version":
		fmt.Fprintln(out, "whosqu", version)
		return nil
	case "backup":
		if len(args) < 3 || args[1] != "check" {
			return errUsage
		}
		for _, img := range args[2:] {
			if err := store.CheckIntegrity(ctx, img); err != nil {
				return fmt.Errorf("backup check %s: %w", filepath.Base(img), err)
			}
		}
		fmt.Fprintln(out, "ok")
		return nil
	}

	var home config.Home
	var err error
	if homeDir == "" {
		home, err = config.DefaultHome()
	} else {
		var abs string
		abs, err = filepath.Abs(homeDir)
		home = config.Home(abs)
	}
	if err != nil {
		return err
	}

	cli := &cliApp{home: home, in: in, out: out, adminURL: *adminURL, adminToken: os.Getenv("WHOSQU_ADMIN_TOKEN")}
	global.Visit(func(f *flag.Flag) {
		if f.Name == "admin" {
			cli.adminSet = true
		}
	})
	switch args[0] {
	case "run":
		return cli.cmdRun(ctx, args[1:])
	case "doctor":
		return cli.cmdDoctor(ctx, args[1:])
	case "health":
		return cli.cmdHealth(ctx, args[1:])
	case "agent":
		return cli.cmdAgent(ctx, args[1:])
	case "token":
		return cli.cmdToken(ctx, args[1:])
	case "device":
		return cli.cmdDevice(ctx, args[1:])
	case "key":
		return cli.cmdKey(ctx, args[1:])
	case "secret":
		return cli.cmdSecret(ctx, args[1:])
	case "kb":
		return cli.cmdKB(ctx, args[1:])
	case "memory":
		return cli.cmdMemory(ctx, args[1:])
	case "contact":
		return cli.cmdContact(ctx, args[1:])
	case "privacy":
		return cli.cmdPrivacy(ctx, args[1:])
	case "handoff":
		return cli.cmdHandoff(ctx, args[1:])
	case "template":
		return cli.cmdTemplate(ctx, args[1:])
	case "fleet":
		return cli.cmdFleet(ctx, args[1:])
	case "migrate":
		return cli.cmdMigrate(ctx, args[1:])
	case "media":
		return cli.cmdMedia(ctx, args[1:])
	case "owner":
		return cli.cmdOwner(ctx, args[1:])
	case "alert":
		return cli.cmdAlert(ctx, args[1:])
	case "ask":
		return cli.cmdAsk(ctx, args[1:])
	case "status":
		return cli.cmdStatus(ctx)
	case "logs", "usage", "report":
		return cli.cmdAdminView(ctx, args[0], args[1:])
	case "approve":
		return cli.cmdApprove(ctx, args[1:])
	default:
		return errUsage
	}
}

type cliApp struct {
	home        config.Home
	in          io.Reader
	out         io.Writer
	adminURL    string
	adminSet    bool // --admin was given explicitly: ask and fleet test go through the admin API
	adminToken  string
	adminClient *http.Client
}

func (c *cliApp) cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	adminAddr := fs.String("admin", envDefault("WHOSQU_ADMIN_ADDR", "127.0.0.1:7878"), "")
	panelAddr := fs.String("panel", envDefault("WHOSQU_PANEL_ADDR", "off"), "")
	allowChanErr := fs.Bool("allow-channel-errors", false, "")
	if err := fs.Parse(args); err != nil {
		return errUsage
	}
	inst, err := app.New(
		app.WithHome(c.home),
		app.WithAdminAddr(*adminAddr),
		app.WithPanelAddr(*panelAddr),
		app.WithTolerateChannelErrors(*allowChanErr),
	).Build(ctx)
	if err != nil {
		return err
	}
	defer inst.Close()
	fmt.Fprintf(c.out, "whosqu %s running (home=%s admin=%s panel=%s)\n", version, c.home, *adminAddr, *panelAddr)
	return inst.Run(ctx)
}

func envDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

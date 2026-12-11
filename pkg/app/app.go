// Package app is the stable public builder for composing whosqu-agents core
// (and private editions) from compile-time ext.Extension
// hooks, providers, channels, plans, branding, templates, and subject handlers.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/panel"
	"github.com/lukatedev/whosqu-agents/internal/push"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/templates"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/templates/community"
)

// Option configures an App builder.
type Option func(*Builder)

// Builder collects core and extension wiring before constructing a runnable Instance.
type Builder struct {
	home                   config.Home
	masterKeyPath          string
	secrets                ext.TenantSecretResolver
	envFile                string
	extensions             []ext.Extension
	providers              []ext.ProviderFactory
	channels               []ext.ChannelFactory
	embedders              []ext.EmbedderFactory
	templateSources        []ext.TemplateSource
	plans                  ext.PlanCatalog
	branding               ext.BrandingProvider
	subjectHandlers        []ext.SubjectHandler
	hooks                  []ext.Hook
	replyHooks             []engine.ReplyHook
	adminAddr              string
	panelAddr              string
	trustedProxies         []netip.Prefix
	hostDailyMicroUSD      int64
	agentIdle              time.Duration
	maxOpenTenantDBs       int
	llmSlots               int
	observeActivation      func(context.Context, core.TenantID, time.Duration)
	offline                bool
	development            bool
	tolerateChannelErrors  bool
	allowLoopbackProviders bool
	gatewayOverride        ext.Gateway
	pushRegistry           push.Registry
	log                    *slog.Logger
}

// New creates a Builder with the given options.
func New(opts ...Option) *Builder {
	b := &Builder{}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

func WithHome(h config.Home) Option                 { return func(b *Builder) { b.home = h } }
func WithMasterKeyPath(p string) Option             { return func(b *Builder) { b.masterKeyPath = p } }
func WithSecrets(r ext.TenantSecretResolver) Option { return func(b *Builder) { b.secrets = r } }

// WithEnvFile sets the operator env file (default $WHOSQU_ENV_FILE). Its allowlisted keys are a
// read-only fallback for operator provider secrets; they are never exported to the environment.
func WithEnvFile(p string) Option { return func(b *Builder) { b.envFile = p } }
func WithExtension(e ext.Extension) Option {
	return func(b *Builder) { b.extensions = append(b.extensions, e) }
}
func WithProviderFactory(f ext.ProviderFactory) Option {
	return func(b *Builder) { b.providers = append(b.providers, f) }
}
func WithChannelFactory(f ext.ChannelFactory) Option {
	return func(b *Builder) { b.channels = append(b.channels, f) }
}
func WithEmbedderFactory(f ext.EmbedderFactory) Option {
	return func(b *Builder) { b.embedders = append(b.embedders, f) }
}
func WithTemplateSource(s ext.TemplateSource) Option {
	return func(b *Builder) { b.templateSources = append(b.templateSources, s) }
}
func WithPlanCatalog(p ext.PlanCatalog) Option    { return func(b *Builder) { b.plans = p } }
func WithBranding(br ext.BrandingProvider) Option { return func(b *Builder) { b.branding = br } }
func WithSubjectHandler(h ext.SubjectHandler) Option {
	return func(b *Builder) { b.subjectHandlers = append(b.subjectHandlers, h) }
}
func WithHook(h ext.Hook) Option { return func(b *Builder) { b.hooks = append(b.hooks, h) } }
func WithReplyHook(h engine.ReplyHook) Option {
	return func(b *Builder) { b.replyHooks = append(b.replyHooks, h) }
}
func WithAdminAddr(addr string) Option           { return func(b *Builder) { b.adminAddr = addr } }
func WithPanelAddr(addr string) Option           { return func(b *Builder) { b.panelAddr = addr } }
func WithTrustedProxies(p []netip.Prefix) Option { return func(b *Builder) { b.trustedProxies = p } }
func WithHostDailyMicroUSD(cap int64) Option     { return func(b *Builder) { b.hostDailyMicroUSD = cap } }
func WithAgentIdle(d time.Duration) Option       { return func(b *Builder) { b.agentIdle = d } }
func WithMaxOpenTenantDBs(n int) Option          { return func(b *Builder) { b.maxOpenTenantDBs = n } }
func WithLLMSlots(n int) Option                  { return func(b *Builder) { b.llmSlots = n } }

// WithActivationObserver reports successful cold runtime construction.
// The duration includes waiting for the shared activation limit.
func WithActivationObserver(f func(context.Context, core.TenantID, time.Duration)) Option {
	return func(b *Builder) { b.observeActivation = f }
}
func WithOffline(v bool) Option     { return func(b *Builder) { b.offline = v } }
func WithDevelopment(v bool) Option { return func(b *Builder) { b.development = v } }
func WithTolerateChannelErrors(v bool) Option {
	return func(b *Builder) { b.tolerateChannelErrors = v }
}
func WithAllowLoopbackProviders(v bool) Option {
	return func(b *Builder) { b.allowLoopbackProviders = v }
}
func WithGateway(g ext.Gateway) Option { return func(b *Builder) { b.gatewayOverride = g } }
func WithLogger(l *slog.Logger) Option { return func(b *Builder) { b.log = l } }

// WithPushRegistry replaces the push delivery adapters (tests inject fakes).
func WithPushRegistry(r push.Registry) Option { return func(b *Builder) { b.pushRegistry = r } }

// Instance is a fully wired whosqu-agents application ready to run or query.
type Instance struct {
	home      config.Home
	store     *store.LRU
	vaults    *secrets.Vaults
	brain     *assemble.BrainSupervisor
	engine    *engine.Engine
	adminSrv  *admin.Server
	panelSrv  *panel.Server
	templates *templates.Registry
	branding  ext.BrandingProvider
	plans     ext.PlanCatalog
	adminAddr string
	panelAddr string
	remote    config.RemoteConfig
	push      *push.Dispatcher
	log       *slog.Logger
}

// Build wires storage, secrets, extensions, brain supervisor, templates, engine,
// admin API, and panel into a ready Instance.
func (b *Builder) Build(ctx context.Context) (*Instance, error) {
	if err := b.loadScalingOptions(); err != nil {
		return nil, err
	}
	home := b.home
	if home == "" {
		var err error
		home, err = config.DefaultHome()
		if err != nil {
			return nil, err
		}
	}
	if b.log == nil {
		b.log = slog.Default()
	}
	if err := home.Init(); err != nil {
		return nil, err
	}
	// An invalid engine.yaml stops startup: a half-applied remote listener
	// config must never fall back to something looser.
	engineCfg, err := home.LoadEngineYAML()
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	st, err := store.NewLRU(ctx, home, b.maxOpenTenantDBs)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = st.Close()
		}
	}()

	var vaults *secrets.Vaults
	secResolver := b.secrets
	if secResolver == nil {
		keyPath := b.masterKeyPath
		if keyPath == "" {
			keyPath = secrets.MasterKeyPath()
		}
		if keyPath != "" {
			mk, err := secrets.LoadMasterKey(keyPath, home)
			if err != nil {
				return nil, fmt.Errorf("app: master key: %w", err)
			}
			v, err := secrets.New(home, mk)
			if err != nil {
				return nil, fmt.Errorf("app: secrets vault: %w", err)
			}
			envPath := b.envFile
			if envPath == "" {
				envPath = os.Getenv(secrets.EnvFileVar)
			}
			if envPath != "" {
				fb, err := secrets.LoadEnvFile(envPath)
				if err != nil {
					return nil, fmt.Errorf("app: %w", err)
				}
				v.SetOperatorFallback(fb)
			}
			vaults = v
			secResolver = v
		}
	}

	plans := b.plans
	if plans == nil {
		var err error
		plans, err = assemble.LoadPlanCatalog(home)
		if err != nil {
			return nil, err
		}
	}
	branding := b.branding
	if branding == nil {
		branding = assemble.DefaultBranding{}
	}

	// Invoke compile-time ext.Extension hooks.
	svc := ext.Services{
		Store:    st,
		Secrets:  secResolver,
		Gateway:  b.gatewayOverride,
		Branding: branding,
		Plans:    plans,
	}
	var extraTools []core.Tool
	var extraToolNames []string
	hooks := append([]ext.Hook(nil), b.hooks...)
	providers := append([]ext.ProviderFactory(nil), b.providers...)
	chans := append([]ext.ChannelFactory(nil), b.channels...)
	tmplSources := []ext.TemplateSource{&templates.FSSource{FS: community.FS, Root: ".", Label: "community"}}
	if homeTemplates := filepath.Join(string(home), "templates"); dirExists(homeTemplates) {
		tmplSources = append(tmplSources, templates.DirSource(homeTemplates))
	}
	tmplSources = append(tmplSources, b.templateSources...)
	subjHandlers := append([]ext.SubjectHandler(nil), b.subjectHandlers...)

	for _, extFn := range b.extensions {
		if extFn == nil {
			continue
		}
		parts, err := extFn(ctx, svc)
		if err != nil {
			return nil, fmt.Errorf("app: extension: %w", err)
		}
		for _, tl := range parts.Tools {
			extraTools = append(extraTools, tl)
			extraToolNames = append(extraToolNames, tl.Def().Name)
		}
		hooks = append(hooks, parts.Hooks...)
		providers = append(providers, parts.Providers...)
		chans = append(chans, parts.Channels...)
		tmplSources = append(tmplSources, parts.TemplateSources...)
		subjHandlers = append(subjHandlers, parts.SubjectHandlers...)
	}

	tmplReg := templates.NewRegistry(assemble.CompiledToolCatalog{Extra: extraToolNames}, tmplSources...)
	if _, err := tmplReg.Reload(ctx); err != nil {
		b.log.Error("template startup failed", "error", err)
		return nil, fmt.Errorf("app: load templates: %w", err)
	}

	brainSup, err := assemble.NewBrainSupervisor(assemble.BrainConfig{
		Home: home,
		Log:  b.log,
	})
	if err != nil {
		return nil, err
	}

	eng, err := engine.New(ctx, engine.Options{
		Home:                   home,
		Store:                  st,
		Secrets:                secResolver,
		Vaults:                 vaults,
		Plans:                  plans,
		Branding:               branding,
		Brain:                  brainSup,
		Gateway:                b.gatewayOverride,
		ProviderFactories:      providers,
		ChannelFactories:       chans,
		Hooks:                  hooks,
		ReplyHooks:             b.replyHooks,
		ExtraTools:             extraTools,
		SubjectHandlers:        subjHandlers,
		HostDailyMicroUSD:      b.hostDailyMicroUSD,
		AgentIdle:              b.agentIdle,
		LLMSlots:               b.llmSlots,
		ObserveActivation:      b.observeActivation,
		Offline:                b.offline,
		Development:            b.development,
		TolerateChannelErrors:  b.tolerateChannelErrors,
		AllowLoopbackProviders: b.allowLoopbackProviders,
		Log:                    b.log,
	})
	if err != nil {
		_ = brainSup.Close()
		return nil, err
	}

	devStore, err := devices.New(st.Engine(), devices.Options{})
	if err != nil {
		_ = eng.Close()
		_ = brainSup.Close()
		return nil, err
	}
	master := &pushMaster{vaults: vaults}
	admSrv, err := admin.New(admin.Options{
		Devices:     devStore,
		PushMaster:  master.get,
		Home:        home,
		Engine:      eng,
		Vaults:      vaults,
		Plans:       plans,
		Branding:    branding,
		KeyVerifier: admin.ProviderKeyVerifier(),
		Redact:      eng.Redact,
		ToolDef:     eng.ToolDef,
		Log:         b.log,
	})
	if err != nil {
		_ = eng.Close()
		_ = brainSup.Close()
		return nil, err
	}
	// Push shares the stream's per-caller event rules (a studio_hosted client
	// never gets budget thresholds), so the dispatcher needs the admin server.
	dispatcher := newPushDispatcher(devStore, master, b.pushRegistry, b.log, admSrv.EventHiddenFor)
	subscribePush(eng.Events(), dispatcher)

	panelSrv, err := panel.New(panel.Options{
		AdminHandler:   admSrv,
		DB:             st.Engine(),
		Branding:       branding,
		TrustedProxies: b.trustedProxies,
	})
	if err != nil {
		_ = eng.Close()
		_ = brainSup.Close()
		return nil, err
	}

	ok = true
	return &Instance{
		home:      home,
		store:     st,
		vaults:    vaults,
		brain:     brainSup,
		engine:    eng,
		adminSrv:  admSrv,
		panelSrv:  panelSrv,
		templates: tmplReg,
		branding:  branding,
		plans:     plans,
		adminAddr: b.adminAddr,
		panelAddr: b.panelAddr,
		remote:    engineCfg.Admin.Remote,
		push:      dispatcher,
		log:       b.log,
	}, nil
}

func (i *Instance) Engine() *engine.Engine           { return i.engine }
func (i *Instance) Admin() *admin.Server             { return i.adminSrv }
func (i *Instance) Panel() *panel.Server             { return i.panelSrv }
func (i *Instance) Templates() *templates.Registry   { return i.templates }
func (i *Instance) Branding() ext.BrandingProvider   { return i.branding }
func (i *Instance) Plans() ext.PlanCatalog           { return i.plans }
func (i *Instance) Brain() *assemble.BrainSupervisor { return i.brain }
func (i *Instance) Store() *store.LRU                { return i.store }
func (i *Instance) Vaults() *secrets.Vaults          { return i.vaults }

// Run starts the engine and optional loopback Admin API / Panel HTTP servers
// until ctx is cancelled, then performs graceful shutdown.
func (i *Instance) Run(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, i.Close()) }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type endpoint struct {
		name     string
		server   *http.Server
		listener net.Listener
	}
	var endpoints []endpoint
	for _, cfg := range []struct {
		name, address string
		handler       http.Handler
	}{
		{"admin", i.adminAddr, i.adminSrv},
		{"panel", i.panelAddr, i.panelSrv},
	} {
		if cfg.address == "" || cfg.address == "off" {
			continue
		}
		listener, err := admin.ListenLoopback(cfg.address)
		if err != nil {
			return fmt.Errorf("app: listen for %s: %w", cfg.name, err)
		}
		defer listener.Close()
		endpoints = append(endpoints, endpoint{
			name:     cfg.name,
			listener: listener,
			server: &http.Server{
				Handler:           cfg.handler,
				ReadHeaderTimeout: 5 * time.Second,
				ReadTimeout:       30 * time.Second,
				IdleTimeout:       60 * time.Second,
			},
		})
	}

	if i.remote.Enabled {
		listener, err := admin.ListenRemote(i.remote)
		if err != nil {
			return fmt.Errorf("app: listen for remote admin: %w", err)
		}
		defer listener.Close()
		endpoints = append(endpoints, endpoint{
			name:     "remote",
			listener: listener,
			server: &http.Server{
				Handler:           i.adminSrv.RemoteHandler(admin.HostAllowlist(i.remote.AllowedHosts), i.remote.AllowStaticTokens),
				ReadHeaderTimeout: 5 * time.Second,
				ReadTimeout:       30 * time.Second,
				IdleTimeout:       60 * time.Second,
			},
		})
	}

	var wg sync.WaitGroup
	wg.Go(func() { i.push.Run(ctx) })
	errs := make(chan error, len(endpoints))
	for _, ep := range endpoints {
		wg.Go(func() {
			if err := ep.server.Serve(ep.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				i.log.Error("HTTP server stopped", "server", ep.name, "error", err)
				errs <- fmt.Errorf("app: serve %s: %w", ep.name, err)
				cancel()
			}
		})
	}

	runErr := i.engine.Run(ctx)
	cancel()
	// Open event streams would hold Shutdown until its timeout.
	i.adminSrv.CloseStreams()
	var shutdownErrs []error
	shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	for _, ep := range endpoints {
		if err := ep.server.Shutdown(shutdownCtx); err != nil {
			shutdownErrs = append(shutdownErrs, fmt.Errorf("app: shut down %s: %w", ep.name, errors.Join(err, ep.server.Close())))
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		shutdownErrs = append(shutdownErrs, err)
	}
	return errors.Join(runErr, errors.Join(shutdownErrs...))
}

// Close releases engine, brain supervisor, and store resources.
func (i *Instance) Close() error {
	var errs []error
	if i.engine != nil {
		errs = append(errs, i.engine.Close())
	}
	if i.brain != nil {
		errs = append(errs, i.brain.Close())
	}
	if i.store != nil {
		errs = append(errs, i.store.Close())
	}
	return errors.Join(errs...)
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

package panel

import (
	"encoding/base64"
	"html/template"
	"net/http"
	"sort"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/svgsafe"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const fallbackLogoSVG = svgsafe.FallbackMark

type agentCard struct {
	ID       string
	Name     string
	Initials string
	Plan     string
	Paused   bool
	Channels int
}

type brandTheme struct {
	Brand           string
	Accent          string
	SecondaryAccent string
	LogoURL         template.URL
}

type dashboardData struct {
	brandTheme
	CanOnboard         bool
	Studio             bool
	Role               string
	CSRF               string
	GlobalPaused       bool
	SandboxOK          bool
	BrainState         string
	ActiveNav          string
	AgentID            string
	ActiveTab          string
	Agents             []agentCard
	Plans              []string
	ActiveCount        int
	PausedCount        int
	TotalCount         int
	MessagesToday      int
	Messages7d         int
	MessagesSpark      string
	CostTodayFormatted string
	BudgetSubtitle     string
	CostSpark          string
	PendingApprovals   int
	ErrorsCount        int
	Chart1D            chartPanel
	Chart1W            chartPanel
	Chart1M            chartPanel
	ApprovalPreviews   []approvalPreview
	RecentConvs        []convPreview
	HostedUsage        *hostedUsage
}

type agentViewData struct {
	brandTheme
	Studio, CanOnboard bool
	CSRF               string
	AgentID            string
	ActiveNav          string
	ActiveTab          string
	Paused             bool
	Plan               string
	ChannelNames       []string
	MessagesToday      int
	CostTodayFormatted string
	BudgetSubtitle     string
	LastActivity       int64
	Role               string
	HostedUsage        *hostedUsage
	Business           config.Business
	Editable           map[string]bool
	BusinessLocked     bool
	Tones              []string
	Notice             string
}

type loginData struct {
	brandTheme
	Error string
}

const sharedPartials = `
{{define "head"}}<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.PageTitle}} — {{.Brand}}</title>
<link rel="stylesheet" href="/panel/styles.css">
<style>:root{--accent:{{.Accent}};--accent-secondary:{{.SecondaryAccent}};}</style>
<script src="/panel/app.js" defer></script>
</head>{{end}}

{{define "sidebar"}}
<div class="sidebar-backdrop" aria-hidden="true"></div>
<aside class="sidebar" aria-label="Sidebar navigation">
  <div style="display:flex;align-items:center;gap:8px">
    <a class="brand-link" href="/panel">
      <span class="brand-mark"><img src="{{.LogoURL}}" alt=""></span>
      <span>{{.Brand}}</span>
    </a>
    <button type="button" class="icon-btn sidebar-close" data-nav-close aria-label="Close navigation">
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M18 6 6 18M6 6l12 12"/></svg>
    </button>
  </div>

  <nav class="nav-group" aria-label="Primary">
    <span class="nav-label">Workspace</span>
    <a class="nav-item" href="/panel"{{if eq .ActiveNav "dashboard"}} aria-current="page"{{end}}>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="7" height="9" rx="2"/><rect x="14" y="3" width="7" height="5" rx="2"/><rect x="14" y="12" width="7" height="9" rx="2"/><rect x="3" y="16" width="7" height="5" rx="2"/></svg>
      <span>Dashboard</span>
    </a>
    <a class="nav-item" href="/panel/agents"{{if eq .ActiveNav "agents"}} aria-current="page"{{end}}>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2"/><circle cx="9" cy="7" r="4"/><path d="M22 21v-2a4 4 0 0 0-3-3.87"/><path d="M16 3.13a4 4 0 0 1 0 7.75"/></svg>
      <span>Agents</span>
    </a>
    {{if or (eq .Role "studio") (eq .Role "client")}}
    <a class="nav-item" href="/panel/devices"{{if eq .ActiveNav "devices"}} aria-current="page"{{end}}>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="7" y="2" width="10" height="20" rx="2"/><path d="M11 18h2"/></svg>
      <span>Devices</span>
    </a>
    {{end}}
    {{if .CanOnboard}}
    <a class="nav-item" href="/panel/onboarding"{{if eq .ActiveNav "onboarding"}} aria-current="page"{{end}}>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M12 8v8M8 12h8"/></svg>
      <span>Add agent</span>
    </a>
    {{end}}
  </nav>

  <div class="sidebar-foot">
    <button type="button" class="secondary sm" data-theme-toggle aria-pressed="false" style="justify-content:flex-start">
      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>
      <span data-theme-label>Dark mode</span>
    </button>
    <form method="post" action="/panel/logout" style="margin:0">
      <input type="hidden" name="csrf" value="{{.CSRF}}">
      <button type="submit" class="secondary sm" style="width:100%;justify-content:flex-start">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4"/><polyline points="16 17 21 12 16 7"/><line x1="21" y1="12" x2="9" y2="12"/></svg>
        <span>Sign out</span>
      </button>
    </form>
  </div>
</aside>
{{end}}

{{define "mobilebar"}}
<header class="mobile-bar">
  <button type="button" class="icon-btn" data-nav-toggle aria-label="Open navigation">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M3 6h18M3 12h18M3 18h18"/></svg>
  </button>
  <a class="brand-link" href="/panel" style="padding:0">
    <span class="brand-mark"><img src="{{.LogoURL}}" alt=""></span>
    <span>{{.Brand}}</span>
  </a>
  <button type="button" class="icon-btn" data-theme-toggle aria-pressed="false" aria-label="Toggle theme">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>
  </button>
</header>
{{end}}

{{define "agenttabs"}}
<nav class="tabs" aria-label="Agent operations">
  <a class="tab" href="/panel/agents/{{.AgentID}}"{{if eq .ActiveTab "overview"}} aria-current="page"{{end}}>Overview</a>
  {{if .Studio}}
  <a class="tab" href="/panel/agents/{{.AgentID}}/contacts"{{if eq .ActiveTab "contacts"}} aria-current="page"{{end}}>Contacts</a>
  {{end}}
  {{if or .Studio (eq .Role "client")}}
  <a class="tab" href="/panel/agents/{{.AgentID}}/keys"{{if eq .ActiveTab "keys"}} aria-current="page"{{end}}>Provider keys</a>
  <a class="tab" href="/panel/agents/{{.AgentID}}/approvals"{{if eq .ActiveTab "approvals"}} aria-current="page"{{end}}>Approvals</a>
  <a class="tab" href="/panel/agents/{{.AgentID}}/payments"{{if eq .ActiveTab "payments"}} aria-current="page"{{end}}>Payments</a>
  <a class="tab" href="/panel/agents/{{.AgentID}}/simulate"{{if eq .ActiveTab "simulate"}} aria-current="page"{{end}} lang="es">Prueba tu agente</a>
  {{end}}
  {{if .Studio}}
  <a class="tab" href="/panel/agents/{{.AgentID}}/logs"{{if eq .ActiveTab "logs"}} aria-current="page"{{end}}>Logs</a>
  {{end}}
  {{if .CanOnboard}}
  <a class="tab" href="/panel/agents/{{.AgentID}}/policy"{{if eq .ActiveTab "policy"}} aria-current="page"{{end}}>Policy</a>
  <a class="tab" href="/panel/agents/{{.AgentID}}/whatsapp"{{if eq .ActiveTab "whatsapp"}} aria-current="page"{{end}}>WhatsApp</a>
  <a class="tab" href="/panel/agents/{{.AgentID}}/onboarding"{{if eq .ActiveTab "onboarding"}} aria-current="page"{{end}}>Client tokens</a>
  {{end}}
</nav>
{{end}}

{{define "usagebar"}}
<div class="usage">
  <p class="usage-line"><strong>{{.Used}}</strong>{{if .HasLimit}} of {{.Limit}}{{end}} requests used today</p>
  {{if .HasLimit}}
  <progress class="meter" max="100" value="{{.Percent}}" aria-label="Requests used today">{{.Percent}}%</progress>
  <p class="usage-note">{{.Percent}}% of today's limit</p>
  {{else}}
  <p class="usage-note">This plan has no daily request limit.</p>
  {{end}}
</div>
{{end}}
`

var templateFuncs = template.FuncMap{
	"logTime": func(at int64) time.Time { return time.UnixMilli(at).UTC() },
	"unixTime": func(at int64) string {
		if at <= 0 {
			return "—"
		}
		return time.UnixMilli(at).UTC().Format("Jan 2, 15:04 UTC")
	},
	"sliceCharts": func(a, b, c chartPanel) []chartPanel {
		return []chartPanel{a, b, c}
	},
}

var (
	loginTmpl = template.Must(template.New("login").Funcs(templateFuncs).Parse(sharedPartials + `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Sign in — {{.Brand}}</title>
<link rel="stylesheet" href="/panel/styles.css">
<style>:root{--accent:{{.Accent}};--accent-secondary:{{.SecondaryAccent}};}</style>
<script src="/panel/app.js" defer></script>
</head>
<body>
<a class="skip" href="#main">Skip to content</a>
<div class="login-wrap">
  <button type="button" class="icon-btn login-theme" data-theme-toggle aria-pressed="false" aria-label="Toggle theme">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>
  </button>
  <main id="main" class="login-card">
    <div class="login-brand">
      <span class="brand-mark"><img src="{{.LogoURL}}" alt=""></span>
      <span>{{.Brand}}</span>
    </div>
    <h1 class="page-title" style="font-size:1.5rem">Sign in</h1>
    <p class="page-sub" style="margin-bottom:1.25rem">Enter your access token to open the control panel.</p>
    {{if .Error}}<p class="alert" role="alert">{{.Error}}</p>{{end}}
    <form method="post" action="/panel/login">
      <label for="token">Access token</label>
      <input id="token" name="token" type="password" autocomplete="current-password" required>
      <div class="actions" style="margin-top:1.25rem">
        <button type="submit" style="width:100%">Continue</button>
      </div>
    </form>
  </main>
</div>
</body></html>`))

	dashTmpl = template.Must(template.New("dash").Funcs(templateFuncs).Parse(sharedPartials + `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Dashboard — {{.Brand}}</title>
<link rel="stylesheet" href="/panel/styles.css">
<style>:root{--accent:{{.Accent}};--accent-secondary:{{.SecondaryAccent}};}</style>
<script src="/panel/app.js" defer></script>
</head>
<body>
<a class="skip" href="#main">Skip to content</a>
<div class="shell">
  {{template "sidebar" .}}
  <main id="main" class="main-col">
    {{template "mobilebar" .}}

    <div class="page-head">
      <div>
        <h1 class="page-title">Hi, {{if .Role}}{{.Role}}{{else}}operator{{end}}</h1>
        <p class="page-sub">Engine health, usage, approvals, and recent agent activity.</p>
      </div>
      <div class="head-actions">
        <a class="btn secondary" href="/panel/agents">All agents</a>
        {{if .CanOnboard}}<a class="btn" href="/panel/onboarding">+ Add agent</a>{{end}}
      </div>
    </div>

    <div class="grid-dash">
      <section class="overview-card" aria-label="System overview">
        <div class="overview-top">
          <h2 class="card-title" style="color:var(--text-contrast)">System overview</h2>
          <span class="pill{{if .GlobalPaused}} warn{{else}} ok{{end}}">
            <span class="pill-dot"></span>
            {{if .GlobalPaused}}Global paused{{else}}Running{{end}}
          </span>
        </div>
        {{if ne .Role "client"}}<p class="overview-status">
          Sandbox: {{if .SandboxOK}}OK{{else}}Unavailable{{end}}{{if .BrainState}} · Brain: {{.BrainState}}{{end}}{{if .Role}} · Role: {{.Role}}{{end}}
        </p>{{end}}
        <div class="overview-tiles">
          <div class="overview-tile">
            <div class="overview-tile-val">{{.ActiveCount}}</div>
            <div class="overview-tile-lbl">Active agents</div>
          </div>
          <div class="overview-tile">
            <div class="overview-tile-val">{{.PausedCount}}</div>
            <div class="overview-tile-lbl">Paused</div>
          </div>
          <div class="overview-tile">
            <div class="overview-tile-val">{{.TotalCount}}</div>
            <div class="overview-tile-lbl">Total agents</div>
          </div>
        </div>
      </section>

      {{if .HostedUsage}}
      <section class="card" aria-label="Requests today">
        <div class="card-head"><h2 class="card-title">Requests today</h2></div>
        {{template "usagebar" .HostedUsage}}
      </section>
      {{end}}

      {{if .Studio}}
      <section class="card" aria-label="Pending approvals preview">
        <div class="card-head">
          <h2 class="card-title">Approvals preview</h2>
          <span class="pill{{if gt .PendingApprovals 0}} warn{{else}} neutral{{end}}">{{.PendingApprovals}} pending</span>
        </div>
        {{if .ApprovalPreviews}}
        <ul class="clean-list">
          {{range .ApprovalPreviews}}
          <li class="list-row">
            <div>
              <div style="font-weight:600;font-size:var(--text-sm)">{{.ToolName}}</div>
              <div class="muted" style="font-size:var(--text-xs)">{{.AgentID}} · Expires {{.ExpiresAt.UTC.Format "Jan 2, 15:04"}}</div>
            </div>
            <a class="btn secondary sm" href="/panel/agents/{{.AgentID}}/approvals">Review</a>
          </li>
          {{end}}
        </ul>
        {{else}}
        <div class="empty-state">
          <span class="empty-icon" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 11l3 3L22 4"/><path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11"/></svg>
          </span>
          <span class="empty-title">No pending approvals.</span>
          <span class="empty-hint">Sensitive tool requests requiring human review will appear here.</span>
        </div>
        {{end}}
      </section>
      {{end}}
    </div>

    <section class="grid-4" aria-label="Key metrics">
      {{if not .HostedUsage}}
      <article class="card kpi-card">
        <div class="kpi-top">
          <span class="kpi-icon" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/></svg>
          </span>
          <span class="kpi-label">Messages today</span>
        </div>
        <div class="kpi-row">
          <div>
            <div class="kpi-val">{{.MessagesToday}}</div>
            <div class="kpi-delta">{{.Messages7d}} in last 7 days</div>
          </div>
          {{if .MessagesSpark}}
          <svg class="spark" viewBox="0 0 72 28" aria-hidden="true"><path d="{{.MessagesSpark}}" fill="none" stroke="var(--accent)" stroke-width="2" stroke-linecap="round"/></svg>
          {{end}}
        </div>
      </article>

      <article class="card kpi-card">
        <div class="kpi-top">
          <span class="kpi-icon ok" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 1v22M17 5H9.5a3.5 3.5 0 0 0 0 7h5a3.5 3.5 0 0 1 0 7H6"/></svg>
          </span>
          <span class="kpi-label">Cost today</span>
        </div>
        <div class="kpi-row">
          <div>
            <div class="kpi-val">{{.CostTodayFormatted}}</div>
            <div class="kpi-delta">{{.BudgetSubtitle}}</div>
          </div>
          {{if .CostSpark}}
          <svg class="spark" viewBox="0 0 72 28" aria-hidden="true"><path d="{{.CostSpark}}" fill="none" stroke="var(--success)" stroke-width="2" stroke-linecap="round"/></svg>
          {{end}}
        </div>
      </article>

      {{end}}
      {{if .Studio}}
      <article class="card kpi-card{{if gt .PendingApprovals 0}} card-accent{{end}}">
        <div class="kpi-top">
          <span class="kpi-icon warn" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M9 11l3 3L22 4"/><path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11"/></svg>
          </span>
          <span class="kpi-label">Pending approvals</span>
        </div>
        <div class="kpi-row">
          <div>
            <div class="kpi-val">{{.PendingApprovals}}</div>
            <div class="kpi-delta">{{if gt .PendingApprovals 0}}Action required{{else}}All clear{{end}}</div>
          </div>
        </div>
      </article>

      <article class="card kpi-card">
        <div class="kpi-top">
          <span class="kpi-icon bad" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="10"/><line x1="12" y1="8" x2="12" y2="12"/><line x1="12" y1="16" x2="12.01" y2="16"/></svg>
          </span>
          <span class="kpi-label">Errors &amp; denials</span>
        </div>
        <div class="kpi-row">
          <div>
            <div class="kpi-val">{{.ErrorsCount}}</div>
            <div class="kpi-delta">Recent audit window</div>
          </div>
        </div>
      </article>
      {{end}}
    </section>

    <div class="grid-dash">
      {{if not .HostedUsage}}
      <section class="card" data-chart-card aria-label="Usage over time">
        <div class="card-head">
          <div>
            <h2 class="card-title">Usage &amp; requests</h2>
            <p class="muted" style="margin:2px 0 0">Hover or focus data points for daily totals</p>
          </div>
          <div class="seg-tabs" role="tablist" aria-label="Usage range">
            <button type="button" class="seg-tab" role="tab" data-range="1D" aria-selected="false">1D</button>
            <button type="button" class="seg-tab" role="tab" data-range="1W" aria-selected="true">1W</button>
            <button type="button" class="seg-tab" role="tab" data-range="1M" aria-selected="false">1M</button>
          </div>
        </div>
        <div class="chart-box">
          <div class="chart-tooltip" hidden role="status"></div>
          {{range $idx, $panel := (sliceCharts .Chart1D .Chart1W .Chart1M)}}
          <div data-range-panel="{{$panel.Range}}"{{if ne $panel.Range "1W"}} hidden{{end}}>
            {{if $panel.HasData}}
            <svg class="chart-svg" viewBox="0 0 640 190" role="img" aria-label="Usage area chart {{$panel.Range}}">
              <defs>
                <linearGradient id="areaGrad{{$panel.Range}}" x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0%" stop-color="var(--accent)" stop-opacity="0.28"/>
                  <stop offset="100%" stop-color="var(--accent)" stop-opacity="0.01"/>
                </linearGradient>
              </defs>
              <line class="chart-grid" x1="16" y1="16" x2="624" y2="16"/>
              <line class="chart-grid" x1="16" y1="95" x2="624" y2="95"/>
              <line class="chart-grid" x1="16" y1="174" x2="624" y2="174"/>
              <text class="chart-label" x="16" y="12">{{$panel.MaxLabel}}</text>
              <text class="chart-label" x="16" y="91">{{$panel.MidLabel}}</text>
              <path d="{{$panel.AreaPath}}" fill="url(#areaGrad{{$panel.Range}})"/>
              <path class="chart-line" d="{{$panel.LinePath}}"/>
              {{range $panel.Points}}
              <circle class="chart-dot" cx="{{printf "%.1f" .X}}" cy="{{printf "%.1f" .Y}}" r="4"
                tabindex="0" data-point data-x="{{.XPct}}" data-y="{{.YPct}}" data-label="{{.Label}}" data-value="{{.Value}}"
                aria-label="{{.Label}}: {{.Value}}"/>
              {{end}}
            </svg>
            {{else}}
            <div class="chart-empty">
              <svg class="chart-empty-svg" viewBox="0 0 640 112" aria-hidden="true">
                <line class="chart-grid" x1="16" y1="20" x2="624" y2="20"/>
                <line class="chart-grid" x1="16" y1="58" x2="624" y2="58"/>
                <line x1="16" y1="96" x2="624" y2="96" stroke="var(--border)" stroke-width="2" stroke-linecap="round"/>
                <circle cx="320" cy="96" r="3.5" fill="var(--surface)" stroke="var(--muted)" stroke-width="2"/>
              </svg>
              <span class="empty-title">No usage data recorded for {{$panel.Range}}.</span>
              <span class="empty-hint">Requests and token spend will appear here once agents process messages.</span>
            </div>
            {{end}}
          </div>
          {{end}}
        </div>
      </section>
      {{end}}

      <section class="card" aria-label="Recent conversations">
        <div class="card-head">
          <h2 class="card-title">Recent conversations</h2>
        </div>
        {{if .RecentConvs}}
        <ul class="clean-list">
          {{range .RecentConvs}}
          <li class="list-row">
            <div style="min-width:0">
              <div style="font-weight:600;font-size:var(--text-sm);overflow:hidden;text-overflow:ellipsis;white-space:nowrap">{{.ChatID}}</div>
              <div class="muted" style="font-size:var(--text-xs)">{{.AgentID}} · {{.ProfileID}}</div>
            </div>
            <div style="text-align:right;flex-shrink:0">
              <span class="pill neutral">{{.Channel}}</span>
              <div class="muted" style="font-size:var(--text-xs);margin-top:2px">{{unixTime .LastActivity}}</div>
            </div>
          </li>
          {{end}}
        </ul>
        {{else}}
        <div class="empty-state">
          <span class="empty-icon" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/></svg>
          </span>
          <span class="empty-title">No recent conversations.</span>
          <span class="empty-hint">Active customer threads and channel activity will appear here.</span>
        </div>
        {{end}}
      </section>
    </div>

    <section class="card" aria-label="Agents summary">
      <div class="card-head">
        <h2 class="card-title">Agents</h2>
        <a class="btn secondary sm" href="/panel/agents">Manage all</a>
      </div>
      {{if .Agents}}
      <div class="table-wrap">
        <table class="data-table">
          <thead>
            <tr><th>Agent</th><th>Plan</th><th>Status</th><th>Actions</th></tr>
          </thead>
          <tbody>
          {{range .Agents}}
            <tr>
              <td data-label="Agent">
                <div class="entity-cell">
                  <span class="avatar" aria-hidden="true">{{.Initials}}</span>
                  <div>
                    <a class="entity-name" href="/panel/agents/{{.ID}}">{{.Name}}</a>
                    <div class="entity-sub">{{.ID}}</div>
                  </div>
                </div>
              </td>
              <td data-label="Plan"><span class="pill neutral">{{if .Plan}}{{.Plan}}{{else}}unset{{end}}</span></td>
              <td data-label="Status"><span class="pill{{if .Paused}} warn{{else}} ok{{end}}"><span class="pill-dot"></span>{{if .Paused}}Paused{{else}}Active{{end}}</span></td>
              <td data-label="" class="actions-cell">
                <div class="menu-wrap">
                  <a class="btn secondary sm" href="/panel/agents/{{.ID}}">Manage</a>
                  {{if $.Studio}}
                  <button type="button" class="icon-btn" style="width:34px;height:34px;min-height:34px" data-menu-btn aria-expanded="false" aria-label="More actions for {{.ID}}">
                    <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="12" cy="5" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="12" cy="19" r="1.7"/></svg>
                  </button>
                  <div class="menu-pop" role="menu">
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/contacts">Contacts</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/approvals">Approvals</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/logs">Logs</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/keys">Provider keys</a>
                    {{if $.CanOnboard}}
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/policy">Policy</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/whatsapp">WhatsApp</a>
                    {{end}}
                  </div>
                  {{end}}
                </div>
              </td>
            </tr>
          {{end}}
          </tbody>
        </table>
      </div>
      {{else}}
      <p class="empty-state">No agents configured.</p>
      {{end}}
    </section>
  </main>
</div>
</body></html>`))

	agentsTmpl = template.Must(template.New("agents").Funcs(templateFuncs).Parse(sharedPartials + `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Agents — {{.Brand}}</title>
<link rel="stylesheet" href="/panel/styles.css">
<style>:root{--accent:{{.Accent}};--accent-secondary:{{.SecondaryAccent}};}</style>
<script src="/panel/app.js" defer></script>
</head>
<body>
<a class="skip" href="#main">Skip to content</a>
<div class="shell">
  {{template "sidebar" .}}
  <main id="main" class="main-col">
    {{template "mobilebar" .}}

    <div class="page-head">
      <div>
        <h1 class="page-title">Agents</h1>
        <p class="page-sub">Manage configured agents, plans, and service state.</p>
      </div>
      <div class="head-actions">
        {{if .CanOnboard}}<a class="btn" href="/panel/onboarding">+ Add agent</a>{{end}}
      </div>
    </div>

    <section class="grid-4" aria-label="Agent summary">
      <article class="card kpi-card">
        <div class="kpi-top"><span class="kpi-icon"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2"/><circle cx="9" cy="7" r="4"/></svg></span><span class="kpi-label">Total agents</span></div>
        <div class="kpi-val">{{.TotalCount}}</div>
      </article>
      <article class="card kpi-card">
        <div class="kpi-top"><span class="kpi-icon ok"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="20 6 9 17 4 12"/></svg></span><span class="kpi-label">Active</span></div>
        <div class="kpi-val">{{.ActiveCount}}</div>
      </article>
      <article class="card kpi-card">
        <div class="kpi-top"><span class="kpi-icon warn"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="6" y="4" width="4" height="16"/><rect x="14" y="4" width="4" height="16"/></svg></span><span class="kpi-label">Paused</span></div>
        <div class="kpi-val">{{.PausedCount}}</div>
      </article>
      <article class="card kpi-card">
        <div class="kpi-top"><span class="kpi-icon"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polygon points="12 2 2 7 12 12 22 7 12 2"/><polyline points="2 17 12 22 22 17"/><polyline points="2 12 12 17 22 12"/></svg></span><span class="kpi-label">Plans in use</span></div>
        <div class="kpi-val">{{len .Plans}}</div>
      </article>
    </section>

    <section class="card" data-filter-scope>
      <div class="toolbar">
        <div class="search-wrap">
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="8"/><path d="m21 21-4.3-4.3"/></svg>
          <input class="search-input" type="search" data-search placeholder="Search agents by name or ID..." aria-label="Search agents">
        </div>
        <div class="filters">
          <select class="filter-select" data-filter="plan" aria-label="Filter by plan">
            <option value="">All plans</option>
            {{range .Plans}}<option value="{{.}}">{{.}}</option>{{end}}
          </select>
          <select class="filter-select" data-filter="status" aria-label="Filter by status">
            <option value="">All statuses</option>
            <option value="active">Active</option>
            <option value="paused">Paused</option>
          </select>
        </div>
      </div>

      {{if .Agents}}
      <div class="table-wrap">
        <table class="data-table">
          <thead>
            <tr><th>Agent</th><th>Plan</th><th>Status</th><th>Channels</th><th>Actions</th></tr>
          </thead>
          <tbody>
          {{range .Agents}}
            <tr data-row data-text="{{.Name}} {{.ID}} {{.Plan}}" data-plan="{{.Plan}}" data-status="{{if .Paused}}paused{{else}}active{{end}}">
              <td data-label="Agent">
                <div class="entity-cell">
                  <span class="avatar" aria-hidden="true">{{.Initials}}</span>
                  <div>
                    <a class="entity-name" href="/panel/agents/{{.ID}}">{{.Name}}</a>
                    <div class="entity-sub">{{.ID}}</div>
                  </div>
                </div>
              </td>
              <td data-label="Plan"><span class="pill neutral">{{if .Plan}}{{.Plan}}{{else}}unset{{end}}</span></td>
              <td data-label="Status"><span class="pill{{if .Paused}} warn{{else}} ok{{end}}"><span class="pill-dot"></span>{{if .Paused}}Paused{{else}}Active{{end}}</span></td>
              <td data-label="Channels">{{.Channels}}</td>
              <td data-label="" class="actions-cell">
                <div class="menu-wrap">
                  <a class="btn secondary sm" href="/panel/agents/{{.ID}}">Manage</a>
                  {{if $.Studio}}
                  <button type="button" class="icon-btn" style="width:34px;height:34px;min-height:34px" data-menu-btn aria-expanded="false" aria-label="More actions for {{.ID}}">
                    <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="12" cy="5" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="12" cy="19" r="1.7"/></svg>
                  </button>
                  <div class="menu-pop" role="menu">
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/contacts">Contacts</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/approvals">Approvals</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/logs">Logs</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/keys">Provider keys</a>
                    {{if $.CanOnboard}}
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/policy">Policy</a>
                    <a class="menu-item" role="menuitem" href="/panel/agents/{{.ID}}/whatsapp">WhatsApp</a>
                    {{end}}
                  </div>
                  {{end}}
                </div>
              </td>
            </tr>
          {{end}}
          </tbody>
        </table>
      </div>
      <div class="pager">
        <span data-page-info>Showing {{len .Agents}} agents</span>
        <div class="pager-btns">
          <button type="button" class="secondary sm" data-page-prev>Previous</button>
          <button type="button" class="secondary sm" data-page-next>Next</button>
        </div>
      </div>
      {{else}}
      <p class="empty-state">No agents configured.</p>
      {{end}}
    </section>

    {{if .CanOnboard}}
    <a class="dashed-card" href="/panel/onboarding">
      <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="12" cy="12" r="9"/><path d="M12 8v8M8 12h8"/></svg>
      <span>Add new agent</span>
    </a>
    {{end}}
  </main>
</div>
</body></html>`))

	agentTmpl = template.Must(template.New("agent").Funcs(templateFuncs).Parse(sharedPartials + `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.AgentID}} — {{.Brand}}</title>
<link rel="stylesheet" href="/panel/styles.css">
<style>:root{--accent:{{.Accent}};--accent-secondary:{{.SecondaryAccent}};}</style>
<script src="/panel/app.js" defer></script>
</head>
<body>
<a class="skip" href="#main">Skip to content</a>
<div class="shell">
  {{template "sidebar" .}}
  <main id="main" class="main-col">
    {{template "mobilebar" .}}

    <div class="page-head">
      <div>
        <h1 class="page-title">Agent: {{.AgentID}}</h1>
        <p class="page-sub">Configure service state and business profile.</p>
      </div>
      <div class="head-actions">
        {{if .Paused}}
        <form method="post" action="/panel/agents/{{.AgentID}}/resume" style="margin:0"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit">Resume</button></form>
        {{else}}
        <form method="post" action="/panel/agents/{{.AgentID}}/pause" style="margin:0"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit" class="secondary">Pause</button></form>
        {{end}}
      </div>
    </div>

    {{template "agenttabs" .}}

    {{if eq .Notice "reload-required"}}<p class="alert" role="status">Profile saved. The engine could not reload it.</p>
    {{else if .Notice}}<p class="alert ok" role="status">Updated ({{.Notice}}).</p>{{end}}

    <div class="grid-dash">
      <section class="card">
        <div class="card-head">
          <h2 class="card-title">Business profile</h2>
        </div>
        <form method="post" action="/panel/agents/{{.AgentID}}/business">
          <input type="hidden" name="csrf" value="{{.CSRF}}">
          {{if .BusinessLocked}}<p class="hint">Your plan does not allow editing the read-only fields.</p>{{end}}
          <label for="name">Business name</label>
          <input id="name" name="name" value="{{.Business.Name}}" required{{if not (index .Editable "name")}} readonly{{end}}>
          <label for="description">Description</label>
          <textarea id="description" name="description" rows="3"{{if not (index .Editable "description")}} readonly{{end}}>{{.Business.Description}}</textarea>
          <div class="grid-2">
            <div>
              <label for="address">Address</label>
              <input id="address" name="address" value="{{.Business.Address}}"{{if not (index .Editable "address")}} readonly{{end}}>
            </div>
            <div>
              <label for="phone">Phone</label>
              <input id="phone" name="phone" value="{{.Business.Phone}}"{{if not (index .Editable "phone")}} readonly{{end}}>
            </div>
          </div>
          <label for="payment_methods">Payment methods</label>
          <input id="payment_methods" name="payment_methods" value="{{.Business.PaymentMethods}}"{{if not (index .Editable "payment_methods")}} readonly{{end}}>
          <label for="delivery_info">Delivery info</label>
          <textarea id="delivery_info" name="delivery_info" rows="2"{{if not (index .Editable "delivery_info")}} readonly{{end}}>{{.Business.DeliveryInfo}}</textarea>
          <label for="tone">Reply tone</label>
          <select id="tone"{{if not (index .Editable "tone")}} disabled{{else}} name="tone"{{end}}>
            {{range .Tones}}<option value="{{.}}"{{if eq . $.Business.Tone}} selected{{end}}>{{.}}</option>{{end}}
          </select>
          {{if not (index .Editable "tone")}}<input type="hidden" name="tone" value="{{.Business.Tone}}">{{end}}
          <div class="actions"><button type="submit">Save profile</button></div>
        </form>
      </section>

      <aside class="card" aria-label="Agent summary">
        <div class="card-head">
          <h2 class="card-title">Agent summary</h2>
          <span class="pill{{if .Paused}} warn{{else}} ok{{end}}">
            <span class="pill-dot"></span>{{if .Paused}}Paused{{else}}Active{{end}}
          </span>
        </div>
        <ul class="clean-list">
          <li class="list-row">
            <span class="muted">Status</span>
            <strong>{{if .Paused}}Paused{{else}}Running{{end}}</strong>
          </li>
          <li class="list-row">
            <span class="muted">Plan</span>
            <span class="pill neutral">{{if .Plan}}{{.Plan}}{{else}}unset{{end}}</span>
          </li>
          <li class="list-row">
            <span class="muted">Channels</span>
            <span style="text-align:right">{{if .ChannelNames}}{{len .ChannelNames}} configured{{else}}None configured{{end}}</span>
          </li>
          <li class="list-row">
            <span class="muted">Usage today</span>
            {{if .HostedUsage}}
            <div class="usage-cell">{{template "usagebar" .HostedUsage}}</div>
            {{else}}
            <div style="text-align:right">
              <div style="font-weight:600">{{.MessagesToday}} msg · {{.CostTodayFormatted}}</div>
              <div class="muted" style="font-size:var(--text-xs)">{{.BudgetSubtitle}}</div>
            </div>
            {{end}}
          </li>
          <li class="list-row">
            <span class="muted">Last activity</span>
            <span>{{if gt .LastActivity 0}}{{unixTime .LastActivity}}{{else}}No activity recorded{{end}}</span>
          </li>
        </ul>
      </aside>
    </div>
  </main>
</div>
</body></html>`))
)

// colorOr passes a branding colour through the strict svgsafe check; anything
// that is not #rgb or #rrggbb falls back to def.
func colorOr(c, def string) string {
	if v := svgsafe.Color(c); v != "" {
		return v
	}
	return def
}

func (s *Server) accent() string {
	return colorOr(s.branding.PanelTheme().AccentColor, "#4338ca")
}

func (s *Server) theme() brandTheme {
	bt := brandTheme{
		Brand:           s.branding.BrandName(),
		Accent:          s.accent(),
		SecondaryAccent: "#fbbf24",
	}
	logo := fallbackLogoSVG
	if rb, ok := s.branding.(ext.RichBrandingProvider); ok {
		rt := rb.RichPanelTheme()
		bt.Accent = colorOr(rt.AccentColor, bt.Accent)
		bt.SecondaryAccent = colorOr(rt.SecondaryAccentColor, bt.SecondaryAccent)
		// The same strict allowlist as GET /v1/branding: any violation gives
		// the fallback mark, never partial output.
		logo = svgsafe.Or(rt.LogoSVG)
	}
	// Encode SVG bytes into a fixed-scheme URL used only as an image source.
	bt.LogoURL = template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(logo)))
	return bt
}

func (s *Server) renderLogin(w http.ResponseWriter, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = loginTmpl.Execute(w, loginData{
		brandTheme: s.theme(),
		Error:      errMsg,
	})
}

func (s *Server) renderDashboard(w http.ResponseWriter, d dashboardData) {
	d.brandTheme = s.theme()
	d.ActiveNav = "dashboard"
	sort.Slice(d.Agents, func(i, j int) bool { return d.Agents[i].ID < d.Agents[j].ID })
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashTmpl.Execute(w, d)
}

func (s *Server) renderAgentsList(w http.ResponseWriter, d dashboardData) {
	d.brandTheme = s.theme()
	d.ActiveNav = "agents"
	sort.Slice(d.Agents, func(i, j int) bool { return d.Agents[i].ID < d.Agents[j].ID })
	planSet := map[string]struct{}{}
	d.TotalCount = len(d.Agents)
	for _, a := range d.Agents {
		if a.Paused {
			d.PausedCount++
		} else {
			d.ActiveCount++
		}
		if a.Plan != "" {
			planSet[a.Plan] = struct{}{}
		}
	}
	for p := range planSet {
		d.Plans = append(d.Plans, p)
	}
	sort.Strings(d.Plans)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = agentsTmpl.Execute(w, d)
}

func (s *Server) renderAgent(w http.ResponseWriter, d agentViewData) {
	d.brandTheme = s.theme()
	d.ActiveNav = "agents"
	d.ActiveTab = "overview"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = agentTmpl.Execute(w, d)
}

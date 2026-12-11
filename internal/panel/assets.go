package panel

import "net/http"

func (s *Server) handleStyles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write([]byte(panelCSS + configCSS))
}

func (s *Server) handleScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	_, _ = w.Write([]byte(panelJS))
}

const panelCSS = `
:root {
  --bg: #f4f3ee;
  --bg-grad: radial-gradient(circle at 12% 0%, rgba(67, 56, 202, 0.06), transparent 42%);
  --surface: #ffffff;
  --surface-2: #f8f7f2;
  --surface-contrast: #14161c;
  --surface-contrast-tile: #21242e;
  --text: #16181d;
  --text-contrast: #f8fafc;
  --muted: #59606d;
  --muted-contrast: #a1a8b8;
  --border: #e5e3da;
  --accent: #4338ca;
  --accent-fg: #4338ca;
  --accent-secondary: #fbbf24;
  --accent-soft: color-mix(in srgb, var(--accent) 11%, transparent);
  --accent-text: #ffffff;
  --success: #15803d;
  --success-soft: #dcfce7;
  --warning: #a16207;
  --warning-soft: #fef3c7;
  --danger: #b91c1c;
  --danger-soft: #fee2e2;
  --radius: 22px;
  --radius-md: 14px;
  --radius-sm: 10px;
  --radius-pill: 999px;
  --shadow: 0 4px 20px -2px rgba(20, 22, 30, 0.06), 0 1px 3px rgba(20, 22, 30, 0.04);
  --shadow-lg: 0 16px 38px -10px rgba(20, 22, 30, 0.14);
  --sp-1: 4px;
  --sp-2: 8px;
  --sp-3: 12px;
  --sp-4: 16px;
  --sp-5: 20px;
  --sp-6: 24px;
  --sp-8: 32px;
  --text-xs: 0.75rem;
  --text-sm: 0.875rem;
  --text-base: 0.9375rem;
  --text-lg: 1.125rem;
  --text-xl: 1.375rem;
  --text-2xl: 1.75rem;
  --font: system-ui, -apple-system, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
  --mono: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
}

@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) {
    --bg: #0c0d12;
    --bg-grad: radial-gradient(circle at 18% 0%, color-mix(in srgb, var(--accent) 20%, transparent), transparent 48%), radial-gradient(circle at 85% 90%, rgba(251, 191, 36, 0.06), transparent 40%);
    --surface: #14161d;
    --surface-2: #1b1e28;
    --surface-contrast: #191c25;
    --surface-contrast-tile: #232734;
    --text: #f3f4f6;
    --text-contrast: #f9fafb;
    --muted: #9ca3af;
    --muted-contrast: #9ca3af;
    --border: rgba(255, 255, 255, 0.09);
    --accent-fg: color-mix(in srgb, var(--accent) 45%, #ffffff);
    --accent-soft: color-mix(in srgb, var(--accent) 24%, transparent);
    --success: #4ade80;
    --success-soft: rgba(74, 222, 128, 0.14);
    --warning: #fbbf24;
    --warning-soft: rgba(251, 191, 36, 0.14);
    --danger: #f87171;
    --danger-soft: rgba(248, 113, 113, 0.14);
    --shadow: 0 10px 30px -6px rgba(0, 0, 0, 0.5);
    --shadow-lg: 0 20px 44px -10px rgba(0, 0, 0, 0.65);
  }
}

:root[data-theme="dark"] {
  --bg: #0c0d12;
  --bg-grad: radial-gradient(circle at 18% 0%, color-mix(in srgb, var(--accent) 20%, transparent), transparent 48%), radial-gradient(circle at 85% 90%, rgba(251, 191, 36, 0.06), transparent 40%);
  --surface: #14161d;
  --surface-2: #1b1e28;
  --surface-contrast: #191c25;
  --surface-contrast-tile: #232734;
  --text: #f3f4f6;
  --text-contrast: #f9fafb;
  --muted: #9ca3af;
  --muted-contrast: #9ca3af;
  --border: rgba(255, 255, 255, 0.09);
  --accent-fg: color-mix(in srgb, var(--accent) 45%, #ffffff);
  --accent-soft: color-mix(in srgb, var(--accent) 24%, transparent);
  --success: #4ade80;
  --success-soft: rgba(74, 222, 128, 0.14);
  --warning: #fbbf24;
  --warning-soft: rgba(251, 191, 36, 0.14);
  --danger: #f87171;
  --danger-soft: rgba(248, 113, 113, 0.14);
  --shadow: 0 10px 30px -6px rgba(0, 0, 0, 0.5);
  --shadow-lg: 0 20px 44px -10px rgba(0, 0, 0, 0.65);
}

*, *::before, *::after { box-sizing: border-box; }
html { font-size: 16px; }
body {
  margin: 0;
  font-family: var(--font);
  font-size: var(--text-base);
  line-height: 1.5;
  color: var(--text);
  background: var(--bg-grad), var(--bg);
  min-height: 100vh;
  -webkit-font-smoothing: antialiased;
}

.skip {
  position: absolute;
  left: -9999px;
  top: 0;
}
.skip:focus {
  left: var(--sp-4);
  top: var(--sp-4);
  z-index: 100;
  background: var(--accent);
  color: var(--accent-text);
  padding: var(--sp-2) var(--sp-4);
  border-radius: var(--radius-pill);
  font-weight: 600;
  text-decoration: none;
}

:focus-visible {
  outline: 2.5px solid var(--accent);
  outline-offset: 2px;
}

/* App Shell: Floating detached sidebar + main canvas */
.shell {
  display: flex;
  min-height: 100vh;
  max-width: 1480px;
  margin: 0 auto;
  padding: var(--sp-4);
  gap: var(--sp-6);
}

.sidebar {
  width: 248px;
  flex-shrink: 0;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: var(--shadow);
  padding: var(--sp-5) var(--sp-4);
  display: flex;
  flex-direction: column;
  gap: var(--sp-5);
  position: sticky;
  top: var(--sp-4);
  height: calc(100vh - 32px);
  overflow-y: auto;
}

.brand-link {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  text-decoration: none;
  color: var(--text);
  font-weight: 700;
  font-size: var(--text-lg);
  letter-spacing: -0.02em;
  padding: var(--sp-1) var(--sp-2);
}
.brand-mark {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 34px;
  height: 34px;
  border-radius: 10px;
  overflow: hidden;
  flex-shrink: 0;
}
.brand-mark img {
  width: 32px;
  height: 32px;
  object-fit: contain;
}

.nav-group { display: flex; flex-direction: column; gap: var(--sp-1); }
.nav-label {
  font-size: var(--text-xs);
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  color: var(--muted);
  padding: var(--sp-2) var(--sp-3) var(--sp-1);
}

.nav-item {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  padding: 10px var(--sp-3);
  border-radius: var(--radius-md);
  border: 1px solid transparent;
  color: var(--muted);
  text-decoration: none;
  font-weight: 500;
  font-size: var(--text-sm);
  min-height: 42px;
  transition: background 0.15s ease, color 0.15s ease, border-color 0.15s ease;
}
.nav-item:hover {
  background: var(--surface-2);
  color: var(--text);
}
.nav-item[aria-current="page"], .nav-item.active {
  background: linear-gradient(90deg, color-mix(in srgb, var(--accent) 18%, transparent), color-mix(in srgb, var(--accent) 4%, transparent));
  border-color: color-mix(in srgb, var(--accent-fg) 18%, transparent);
  color: var(--accent-fg);
  font-weight: 600;
}
@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) .nav-item[aria-current="page"],
  :root:not([data-theme="light"]) .nav-item.active {
    background: linear-gradient(90deg, color-mix(in srgb, var(--accent) 34%, rgba(255, 255, 255, 0.08)), color-mix(in srgb, var(--accent) 8%, transparent) 88%, transparent);
    border-color: rgba(255, 255, 255, 0.12);
    color: var(--accent-fg);
  }
}
:root[data-theme="dark"] .nav-item[aria-current="page"],
:root[data-theme="dark"] .nav-item.active {
  background: linear-gradient(90deg, color-mix(in srgb, var(--accent) 34%, rgba(255, 255, 255, 0.08)), color-mix(in srgb, var(--accent) 8%, transparent) 88%, transparent);
  border-color: rgba(255, 255, 255, 0.12);
  color: var(--accent-fg);
}
.nav-item svg { width: 18px; height: 18px; flex-shrink: 0; }

.sidebar-foot {
  margin-top: auto;
  padding-top: var(--sp-4);
  border-top: 1px solid var(--border);
  display: flex;
  flex-direction: column;
  gap: var(--sp-2);
}

.main-col {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: var(--sp-5);
  padding-bottom: var(--sp-8);
}

/* Mobile topbar (hidden on desktop) */
.mobile-bar {
  display: none;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: var(--sp-3) var(--sp-4);
  box-shadow: var(--shadow);
}
.sidebar-backdrop { display: none; }
.sidebar-close { display: none; }

/* Page Header */
.page-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-4);
  padding-top: var(--sp-1);
}
.page-title {
  margin: 0;
  font-size: var(--text-2xl);
  font-weight: 700;
  letter-spacing: -0.025em;
  line-height: 1.2;
}
.page-sub {
  margin: var(--sp-1) 0 0;
  color: var(--muted);
  font-size: var(--text-sm);
}
.head-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--sp-2);
}

/* Buttons & Icon Buttons */
button, .btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: var(--sp-2);
  min-height: 40px;
  padding: 0 var(--sp-4);
  border-radius: var(--radius-pill);
  border: 1px solid var(--accent);
  background: var(--accent);
  color: var(--accent-text);
  font-family: inherit;
  font-size: var(--text-sm);
  font-weight: 600;
  cursor: pointer;
  text-decoration: none;
  white-space: nowrap;
  transition: transform 0.1s ease, opacity 0.15s ease, background 0.15s ease;
}
button:hover, .btn:hover { opacity: 0.92; }
button:active, .btn:active { transform: translateY(1px); }

button.secondary, .btn.secondary {
  background: var(--surface);
  color: var(--text);
  border-color: var(--border);
}
button.secondary:hover, .btn.secondary:hover {
  background: var(--surface-2);
}
button.danger, .btn.danger {
  background: var(--danger-soft);
  color: var(--danger);
  border-color: transparent;
}
button.sm, .btn.sm {
  min-height: 34px;
  padding: 0 var(--sp-3);
  font-size: var(--text-xs);
}
.icon-btn {
  width: 40px;
  height: 40px;
  min-height: 40px;
  padding: 0;
  border-radius: 50%;
  background: var(--surface);
  color: var(--text);
  border: 1px solid var(--border);
  box-shadow: var(--shadow);
}
.icon-btn:hover { background: var(--surface-2); }
.icon-btn svg { width: 18px; height: 18px; }

/* Cards & Grids */
.card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: var(--shadow);
  padding: var(--sp-5) var(--sp-6);
  min-width: 0;
  overflow-wrap: anywhere;
}
.card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  margin-bottom: var(--sp-4);
}
.card-title {
  margin: 0;
  font-size: var(--text-lg);
  font-weight: 600;
  letter-spacing: -0.01em;
}
.card-accent {
  background: linear-gradient(135deg, var(--accent), color-mix(in srgb, var(--accent) 78%, #000));
  color: #ffffff;
  border-color: transparent;
}
.card-accent .kpi-label, .card-accent .kpi-delta { color: rgba(255, 255, 255, 0.85); }
.card-accent .kpi-icon { background: rgba(255, 255, 255, 0.18); color: #ffffff; }

.grid-4 {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: var(--sp-4);
}
.grid-2 {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--sp-5);
}
.grid-dash {
  display: grid;
  grid-template-columns: minmax(0, 1.55fr) minmax(0, 1fr);
  gap: var(--sp-5);
}
.grid-cards {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(300px, 1fr));
  gap: var(--sp-4);
}

/* Dark Contrast Overview Card (from 2.png + 1.png) */
.overview-card {
  background:
    radial-gradient(circle at 86% 12%, color-mix(in srgb, var(--accent) 30%, transparent), transparent 56%),
    linear-gradient(145deg, var(--surface-contrast), color-mix(in srgb, var(--surface-contrast) 88%, var(--accent)));
  color: var(--text-contrast);
  border: 1px solid rgba(255, 255, 255, 0.08);
  border-radius: var(--radius);
  padding: var(--sp-5) var(--sp-6);
  box-shadow: var(--shadow-lg);
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  gap: var(--sp-4);
}
@media (prefers-color-scheme: dark) {
  :root:not([data-theme="light"]) .overview-card {
    background:
      radial-gradient(circle at 86% 14%, color-mix(in srgb, var(--accent) 38%, transparent), transparent 58%),
      radial-gradient(circle at 12% 96%, color-mix(in srgb, var(--accent-secondary) 14%, transparent), transparent 48%),
      linear-gradient(145deg, #1b1f2e, #12141c);
    border-color: color-mix(in srgb, var(--accent-fg) 26%, rgba(255, 255, 255, 0.1));
    box-shadow: 0 18px 42px -12px rgba(0, 0, 0, 0.72), inset 0 1px 0 rgba(255, 255, 255, 0.08);
  }
  :root:not([data-theme="light"]) .overview-tile {
    background: rgba(255, 255, 255, 0.05);
    border-color: rgba(255, 255, 255, 0.09);
  }
}
:root[data-theme="dark"] .overview-card {
  background:
    radial-gradient(circle at 86% 14%, color-mix(in srgb, var(--accent) 38%, transparent), transparent 58%),
    radial-gradient(circle at 12% 96%, color-mix(in srgb, var(--accent-secondary) 14%, transparent), transparent 48%),
    linear-gradient(145deg, #1b1f2e, #12141c);
  border-color: color-mix(in srgb, var(--accent-fg) 26%, rgba(255, 255, 255, 0.1));
  box-shadow: 0 18px 42px -12px rgba(0, 0, 0, 0.72), inset 0 1px 0 rgba(255, 255, 255, 0.08);
}
:root[data-theme="dark"] .overview-tile {
  background: rgba(255, 255, 255, 0.05);
  border-color: rgba(255, 255, 255, 0.09);
}
.overview-top {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
}
.overview-status {
  margin: 0;
  padding: var(--sp-2) 0;
  border-top: 1px solid rgba(255, 255, 255, 0.08);
  border-bottom: 1px solid rgba(255, 255, 255, 0.08);
  font-size: var(--text-sm);
  color: var(--muted-contrast);
}
.overview-tiles {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: var(--sp-3);
}
.overview-tile {
  background: var(--surface-contrast-tile);
  border: 1px solid rgba(255, 255, 255, 0.06);
  border-radius: var(--radius-md);
  padding: var(--sp-3) var(--sp-4);
}
.overview-tile-val {
  font-size: var(--text-xl);
  font-weight: 700;
  line-height: 1.2;
}
.overview-tile-lbl {
  font-size: var(--text-xs);
  color: var(--muted-contrast);
  margin-top: 2px;
}

/* KPI Stat Cards (from 4.png + 3.png) */
.kpi-card {
  display: flex;
  flex-direction: column;
  gap: var(--sp-3);
  padding: var(--sp-5);
}
.kpi-top {
  display: flex;
  align-items: center;
  justify-content: flex-start;
  gap: var(--sp-3);
}
.kpi-icon {
  width: 40px;
  height: 40px;
  border-radius: 50%;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  background: var(--accent-soft);
  color: var(--accent-fg);
  flex-shrink: 0;
}
.kpi-icon.ok { background: var(--success-soft); color: var(--success); }
.kpi-icon.warn { background: var(--warning-soft); color: var(--warning); }
.kpi-icon.bad { background: var(--danger-soft); color: var(--danger); }
.kpi-icon svg { width: 19px; height: 19px; }
.kpi-label {
  font-size: var(--text-sm);
  font-weight: 600;
  color: var(--muted);
}
.kpi-row {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: var(--sp-2);
}
.kpi-val {
  font-size: 2rem;
  font-weight: 700;
  letter-spacing: -0.025em;
  line-height: 1.1;
}
.kpi-delta {
  font-size: var(--text-xs);
  color: var(--muted);
  margin-top: var(--sp-1);
}
.spark { width: 72px; height: 28px; flex-shrink: 0; }

/* Segmented Pill Tabs (from 1.png) */
.seg-tabs {
  display: inline-flex;
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: var(--radius-pill);
  padding: 3px;
  gap: 2px;
}
.seg-tab {
  min-height: 30px;
  padding: 0 12px;
  border-radius: var(--radius-pill);
  border: none;
  background: transparent;
  color: var(--muted);
  font-size: var(--text-xs);
  font-weight: 600;
}
.seg-tab:hover { color: var(--text); opacity: 1; }
.seg-tab[aria-selected="true"] {
  background: var(--surface);
  color: var(--text);
  box-shadow: 0 1px 4px rgba(0, 0, 0, 0.08);
}

/* Agent Horizontal Tabs */
.tabs {
  display: flex;
  flex-wrap: wrap;
  gap: var(--sp-2);
  border-bottom: 1px solid var(--border);
  padding-bottom: var(--sp-3);
}
.tab {
  display: inline-flex;
  align-items: center;
  min-height: 36px;
  padding: 0 var(--sp-4);
  border-radius: var(--radius-pill);
  font-size: var(--text-sm);
  font-weight: 500;
  color: var(--muted);
  text-decoration: none;
  background: transparent;
  border: 1px solid transparent;
}
.tab:hover { background: var(--surface); color: var(--text); }
.tab[aria-current="page"] {
  background: var(--surface);
  color: var(--accent-fg);
  border-color: var(--border);
  font-weight: 600;
  box-shadow: var(--shadow);
}

/* Pills & Status Badges */
.pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 3px 10px;
  border-radius: var(--radius-pill);
  font-size: var(--text-xs);
  font-weight: 600;
  background: var(--accent-soft);
  color: var(--accent-fg);
  white-space: nowrap;
}
.pill.ok { background: var(--success-soft); color: var(--success); }
.pill.warn { background: var(--warning-soft); color: var(--warning); }
.pill.bad { background: var(--danger-soft); color: var(--danger); }
.pill.neutral { background: var(--surface-2); color: var(--muted); border: 1px solid var(--border); }
.pill-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
}

/* Search & Filter Toolbar (from 4.png + 3.png) */
.toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  margin-bottom: var(--sp-4);
}
.search-wrap {
  position: relative;
  flex: 1 1 240px;
  max-width: 380px;
}
.search-wrap svg {
  position: absolute;
  left: 14px;
  top: 50%;
  transform: translateY(-50%);
  width: 16px;
  height: 16px;
  color: var(--muted);
  pointer-events: none;
}
.search-wrap input.search-input {
  width: 100%;
  min-height: 40px;
  padding: 0 var(--sp-4) 0 42px;
  border-radius: var(--radius-pill);
  border: 1px solid var(--border);
  background: var(--surface-2);
  color: var(--text);
  font: inherit;
  font-size: var(--text-sm);
}
.filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--sp-2);
}
.filter-select {
  min-height: 40px;
  padding: 0 var(--sp-4);
  border-radius: var(--radius-pill);
  border: 1px solid var(--border);
  background: var(--surface-2);
  color: var(--text);
  font: inherit;
  font-size: var(--text-sm);
  width: auto;
}

/* Data Table (from 4.png) + Responsive Stacked Cards */
.table-wrap { width: 100%; overflow-x: auto; }
table.data-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--text-sm);
}
.data-table th {
  text-align: left;
  font-size: var(--text-xs);
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  color: var(--muted);
  padding: var(--sp-3) var(--sp-3);
  border-bottom: 1px solid var(--border);
  background: var(--surface-2);
}
.data-table th:first-child { border-radius: var(--radius-sm) 0 0 var(--radius-sm); }
.data-table th:last-child { border-radius: 0 var(--radius-sm) var(--radius-sm) 0; text-align: right; }
.data-table td {
  padding: var(--sp-3);
  border-bottom: 1px solid var(--border);
  vertical-align: middle;
}
.data-table tbody tr:last-child td { border-bottom: none; }
.data-table tbody tr:hover { background: var(--surface-2); }
.data-table td.num, .data-table td.actions-cell { text-align: right; }

.avatar {
  width: 34px;
  height: 34px;
  border-radius: 50%;
  background: var(--accent-soft);
  border: 1px solid color-mix(in srgb, var(--accent-fg) 22%, transparent);
  color: var(--accent-fg);
  font-weight: 700;
  font-size: var(--text-xs);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  text-transform: uppercase;
  flex-shrink: 0;
}
.entity-cell { display: flex; align-items: center; gap: var(--sp-3); }
.entity-name { font-weight: 600; color: var(--text); text-decoration: none; }
.entity-sub { font-size: var(--text-xs); color: var(--muted); font-family: var(--mono); }

/* Row Action Menu */
.menu-wrap {
  position: relative;
  display: inline-flex;
  align-items: center;
  gap: var(--sp-2);
  vertical-align: middle;
}
.menu-pop {
  display: none;
  position: absolute;
  right: 0;
  top: calc(100% + 4px);
  min-width: 170px;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius-md);
  box-shadow: var(--shadow-lg);
  padding: var(--sp-1);
  z-index: 30;
  text-align: left;
}
.menu-wrap.open .menu-pop { display: block; }
.menu-item {
  display: block;
  width: 100%;
  text-align: left;
  padding: 8px 12px;
  border-radius: var(--radius-sm);
  border: none;
  background: transparent;
  color: var(--text);
  font-size: var(--text-sm);
  font-weight: 500;
  text-decoration: none;
  cursor: pointer;
  min-height: 36px;
}
.menu-item:hover { background: var(--surface-2); opacity: 1; }

/* Pagination */
.pager {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  margin-top: var(--sp-4);
  padding-top: var(--sp-3);
  border-top: 1px solid var(--border);
  font-size: var(--text-xs);
  color: var(--muted);
}
.pager-btns { display: flex; gap: var(--sp-1); }
.pager-btns[hidden] { display: none; }

/* Dashed Add New Card (from 2.png) */
.dashed-card {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: var(--sp-2);
  min-height: 120px;
  border: 2px dashed var(--border);
  border-radius: var(--radius);
  background: transparent;
  color: var(--muted);
  text-decoration: none;
  font-weight: 600;
  font-size: var(--text-sm);
  padding: var(--sp-5);
  transition: border-color 0.15s ease, color 0.15s ease, background 0.15s ease;
}
.dashed-card:hover {
  border-color: var(--accent-fg);
  color: var(--accent-fg);
  background: var(--accent-soft);
}

/* Usage Chart & Tooltip (from 1.png) */
.chart-box { position: relative; width: 100%; }
.chart-svg { width: 100%; height: 220px; display: block; overflow: visible; }
.chart-grid { stroke: var(--border); stroke-dasharray: 3 3; }
.chart-label { fill: var(--muted); font-size: 11px; font-family: var(--font); }
.chart-line { fill: none; stroke: var(--accent); stroke-width: 2.5; stroke-linecap: round; stroke-linejoin: round; }
.chart-dot { fill: var(--surface); stroke: var(--accent); stroke-width: 2.5; cursor: pointer; transition: r 0.12s ease; }
.chart-dot:hover, .chart-dot:focus { r: 6; fill: var(--accent); }
.chart-tooltip {
  position: absolute;
  pointer-events: none;
  background: var(--surface-contrast);
  color: var(--text-contrast);
  border: 1px solid rgba(255, 255, 255, 0.12);
  border-radius: var(--radius-sm);
  padding: 6px 10px;
  font-size: var(--text-xs);
  box-shadow: var(--shadow-lg);
  transform: translate(-50%, -115%);
  white-space: nowrap;
  z-index: 10;
}
.chart-tooltip[hidden] { display: none; }

/* Lists & Empty States */
.clean-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: var(--sp-3); }
.list-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  padding: var(--sp-3);
  border-radius: var(--radius-md);
  background: var(--surface-2);
}
.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: var(--sp-2);
  text-align: center;
  padding: var(--sp-6) var(--sp-4);
  color: var(--muted);
  font-size: var(--text-sm);
  margin: 0;
}
.empty-icon {
  width: 40px;
  height: 40px;
  border-radius: 50%;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  background: var(--surface-2);
  border: 1px solid var(--border);
  color: var(--muted);
}
.empty-icon svg { width: 18px; height: 18px; }
.empty-title { color: var(--text); font-weight: 500; }
.empty-hint { font-size: var(--text-xs); color: var(--muted); max-width: 36ch; }
.chart-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: var(--sp-2);
  text-align: center;
  padding: var(--sp-3) var(--sp-2);
  color: var(--muted);
  font-size: var(--text-sm);
}
.chart-empty-svg { width: 100%; height: 112px; display: block; opacity: 0.7; }

/* Forms */
label { display: block; font-weight: 600; font-size: var(--text-sm); margin: var(--sp-3) 0 var(--sp-1); }
input:not([type="checkbox"]), textarea, select {
  width: 100%;
  min-height: 42px;
  padding: 8px var(--sp-3);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  font: inherit;
  font-size: var(--text-sm);
  background: var(--surface-2);
  color: var(--text);
}
.check {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  min-height: 38px;
  margin: var(--sp-2) 0;
  font-weight: 500;
}
.check input { width: 18px; height: 18px; accent-color: var(--accent); }
.actions { display: flex; flex-wrap: wrap; gap: var(--sp-2); margin-top: var(--sp-4); }
.narrow { max-width: 40rem; }

/* Alerts */
.alert {
  padding: var(--sp-3) var(--sp-4);
  border-radius: var(--radius-md);
  margin-bottom: var(--sp-4);
  background: var(--danger-soft);
  color: var(--danger);
  font-size: var(--text-sm);
  font-weight: 500;
}
.alert.ok { background: var(--success-soft); color: var(--success); }

/* Login Page */
.login-wrap {
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: var(--sp-5);
  position: relative;
}
.login-card {
  width: 100%;
  max-width: 420px;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: var(--shadow-lg);
  padding: var(--sp-8) var(--sp-6);
}
.login-brand {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  margin-bottom: var(--sp-5);
  font-weight: 700;
  font-size: var(--text-xl);
}
.login-theme { position: absolute; top: var(--sp-5); right: var(--sp-5); }

.muted { color: var(--muted); font-size: var(--text-sm); }
.mono { font-family: var(--mono); }

/* Responsive <= 1080px */
@media (max-width: 1080px) {
  .grid-4 { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .grid-dash { grid-template-columns: 1fr; }
  .grid-2 { grid-template-columns: 1fr; }
}

/* Responsive <= 820px (Mobile / 390px) */
@media (max-width: 820px) {
  .shell { flex-direction: column; padding: var(--sp-3); gap: var(--sp-4); }
  .mobile-bar { display: flex; }
  .sidebar {
    position: fixed;
    left: var(--sp-3);
    top: var(--sp-3);
    bottom: var(--sp-3);
    height: auto;
    z-index: 60;
    transform: translateX(-115%);
    transition: transform 0.2s ease;
  }
  .shell.nav-open .sidebar { transform: translateX(0); }
  .shell.nav-open .sidebar-backdrop {
    display: block;
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.45);
    z-index: 50;
  }
  .sidebar-close { display: inline-flex; margin-left: auto; }
  .grid-4 { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: var(--sp-3); }
  .kpi-card { padding: var(--sp-4); }
  .overview-tiles { grid-template-columns: repeat(3, minmax(0, 1fr)); }
  .card { padding: var(--sp-4); border-radius: 18px; }

  /* Stacked cards for data tables on 390px */
  .data-table thead { display: none; }
  .data-table, .data-table tbody, .data-table tr, .data-table td { display: block; width: 100%; }
  .data-table tr {
    background: var(--surface-2);
    border: 1px solid var(--border);
    border-radius: var(--radius-md);
    padding: var(--sp-3);
    margin-bottom: var(--sp-3);
  }
  .data-table td {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--sp-2);
    border-bottom: 1px solid var(--border);
    padding: var(--sp-2) 0;
    text-align: right;
  }
  .data-table td:last-child { border-bottom: none; }
  .data-table td::before {
    content: attr(data-label);
    font-size: var(--text-xs);
    font-weight: 600;
    color: var(--muted);
    text-align: left;
  }
  .data-table td[data-label=""]::before { display: none; }
}

/* Responsive <= 420px (Compact Mobile) */
@media (max-width: 420px) {
  .kpi-top { gap: var(--sp-2); }
  .kpi-icon { width: 32px; height: 32px; }
  .kpi-icon svg { width: 16px; height: 16px; }
  .kpi-label { font-size: var(--text-xs); line-height: 1.25; }
}
`

const panelJS = `(function () {
  var root = document.documentElement;
  var key = 'whosqu_theme';
  function preferred() {
    try {
      var saved = localStorage.getItem(key);
      if (saved === 'light' || saved === 'dark') return saved;
    } catch (e) {}
    return window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  }
  function applyTheme(t) {
    root.setAttribute('data-theme', t);
    var btns = document.querySelectorAll('[data-theme-toggle]');
    for (var i = 0; i < btns.length; i++) {
      btns[i].setAttribute('aria-pressed', t === 'dark' ? 'true' : 'false');
      var lbl = btns[i].querySelector('[data-theme-label]');
      if (lbl) lbl.textContent = t === 'dark' ? 'Light mode' : 'Dark mode';
    }
  }
  applyTheme(preferred());

  document.addEventListener('DOMContentLoaded', function () {
    applyTheme(preferred());

    document.addEventListener('click', function (e) {
      var tbtn = e.target.closest('[data-theme-toggle]');
      if (tbtn) {
        var next = root.getAttribute('data-theme') === 'dark' ? 'light' : 'dark';
        try { localStorage.setItem(key, next); } catch (err) {}
        applyTheme(next);
        return;
      }

      var shell = document.querySelector('.shell');
      if (shell && e.target.closest('[data-nav-toggle]')) {
        shell.classList.add('nav-open');
        var closeBtn = shell.querySelector('[data-nav-close]');
        if (closeBtn) closeBtn.focus();
        return;
      }
      if (shell && (e.target.closest('[data-nav-close]') || e.target.classList.contains('sidebar-backdrop'))) {
        shell.classList.remove('nav-open');
        return;
      }

      var rtab = e.target.closest('[data-range]');
      if (rtab) {
        var range = rtab.getAttribute('data-range');
        var box = rtab.closest('[data-chart-card]');
        if (box) {
          var tabs = box.querySelectorAll('[data-range]');
          for (var i = 0; i < tabs.length; i++) {
            tabs[i].setAttribute('aria-selected', tabs[i] === rtab ? 'true' : 'false');
          }
          var panels = box.querySelectorAll('[data-range-panel]');
          for (var j = 0; j < panels.length; j++) {
            panels[j].hidden = panels[j].getAttribute('data-range-panel') !== range;
          }
        }
        return;
      }

      var mbtn = e.target.closest('[data-menu-btn]');
      var wraps = document.querySelectorAll('.menu-wrap.open');
      for (var k = 0; k < wraps.length; k++) {
        if (!mbtn || !wraps[k].contains(mbtn)) {
          wraps[k].classList.remove('open');
          var b = wraps[k].querySelector('[data-menu-btn]');
          if (b) b.setAttribute('aria-expanded', 'false');
        }
      }
      if (mbtn) {
        var wrap = mbtn.closest('.menu-wrap');
        var open = wrap.classList.toggle('open');
        mbtn.setAttribute('aria-expanded', open ? 'true' : 'false');
      }
    });

    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape') {
        var shell = document.querySelector('.shell.nav-open');
        if (shell) shell.classList.remove('nav-open');
        var wraps = document.querySelectorAll('.menu-wrap.open');
        for (var i = 0; i < wraps.length; i++) {
          wraps[i].classList.remove('open');
          var b = wraps[i].querySelector('[data-menu-btn]');
          if (b) b.setAttribute('aria-expanded', 'false');
        }
      }
    });

    // Chart hover/focus tooltips
    var boxes = document.querySelectorAll('.chart-box');
    for (var b = 0; b < boxes.length; b++) {
      (function (box) {
        var tip = box.querySelector('.chart-tooltip');
        if (!tip) return;
        function showTip(pt) {
          tip.textContent = pt.getAttribute('data-label') + ' · ' + pt.getAttribute('data-value');
          tip.style.left = pt.getAttribute('data-x') + '%';
          tip.style.top = pt.getAttribute('data-y') + '%';
          tip.hidden = false;
        }
        function hideTip() { tip.hidden = true; }
        box.addEventListener('mouseover', function (e) {
          var pt = e.target.closest('[data-point]');
          if (pt) showTip(pt);
        });
        box.addEventListener('mouseout', function (e) {
          if (e.target.closest('[data-point]')) hideTip();
        });
        box.addEventListener('focusin', function (e) {
          var pt = e.target.closest('[data-point]');
          if (pt) showTip(pt);
        });
        box.addEventListener('focusout', function (e) {
          if (e.target.closest('[data-point]')) hideTip();
        });
      })(boxes[b]);
    }

    // Table search + filters + pagination
    var tables = document.querySelectorAll('[data-filter-scope]');
    for (var t = 0; t < tables.length; t++) {
      (function (scope) {
        var search = scope.querySelector('[data-search]');
        var filters = scope.querySelectorAll('[data-filter]');
        var rows = Array.prototype.slice.call(scope.querySelectorAll('[data-row]'));
        var info = scope.querySelector('[data-page-info]');
        var btns = scope.querySelector('.pager-btns');
        var prev = scope.querySelector('[data-page-prev]');
        var next = scope.querySelector('[data-page-next]');
        var page = 1;
        var pageSize = 10;

        function apply() {
          var q = search ? search.value.trim().toLowerCase() : '';
          var activeFilters = [];
          for (var i = 0; i < filters.length; i++) {
            var val = filters[i].value;
            if (val) activeFilters.push({ key: filters[i].getAttribute('data-filter'), val: val.toLowerCase() });
          }
          var matched = [];
          for (var r = 0; r < rows.length; r++) {
            var row = rows[r];
            var text = (row.getAttribute('data-text') || row.textContent || '').toLowerCase();
            var ok = !q || text.indexOf(q) !== -1;
            for (var f = 0; ok && f < activeFilters.length; f++) {
              var rv = (row.getAttribute('data-' + activeFilters[f].key) || '').toLowerCase();
              if (rv !== activeFilters[f].val) ok = false;
            }
            if (ok) matched.push(row);
          }
          var totalPages = Math.max(1, Math.ceil(matched.length / pageSize));
          if (page > totalPages) page = totalPages;
          var start = (page - 1) * pageSize;
          var end = start + pageSize;
          for (var j = 0; j < rows.length; j++) rows[j].hidden = true;
          for (var m = start; m < matched.length && m < end; m++) matched[m].hidden = false;
          if (info) {
            info.textContent = matched.length === 0
              ? 'Showing 0 of 0'
              : 'Showing ' + (start + 1) + '–' + Math.min(end, matched.length) + ' of ' + matched.length;
          }
          if (btns) btns.hidden = totalPages <= 1;
          if (prev) prev.disabled = page <= 1;
          if (next) next.disabled = page >= totalPages;
        }

        if (search) search.addEventListener('input', function () { page = 1; apply(); });
        for (var i = 0; i < filters.length; i++) {
          filters[i].addEventListener('change', function () { page = 1; apply(); });
        }
        if (prev) prev.addEventListener('click', function () { if (page > 1) { page--; apply(); } });
        if (next) next.addEventListener('click', function () { page++; apply(); });
        apply();
      })(tables[t]);
    }
  });
})();
`

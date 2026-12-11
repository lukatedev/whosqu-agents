package panel

// configCSS styles the configuration screens (policy, WhatsApp, devices, keys,
// approvals) and the usage bar. It only uses the tokens of panelCSS. Sections
// are open and separated by hairlines; there are no nested cards.
const configCSS = `
.sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  margin: -1px;
  padding: 0;
  overflow: hidden;
  clip: rect(0 0 0 0);
  white-space: nowrap;
  border: 0;
}

.cfg { display: flex; flex-direction: column; max-width: 920px; min-width: 0; }
.cfg-section { padding: var(--sp-6) 0; border-top: 1px solid var(--border); min-width: 0; }
.cfg > .cfg-section:first-child, .cfg > form > .cfg-section:first-of-type { border-top: 0; padding-top: var(--sp-2); }
.cfg h2 { margin: 0 0 var(--sp-2); font-size: var(--text-lg); font-weight: 700; letter-spacing: -0.01em; }
.cfg p { margin: 0 0 var(--sp-3); }
.cfg .hint { color: var(--muted); font-size: var(--text-sm); }
.cfg label { display: block; margin: var(--sp-4) 0 var(--sp-1); font-size: var(--text-sm); font-weight: 600; }
.cfg label.check { display: flex; align-items: flex-start; gap: var(--sp-3); min-height: 44px; padding: var(--sp-2) 0; font-weight: 500; }
.cfg label.check input { flex: 0 0 auto; width: 22px; height: 22px; margin: 0; }
.cfg input[type="text"], .cfg input[type="password"], .cfg select, .cfg textarea {
  width: 100%;
  max-width: 100%;
  min-height: 44px;
  padding: var(--sp-2) var(--sp-3);
  font: inherit;
  color: var(--text);
  background: var(--surface);
  border: 1px solid var(--muted);
  border-radius: var(--radius-sm);
}
.cfg input[type="text"], .cfg input[type="password"], .cfg select { max-width: 30rem; }
.cfg textarea.code { font-family: var(--mono); font-size: var(--text-sm); line-height: 1.5; resize: vertical; white-space: pre; overflow: auto; tab-size: 2; }
.cfg button, .cfg .btn { min-height: 44px; }
.cfg [aria-invalid="true"] { border-color: var(--danger); border-width: 2px; }
.cfg fieldset { margin: var(--sp-4) 0 0; padding: 0; border: 0; min-width: 0; }
.cfg legend { padding: 0; font-size: var(--text-sm); font-weight: 600; }
.cfg .actions { display: flex; flex-wrap: wrap; align-items: center; gap: var(--sp-3); margin-top: var(--sp-4); }
.cfg .row-form { display: flex; flex-wrap: wrap; align-items: flex-end; gap: var(--sp-3); }
.cfg .row-form .grow { flex: 1 1 14rem; max-width: 30rem; min-width: 0; }
.cfg .row-form label { margin-top: 0; }
.cfg .plain-form { margin: 0; }

.field-error { margin: var(--sp-2) 0 0; color: var(--danger); font-size: var(--text-sm); font-weight: 600; overflow-wrap: anywhere; }
.state-ok { color: var(--success); font-weight: 600; }
.state-warn { color: var(--warning); font-weight: 600; }
.state-bad { color: var(--danger); font-weight: 600; }

.cfg dl.result { margin: var(--sp-4) 0 0; }
.cfg dl.result > div { display: flex; flex-wrap: wrap; gap: var(--sp-1) var(--sp-4); padding: var(--sp-2) 0; border-top: 1px solid var(--border); }
.cfg dl.result dt { flex: 0 0 7rem; color: var(--muted); font-size: var(--text-sm); font-weight: 600; }
.cfg dl.result dd { flex: 1 1 12rem; margin: 0; min-width: 0; overflow-wrap: anywhere; }

.cfg ul.rows { list-style: none; margin: 0; padding: 0; }
.cfg .row-item { padding: var(--sp-4) 0; border-top: 1px solid var(--border); }
.cfg .row-item:first-child { border-top: 0; padding-top: 0; }
.cfg .row-head { display: flex; flex-wrap: wrap; justify-content: space-between; gap: var(--sp-2); margin-bottom: var(--sp-2); }

.flat-table { width: 100%; border-collapse: collapse; }
.flat-table th { padding: var(--sp-2) var(--sp-3) var(--sp-2) 0; text-align: left; color: var(--muted); font-size: var(--text-xs); font-weight: 600; text-transform: uppercase; letter-spacing: 0.05em; border-bottom: 1px solid var(--border); }
.flat-table td { padding: var(--sp-3) var(--sp-3) var(--sp-3) 0; vertical-align: middle; border-bottom: 1px solid var(--border); overflow-wrap: normal; }
.flat-table td.wrap { overflow-wrap: anywhere; }
.flat-table .nw { white-space: nowrap; }
.flat-table td .actions { margin-top: 0; }
.flat-table td .plain-form { margin: 0; }
.flat-table td:last-child, .flat-table th:last-child { padding-right: 0; }

.qr { display: block; width: min(100%, 320px); height: auto; margin: var(--sp-3) 0; background: #ffffff; border: 1px solid var(--border); image-rendering: pixelated; }
.pairing-code code { display: inline-block; padding: var(--sp-2) 0; font-family: var(--mono); font-size: var(--text-2xl); font-weight: 700; letter-spacing: 0.12em; overflow-wrap: anywhere; }

input[readonly], textarea[readonly], select:disabled { background: transparent; border-style: dashed; color: var(--muted); }
.grid-dash > .card:only-child { grid-column: 1 / -1; }
.grid-4:not(:has(*)) { display: none; }

.usage { min-width: 0; }
.usage-line { margin: var(--sp-2) 0; font-size: var(--text-base); }
.usage-note { margin: var(--sp-1) 0 0; color: var(--muted); font-size: var(--text-sm); }
.usage-cell { flex: 1 1 12rem; min-width: 0; }
progress.meter { appearance: none; -webkit-appearance: none; display: block; width: 100%; height: 12px; border: 0; border-radius: 6px; background: var(--border); overflow: hidden; }
progress.meter::-webkit-progress-bar { background: var(--border); }
progress.meter::-webkit-progress-value { background: var(--accent-fg); }
progress.meter::-moz-progress-bar { background: var(--accent-fg); }

@media (max-width: 820px) {
  .flat-table thead { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); }
  .flat-table, .flat-table tbody, .flat-table tr, .flat-table td { display: block; width: 100%; }
  .flat-table tr { padding: var(--sp-3) 0; border-bottom: 1px solid var(--border); }
  .flat-table td { display: flex; justify-content: space-between; gap: var(--sp-4); padding: var(--sp-1) 0; border: 0; text-align: right; }
  .flat-table td::before { content: attr(data-label); flex: 0 0 6.5rem; color: var(--muted); font-size: var(--text-xs); font-weight: 600; text-align: left; }
  .flat-table td .nw:first-of-type { margin-left: auto; }
  .flat-table td .nw + .nw { margin-left: calc(var(--sp-2) - var(--sp-4)); }
  .cfg dl.result dt { flex-basis: 100%; }
}

@media (prefers-reduced-motion: reduce) {
  *, *::before, *::after { animation: none !important; transition: none !important; scroll-behavior: auto !important; }
}
`

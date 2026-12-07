# Evidence for nwverse/persona#25169

Real headless-Chromium captures of a long code block scrolled to its middle on mock data,
before (base main 22c3d2e2fd) and after the fix.

- `shots/after/` — fixed branch: the code head / Copy affordance stays pinned to the scroll area top.
- `shots/before/` — base code: the head is trapped by `overflow-hidden` fold/card boxes or scrolls
  away with the hand-written views; the to-do detail `--sticky-top` stays the one-row height when the bar wraps.

Naming: `<width>-<theme>-<surface>.png`, widths 1280 and 390, themes light and dark.
Surfaces: `fold` (shared Collapse + CodeBlock), `kbcard` (knowledge Card), `gitpr` (session PRView
PRSection review thread), `mermaid` (Mermaid source strip), `codeview` (extension CodeView title bar),
`history` (Inbox history Raw), `todod` (to-do detail wrapped actions bar).

Captured with Playwright 1.65 + Chromium 1254 at deviceScaleFactor 2.

# Bug: OSC-11 background query from a hex/TrueColor TUI (Hermes) goes unanswered when it arrives before the terminal component mounts

## Symptom
Reported against the light-mode pass of UAT (issue #78): in a light-mode
PairAdmin window, a TUI that themes itself in hex colours — `hermes --tui`, an
Ink/Node app that converts its hex palette to TrueColor or 256-colour escapes —
still paints its **dark** palette, so its dimmed/secondary text (grey on white)
is unreadable. The 16-slot ANSI palette fix from the earlier light-mode work
does not help here: it remaps `theme.ansi[0..15]`, and a TrueColor/hex TUI never
uses those slots.

The documented durable fix for this class of problem is the terminal's own
**OSC 11 background query round trip**: the TUI asks `ESC ] 11 ; ? BEL` at
startup and picks light or dark from the answer the terminal sends back. If that
answer never arrives, the TUI stays dark no matter what PairAdmin's palette is.

## Where
- `frontend/src/components/terminal/TerminalPreview.tsx` — PTY output →
  `term.write`, and `term.onData` → `WriteInput`.
- `services/pty_service.go` — `pumpPTYOutput` (local PTY), the `pty:output`
  emission path, and the new `emitOutput`/`AttachTerminal`.

## What was verified working before this fix (so the fix targets the real break)
Each link of the chain was tested directly rather than assumed, using the
**real** `@xterm/xterm` 6.0.0 that the app ships (the existing
`TerminalPreview.test.tsx` mocks xterm with a `FakeTerminal` that cannot answer
queries, so it could never have shown this):

1. **xterm.js answers the query** — writing `ESC ] 11 ; ? BEL` into a real
   `Terminal` themed with `LIGHT_XTERM_THEME` produces
   `ESC ] 11 ; rgb:ffff/ffff/ffff ESC \` on `term.onData`, and the dark theme
   produces `rgb:0d0d/0d0d/0d0d`. It only answers once the terminal is
   `open()`ed, which the component does before it subscribes.
2. **The component forwards it** — driving the real component with a
   `pty:output` event carrying the query makes it call
   `WriteInput(tabId, "\x1b]11;rgb:ffff/ffff/ffff\x1b\\")` in light mode and
   the `0d0d0d` reply in dark mode, both at mount and across a runtime theme
   toggle (the `MutationObserver` on `<html class="dark">` refreshes
   `term.options.theme`, and xterm.js's colour report follows it).
3. **The Go input path is unfiltered** — `WriteInput` writes the bytes straight
   to `ptmx`/ConPTY/SSH stdin, no escape stripping to drop the reply.
4. **The tool's parser accepts the reply** — Hermes's own
   `ui-tui/packages/hermes-ink/src/ink/osc-response-chain.test.ts` carries a
   table case for `ESC ] 11 ; rgb:ffff/ffff/ffff ESC \` (ST-terminated, which is
   the form xterm.js emits) alongside the BEL-terminated one.
5. Not a factor: the tool distrusts only a **pure `#000000`** answer (its
   "xterm.js host with no terminal background set" heuristic). PairAdmin's
   themes report `#ffffff` / `#0d0d0d`, so a delivered answer is trusted.

So the reply path is sound — **the failure is on the query side**.

## Root cause
`pumpPTYOutput` emitted `pty:output` fire-and-forget, and **Wails events are not
replayed to late subscribers**. The frontend only subscribes once
`TerminalPreview` mounts, but the PTY is already running by then:
`NewTerminalDialog.tsx` does `await OpenNewTerminal(id)` and only adds the tab to
the store afterwards, so React mounts (and subscribes) strictly *after* the
shell has started producing output.

Anything emitted in that window is lost permanently. Two consequences:

- Every new tab loses its first output (typically the shell prompt).
- A tool that queries the terminal at startup loses the query itself. xterm.js
  can only answer a query it parsed, and Hermes's querier never times out (its
  own source comment: *"if any segment drops the reply, detection dies
  silently because the querier never times out"*) — so the missing answer is
  indistinguishable from "this terminal has no opinion", and the TUI keeps its
  dark palette on a light terminal.

## Fix
Buffer terminal output per tab until the frontend says a terminal is listening,
and hand the buffer over in that call.

- `services/pty_service.go`: `ptySession` gains `attached`/`pending`;
  `emitOutput` is now the single funnel for all five `pty:output` emit sites
  (local PTY, ConPTY, WinRM ×2, SSH). While a session has not attached it
  appends to a bounded (64 KiB, newest-kept) buffer instead of emitting; the new
  exported `AttachTerminal(tabId)` marks the session attached, returns the
  buffered bytes exactly once, and clears them. Output for an unknown tab is
  still emitted, so nothing else changes behaviour.
- `TerminalPreview.tsx`: for push-based tabs, subscribe first, **hold** incoming
  chunks, call `AttachTerminal`, write the replayed buffer, then release the
  held chunks in order. Holding is what keeps the stream ordered — a chunk that
  arrives while the attach call is in flight must not jump ahead of the replay
  it might be the continuation of. A failed attach releases the held chunks and
  streams on (worst case: the old behaviour, rather than a frozen pane).
- `frontend/wailsjs/go/services/PTYService.{js,d.ts}`: the `AttachTerminal`
  binding (byte-identical to `wails generate module` output).

This deliberately does **not** try to re-answer terminal queries in PairAdmin's
own code: xterm.js already answers them correctly from the live theme, and a
second responder would double-reply to every query. The only thing missing was
delivering the query.

## Verification done
- **Regression tests that fail without the fix** (all inline-commented with the
  production deletion that reddens them, per AGENTS.md §5):
  - `services/pty_attach_test.go` (7 tests): buffered-not-emitted before attach,
    replay handed over exactly once, drain-on-attach behaviour, bounded buffer
    keeping the newest bytes, per-tab isolation, unknown tab still emits,
    `appendBounded` edge cases.
  - `frontend/.../TerminalPreview.osc11.test.tsx` (6 tests) driving the **real**
    xterm.js: light reply, dark reply, a query that exists **only** in the
    replayed buffer is answered, a query arriving mid-handshake is answered,
    replay-before-held-chunks ordering (asserted behaviourally: the query is
    split across the boundary, so it only parses if the order is right), and
    `windows:` tabs are not attached.
- **Mutation checks — 7 mutants, 7 caught, each by the intended test**: Go
  (emit immediately; attach without clearing; unbounded buffer) → 3/3 red;
  frontend (drop the replay; release held chunks before the replay; no hold;
  no attach call) → 4/4 red. Go mutants were re-run after a first attempt was
  rejected for failing to *compile* rather than failing an assertion.
- **Existing tests updated, not weakened**: four SSH/tmux tests asserted on
  echoed output that is now buffered; they now attach the way the frontend does
  and search replay + events. The negative one (`UseTmux=false` → no tmux
  command) would otherwise have passed *vacuously*; it now sees the output and
  is a real guard.
- **Suites**: `go test ./services/... -count=1` ok; frontend `vitest run`
  50 files / 529 tests pass (master baseline: 49 / 523; no pre-existing
  failures either side). `go build ./...`, `npm run build` (tsc + vite),
  `gofmt` on touched files and `go vet ./services/...` clean.
- **Race**: `go test ./services/ -race` on the new/edited tests is clean. The
  package-wide `-race` failures are pre-existing and unrelated
  (`llm_service_test.go`'s mock and `scanner/probe_hostname_test.go`'s cleanup
  handler — both reproduce on master, neither file touched here).

## Suggested follow-up for the implementer
- **The residual is upstream, in Hermes.** If the round trip now completes but
  the TUI still renders dark, check its cached boot pin: `themeBoot.ts` seeds
  `HERMES_TUI_THEME` from `tui-theme-boot.json`'s `mode`, and `detectLightMode`
  returns early on that variable *before* it looks at `HERMES_TUI_BACKGROUND`
  (the live OSC-11 value). A cache written while the terminal was dark can
  therefore outrank a correct live light answer, which contradicts that file's
  own docstring ("the cache is a hint, never an authority").
- **Windows native-console tabs can never complete this round trip**: they are
  pull-based (`GetWindowsContent` returns rendered console *text*), so no
  escape sequence — query or reply — passes between the app and the tool. If
  light-mode TUIs on Windows native consoles matter, that path needs a real
  ConPTY or an explicit background signal (e.g. `COLORFGBG` in the spawned
  environment) rather than buffer replay.
- The same 64 KiB buffer now also removes the "first prompt missing on a new
  tab" wart; worth a manual smoke check that no tab shows doubled output
  (the replay/hold split is covered by tests, but a real PTY is the real PTY).

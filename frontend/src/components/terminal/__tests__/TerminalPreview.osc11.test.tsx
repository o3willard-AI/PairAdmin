import { describe, it, expect, vi, beforeAll, beforeEach } from "vitest";
import { render, act } from "@testing-library/react";
import { Terminal } from "@xterm/xterm";
import { installRealXtermPolyfills } from "./realXtermEnv";

// The OSC-11 background round-trip, end to end inside the frontend.
//
// Issue #78: a TUI that themes in hex/TrueColor (Ink, chalk) asks the
// terminal for its background at startup (`ESC ] 11 ; ? BEL`) and picks its
// light or dark palette from the answer. xterm.js answers that query with the
// colour from its own theme object — but ONLY if it actually parsed the query,
// so the whole chain has to hold:
//
//   PTY output -> term.write -> xterm.js parses OSC 11 -> term.onData ->
//   WriteInput -> PTY -> tool's stdin
//
// These tests drive the REAL @xterm/xterm (the sibling TerminalPreview.test.tsx
// replaces it with a fake, which cannot answer queries) so a break anywhere in
// that chain — including a dropped query, the bug this fixes — shows up as a
// missing reply instead of passing silently.
const { ptyHandlers, attachCalls, mockWriteInput, attachImpl } = vi.hoisted(() => ({
  ptyHandlers: [] as Array<(event: { tabId: string; data: string }) => void>,
  attachCalls: [] as string[],
  mockWriteInput: vi.fn((..._args: unknown[]) => Promise.resolve()),
  // Overridden per test to control what the backend replays / when it answers.
  attachImpl: { current: null as null | ((tabId: string) => Promise<string>) },
}));

vi.mock("../../../../wailsjs/go/services/PTYService", () => ({
  GetWindowsContent: vi.fn(() => Promise.resolve("")),
  WriteInput: (...args: unknown[]) => mockWriteInput(...args),
  ResizeTerminal: vi.fn(() => Promise.resolve()),
  AttachTerminal: (tabId: string) => {
    attachCalls.push(tabId);
    return attachImpl.current ? attachImpl.current(tabId) : Promise.resolve("");
  },
}));

vi.mock("../../../../wailsjs/runtime/runtime", () => ({
  EventsOn: (name: string, cb: (event: { tabId: string; data: string }) => void) => {
    if (name === "pty:output") ptyHandlers.push(cb);
    return () => {};
  },
}));

import { TerminalPreview } from "@/components/terminal/TerminalPreview";

const OSC11_QUERY = "\x1b]11;?\x07";
const LIGHT_REPLY = "\x1b]11;rgb:ffff/ffff/ffff\x1b\\";
const DARK_REPLY = "\x1b]11;rgb:0d0d/0d0d/0d0d\x1b\\";

// Everything written to any real terminal in this file, recorded by the spy
// installed below. Most tests assert on the replies that came out of xterm.js
// (the meaningful end of the round trip); the closed-tab test needs to see the
// write itself, because writing into a disposed terminal produces no reply
// either way.
const termWrites: string[] = [];

beforeAll(() => {
  installRealXtermPolyfills();

  // Records term.write() calls and still calls through, so xterm.js keeps
  // parsing and answering as usual.
  const originalWrite = Terminal.prototype.write;
  vi.spyOn(Terminal.prototype, "write").mockImplementation(function (
    this: Terminal,
    data: string,
    ...rest: unknown[]
  ) {
    termWrites.push(typeof data === "string" ? data : String(data));
    return (originalWrite as unknown as (...args: unknown[]) => void).apply(this, [data, ...rest]);
  } as unknown as Terminal["write"]);
});

beforeEach(() => {
  ptyHandlers.length = 0;
  attachCalls.length = 0;
  mockWriteInput.mockClear();
  attachImpl.current = null;
  document.documentElement.className = "";
});

const renderTerminal = async (tabId: string) => {
  const utils = render(<TerminalPreview tabId={tabId} />);

  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 50));
  });

  return utils;
};

// Delivers one pty:output chunk and lets xterm.js finish parsing it (its write
// buffer is asynchronous).
const emitPtyOutput = async (tabId: string, data: string) => {
  await act(async () => {
    for (const handler of ptyHandlers) handler({ tabId, data });
    await new Promise((resolve) => setTimeout(resolve, 120));
  });
};

const writesToPty = (tabId: string) =>
  mockWriteInput.mock.calls.filter((call) => call[0] === tabId).map((call) => call[1] as string);

describe("TerminalPreview OSC-11 background round-trip", () => {
  // Mutation check: removing the `term.onData` -> `WriteInput` forwarding in
  // TerminalPreview.tsx (or the theme's `background` from
  // LIGHT_XTERM_THEME) leaves xterm.js answering correctly but nothing
  // reaching the PTY, so this fails with no reply at all.
  it("answers the tool's OSC-11 query with the light theme background", async () => {
    const { unmount } = await renderTerminal("t-light");

    await emitPtyOutput("t-light", OSC11_QUERY);

    expect(writesToPty("t-light")).toContain(LIGHT_REPLY);
    unmount();
  });

  // Mutation check: hard-coding the light theme (or reading the background
  // from anywhere other than the live theme object) makes this fail — the
  // reply must follow the app's dark/light state.
  it("answers with the dark theme background when the app is in dark mode", async () => {
    document.documentElement.classList.add("dark");

    const { unmount } = await renderTerminal("t-dark");

    await emitPtyOutput("t-dark", OSC11_QUERY);

    expect(writesToPty("t-dark")).toContain(DARK_REPLY);
    unmount();
  });

  // The regression this PR fixes. The PTY starts pumping before this component
  // mounts (NewTerminalDialog awaits OpenNewTerminal, then the tab is added to
  // the store) and Wails events are not replayed, so the backend buffers
  // pre-attach output and hands it over in the AttachTerminal reply.
  //
  // Mutation check: dropping the replayed buffer in releaseHeldOutput
  // (writing only the held chunks, i.e. the pre-fix behavior) leaves xterm.js
  // with no query to answer and this fails with no reply — which is exactly
  // how the light-mode bug stayed silent in the live app.
  it("answers a query the backend buffered before the terminal subscribed", async () => {
    attachImpl.current = () => Promise.resolve("user@host:~$ " + OSC11_QUERY);

    const { unmount } = await renderTerminal("t-replay");

    expect(writesToPty("t-replay")).toContain(LIGHT_REPLY);
    unmount();
  });

  // A chunk emitted after we subscribe but before the attach reply lands must
  // not be written straight through: it would land before the replay and
  // scramble the stream.
  //
  // Mutation check: writing held chunks as they arrive (instead of queueing
  // them until the replay is written) makes the ordering test below fail, and
  // this one fail whenever the chunk is a query that must be answered.
  it("answers a query that arrives while the attach handshake is in flight", async () => {
    let releaseAttach: (buffered: string) => void = () => {};
    attachImpl.current = () =>
      new Promise<string>((resolve) => {
        releaseAttach = resolve;
      });

    const { unmount } = await renderTerminal("t-held");

    await emitPtyOutput("t-held", OSC11_QUERY);
    expect(writesToPty("t-held")).not.toContain(LIGHT_REPLY);

    await act(async () => {
      releaseAttach("");
      await new Promise((resolve) => setTimeout(resolve, 120));
    });

    expect(writesToPty("t-held")).toContain(LIGHT_REPLY);
    unmount();
  });

  // Ordering, asserted through behaviour rather than through a spy on
  // term.write: the query is split across the replay/hold boundary, so it only
  // parses — and is only answered — if the replayed half is written first.
  //
  // Mutation check: writing held chunks before the replay makes the sequence
  // unparseable (";?BEL" arrives before "ESC ] 11") and no reply is produced.
  it("writes the replayed output before chunks held during the handshake", async () => {
    let releaseAttach: (buffered: string) => void = () => {};
    attachImpl.current = () =>
      new Promise<string>((resolve) => {
        releaseAttach = resolve;
      });

    const { unmount } = await renderTerminal("t-order");

    await emitPtyOutput("t-order", ";?\x07");

    await act(async () => {
      releaseAttach("\x1b]11");
      await new Promise((resolve) => setTimeout(resolve, 120));
    });

    expect(writesToPty("t-order")).toContain(LIGHT_REPLY);
    unmount();
  });

  // Windows native-console tabs are pull-based (GetWindowsContent) and have no
  // PTY stream, so there is nothing to attach to — calling AttachTerminal for
  // them would be a pointless round-trip on every mount.
  it("does not attach a windows: tab", async () => {
    const { unmount } = await renderTerminal("windows:1");

    expect(attachCalls).not.toContain("windows:1");
    unmount();
  });

  // pty:output is a single bus for every tab, so a chunk addressed to another
  // tab must not reach this terminal — writing it here would corrupt this
  // pane's stream (and, for a query, make this tab answer for the other one).
  //
  // Mutation check: dropping the `event.tabId !== tabId` guard makes the other
  // tab's query land in this terminal and produce a reply.
  it("ignores output addressed to another tab", async () => {
    const { unmount } = await renderTerminal("t-mine");

    await emitPtyOutput("t-other", OSC11_QUERY);

    expect(writesToPty("t-mine")).not.toContain(LIGHT_REPLY);
    unmount();
  });

  // The attach reply can land after the tab is gone (fast tab close). Writing
  // to a disposed terminal throws inside a promise chain and, worse, would
  // resurrect output in a torn-down pane.
  //
  // Asserted on the writes themselves rather than on a reply: a write into a
  // disposed terminal produces no reply, so a reply-based assertion would pass
  // with or without the guard (verified — that mutant survived).
  //
  // Mutation check: removing the `if (disposed.current) return` guard in
  // releaseHeldOutput makes the replayed bytes get written after dispose and
  // this fails on the non-empty write list.
  it("writes nothing when the tab closes before the attach reply lands", async () => {
    let releaseAttach: (buffered: string) => void = () => {};
    attachImpl.current = () =>
      new Promise<string>((resolve) => {
        releaseAttach = resolve;
      });

    const { unmount } = await renderTerminal("t-closed");
    unmount();
    termWrites.length = 0;

    await act(async () => {
      releaseAttach(OSC11_QUERY);
      await new Promise((resolve) => setTimeout(resolve, 120));
    });

    expect(termWrites).toEqual([]);
    expect(writesToPty("t-closed")).not.toContain(LIGHT_REPLY);
  });

  // A failed attach must not freeze the pane: the held chunks are released and
  // streaming continues, so a query that would have been replayed is still
  // answered by the held copy.
  //
  // Mutation check: replacing `.catch(() => releaseHeldOutput(undefined))`
  // with a no-op swallow leaves `attaching` true forever — the held query is
  // never written and no reply is ever produced.
  it("releases held output when the attach call fails", async () => {
    attachImpl.current = () => Promise.reject(new Error("attach unavailable"));

    const { unmount } = await renderTerminal("t-failed");

    await emitPtyOutput("t-failed", OSC11_QUERY);

    expect(writesToPty("t-failed")).toContain(LIGHT_REPLY);
    unmount();
  });
});

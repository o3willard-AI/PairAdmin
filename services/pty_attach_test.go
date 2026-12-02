package services

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// newAttachTestService builds a PTYService whose "pty:output" emissions are
// recorded instead of sent to Wails, with one registered session per tab id
// (no PTY master needed — emitOutput/AttachTerminal only touch the session
// map).
func newAttachTestService(tabIds ...string) (*PTYService, *[]PTYOutputEvent) {
	events := &[]PTYOutputEvent{}

	svc := &PTYService{
		ctx:      context.Background(),
		sessions: map[string]*ptySession{},
	}

	svc.emitFn = func(_ context.Context, event string, optionalData ...interface{}) {
		if event != "pty:output" || len(optionalData) != 1 {
			return
		}

		if ev, ok := optionalData[0].(PTYOutputEvent); ok {
			*events = append(*events, ev)
		}
	}

	for _, tabId := range tabIds {
		svc.sessions[tabId] = &ptySession{}
	}

	return svc, events
}

// TestPTYService_EmitOutput_BuffersUntilAttach pins the fix for issue #78's
// silent-failure mode: output produced between the PTY starting and the
// frontend subscribing must survive, because Wails events have no replay.
//
// Mutation check: deleting the `ok && !session.attached` branch in emitOutput
// (emitting every chunk immediately, the old behavior) makes the pre-attach
// assertion fail with two emitted events, and makes the AttachTerminal replay
// assertion fail with an empty string — the startup OSC-11 query would never
// reach xterm.js, so no background answer would ever be produced.
func TestPTYService_EmitOutput_BuffersUntilAttach(t *testing.T) {
	svc, events := newAttachTestService("tab-1")

	// A shell prompt, then a TUI's startup background query — the exact
	// sequence a tool emits in the window before the frontend can subscribe.
	svc.emitOutput("tab-1", "user@host:~$ ")
	svc.emitOutput("tab-1", "\x1b]11;?\x07")

	if len(*events) != 0 {
		t.Fatalf("pre-attach output must not be emitted (no listener exists yet), got %d events: %+v", len(*events), *events)
	}

	buffered, err := svc.AttachTerminal("tab-1")
	if err != nil {
		t.Fatalf("AttachTerminal() unexpected error: %v", err)
	}

	if buffered != "user@host:~$ \x1b]11;?\x07" {
		t.Fatalf("AttachTerminal() must replay the buffered bytes in order, got %q", buffered)
	}

	if !strings.HasSuffix(buffered, "\x1b]11;?\x07") {
		t.Fatalf("replayed output must carry the intact OSC-11 query, got %q", buffered)
	}

	// Once attached, output streams as an event again.
	svc.emitOutput("tab-1", "after-attach")

	if len(*events) != 1 {
		t.Fatalf("post-attach output must be emitted, got %d events: %+v", len(*events), *events)
	}

	if (*events)[0].TabID != "tab-1" || (*events)[0].Data != "after-attach" {
		t.Fatalf("unexpected post-attach event: %+v", (*events)[0])
	}
}

// Mutation check: removing the `session.pending = nil` line in
// AttachTerminal makes the second call return the same bytes again — the
// frontend would then write the replay twice, duplicating terminal output.
func TestPTYService_AttachTerminal_ReplaysOnce(t *testing.T) {
	svc, _ := newAttachTestService("tab-1")

	svc.emitOutput("tab-1", "banner\r\n")

	first, err := svc.AttachTerminal("tab-1")
	if err != nil {
		t.Fatalf("AttachTerminal() unexpected error: %v", err)
	}

	if first != "banner\r\n" {
		t.Fatalf("first attach must replay the buffer, got %q", first)
	}

	second, err := svc.AttachTerminal("tab-1")
	if err != nil {
		t.Fatalf("second AttachTerminal() unexpected error: %v", err)
	}

	if second != "" {
		t.Fatalf("the replay must be handed over exactly once, got %q on the second attach", second)
	}
}

// Mutation check: dropping the bound (appending unconditionally in
// emitOutput) makes this fail on the length assertion — a tab whose frontend
// never attaches would then grow without limit.
func TestPTYService_EmitOutput_BoundedReplayKeepsNewest(t *testing.T) {
	svc, _ := newAttachTestService("tab-1")

	chunk := strings.Repeat("a", 40*1024)
	svc.emitOutput("tab-1", chunk)
	svc.emitOutput("tab-1", chunk)
	svc.emitOutput("tab-1", "NEWEST")

	buffered, err := svc.AttachTerminal("tab-1")
	if err != nil {
		t.Fatalf("AttachTerminal() unexpected error: %v", err)
	}

	if len(buffered) != maxPendingOutputBytes {
		t.Fatalf("replay must be capped at %d bytes, got %d", maxPendingOutputBytes, len(buffered))
	}

	if !strings.HasSuffix(buffered, "NEWEST") {
		t.Fatalf("overflow must drop the OLDEST bytes and keep the newest, got suffix %q", buffered[len(buffered)-16:])
	}
}

// Mutation check: making AttachTerminal allocate a fresh (empty) session when
// the tab is unknown — or emit an error — turns this red; the frontend calls
// it for every push-based tab, including ones whose session already exited.
func TestPTYService_AttachTerminal_UnknownTabIsANoOp(t *testing.T) {
	svc, _ := newAttachTestService()

	buffered, err := svc.AttachTerminal("never-opened")
	if err != nil {
		t.Fatalf("AttachTerminal() on an unknown tab must not error, got %v", err)
	}

	if buffered != "" {
		t.Fatalf("AttachTerminal() on an unknown tab must return empty, got %q", buffered)
	}
}

// Output for a tab that is no longer in the session map keeps the previous
// behavior (emitted, not buffered) so a late chunk from a read loop that is
// racing CloseTerminal is not swallowed.
func TestPTYService_EmitOutput_UnknownTabStillEmits(t *testing.T) {
	svc, events := newAttachTestService()

	svc.emitOutput("closed-tab", "late chunk")

	if len(*events) != 1 || (*events)[0].Data != "late chunk" {
		t.Fatalf("expected the late chunk to be emitted, got %+v", *events)
	}
}

// Buffering is per-tab: attaching one terminal must not hand another tab's
// output over (or mark it attached).
func TestPTYService_EmitOutput_BuffersPerTab(t *testing.T) {
	svc, events := newAttachTestService("tab-1", "tab-2")

	svc.emitOutput("tab-1", "one")
	svc.emitOutput("tab-2", "two")

	first, err := svc.AttachTerminal("tab-1")
	if err != nil {
		t.Fatalf("AttachTerminal(tab-1) unexpected error: %v", err)
	}

	if first != "one" {
		t.Fatalf("tab-1 must replay only its own output, got %q", first)
	}

	// tab-2 was untouched by tab-1's attach: still buffered, nothing emitted.
	if len(*events) != 0 {
		t.Fatalf("tab-2 must still be buffering, got %d emitted events", len(*events))
	}

	second, err := svc.AttachTerminal("tab-2")
	if err != nil {
		t.Fatalf("AttachTerminal(tab-2) unexpected error: %v", err)
	}

	if second != "two" {
		t.Fatalf("tab-2 must replay its own output, got %q", second)
	}
}

// Mutation check: returning a re-slice of buf instead of a copy in
// appendBounded would let a later append mutate bytes already handed to the
// frontend — the trimmed cases below assert on independent slices.
func TestAppendBounded(t *testing.T) {
	tests := []struct {
		name   string
		buf    string
		data   string
		limit  int
		expect string
	}{
		{name: "fits", buf: "abc", data: "def", limit: 10, expect: "abcdef"},
		{name: "exact fit", buf: "abc", data: "de", limit: 5, expect: "abcde"},
		{name: "trims oldest", buf: "abc", data: "def", limit: 4, expect: "cdef"},
		{name: "data longer than limit", buf: "abc", data: "wxyz", limit: 2, expect: "yz"},
		{name: "empty buffer", buf: "", data: "xy", limit: 5, expect: "xy"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(appendBounded([]byte(tc.buf), tc.data, tc.limit))

			if got != tc.expect {
				t.Fatalf("appendBounded(%q, %q, %d) = %q, want %q", tc.buf, tc.data, tc.limit, got, tc.expect)
			}

			if len(got) > tc.limit {
				t.Fatalf("appendBounded must never exceed the limit, got %d > %d", len(got), tc.limit)
			}
		})
	}
}

// The WinRM output pump is a separate emit site from the local PTY/ConPTY/SSH
// ones and has no integration test (it needs a live WinRM host), so this pins
// the contract it shares with them: its output goes through emitOutput, so it
// is buffered until a terminal attaches and streamed afterwards.
//
// Mutation check: changing pumpWinRMOutput's emit back to a direct
// `s.emitFn(s.ctx, "pty:output", ...)` call makes the console output arrive as
// an event before anything attached, and this fails on the first expectation.
func TestPTYService_PumpWinRMOutput_UsesTheAttachGate(t *testing.T) {
	svc, events := newAttachTestService("winrm-tab")

	pr, pw := io.Pipe()
	go svc.pumpWinRMOutput("winrm-tab", pr)

	buffered := "Windows PowerShell\r\n> "
	if _, err := pw.Write([]byte(buffered)); err != nil {
		t.Fatalf("pipe write: %v", err)
	}

	waitFor(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()

		session, ok := svc.sessions["winrm-tab"]

		return ok && len(session.pending) == len(buffered)
	})

	if len(*events) != 0 {
		t.Fatalf("pre-attach WinRM output must not be emitted, got %d events: %+v", len(*events), *events)
	}

	replay, err := svc.AttachTerminal("winrm-tab")
	if err != nil {
		t.Fatalf("AttachTerminal() unexpected error: %v", err)
	}

	if replay != buffered {
		t.Fatalf("AttachTerminal() replay = %q, want the buffered WinRM console output", replay)
	}

	// After the attach, the same pump must stream instead of buffering.
	if _, err := pw.Write([]byte("Get-ChildItem\r\n")); err != nil {
		t.Fatalf("pipe write: %v", err)
	}

	waitFor(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()

		session, ok := svc.sessions["winrm-tab"]

		return ok && len(session.pending) == 0 && len(*events) == 1
	})

	if got := (*events)[0].Data; got != "Get-ChildItem\r\n" {
		t.Fatalf("post-attach output = %q, want it emitted as a pty:output event", got)
	}

	pw.Close()
}

// waitFor polls cond until it holds or the deadline expires.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("condition never became true")
}

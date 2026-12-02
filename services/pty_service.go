package services

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"pairadmin/services/capture"
	"pairadmin/services/config"
	"pairadmin/services/keychain"

	"github.com/creack/pty"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/crypto/ssh"
)

type ptySession struct {
	ptmx   *os.File    // Unix: pseudoterminal master
	winPty interface{} // Windows only: *conpty.ConPty (nil on Unix / non-ConPTY tabs)
	pid    int         // Windows only: child process ID (0 on Unix)
	cmd    *exec.Cmd   // Store cmd to allow killing process

	sshClient *ssh.Client    // non-nil for "ssh:" remote sessions
	sshSess   *ssh.Session   // non-nil for "ssh:" remote sessions
	sshStdin  io.WriteCloser // non-nil for "ssh:" remote sessions

	winrm *winrmSession // non-nil for "winrm:" remote sessions

	// attached is set by AttachTerminal once the frontend's terminal
	// component has subscribed to "pty:output" for this tab. Until then,
	// output accumulates in pending instead of being emitted — see
	// emitOutput for why.
	attached bool

	// pending is the pre-attach output buffer, handed to the frontend by
	// AttachTerminal and then cleared. Bounded to maxPendingOutputBytes.
	pending []byte
}

// maxPendingOutputBytes caps the per-tab pre-attach output buffer. Terminal
// output is not replayable, so this buffer only has to survive the gap
// between the PTY starting and TerminalPreview subscribing (tens of
// milliseconds: a shell prompt plus a tool's startup queries). If it is ever
// exceeded, the OLDEST bytes are dropped and the most recent output is kept,
// matching what a scrollback-limited terminal would show.
const maxPendingOutputBytes = 64 * 1024

// PTYOutputEvent is emitted on "pty:output" events.
type PTYOutputEvent struct {
	TabID string `json:"tabId"`
	Data  string `json:"data"`
}

// PTYService manages interactive shell sessions backed by pseudoterminals,
// as well as remote SSH and WinRM sessions.
type PTYService struct {
	ctx            context.Context
	mu             sync.Mutex
	sessions       map[string]*ptySession
	emitFn         func(ctx context.Context, event string, optionalData ...interface{})
	captureManager *capture.CaptureManager
	keychainClient *keychain.Client
}

func NewPTYService() *PTYService {
	return &PTYService{
		sessions: make(map[string]*ptySession),
		emitFn:   wailsruntime.EventsEmit,
	}
}

func (s *PTYService) SetCaptureManager(manager *capture.CaptureManager) {
	s.captureManager = manager
}

// SetKeychainClient wires the OS keychain client used to resolve saved remote
// host credentials (by RemoteHost.ID) when reconnecting via SavedHostId.
func (s *PTYService) SetKeychainClient(client *keychain.Client) {
	s.keychainClient = client
}

func (s *PTYService) Startup(ctx context.Context) {
	s.ctx = ctx
}

func (s *PTYService) OpenNewTerminal(tabId string) (string, error) {
	if runtime.GOOS == "windows" {
		return s.openWindowsTerminal(tabId)
	}

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "bash"
	}
	cmd := exec.Command(shell)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")

	ptmx, err := pty.Start(cmd)
	if err != nil {
		return "", fmt.Errorf("failed to start terminal: %w", err)
	}

	s.mu.Lock()
	s.sessions[tabId] = &ptySession{ptmx: ptmx, cmd: cmd}
	s.mu.Unlock()

	go s.pumpPTYOutput(tabId, ptmx)

	return tabId, nil
}

// pumpPTYOutput is the shared read loop for Unix PTY-backed terminals
// (OpenNewTerminal's plain shell and openLocalTMTerminal's tmux shell). It
// reads from the PTY master and emits "pty:output" events per chunk until the
// read fails, then removes the session and emits "pty:closed" — closing the
// master only if it was still registered (CloseTerminal may have beaten the
// read loop to it and already closed everything).
func (s *PTYService) pumpPTYOutput(tabId string, ptmx *os.File) {
	buf := make([]byte, 4096)
	for {
		n, err := ptmx.Read(buf)
		if n > 0 {
			s.emitOutput(tabId, string(buf[:n]))
		}
		if err != nil {
			s.mu.Lock()
			_, stillOpen := s.sessions[tabId]
			delete(s.sessions, tabId)
			s.mu.Unlock()
			if stillOpen {
				ptmx.Close()
			}
			s.emitFn(s.ctx, "pty:closed", map[string]string{"tabId": tabId})
			return
		}
	}
}

// emitOutput is the single funnel for terminal output, replacing the direct
// "pty:output" emits that used to sit in every read loop (local PTY, ConPTY,
// SSH, WinRM).
//
// Why a funnel: Wails events have no replay. A tab's PTY starts pumping as
// soon as OpenNewTerminal returns, but TerminalPreview only subscribes to
// "pty:output" after that call resolves AND React has mounted the tab
// (NewTerminalDialog awaits OpenNewTerminal before adding the tab to the
// store). Everything produced in that window was dropped on the floor —
// including the shell's first prompt, and any query a tool sends at startup.
// That last case is what issue #78 ran into: a TUI that asks the terminal for
// its background (OSC 11) at startup gets no answer at all, falls back to its
// dark palette on a light terminal, and its secondary text becomes
// unreadable. Hermes's querier never times out on a missing reply, so the
// failure is completely silent.
//
// So: buffer until the frontend attaches, then stream. AttachTerminal hands
// the buffered bytes over and flips the session to streaming, which keeps
// ordering exact — a chunk is either buffered or emitted, never both, and the
// frontend writes the replay before any post-attach chunk it held back.
func (s *PTYService) emitOutput(tabId, data string) {
	s.mu.Lock()
	session, ok := s.sessions[tabId]
	if ok && !session.attached {
		session.pending = appendBounded(session.pending, data, maxPendingOutputBytes)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	s.emitFn(s.ctx, "pty:output", PTYOutputEvent{
		TabID: tabId,
		Data:  data,
	})
}

// appendBounded appends data to buf, keeping only the last limit bytes. A
// fresh slice is returned when trimming (never a re-slice of buf), so the
// caller's buffer can be handed to the frontend without aliasing whatever the
// next append writes.
func appendBounded(buf []byte, data string, limit int) []byte {
	if len(data) >= limit {
		return []byte(data[len(data)-limit:])
	}

	if len(buf)+len(data) <= limit {
		return append(buf, data...)
	}

	drop := len(buf) + len(data) - limit
	kept := make([]byte, 0, limit)
	kept = append(kept, buf[drop:]...)
	kept = append(kept, data...)

	return kept
}

// AttachTerminal marks tabId as streamed-to and returns whatever output the
// backend accumulated before the frontend subscribed — empty when nothing was
// buffered (the frontend won the race, or the tab is not a PTY-backed
// session). Called by TerminalPreview immediately after it subscribes to
// "pty:output"; see emitOutput.
func (s *PTYService) AttachTerminal(tabId string) (string, error) {
	s.mu.Lock()
	session, ok := s.sessions[tabId]
	if !ok {
		s.mu.Unlock()
		return "", nil
	}

	session.attached = true
	buffered := session.pending
	session.pending = nil
	s.mu.Unlock()

	return string(buffered), nil
}

// OpenRemoteTerminal opens a remote SSH or WinRM session for tabId (expected to be
// prefixed "ssh:"/"winrm:" by the frontend, matching the tmux:/atspi:/windows: pane-ID
// namespacing convention used elsewhere). It never modifies OpenNewTerminal's behavior
// or signature — this is a sibling entry point for the "+ New" remote connection dialog.
func (s *PTYService) OpenRemoteTerminal(tabId string, params RemoteConnectParams) (string, error) {
	resolved, err := s.resolveRemoteCredentials(params)
	if err != nil {
		return "", err
	}
	switch resolved.Kind {
	case RemoteKindSSH:
		return s.openSSHTerminal(tabId, resolved)
	case RemoteKindWinRM:
		return s.openWinRMTerminal(tabId, resolved)
	case RemoteKindLocal:
		// Local shells ride the same "+ New" connection plumbing as SSH/WinRM
		// so the "Rename and Save tmux session" flow works for them too.
		// resolveRemoteCredentials is a no-op here (no SavedHostId/secret).
		return s.openLocalTMTerminal(tabId, resolved.TmuxSessionName)
	default:
		return "", fmt.Errorf("unknown remote kind: %q", resolved.Kind)
	}
}

// HostKeyStatus reports whether an SSH host:port's key is already pinned in
// ~/.pairadmin/known_hosts.yaml, alongside the key it actually presented just
// now — used by the New Terminal dialog's "prompt for new host keys" flow
// (config.AppConfig.PromptNewHostKeys) to decide whether to show the user an
// accept/reject prompt before connecting.
type HostKeyStatus struct {
	Known bool `json:"known"`
	// Changed is true when this host:port has a PREVIOUSLY pinned key that
	// no longer matches what it just presented — the real MITM-suspect case,
	// as opposed to Known=false on a host:port PairAdmin has simply never
	// seen before. The frontend should show a materially scarier prompt for
	// this case; either way the backend's own openSSHTerminal always refuses
	// to connect when this is true, regardless of what the user clicks.
	Changed     bool   `json:"changed"`
	KeyType     string `json:"keyType"`
	Fingerprint string `json:"fingerprint"`
}

// CheckHostKeyTrust probes host:port's current SSH host key (without
// authenticating — see probeHostKey) and reports whether it matches what's
// already pinned for that host:port. Known is false both when this is a
// genuinely new host:port and when the presented key no longer matches a
// previously pinned one — either way, the caller should not silently trust
// it without asking the user first.
func (s *PTYService) CheckHostKeyTrust(host string, port int) (*HostKeyStatus, error) {
	keyType, fingerprint, err := probeHostKey(host, port)
	if err != nil {
		return nil, err
	}
	hosts, err := config.LoadKnownHosts()
	if err != nil {
		return nil, fmt.Errorf("failed to load known hosts: %w", err)
	}
	existing, known := hosts[hostPortKey(host, port)]
	matches := known && existing.Fingerprint == fingerprint
	return &HostKeyStatus{
		Known:       matches,
		Changed:     known && !matches,
		KeyType:     keyType,
		Fingerprint: fingerprint,
	}, nil
}

// resolveRemoteCredentials fills in missing per-host details when SavedHostId
// is set and the frontend didn't supply them inline (a one-click reconnect to
// a remembered host rather than a fresh connection form submission):
//   - password/passphrase from the keychain, as before;
//   - WinRM transport settings (UseTLS/InsecureSkipVerify) and port from the
//     persisted RemoteHost record, so a saved host's TLS choice is honored on
//     reconnect. The frontend params win when explicitly set (fresh form
//     submissions carry UI values); an unset Port (0) always follows the
//     saved record so the 5986/5985 default lands correctly for TLS hosts.
func (s *PTYService) resolveRemoteCredentials(params RemoteConnectParams) (RemoteConnectParams, error) {
	if params.SavedHostId == "" || s.keychainClient == nil {
		return params, nil
	}
	if params.AuthType == RemoteAuthPassword && params.Password == "" {
		pw, err := s.keychainClient.Get(remoteKeychainKey(params.SavedHostId, "password"))
		if err != nil {
			return params, fmt.Errorf("failed to load saved password: %w", err)
		}
		params.Password = pw
	}
	if params.AuthType == RemoteAuthPrivateKey && params.Passphrase == "" {
		// Passphrase may legitimately be empty (unencrypted key) — ignore lookup errors.
		if pp, err := s.keychainClient.Get(remoteKeychainKey(params.SavedHostId, "passphrase")); err == nil {
			params.Passphrase = pp
		}
	}
	// Saved-host metadata threading (best-effort: the connection can proceed
	// with the frontend-provided values if the record can't be read).
	if appCfg, err := config.LoadAppConfig(); err == nil {
		for _, h := range appCfg.RemoteHosts {
			if h.ID != params.SavedHostId {
				continue
			}
			if params.Kind == RemoteKindWinRM && !params.UseTLS && !params.InsecureSkipVerify {
				// Frontend left the transport flags unset — take the saved
				// host's choice (legacy plaintext hosts carry false/false).
				params.UseTLS = h.UseTLS
				params.InsecureSkipVerify = h.InsecureSkipVerify
			}
			if params.Port == 0 && h.Port != 0 {
				params.Port = h.Port
			}
			break
		}
	}
	return params, nil
}

// openLocalTMTerminal spawns the user's own shell in a PTY — exactly like
// OpenNewTerminal — and, like openSSHTerminal does over SSH, writes a tmux
// create-or-attach command into it after tmuxAttachDelay. `-A` makes it
// create-or-attach: the named session is created if it doesn't exist (first
// connect, or it was killed from outside) and attached to if it does. There
// is deliberately no force-detach or special handling: if tmux is missing or
// the command fails for any reason, the error text is visible in the terminal
// and the tab continues as a plain shell.
//
// The session name is user-supplied and interpolated unquoted into a shell
// command line written as literal keystrokes, so it goes through the SAME
// whitelist sanitizer as the SSH path (sanitizeTmuxSessionName).
func (s *PTYService) openLocalTMTerminal(tabId, sessionName string) (string, error) {
	if runtime.GOOS == "windows" {
		return "", fmt.Errorf("local tmux sessions are not supported on Windows")
	}

	// Spawn $SHELL exactly like OpenNewTerminal.
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "bash"
	}
	cmd := exec.Command(shell)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")

	ptmx, err := pty.Start(cmd)
	if err != nil {
		return "", fmt.Errorf("failed to start terminal: %w", err)
	}

	s.mu.Lock()
	s.sessions[tabId] = &ptySession{ptmx: ptmx, cmd: cmd}
	s.mu.Unlock()

	go s.pumpPTYOutput(tabId, ptmx)

	// Same create-or-attach timing as the SSH path: give the shell time to
	// reach a prompt, then write the tmux command as keystrokes to the PTY
	// master (the shell executes it like typed input).
	cleanName := sanitizeTmuxSessionName(sessionName)
	go func() {
		time.Sleep(tmuxAttachDelay)
		ptmx.Write([]byte(fmt.Sprintf("tmux new-session -A -s %s\r", cleanName)))
	}()

	return tabId, nil
}

func (s *PTYService) CloseTerminal(tabId string) error {
	s.mu.Lock()
	session, ok := s.sessions[tabId]
	if ok {
		delete(s.sessions, tabId)
	}
	s.mu.Unlock()

	if !ok {
		// If it's a discovered window (not opened via PTYService), we might not be able to "close" it
		// without a PID. For now, just return.
		return nil
	}

	if session.ptmx != nil {
		session.ptmx.Close()
	}
	if session.winPty != nil {
		s.closeConPTY(session.winPty)
	}
	if session.sshSess != nil {
		session.sshSess.Close()
	}
	if session.sshClient != nil {
		session.sshClient.Close()
	}
	if session.winrm != nil {
		session.winrm.Close()
	}
	if session.cmd != nil && session.cmd.Process != nil {
		pid := uint32(session.cmd.Process.Pid)
		// Remove from whitelist
		if s.captureManager != nil {
			s.captureManager.RemoveAllowedPid(pid)
		}

		// Force kill the process group on Windows if possible, or just the process.
		if runtime.GOOS == "windows" {
			// On Windows, taskkill is often more effective at cleaning up conhost.
			exec.Command("taskkill", "/F", "/T", "/PID", fmt.Sprintf("%d", pid)).Run()
		} else {
			session.cmd.Process.Kill()
		}
	}
	return nil
}

func (s *PTYService) WriteInput(tabId string, data string) error {
	s.mu.Lock()
	session, ok := s.sessions[tabId]
	s.mu.Unlock()

	if ok && session.sshStdin != nil {
		_, err := session.sshStdin.Write([]byte(data))
		return err
	}
	if ok && session.winrm != nil {
		// WinRM has no live PTY stream — buffer keystrokes per-tab until a full
		// line is submitted. Buffering itself is synchronous (and must stay so,
		// to keep keystroke order deterministic); only the resulting network
		// write is dispatched async, inside feedWinRMInput.
		s.feedWinRMInput(tabId, session.winrm, data)
		return nil
	}

	// If it's a native Windows console (no PTY), route to CaptureManager
	if !ok || (session.ptmx == nil && session.winPty == nil) {
		if s.captureManager != nil {
			return s.captureManager.WriteInput(tabId, data)
		}
		return nil
	}
	if runtime.GOOS == "windows" && session.winPty != nil {
		return s.writeConPTYInput(session.winPty, data)
	}
	_, err := session.ptmx.Write([]byte(data))
	return err
}

func (s *PTYService) ResizeTerminal(tabId string, cols, rows int) error {
	s.mu.Lock()
	session, ok := s.sessions[tabId]
	s.mu.Unlock()
	if !ok {
		return nil // not a PTY tab — silently ignore
	}
	if session.sshSess != nil {
		return session.sshSess.WindowChange(rows, cols)
	}
	if session.winrm != nil {
		return nil // WinRM has no PTY concept — resize is a no-op
	}
	if runtime.GOOS == "windows" && session.winPty != nil {
		return s.resizeConPTY(session.winPty, cols, rows)
	}
	return pty.Setsize(session.ptmx, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	})
}

// GetWindowsContent provides a bridge for the frontend to pull content from Windows console windows.
// This is only used on Windows and only for non-PTY tabs (native cmd.exe/powershell windows).
func (s *PTYService) GetWindowsContent(tabId string) (string, error) {
	if runtime.GOOS != "windows" {
		return "", nil
	}
	if s.captureManager == nil {
		return "", nil
	}

	return s.captureManager.GetWindowsContent(tabId)
}

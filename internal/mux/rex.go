package mux

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/google/uuid"
)

// A server instance is one run, not a socket path or a session label. Even
// restored Rex sessions can keep their block IDs across restarts.
type rexMux struct {
	exe, endpoint, generation string
	socket                    os.FileInfo
	caller, origin            string
}

func rexNativeID(id, kind string) bool {
	raw, ok := strings.CutPrefix(id, kind+":")
	return ok && len(raw) == 36 && uuid.Validate(raw) == nil
}

func rexCaller() bool {
	return os.Getenv("TERM_PROGRAM") == "rex" && rexNativeID(os.Getenv("REX_BLOCK"), "block")
}

func RexPicker() bool {
	return os.Getenv("AX_REX_ORIGIN") != "" && DetectedName() == "rex"
}

func currentRex() rexMux {
	if !rexCaller() {
		return rexMux{}
	}
	r, ok := probedRex()
	if !ok {
		return rexMux{}
	}
	r.caller = os.Getenv("REX_BLOCK")
	r.origin = os.Getenv("AX_REX_ORIGIN")
	if r.origin == "" {
		r.origin = r.caller
	}
	return r
}

func rexSocket(endpoint string) (os.FileInfo, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "unix" || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !filepath.IsAbs(u.Path) {
		return nil, errors.New("Rex requires a local Unix socket")
	}
	info, err := os.Stat(u.Path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || !ownedByCurrentUser(info) {
		return nil, errors.New("no local Rex socket owned by this user")
	}
	return info, nil
}

// Let Rex resolve the platform default. An explicit REX_SERVER, however,
// must be pinned with --server: Rex otherwise falls back to its default
// when the requested endpoint is down.
func probedRex() (rexMux, bool) {
	if runtime.GOOS == "windows" {
		return rexMux{}, false
	}
	exe, err := rexcli.LookPath()
	if err != nil {
		return rexMux{}, false
	}
	r := rexMux{exe: exe, endpoint: os.Getenv("REX_SERVER")}
	if r.endpoint != "" {
		if r.socket, err = rexSocket(r.endpoint); err != nil {
			return rexMux{}, false
		}
	}
	var status struct {
		Endpoint string
		Instance string `json:"instance_id"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	if r.run(ctx, nil, &status, "server", "status", "--json") != nil || !rexNativeID("server:"+status.Instance, "server") {
		return rexMux{}, false
	}
	info, err := rexSocket(status.Endpoint)
	if err != nil || r.socket != nil && !os.SameFile(r.socket, info) {
		return rexMux{}, false
	}
	r.endpoint, r.socket, r.generation = status.Endpoint, info, "rex:"+status.Instance
	return r, true
}

func (r rexMux) Active() bool {
	if r.socket == nil {
		return false
	}
	info, err := rexSocket(r.endpoint)
	return err == nil && os.SameFile(info, r.socket) && info.ModTime().Equal(r.socket.ModTime())
}

func (rexMux) HasWindows() bool { return true }

func (r rexMux) scope() string {
	return fmt.Sprintf("rex:%x", sha256.Sum256([]byte(r.endpoint)))
}

func (r rexMux) currentPane() string { return r.caller }

func (r rexMux) run(ctx context.Context, args, dst any, command ...string) error {
	ctx, cancel := context.WithTimeout(ctx, muxCmdTimeout)
	defer cancel()
	argv := []string{"--autostart=false"}
	if r.endpoint != "" {
		argv = append(argv, "--server", r.endpoint)
	}
	cmd := exec.CommandContext(ctx, r.exe, append(argv, command...)...)
	// Never inherit a client or implicit block selector. In particular a
	// stale block must not redirect script calls to an unrelated session.
	cmd.Env = append(os.Environ(), "REX_SERVER=", "REX_BLOCK=", "REX_CLIENT=")
	if args != nil {
		data, err := json.Marshal(args)
		if err != nil {
			return err
		}
		cmd.Stdin = bytes.NewReader(data)
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return rexCommandError(command[0], err)
	}
	if dst != nil && json.Unmarshal(out, dst) != nil {
		return errors.New("invalid Rex response")
	}
	return nil
}

type rexExecError struct {
	verb   string
	cause  error
	script string
	rpc    string
	noPTY  bool
}

func (e *rexExecError) Error() string {
	detail := e.script
	if e.rpc != "" {
		if detail != "" {
			detail += " (" + e.rpc + ")"
		} else {
			detail = e.rpc
		}
	}
	if detail != "" {
		return fmt.Sprintf("Rex %s failed (%s): %v", e.verb, detail, e.cause)
	}
	return fmt.Sprintf("Rex %s failed: %v", e.verb, e.cause)
}

func (e *rexExecError) Unwrap() error { return e.cause }

// CLI diagnostics may echo a command, prompt, or terminal content. Keep only
// explicitly allowlisted AX script codes, Rex protocol codes, a bare Lua
// assertion marker and the fact that Rex reported PTY exhaustion.
var rexAllowedScriptCodes = map[string]bool{
	"server_status": true, "server_instance": true, "picker_session": true, "picker_block": true,
	"list_clients": true, "client_missing": true, "client_ambiguous": true,
	"session_view": true, "window_missing": true, "picker_layer": true, "picker_label": true,
	"picker_process": true, "origin_missing": true, "origin_process": true, "focus_lost": true,
	"stale_revision": true, "target_missing": true, "target_changed": true, "target_process": true,
	"new_window": true, "duplicate_window": true, "client_perform": true, "focus_block": true, "focus_confirm": true,
}

var rexAllowedRPCCodes = map[string]bool{
	"bad_request": true, "client_unavailable": true, "conflict": true,
	"internal": true, "not_found": true, "not_supported": true,
	"refused": true, "session_not_found": true, "timeout": true,
}

func rexCommandError(verb string, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || len(exit.Stderr) == 0 {
		return fmt.Errorf("Rex %s failed: %w", verb, err)
	}
	script, rpc, noPTY := parseRexStderr(string(exit.Stderr))
	if script == "" && rpc == "" && !noPTY {
		return fmt.Errorf("Rex %s failed: %w", verb, err)
	}
	return &rexExecError{verb: verb, cause: err, script: script, rpc: rpc, noPTY: noPTY}
}

// Only a launch can use this advice. A bare internal error does not identify
// the cause, and opening /dev/ptmx to check would consume a terminal slot.
func rexLaunchError(action string, err error) error {
	var re *rexExecError
	if errors.As(err, &re) && re.noPTY {
		return fmt.Errorf("Rex %s not confirmed: no free PTYs. Close unused terminals and check tabs before retrying: %w", action, err)
	}
	return fmt.Errorf("Rex %s not confirmed; check tabs before retrying: %w", action, err)
}

func parseRexStderr(stderr string) (script, rpc string, noPTY bool) {
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "Error:")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if after, ok := strings.CutPrefix(rest, "-e:"); ok {
			if digits, tail := cutRexDigits(after); digits != "" {
				if tail, ok = strings.CutPrefix(tail, ":"); ok {
					rest = strings.TrimSpace(tail)
				}
			}
		}
		if script == "" {
			if after, ok := strings.CutPrefix(rest, "ax_rex:"); ok {
				if tok, tail := cutRexIdent(after); rexAllowedScriptCodes[tok] && (tail == "" || tail[0] == ':' || tail[0] == ' ') {
					script = tok
				}
			}
		}
		const exhausted = "open /dev/ptmx: no pty is free"
		reason := strings.TrimSuffix(rest, " (status=500 code=internal)")
		reason = strings.TrimSuffix(reason, ", which usually means the system has as many open as sysctl kern.tty.ptmx_max")
		if reason == exhausted || strings.HasSuffix(reason, ": "+exhausted) {
			noPTY = true
		}
		if code := extractRexRPCCode(rest); code != "" {
			rpc = code
		} else if script == "" && rpc == "" && strings.HasPrefix(rest, "assertion failed") {
			rpc = "assertion failed"
		}
	}
	return script, rpc, noPTY
}

func extractRexRPCCode(s string) string {
	if i := strings.LastIndex(s, "(status="); i >= 0 {
		status, tail := cutRexDigits(s[i+len("(status="):])
		if len(status) == 3 {
			if tail, ok := strings.CutPrefix(tail, " code="); ok {
				if code, end := cutRexIdent(tail); rexAllowedRPCCodes[code] && strings.HasPrefix(end, ")") {
					return "status=" + status + " code=" + code
				}
			}
		}
	}
	if i := strings.LastIndex(s, "code="); i >= 0 && (i == 0 || s[i-1] == ' ' || s[i-1] == '(' || s[i-1] == ',') {
		if code, end := cutRexIdent(s[i+len("code="):]); rexAllowedRPCCodes[code] && (end == "" || end[0] == ')' || end[0] == ' ' || end[0] == ',') {
			return "code=" + code
		}
	}
	return ""
}

func cutRexDigits(s string) (string, string) {
	n := 0
	for n < len(s) && n < 6 && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return s[:n], s[n:]
}

func cutRexIdent(s string) (string, string) {
	n := 0
	for n < len(s) && n < 64 && (s[n] >= 'a' && s[n] <= 'z' || s[n] >= '0' && s[n] <= '9' || s[n] == '_') {
		n++
	}
	return s[:n], s[n:]
}

func (r rexMux) request(ctx context.Context, args, dst any, command ...string) error {
	if !r.Active() {
		return errors.New("local Rex server changed or disconnected; refresh Locations")
	}
	if err := r.run(ctx, args, dst, command...); err != nil {
		return err
	}
	if !r.Active() {
		return errors.New("Rex server changed during request; inspect before retrying")
	}
	return nil
}

func (r rexMux) call(method string, args any, dst any) error {
	if args == nil {
		args = struct{}{}
	}
	if err := r.request(context.Background(), args, dst, "api", "call", method, "-"); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

package mux

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

const zellijOMPKey = "AX_ZELLIJ_OMP"

// The response and the exec can arrive in either order. Publish both halves
// exclusively: a replayed command (including resurrection) cannot rebind one.
func zellijNewPane(owner string, args []string, command string) (string, error) {
	var nonce string
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") &&
		(strings.Contains(command, "'__ax_omp_launch'") || strings.Contains(command, "export AX_OMP_RESUME_FILE=")) {
		nonce = uuid.NewString()
		command = "export " + zellijOMPKey + "=" + nonce + "; " + command
	}
	if command != "" {
		runner, argv := shell.ExecReplaceArgs(command)
		args = append(args, "--", runner)
		args = append(args, argv[1:]...)
	}
	pane, err := zellijOutput(owner, args...)
	if err == nil && nonce != "" {
		_ = axdir.WriteFileExclusive(zellijReceipt(nonce), []byte(locationScope("zellij")+"\x00"+owner+"/"+pane), 0600)
	}
	return pane, err
}

func zellijReceipt(nonce string) string { return axdir.StatePath("omp-tui", "zellij", nonce) }

type zellijBirth struct {
	PID, Server            int
	Started, ServerStarted time.Time
	Target, SessionID      string
}

// RecordZellijOMPLaunch runs in the placed terminal immediately before exec.
// A shell launching ax omp manually has no new-pane receipt and is ineligible.
func RecordZellijOMPLaunch() {
	nonce := os.Getenv(zellijOMPKey)
	if len(nonce) != 36 || uuid.Validate(nonce) != nil || os.Getenv("ZELLIJ") == "" {
		return
	}
	pid, server := os.Getpid(), os.Getppid()
	b := zellijBirth{PID: pid, Server: server, Started: live.ProcessStartedAt(pid), ServerStarted: live.ProcessStartedAt(server),
		Target: os.Getenv("ZELLIJ_SESSION_NAME") + "/terminal_" + os.Getenv("ZELLIJ_PANE_ID"), SessionID: os.Getenv("ZELLIJ_SESSION_ID")}
	if b.Started.IsZero() || b.ServerStarted.IsZero() || b.SessionID == "" || server <= 1 {
		return
	}
	if data, err := json.Marshal(b); err == nil {
		_ = axdir.WriteFileExclusive(zellijReceipt(nonce)+".birth", data, 0600)
	}
}

func zellijNonce(start string) string {
	script, ok := zellijDashCScript(start)
	id, _, found := strings.Cut(script, "; ")
	nonce, marked := strings.CutPrefix(id, "export "+zellijOMPKey+"=")
	if !ok || !found || !marked || len(nonce) != 36 || uuid.Validate(nonce) != nil {
		return ""
	}
	return nonce
}

func ZellijOMPViewCandidate(p Pane) bool {
	return p.PID == 0 && IsOMPPane(p) && !p.Dead && !p.Shell() && p.SessionID == "" && !p.SessionVerified &&
		!strings.Contains(p.Tag, "/") && p.Location.IsTarget() && (p.Location.Instance == "" || p.Location.Instance == "zellij::") && zellijNonce(p.Start) != ""
}

// ZellijOMPView returns display evidence only. Never set Pane.PID, SessionID
// or SessionVerified from a receipt: list-panes has no foreground PID or TTY.
func ZellijOMPView(ctx context.Context, m Multiplexer, p Pane) string {
	if ctx.Err() != nil || !ZellijOMPViewCandidate(p) {
		return ""
	}
	if c, ok := m.(*compositeMux); ok {
		member, found := c.memberByName("zellij")
		if !found || p.Location.Instance != "zellij::" || !strings.HasPrefix(p.ID, "zellij::") {
			return ""
		}
		m, p.ID, p.Location.Instance = member.backend, strings.TrimPrefix(p.ID, "zellij::"), ""
	}
	switch m.(type) {
	case zellij, *probedZellij:
	default:
		return ""
	}
	path := zellijReceipt(zellijNonce(p.Start))
	target, err := os.ReadFile(path)
	var b zellijBirth
	if err != nil || p.Location.Instance != "" || string(target) != locationScope("zellij")+"\x00"+p.ID ||
		axdir.ReadJSON(path+".birth", &b) != nil || b.Target != p.ID || b.PID <= 1 || b.Server <= 1 {
		return ""
	}
	// The server spawns the terminal before returning its ID. A command
	// resurrected after an incomplete launch cannot supply the missing half.
	receipt, err := os.Stat(path)
	if err != nil || b.Started.After(receipt.ModTime()) {
		return ""
	}
	name, pane, err := splitZellijTarget(p.ID)
	if err != nil || name != p.Location.SessionID || b.Started.IsZero() || !live.ProcessStartedAt(b.PID).Equal(b.Started) {
		return ""
	}
	for id, owner := range live.OMPOwners() {
		if owner.PID != b.PID {
			continue
		}
		if b.current(ctx, p, pane) && live.OMPOwners()[id] == owner && ctx.Err() == nil {
			return id
		}
		break
	}
	return ""
}

func (b zellijBirth) current(ctx context.Context, p Pane, pane string) bool {
	bin, err := exec.LookPath("zellij")
	if err != nil || b.SessionID == "" || b.ServerStarted.IsZero() || !b.ServerStarted.Equal(live.ProcessStartedAt(b.Server)) {
		return false
	}
	if !zellijServer(live.ProcessExePath(b.Server), b.Server, b.SessionID) || !zellijTerminalCurrent(ctx, bin, b.SessionID, p, pane) {
		return false
	}
	// The stock wrapper execs in place. An orphan, background job or a
	// different foreground group cannot claim the old terminal.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	pid := strconv.Itoa(b.PID)
	data, err := exec.CommandContext(ctx, "/bin/ps", "-p", pid, "-o", "ppid=,pgid=,tpgid=").Output()
	f := strings.Fields(string(data))
	return err == nil && len(f) == 3 && f[0] == strconv.Itoa(b.Server) && f[1] == pid && f[2] == pid && b.ServerStarted.Equal(live.ProcessStartedAt(b.Server))
}

func zellijTerminalCurrent(ctx context.Context, bin, sessionID string, p Pane, pane string) bool {
	// 0.46.1 resolves events without --session by the stable session ID,
	// refusing a recycled display name. Read just the native initial state.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "events")
	cmd.Env = shell.MergeEnv(os.Environ(), []string{"ZELLIJ_SESSION_ID=" + sessionID}, "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID")
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return false
	}
	ok := sameZellijTerminal(io.LimitReader(out, 4<<20), p, pane)
	out.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return ok && ctx.Err() == nil
}

func sameZellijTerminal(r io.Reader, p Pane, pane string) bool {
	var initial struct {
		Event   string
		Session string `json:"session_name"`
		Panes   []struct {
			ID         string `json:"pane_id"`
			Tab        *int   `json:"tab_id"`
			Start      string `json:"terminal_command"`
			Plugin     *bool  `json:"is_plugin"`
			Suppressed *bool  `json:"is_suppressed"`
			Exited     *bool  `json:"exited"`
		} `json:"panes"`
	}
	if json.NewDecoder(r).Decode(&initial) != nil || initial.Event != "initial_state" || initial.Session != p.Location.SessionID {
		return false
	}
	found := false
	nonce := zellijNonce(p.Start)
	for _, row := range initial.Panes {
		if row.ID != pane && (nonce == "" || zellijNonce(row.Start) != nonce) {
			continue
		}
		if found || row.ID != pane || (nonce != "" && row.Start != p.Start) || row.Tab == nil || strconv.Itoa(*row.Tab) != p.Location.WindowID ||
			row.Plugin == nil || *row.Plugin || row.Suppressed == nil || *row.Suppressed || row.Exited == nil || *row.Exited {
			return false
		}
		found = true
	}
	return found
}

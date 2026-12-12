package finder

import (
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

// Never interpret an old reindex as the result of a new keystroke. A native
// acknowledgement is authoritative immediately; staging a restart is not.
type modeChange struct {
	on, acknowledged bool
	until            time.Time
}

func (p *picker) rememberMode(key string, on, ack bool) {
	if p.modeChanges == nil {
		p.modeChanges = map[string]modeChange{}
	}
	p.modeChanges[key] = modeChange{on, ack, time.Now().Add(8 * time.Second)}
	if ack {
		if p.Meta == nil {
			p.Meta = map[string]view.RowMeta{}
		}
		m := p.Meta[key]
		m.Yolo = on
		p.Meta[key] = m
	}
	p.kickReindex()
}

func (p *picker) reconcileModes() {
	for key, change := range p.modeChanges {
		m, ok := p.Meta[key]
		switch {
		case !ok || time.Now().After(change.until) || m.Yolo == change.on:
			delete(p.modeChanges, key)
		case change.acknowledged:
			m.Yolo = change.on
			p.Meta[key] = m
		}
	}
}

func (p *picker) choosePermissions() bool {
	s, ok := p.cur()
	if !ok || p.locations.focused || len(p.marks) > 0 || p.visual >= 0 {
		p.notice = "YOLO: highlight one Session without marks"
		return false
	}
	if s.Host != "" || s.Subagent {
		p.notice = "Change permissions on the host running the top-level Session"
		return false
	}
	i := slices.IndexFunc(p.Config.Harnesses, func(h config.Harness) bool { return h.Name == s.Harness })
	if i < 0 {
		p.notice = "Unknown harness"
		return false
	}
	h := p.Config.Harnesses[i]
	if h.AlwaysYOLO && h.GuardedPermissions == "" {
		p.notice = h.Name + ": ☠︎ no built-in approval gate; there is nothing to toggle"
		return false
	}
	if h.SkipPermissions == "" || h.GuardedPermissions == "" || len(h.ResumeArgv) == 0 {
		p.notice = h.Name + " has no configured YOLO on/off modes"
		return false
	}
	if s.LivePane != "" {
		p.notice = h.Name + ": this client hasn’t reported its conversation ID; no permissions changed"
		return false
	}
	key := session.Key(s)
	m := p.Meta[key]
	if c, ok := p.modeChanges[key]; (ok && time.Now().Before(c.until) && !c.acknowledged) || live.PermissionRestartPending(s.ID) {
		p.notice = "Permission restart already in progress"
		return false
	}
	on := !m.Yolo
	mode := "off"
	if on {
		mode = "on"
	}
	if h.Format == "codex" && p.CodexPermissions != nil {
		loaded, err := p.CodexPermissions(h, s, mode)
		if err != nil {
			p.reportError("Codex control: ", err)
			return false
		}
		if loaded {
			p.rememberMode(key, on, true)
			p.notice = "Codex YOLO " + mode + " · applies to subsequent turns"
			return false
		}
	}
	c := Choice{Picked: []session.Session{s}, Permissions: mode}
	if m.State == state.Live {
		var pane mux.Pane
		if p.Inventory != nil {
			pane = p.Inventory.LiveSessions[key]
		}
		owner := live.PermissionOwner(h, s.ID, pane.PID)
		if !live.Running(owner) || !pane.Location.IsTarget() {
			p.notice = "Cannot verify this Session’s running process and Target; nothing restarted"
			return false
		}
		c.OwnerPID, c.OwnerStart = owner.PID, owner.StartToken
		c.ResumeLocations = map[string]mux.Location{key: pane.Location}
	} else if rows := p.locations.distinctRecoveryWindows(p.locations.rememberedWindows(key)); len(rows) == 1 {
		c.ResumeLocations = map[string]mux.Location{key: rows[0].Location}
	}
	// No destination dialog or implicit move: a stopped Session with ambiguous
	// history follows the ordinary default launch route, never another live pane.
	p.choice = c
	return true
}

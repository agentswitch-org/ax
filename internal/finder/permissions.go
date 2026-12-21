package finder

import (
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

// Never interpret an old reindex as the result of a new keystroke. A native
// acknowledgement is authoritative immediately; staging a restart is not.
type modeChange struct {
	id               string
	on, acknowledged bool
	startedAt        time.Time
	until            time.Time
	bypassAt         time.Time
}

func (p *picker) rememberMode(s session.Session, on, ack bool) {
	key := session.Key(s)
	if p.modeChanges == nil {
		p.modeChanges = map[string]modeChange{}
	}
	now := time.Now()
	p.modeChanges[key] = modeChange{
		id:           s.ID,
		on:           on,
		acknowledged: ack,
		startedAt:    now,
		until:        now.Add(15 * time.Second),
		bypassAt:     s.BypassAt,
	}
	if p.Meta == nil {
		p.Meta = map[string]view.RowMeta{}
	}
	m := p.Meta[key]
	if ack {
		m.Yolo = on
		m.YoloPending = ""
	} else if on {
		m.YoloPending = "on"
	} else {
		m.YoloPending = "off"
	}
	p.Meta[key] = m
	p.kickReindex()
}

func (p *picker) hasPendingYolo() bool {
	for _, c := range p.modeChanges {
		if !c.acknowledged {
			return true
		}
	}
	for _, m := range p.Meta {
		if m.YoloPending != "" {
			return true
		}
	}
	return false
}

func (p *picker) reconcileModes() {
	byKey := make(map[string]session.Session, len(p.Sessions))
	for _, s := range p.Sessions {
		byKey[session.Key(s)] = s
	}
	for key, change := range p.modeChanges {
		m, ok := p.Meta[key]
		if !ok {
			delete(p.modeChanges, key)
			continue
		}
		if !change.acknowledged {
			if msg := live.ReadPermissionError(change.id, change.startedAt); msg != "" {
				live.ClearPermissionError(change.id)
				delete(p.modeChanges, key)
				m.YoloPending = ""
				p.Meta[key] = m
				p.notice = "Permissions: " + msg
				continue
			}
			if m.YoloPending != "" {
				continue
			}
			if m.Yolo == change.on {
				delete(p.modeChanges, key)
				if change.on {
					p.flash("YOLO mode activated")
				} else {
					p.flash("YOLO mode disabled")
				}
				continue
			}
			if time.Now().After(change.until) {
				delete(p.modeChanges, key)
				continue
			}
			if change.on {
				m.YoloPending = "on"
			} else {
				m.YoloPending = "off"
			}
			p.Meta[key] = m
			continue
		}
		// An acknowledged in-place toggle (e.g. Codex thread/settings/update)
		// applies to subsequent turns and may not flush to the transcript until
		// the next turn starts. Keep showing the acknowledged mode until the
		// transcript records a newer setting or natively matches.
		s := byKey[key]
		if m.Yolo == change.on || (!s.BypassAt.IsZero() && s.BypassAt.After(change.bypassAt)) {
			delete(p.modeChanges, key)
			continue
		}
		m.Yolo = change.on
		p.Meta[key] = m
	}
}

func (p *picker) choosePermissions() bool {
	s, ok := p.cur()
	if !ok || p.locations.focused || len(p.marks) > 0 || p.visual >= 0 {
		p.notice = "YOLO: highlight one Session without marks"
		return false
	}
	if s.NonAgent {
		p.flash("Not an agent Session")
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
	extPerm := strings.HasPrefix(h.Format, "adapter:") && harness.ExternalHasCapability(p.Config, h, adapter.CapPermissionMode)
	if !extPerm && (h.SkipPermissions == "" || len(h.ResumeArgv) == 0) {
		p.notice = h.Name + " has no configured YOLO on/off modes"
		return false
	}
	if s.LivePane != "" {
		if h.Format == "opencode" {
			p.notice = h.Name + ": this client hasn’t reported its conversation ID (run `ax hook install opencode` or launch via `ax opencode`)"
		} else {
			p.notice = h.Name + ": this client hasn’t reported its conversation ID; no permissions changed"
		}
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
			p.rememberMode(s, on, true)
			if on {
				p.flash("YOLO mode activated")
			} else {
				p.flash("YOLO mode disabled")
			}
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

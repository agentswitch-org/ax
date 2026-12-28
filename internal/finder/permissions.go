package finder

import (
	"time"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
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

func yoloModeName(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func (p *picker) flashYoloMode(on bool) {
	if on {
		p.flash("YOLO mode activated")
	} else {
		p.flash("YOLO mode disabled")
	}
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
		m.Yolo, m.YoloPending = on, ""
	} else {
		m.YoloPending = yoloModeName(on)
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
				p.flashYoloMode(change.on)
				continue
			}
			if time.Now().After(change.until) {
				delete(p.modeChanges, key)
				continue
			}
			m.YoloPending = yoloModeName(change.on)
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
	key := session.Key(s)
	m := p.Meta[key]
	if c, ok := p.modeChanges[key]; ok && time.Now().Before(c.until) && !c.acknowledged {
		p.notice = "Permission restart already in progress"
		return false
	}
	on := !m.Yolo
	mode := yoloModeName(on)
	var pane mux.Pane
	if p.Inventory != nil {
		pane = p.Inventory.LiveSessions[key]
	}
	target, applied, err := service.SelectPermissions(p.Config, s, mode, m.State == state.Live, pane, p.CodexPermissions)
	if err != nil {
		p.reportError("", err)
		return false
	}
	if applied {
		p.rememberMode(s, on, true)
		p.flashYoloMode(on)
		return false
	}
	c := Choice{Picked: []session.Session{s}, Permissions: mode, OwnerPID: target.PID, OwnerStart: target.Start}
	if target.Location.IsTarget() {
		c.ResumeLocations = map[string]mux.Location{key: target.Location}
	} else if target.PID == 0 {
		if rows := p.locations.distinctRecoveryWindows(p.locations.rememberedWindows(key)); len(rows) == 1 {
			c.ResumeLocations = map[string]mux.Location{key: rows[0].Location}
		}
	}
	// No destination dialog or implicit move: a stopped Session with ambiguous
	// history follows the ordinary default launch route, never another live pane.
	p.choice = c
	return true
}

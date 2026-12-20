package finder

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type remoteRename struct {
	host     config.Host
	previous []string // superseded names still possible in cached reports
	name     string   // last acknowledged name
	pending  string
	until    time.Time
}

type renameResult struct {
	key string
	err error
}

func (p *picker) startRemoteRename(s session.Session, name string) {
	i := slices.IndexFunc(p.Config.Hosts, func(h config.Host) bool { return h.Name == s.Host })
	if i < 0 {
		p.notice = "Unknown host: " + s.Host
		return
	}
	if p.renames == nil {
		p.renames = make(map[string]remoteRename)
		p.renameReady = make(chan renameResult, 1)
	}
	key, host := session.Key(s), p.Config.Hosts[i]
	edit := p.renames[key]
	if edit.host != host || time.Now().After(edit.until) {
		edit = remoteRename{host: host, name: s.Name}
	}
	edit.pending = name
	p.renames[key] = edit
	rename, ready, done := p.RemoteRename, p.renameReady, p.done
	go func() {
		err := rename(host, s.ID, name)
		select {
		case ready <- renameResult{key, err}:
		case <-done:
		}
	}()
}

func (p *picker) actionAlert() string {
	var pending string
	for _, edit := range p.renames {
		if edit.pending != "" {
			if pending != "" {
				return view.ANSI("1;36", "Renaming Sessions…")
			}
			pending = edit.host.Name
		}
	}
	if pending != "" {
		return view.ANSI("1;36", "Renaming on "+pending+"…")
	}
	return p.flashText
}

func (p *picker) finishRemoteRename(r renameResult) {
	edit := p.renames[r.key]
	if r.err != nil {
		if time.Now().Before(edit.until) {
			edit.pending = ""
			p.renames[r.key] = edit
		} else {
			delete(p.renames, r.key)
		}
		detail := strings.Join(strings.FieldsFunc(view.StripANSI(r.err.Error()), unicode.IsControl), " ")
		if errors.Is(r.err, context.DeadlineExceeded) {
			detail = "timed out; check the name before retrying"
		}
		p.notice = "Rename on " + edit.host.Name + ": " + detail
		return
	}
	if !slices.Contains(p.Config.Hosts, edit.host) {
		delete(p.renames, r.key)
		p.notice = "Renamed on the previous host; configuration changed"
		return
	}
	ref := p.cursorRef()
	edit.previous = append(edit.previous, edit.name)
	edit.name, edit.pending = edit.pending, ""
	edit.until = time.Now().Add(12 * time.Second)
	p.renames[r.key] = edit
	for i := range p.Sessions {
		if session.Key(p.Sessions[i]) == r.key {
			p.Sessions[i].Name = edit.name
			break
		}
	}
	p.rowText = map[columnTextKey]string{}
	p.applySort()
	p.recomputeKeeping(ref)
	p.flash("Renamed on " + edit.host.Name)
}

// The picker can receive a queued snapshot and several reindexes of the same
// cached peer report before the next poll. Cover only that old name, never a
// different writer's edit, a replaced host or a later change after confirmation.
func (p *picker) reconcileRename(key string, s *session.Session) {
	edit, ok := p.renames[key]
	if !ok || edit.until.IsZero() {
		return
	}
	if s.Name != edit.name && slices.Contains(edit.previous, s.Name) && time.Now().Before(edit.until) && slices.Contains(p.Config.Hosts, edit.host) {
		s.Name = edit.name
	} else if edit.pending == "" {
		delete(p.renames, key)
	}
}

package finder

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

// Keep attribution separate from the native Target and recovery indexes. A
// local history is scoped by harness as well as ID, never by PID or pane.
type logicalSession struct{ key, harness string }

type logicalInfo struct {
	host, project string
	clients       *broker.ClientRegistry
}

func (p *picker) syncLogicalLocations(rows []session.Session, refresh bool) {
	if refresh {
		if p.clientIndex == nil {
			p.clientIndex = new(broker.ClientHistoryIndex)
		}
		p.clientIndex.Refresh()
	}
	var next map[logicalSession]logicalInfo
	for _, s := range rows {
		if s.NonAgent {
			continue
		}
		id := logicalSession{session.Key(s), s.Harness}
		clients := p.locations.logical[id].clients
		if refresh && s.Host == "" {
			clients = p.clientIndex.Lookup(s.Harness, s.ID)
		}
		project := strings.TrimSpace(session.LabelValue(s.Labels, "project"))
		if strings.IndexFunc(project, unicode.IsControl) >= 0 {
			project = ""
		}
		if project == "" && clients == nil {
			continue
		}
		if next == nil {
			next = make(map[logicalSession]logicalInfo)
		}
		next[id] = logicalInfo{s.Host, project, clients}
	}
	p.locations.logical = next
}

func clientKind(origin broker.ClientOrigin) string {
	switch origin.Kind {
	case "web":
		return "Web"
	case "cli", "http", "mcp", "acp", "ssh", "rpc":
		return strings.ToUpper(origin.Kind)
	case "local":
		return "Local"
	case "tty":
		mux, _, _ := strings.Cut(origin.Location, ":")
		switch mux {
		case "tmux", "zellij", "herdr", "herdr-app", "tern", "rex":
			return mux + " TTY"
		}
		return "Terminal"
	}
	return "Unknown"
}

func clientLabel(origin broker.ClientOrigin) string {
	kind := clientKind(origin)
	if origin.ID == "" {
		return kind
	}
	// Registry IDs are opaque hex. Never render arbitrary history strings.
	id := origin.ID
	if strings.Trim(id, "0123456789abcdef") != "" {
		id = fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	}
	if len(id) > 8 {
		id = id[:4] + "…" + id[len(id)-4:]
	}
	return kind + " " + id
}

func (l *locationSidebar) appendLogicalRows() {
	l.members = nil
	if len(l.logical) == 0 {
		return
	}
	// Intersect with All Locations in the selected mux. This includes every
	// verified viewer, not only the representative in the Target column.
	scope := *l
	scope.selectRow(locationRow{})
	l.members = make(map[string]map[logicalSession]bool)
	for _, section := range []string{"Projects", "Clients"} {
		group := locGroupKey("logical", section)
		var children []locationRow
		add := func(id logicalSession, key, label string) {
			key = group + ":" + key
			if l.members[key] == nil {
				l.members[key] = make(map[logicalSession]bool)
				children = append(children, locationRow{groupKey: group, groupDim: section, filterKey: key, filterLabel: label})
			}
			l.members[key][id] = true
			if l.members[group] == nil {
				l.members[group] = make(map[logicalSession]bool)
			}
			l.members[group][id] = true
		}
		for id, info := range l.logical {
			if !l.queryAllowsHost(info.host) || l.hostFilter != "" && cmp.Or(info.host, "local") != l.hostFilter {
				continue
			}
			if scope.agents != nil && !scope.agents[id.key] {
				continue
			}
			if section == "Projects" {
				if info.project != "" {
					add(id, info.project, info.project)
				}
			} else if info.clients != nil {
				for _, c := range info.clients.Clients {
					if c.ID != "" && clientKind(c.ClientOrigin) != "Unknown" {
						add(id, c.Kind+":"+c.ID, clientLabel(c.ClientOrigin))
					}
				}
			}
		}
		if len(children) == 0 {
			continue
		}
		slices.SortFunc(children, func(a, b locationRow) int {
			return cmp.Or(strings.Compare(a.filterLabel, b.filterLabel), strings.Compare(a.filterKey, b.filterKey))
		})
		// A short display ID is never the identity. Keep even matching
		// abbreviations distinguishable, in the same order when reversed.
		for i := 1; i < len(children); i++ {
			if children[i-1].filterLabel == children[i].filterLabel {
				base := children[i].filterLabel
				for j := i - 1; j < len(children) && children[j].filterLabel == base; j++ {
					children[j].filterLabel = fmt.Sprintf("%d. %s", j-i+2, base)
				}
			}
		}
		if l.desc {
			slices.Reverse(children)
		}
		l.groupCounts[group] = len(children)
		l.rows = append(l.rows, locationRow{sectionHeader: section, groupKey: group, groupDim: section, filterKey: group})
		l.rows = append(l.rows, children...)
	}
}

func (p *picker) editProject(sel []session.Session, items []labelItem) {
	var initial string
	for _, item := range items {
		if value, ok := strings.CutPrefix(item.label, "project="); ok && item.n == len(sel) {
			initial = value
			break
		}
	}
	value, accepted := p.sc.editText(initial, func(text string) []string {
		return p.overlay(p.sc.textBox("Project ❯ ", "Enter sets project · blank clears · Esc cancels", text))
	})
	if accepted {
		p.applyLabelEdit(sel, "project="+strings.TrimSpace(value))
	}
}

func (p *picker) clientFooter(s session.Session, width, height int) []string {
	h := p.locations.logical[logicalSession{session.Key(s), s.Harness}].clients
	if h == nil || height < 1 || h.ClientCount == 0 && h.LastVisit == nil && h.LastInteraction == nil {
		return nil
	}
	lines := []string{fmt.Sprintf("Clients: %d", h.ClientCount)}
	add := func(what string, e *broker.ClientEvent) {
		if e == nil {
			return
		}
		text := what + " " + clientLabel(e.ClientOrigin)
		if !e.At.IsZero() {
			text += " " + view.Age(e.At)
		}
		last := len(lines) - 1
		if view.Width(lines[last])+view.Width(text)+5 <= width {
			lines[last] += " · " + text
		} else if len(lines) < height {
			lines = append(lines, text)
		}
	}
	add("last visit", h.LastVisit)
	add("last activity", h.LastInteraction)
	for i, line := range lines {
		lines[i] = view.ANSI("2", "  "+line)
	}
	return lines
}

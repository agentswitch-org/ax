package finder

import (
	"strings"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/view"
)

func keyEvent(key string) (ev, bool) {
	if strings.EqualFold(key, "space") {
		key = "space"
	}
	key = keys.NormKey(key)
	for t, name := range eventKeys {
		if strings.EqualFold(key, name) {
			return ev{t: t}, true
		}
	}
	if r, size := utf8.DecodeRuneInString(key); size == len(key) && size > 0 {
		switch r {
		case '↑':
			return ev{t: evUp}, true
		case '↓':
			return ev{t: evDown}, true
		case '←':
			return ev{t: evLeft}, true
		case '→':
			return ev{t: evRight}, true
		}
		return ev{t: evRune, r: r}, true
	}
	if strings.HasPrefix(strings.ToLower(key), "ctrl-") && len(key) == 6 {
		return ev{t: evCtrl, r: rune(key[5])}, true
	}
	return ev{}, false
}

func controlHint(line string, controls []menuControl, x int) (int, bool) {
	line = view.StripANSI(line)
	for i, control := range controls {
		if at := strings.Index(line, control.text); at >= 0 {
			left := view.Width(line[:at])
			if x >= left && x < left+view.Width(control.text) {
				return i, true
			}
		}
	}
	return 0, false
}

func hintEvent(part string, x int) (ev, bool) {
	if x < 0 || x >= view.Width(part) {
		return ev{}, false
	}
	key, label, _ := strings.Cut(part, " ")
	if first, second, paired := strings.Cut(key, "/"); paired && first != "" && second != "" {
		key = first
		if x >= view.Width(first)+1 && x < view.Width(first)+1+view.Width(second) {
			key = second
		} else if a, _, paired := strings.Cut(label, "/"); paired && x >= view.Width(first+"/"+second+" "+a+"/") {
			key = second
		}
	}
	return keyEvent(key)
}

func (p *picker) hintLine() string {
	line, _, _ := p.hintBar(-1)
	return line
}

func (p *picker) hintAt(x, y int) (ev, bool) {
	g := p.geometry()
	hintY := g.promptY
	if p.mode != mNormal {
		hintY++
	}
	if y == hintY {
		_, e, ok := p.hintBar(x)
		return e, ok
	}
	if len(p.matches) == 0 && g.list.contains(x, y) {
		line := y - g.list.y - 1
		lines := p.emptyStateLines()
		if line >= 0 && line < len(lines) {
			text := view.StripANSI(lines[line])
			for _, action := range []keys.Action{keys.ResetView, keys.Help, keys.New} {
				key := p.km.Key(action)
				if at := strings.Index(text, key+" "); key != "" && at >= 0 && x >= view.Width(text[:at]) && x < min(view.Width(text), g.list.w) {
					return keyEvent(key)
				}
			}
		}
	}
	return ev{}, false
}

func (p *picker) activateHint(e ev) bool {
	p.previewFocused = false
	if action := p.km.Lookup(evToKey(e)); action == keys.Help || action == keys.Quit {
		return p.dispatch(action)
	}
	return p.handle(e)
}

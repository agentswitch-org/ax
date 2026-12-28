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

func hitLabeledSpan(plain string, x int, label string) bool {
	if at := strings.Index(plain, label); at >= 0 {
		left := view.Width(plain[:at])
		return x >= left && x < left+view.Width(label)
	}
	return false
}

func controlHint(line string, controls []menuControl, x int) (int, bool) {
	line = view.StripANSI(line)
	for i, control := range controls {
		if hitLabeledSpan(line, x, view.StripANSI(control.text)) {
			return i, true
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
		_, e, ok := p.hintBar(x - g.header.x)
		return e, ok
	}
	if !p.inAXQL() && len(p.matches) == 0 && g.list.contains(x, y) {
		lines := p.emptyStateLines()
		row := y - g.list.y - max(0, (g.list.h-len(lines))/2)
		if row >= 0 && row < len(lines) {
			part := view.StripANSI(view.Fit(lines[row], g.list.w))
			key := p.km.Key(keys.New)
			col := x - g.list.x - max(0, (g.list.w-view.Width(part))/2)
			if key != "" && strings.HasPrefix(part, key+" ") && col >= 0 && col < view.Width(part) {
				return keyEvent(key)
			}
		}
	}
	return ev{}, false
}

func (p *picker) activateHint(e ev) bool {
	if e.t == evAction {
		return p.dispatchAXQLControl(e.r)
	}
	p.previewFocused = false
	if action := p.km.Lookup(evToKey(e)); action == keys.Help || action == keys.Quit {
		return p.dispatch(action)
	}
	return p.handle(e)
}

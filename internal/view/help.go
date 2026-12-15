package view

import (
	"strconv"
	"strings"
	"sync"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/keys"
)

type hItem struct{ key, desc string }

var (
	helpCacheMu sync.Mutex
	helpCache   = map[string]string{}
)

func helpCacheKey(km keys.Map, cols int) string {
	var b strings.Builder
	b.Grow(256)
	b.WriteString(strconv.Itoa(cols))
	b.WriteByte('|')
	b.WriteString(build.Display())
	for _, d := range keys.Defs {
		b.WriteByte('|')
		for i, k := range km.Keys(d.Action) {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(k)
		}
	}
	return b.String()
}

func Help(km keys.Map, rows, cols int) string {
	cacheKey := helpCacheKey(km, cols)
	helpCacheMu.Lock()
	if cached, ok := helpCache[cacheKey]; ok {
		helpCacheMu.Unlock()
		return cached
	}
	helpCacheMu.Unlock()
	group := func(dst []hItem, name string, first ...hItem) []hItem {
		dst = append(dst, hItem{key: strings.ToUpper(name)})
		dst = append(dst, first...)
		for _, d := range keys.Defs {
			if bindings := km.Keys(d.Action); d.Group == name && len(bindings) > 0 {
				dst = append(dst, hItem{strings.Join(bindings, " / "), d.Desc})
			}
		}
		return dst
	}
	left := []hItem{
		{key: "START HERE"},
		{strings.Join(km.Keys(keys.Filter), " / "), "find a session across columns"},
		{"enter", "keep search while typing; open while browsing"},
	}
	for _, name := range []string{"move", "sort", "view", "search"} {
		left = group(append(left, hItem{}), name)
	}
	left = append(left, hItem{"esc", "clear the query or selection; view filters stay"})
	right := []hItem{
		{key: "LOCATIONS"},
		{"← marker", "Target where this picker opened"},
		{"Enter", "show Sessions; focus a shell-only Target"},
		{"Esc", "back from Sessions"},
		{km.Key(keys.New), "new session in an existing or new Target"},
		{"t", "create an empty mux location"},
		{km.Key(keys.MuxFilter), "cycle active multiplexer filter"},
		{"g", "go to All Locations"},
		{km.Key(keys.Visual), "select a Location range; repeat to mark"},
		{km.Key(keys.Mark), "toggle a Location mark and move down"},
		{"x", "forget marked closed Locations; Esc clears marks"},
		{"g then x", "forget unused closed Locations with history shown"},
	}
	right = group(append(right, hItem{}), "preview")
	right = group(append(right, hItem{}), "session", hItem{"enter", "open or resume the selection, no flags"})
	right = append(right, hItem{}, hItem{key: "MOUSE"},
		hItem{"click", "cycle state/group; select rows; sort headers"},
		hItem{"double-click", "open the selected session"},
		hItem{"drag", "resize column edges/panes; select rows"},
		hItem{"→ Locations", "drag Sessions to move to Target"},
		hItem{"wheel", "move rows or scroll the preview"})
	right = group(append(right, hItem{}), "quit")

	single := cols < 100
	if single {
		left = append(append(left, hItem{}), right...)
		right = nil
	}
	keyW, descW := 0, 0
	for _, list := range [][]hItem{left, right} {
		for _, item := range list {
			if item.desc != "" {
				keyW, descW = max(keyW, Width(item.key)), max(descW, Width(item.desc))
			}
		}
	}
	colW := max(1, min((cols-7)/2, keyW+descW+6))
	if single {
		colW = max(cols-4, 1)
	}
	keyW = min(keyW, max(colW-8, 1))
	descW = colW - keyW - 6
	width, separator := 2*colW+5, colW+2
	if single {
		width = colW + 2
	}
	itemAt := func(items []hItem, i int) string {
		if i >= len(items) || items[i].key == "" {
			return ""
		}
		item := items[i]
		if item.desc == "" {
			return "  " + ANSI("1;36", Clip(item.key, colW-2))
		}
		return "    " + ANSI("1", Pad(item.key, keyW)) + "  " + Clip(item.desc, descW)
	}
	border := func(left, fill, right string) string { return ANSI("90", left+strings.Repeat(fill, width)+right) }
	junction := func(left, middle, right string) string {
		if single {
			return border(left, "─", right)
		}
		return ANSI("90", left+strings.Repeat("─", separator)+middle+strings.Repeat("─", max(width-separator-1, 0))+right)
	}
	full := func(text string) string {
		padding := max(0, width-Width(text))
		return ANSI("90", "│") + strings.Repeat(" ", padding/2) + text + strings.Repeat(" ", padding-padding/2) + ANSI("90", "│")
	}
	lines := []string{border("╭", "─", "╮"), full(ANSI("2", Clip("ax "+build.Display(), width))), junction("├", "┬", "┤")}
	n := max(len(left), len(right))
	for i := range n {
		line := ANSI("90", "│") + " " + Pad(itemAt(left, i), colW) + " "
		if !single {
			line += ANSI("90", "│") + " " + Pad(itemAt(right, i), colW) + " "
		}
		lines = append(lines, line+ANSI("90", "│"))
	}
	lines = append(lines, junction("├", "┴", "┤"),
		full(ANSI("2", Clip("from a shell:  ax list  ·  ax attach <id>  ·  ax new", width))),
		full(ANSI("2", Clip("feedback  ·  support@agentswitch.org", width))), border("╰", "─", "╯"))
	indent := strings.Repeat(" ", max(0, (cols-width-2)/2))
	for i := range lines {
		lines[i] = indent + lines[i]
	}
	out := strings.Join(lines, "\n")
	helpCacheMu.Lock()
	if len(helpCache) >= 16 {
		clear(helpCache)
	}
	helpCache[cacheKey] = out
	helpCacheMu.Unlock()
	return out
}

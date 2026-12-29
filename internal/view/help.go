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

type hSection struct {
	title string
	items []hItem
}

func flattenHelpSections(sections []hSection) []hItem {
	var out []hItem
	for _, sec := range sections {
		if len(sec.items) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, hItem{})
		}
		out = append(out, hItem{key: sec.title})
		out = append(out, sec.items...)
	}
	return out
}

func filterHelpSections(sections []hSection, tokens []string) ([]hSection, int) {
	if len(tokens) == 0 {
		total := 0
		for _, sec := range sections {
			total += len(sec.items)
		}
		return sections, total
	}
	var out []hSection
	total := 0
	for _, sec := range sections {
		var kept []hItem
		secLower := strings.ToLower(sec.title)
		for _, item := range sec.items {
			if item.key == "" {
				continue
			}
			hay := secLower + " " + strings.ToLower(item.key) + " " + strings.ToLower(item.desc)
			matched := true
			for _, tok := range tokens {
				if !strings.Contains(hay, tok) {
					matched = false
					break
				}
			}
			if matched {
				kept = append(kept, item)
			}
		}
		if len(kept) > 0 {
			out = append(out, hSection{title: sec.title, items: kept})
			total += len(kept)
		}
	}
	return out, total
}

func Help(km keys.Map, rows, cols int) string {
	return HelpFiltered(km, rows, cols, "")
}

func HelpFiltered(km keys.Map, rows, cols int, query string) string {
	trimmed := strings.TrimSpace(query)
	var cacheKey string
	if trimmed == "" {
		cacheKey = helpCacheKey(km, cols)
		helpCacheMu.Lock()
		if cached, ok := helpCache[cacheKey]; ok {
			helpCacheMu.Unlock()
			return cached
		}
		helpCacheMu.Unlock()
	}
	groupSec := func(name string, first ...hItem) hSection {
		items := append([]hItem(nil), first...)
		for _, d := range keys.Defs {
			if bindings := km.Keys(d.Action); d.Group == name && len(bindings) > 0 {
				items = append(items, hItem{strings.Join(bindings, " / "), d.Desc})
			}
		}
		return hSection{title: strings.ToUpper(name), items: items}
	}
	searchSec := groupSec("search")
	idSearchKey := "ID search"
	if k := km.Key(keys.Filter); k != "" {
		idSearchKey = k + " + ID"
	}
	searchSec.items = append(searchSec.items,
		hItem{"AXQL inline", "Enter line; Shift-Enter/^R run; Esc NORMAL; v/V VISUAL"},
		hItem{"AXQL editor", "[axql] auto: nvim, vim, vi, nano, builtin; check PATH if missing"},
		hItem{"AXQL Neovim", "0.10+; :w draft; :q quit; :q! discard; NORMAL Tab results"},
		hItem{"Nvim INSERT", "auto suggestions; Tab/^N next; ^P prev; ^Y accept; ^E dismiss"},
		hItem{"AXQL PTY", "vim/vi :wq; nano ^O Enter ^X; then ^R run or i reopen"},
		hItem{"AXQL Ctrl-X", "built-in only: external editor; [axql] editor = \"builtin\""},
		hItem{"AXQL J/K", "down/up: NORMAL editor, results, detail (visible panes only)"},
		hItem{"AXQL grid", "hjkl cells; g/G page ends; 0/$ columns; d/u half page"},
		hItem{"AXQL select", "v page rectangle; V all SELECT rows; h/l extend columns"},
		hItem{"AXQL yank", "y cell/selection (4 MiB); Esc clears; plain y confirms writes"},
		hItem{"AXQL detail", "hjkl text; v chars; V lines; g/G ends; y copy; ^D/^U scroll"},
		hItem{"AXQL pages", "{/} results; [/] page; f view"},
		hItem{"AXQL results", "e hide/show editor; i edit; a apply all pages to AX; Esc back"},
		hItem{"AX scopes", "click a query count or Esc to clear; Session, Location, verified Host"},
		hItem{"AXQL LIKE", `'%term%' or %term%: % and _ are wildcards; use = for literals`},
		hItem{idSearchKey, "reveal hidden subagent in view by ID / 8+ prefix"},
		hItem{"esc", "clear the query or selection; view filters stay"},
	)
	leftSections := []hSection{
		{title: "START HERE", items: []hItem{
			{strings.Join(km.Keys(keys.Filter), " / "), "find a session across columns"},
			{"enter", "keep search while typing; open while browsing"},
		}},
		groupSec("move"),
		groupSec("sort"),
		groupSec("view"),
		{title: "SESSION STATE", items: []hItem{
			{"Top-level", "hide native and ax.parent=ID subagents"},
			{"Live top-level", "running top-level Sessions; hides subagents"},
			{"All + subagents", "include workers; default on Live Locations"},
			{"Live + subagents", "include running subagents"},
			{"Subagents", "only non-archived subagents"},
			{"Needs you", "includes subagent alerts"},
			{"f filters", "OR within set, AND across sets & State; c clears"},
			{"[picker]", "states, filters, multi-field groups, panes & views"},
		}},
		searchSec,
	}
	collapseAllKey := km.Key(keys.CollapseAll)
	expandAllKey := km.Key(keys.ExpandAll)
	foldAllKey := strings.Trim(collapseAllKey+" / "+expandAllKey, " /")
	rightSections := []hSection{
		{title: "LOCATIONS", items: []hItem{
			{"← marker", "Where AgentSwitch opened"},
			{"Enter", "show Sessions or focus a shell-only Location"},
			{"Esc", "clear selection or filter, or return to Sessions"},
			{"/ or i", "filter Locations by name"},
			{"Projects", "filter by project tag without moving Sessions"},
			{"Client", "terminal type (tmux, Tern, Rex, etc.)"},
			{"Clients", "local visits and activity by connection"},
			{"Managed", "AX owns the Session; no native edits here"},
			{km.Key(keys.GroupBy), "group Locations (Host, Client, or custom preset)"},
			{km.Key(keys.Filters), "Location state, filters, and presets"},
			{km.Key(keys.Fold), "collapse or expand selected Location"},
			{"h", "collapse or move up one level"},
			{"l", "expand or switch to Sessions"},
			{foldAllKey, "collapse or expand all Locations"},
			{km.Key(keys.New), "new Session in an existing or new Location"},
			{"t", "create an empty Location"},
			{km.Key(keys.MuxFilter), "cycle Client filter"},
			{km.Key(keys.ToggleClosed), "show or hide closed Locations"},
			{km.Key(keys.TogglePanes), "toggle or choose non-agent panes preset"},
			{"s", "reverse Location sort order"},
			{"R", "rename selected Location"},
			{"M", "move Location or reorder tab left/right"},
			{"S", "swap Locations in tmux"},
			{"g / G", "All Locations / end of list"},
			{km.Key(keys.Visual), "visual: j/k or J/K extend; repeat to mark"},
			{km.Key(keys.Mark), "toggle a Location mark and move down"},
			{km.Key(keys.Yank), "copy live Session IDs from selected Locations"},
			{"x", "close selected terminals and forget Locations"},
			{km.Key(keys.ToggleArchived), "hide Locations here without closing terminals"},
			{"g then x", "forget unused closed Locations with history shown"},
		}},
		groupSec("preview"),
		groupSec("session",
			hItem{"enter", "focus open view in this client first; else split/tab"},
			hItem{"popup / pick", "if unopened: split pane (idle zsh/inline) or new tab"},
			hItem{"ax attach ID", "always join inline here (never focuses another tab)"},
			hItem{"Ctrl+]", "detach this managed client, not the agent"},
			hItem{"Ctrl-s a", "viewer-only inline switch (not the Client launcher)"},
		),
		{title: "MOUSE", items: []hItem{
			{"click", "cycle Host/Client/State/Group/Panes; open filters; sort"},
			{"dbl-click edge", "auto-fit column or Locations width to longest cell"},
			{"double-click", "open the selected session"},
			{"drag", "resize column edges/panes; select rows"},
			{"→ Locations", "prefer attached Location (managed) or move"},
			{"wheel", "move rows or scroll the preview"},
		}},
		groupSec("quit"),
	}

	tokens := strings.Fields(strings.ToLower(trimmed))
	leftFiltered, leftCount := filterHelpSections(leftSections, tokens)
	rightFiltered, rightCount := filterHelpSections(rightSections, tokens)
	totalMatches := leftCount + rightCount

	left := flattenHelpSections(leftFiltered)
	right := flattenHelpSections(rightFiltered)

	single := cols < 100 || (trimmed != "" && (len(left) == 0 || len(right) == 0))
	if single {
		if len(left) > 0 && len(right) > 0 {
			left = append(append(left, hItem{}), right...)
		} else if len(left) == 0 {
			left = right
		}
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
	if trimmed != "" && totalMatches == 0 {
		msg := "No keybindings match \"" + trimmed + "\""
		keyW, descW = 0, max(Width(msg), 36)
	}
	colW := max(1, min((cols-7)/2, keyW+descW+6))
	if single {
		colW = max(cols-4, 1)
		if trimmed != "" && cols >= 80 {
			colW = min(colW, max(keyW+descW+6, 62))
		}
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
	headerText := "ax " + build.Display()
	if trimmed != "" {
		suffix := "matches"
		if totalMatches == 1 {
			suffix = "match"
		}
		headerText += "  ·  /" + trimmed + "  (" + strconv.Itoa(totalMatches) + " " + suffix + ")"
	}
	lines := []string{border("╭", "─", "╮"), full(ANSI("2", Clip(headerText, width))), junction("├", "┬", "┤")}
	if trimmed != "" && totalMatches == 0 {
		lines = append(lines, full(ANSI("2", Clip("No keybindings match \""+trimmed+"\"", width))))
	} else {
		n := max(len(left), len(right))
		for i := range n {
			line := ANSI("90", "│") + " " + Pad(itemAt(left, i), colW) + " "
			if !single {
				line += ANSI("90", "│") + " " + Pad(itemAt(right, i), colW) + " "
			}
			lines = append(lines, line+ANSI("90", "│"))
		}
	}
	lines = append(lines, junction("├", "┴", "┤"),
		full(ANSI("2", Clip("from a shell:  ax list  ·  ax attach <id>  ·  ax new", width))),
		full(ANSI("2", Clip("feedback  ·  support@agentswitch.org", width))), border("╰", "─", "╯"))
	indent := strings.Repeat(" ", max(0, (cols-width-2)/2))
	for i := range lines {
		lines[i] = indent + lines[i]
	}
	out := strings.Join(lines, "\n")
	if trimmed == "" {
		helpCacheMu.Lock()
		if len(helpCache) >= 16 {
			clear(helpCache)
		}
		helpCache[cacheKey] = out
		helpCacheMu.Unlock()
	}
	return out
}

package view

import (
	_ "embed"
	"strings"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/keys"
)

//go:embed banner.txt
var bannerArt string

type hItem struct{ key, desc string }

func Help(km keys.Map, rows, cols int) string {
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
	right := group(nil, "preview")
	right = group(append(right, hItem{}), "session", hItem{"enter", "open or resume the selection, no flags"})
	right = group(append(right, hItem{}), "quit")

	keyW, descW := 0, 0
	for _, list := range [][]hItem{left, right} {
		for _, item := range list {
			if item.desc != "" {
				keyW, descW = max(keyW, Width(item.key)), max(descW, Width(item.desc))
			}
		}
	}
	colW := max(keyW+14, min((cols-7)/2, keyW+descW+6))
	descW = colW - keyW - 6
	width, separator := 2*colW+5, colW+2
	itemAt := func(items []hItem, i int) string {
		if i >= len(items) || items[i].key == "" {
			return ""
		}
		item := items[i]
		if item.desc == "" {
			return "  " + ANSI("1;33", Clip(item.key, colW-2))
		}
		return "    " + ANSI("1;37", Pad(item.key, keyW)) + "  " + Clip(item.desc, descW)
	}
	border := func(left, fill, right string) string { return ANSI("90", left+strings.Repeat(fill, width)+right) }
	junction := func(left, middle, right string) string {
		return ANSI("90", left+strings.Repeat("═", separator)+middle+strings.Repeat("═", width-separator-1)+right)
	}
	full := func(text string) string {
		padding := max(0, width-Width(text))
		return ANSI("90", "║") + strings.Repeat(" ", padding/2) + text + strings.Repeat(" ", padding-padding/2) + ANSI("90", "║")
	}
	lines := []string{border("╔", "═", "╗")}
	banner := strings.Split(strings.TrimRight(bannerArt, "\n"), "\n")
	bannerW := 0
	for _, line := range banner {
		bannerW = max(bannerW, Width(line))
	}
	n := max(len(left), len(right))
	if rows >= len(banner)+n+9 && width >= bannerW {
		for _, line := range banner {
			lines = append(lines, full(ANSI("1;36", line)))
		}
		lines = append(lines, full(ANSI("2", "agentswitch  ·  "+build.Display())), junction("╠", "╤", "╣"))
	}
	for i := range n {
		lines = append(lines, ANSI("90", "║")+" "+Pad(itemAt(left, i), colW)+" "+ANSI("90", "│")+" "+Pad(itemAt(right, i), colW)+" "+ANSI("90", "║"))
	}
	lines = append(lines, junction("╠", "╧", "╣"),
		full(ANSI("2", Clip("from a shell:  ax list  ·  ax attach <id>  ·  ax new", width))),
		full(ANSI("2", "feedback  ·  support@agentswitch.org")), border("╚", "═", "╝"))
	indent := strings.Repeat(" ", max(0, (cols-width-2)/2))
	for i := range lines {
		lines[i] = indent + lines[i]
	}
	tip := "press any key to close"
	return strings.Repeat("\n", max(0, (rows-len(lines)-2)/2)) + strings.Join(lines, "\n") + "\n\n" +
		strings.Repeat(" ", max(0, (cols-len(tip))/2)) + ANSI("2", tip) + "\n"
}

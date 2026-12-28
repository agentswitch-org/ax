package finder

import (
	"fmt"
	"strings"
	"sync"

	"github.com/agentswitch-org/ax/internal/view"
)

// ext_linegrid, without ext_multigrid: Neovim composites its own windows,
// menus and command line into grid 1. Only AX writes to the real terminal.
type nvimGrid struct {
	mu     sync.Mutex
	rows   [][]nvimCell
	styles map[int]string
	x, y   int
	mode   string
	wake   chan struct{}
}

type nvimCell struct {
	text string
	hl   int
}

func nvimInt(v any) int {
	switch n := v.(type) {
	case int64:
		return int(n)
	case uint64:
		return int(n)
	}
	return 0
}

func nvimStyle(attr map[string]any) string {
	var parts []string
	for _, f := range []struct{ name, code string }{{"bold", "1"}, {"italic", "3"}, {"underline", "4"}, {"undercurl", "4"}, {"reverse", "7"}, {"strikethrough", "9"}} {
		if attr[f.name] == true {
			parts = append(parts, f.code)
		}
	}
	for i, name := range []string{"foreground", "background"} {
		if raw, ok := attr[name]; ok {
			c := nvimInt(raw)
			parts = append(parts, fmt.Sprintf("%d;2;%d;%d;%d", 38+i*10, (c>>16)&255, (c>>8)&255, c&255))
		}
	}
	return strings.Join(parts, ";")
}

func (g *nvimGrid) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

func (g *nvimGrid) redraw(updates ...[]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, update := range updates {
		if len(update) == 0 {
			continue
		}
		for _, raw := range update[1:] {
			a, _ := raw.([]any)
			switch update[0] {
			case "flush":
				g.signal()
			case "mode_change":
				g.mode, _ = a[0].(string)
			case "hl_attr_define":
				attr, _ := a[1].(map[string]any)
				g.styles[nvimInt(a[0])] = nvimStyle(attr)
			case "grid_resize":
				w, h := nvimInt(a[1]), nvimInt(a[2])
				rows := make([][]nvimCell, h)
				for y := range rows {
					rows[y] = make([]nvimCell, w)
					if y < len(g.rows) {
						copy(rows[y], g.rows[y])
					}
				}
				g.rows = rows
			case "grid_clear":
				for _, row := range g.rows {
					clear(row)
				}
			case "grid_cursor_goto":
				g.y, g.x = nvimInt(a[1]), nvimInt(a[2])
			case "grid_line":
				row, x := g.rows[nvimInt(a[1])], nvimInt(a[2])
				cells, _ := a[3].([]any)
				hl := 0
				for _, item := range cells {
					cell := item.([]any)
					text := cell[0].(string)
					if len(cell) > 1 {
						hl = nvimInt(cell[1])
					}
					repeat := 1
					if len(cell) > 2 {
						repeat = nvimInt(cell[2])
					}
					// Empty text marks the continuation cell of a wide glyph.
					if text == "" {
						text = "\x00"
					} else if len(text) != 1 || text[0] < ' ' || text[0] >= 127 {
						text = sanitizeAXQLDisplay(text)
					}
					for range repeat {
						row[x] = nvimCell{text, hl}
						x++
					}
				}
			case "grid_scroll":
				top, bottom, left, right, delta := nvimInt(a[1]), nvimInt(a[2]), nvimInt(a[3]), nvimInt(a[4]), nvimInt(a[5])
				// Neovim sends newly exposed cells in subsequent grid_line events.
				for i := top; i < bottom; i++ {
					y := i
					if delta < 0 {
						y = bottom - 1 - (i - top)
					}
					if src := y + delta; src >= top && src < bottom {
						copy(g.rows[y][left:right], g.rows[src][left:right])
					}
				}
			}
		}
	}
}

func (g *nvimGrid) render(width, height int, focused bool) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, height)
	for y, row := range g.rows[:min(height, len(g.rows))] {
		var line, run strings.Builder
		style := ""
		flush := func() {
			if run.Len() > 0 {
				line.WriteString(view.ANSI(style, run.String()))
				run.Reset()
			}
		}
		for x, c := range row[:min(width, len(row))] {
			if c.text == "\x00" {
				continue
			}
			next := g.styles[c.hl]
			if focused && x == g.x && y == g.y {
				next = "1;7"
			}
			if next != style {
				flush()
				style = next
			}
			if c.text == "" {
				run.WriteByte(' ')
			} else {
				run.WriteString(c.text)
			}
		}
		flush()
		out[y] = view.Fit(" "+line.String(), width+2)
	}
	return out
}

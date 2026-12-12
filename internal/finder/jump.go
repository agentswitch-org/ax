package finder

import (
	"cmp"
	"context"
	"encoding/base64"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

const jumpRows = 8

func (p *picker) jumpModal() (session.Session, bool) {
	cands := append([]session.Session(nil), p.Sessions...)
	view.Sort(p.Config, cands, p.Models, -1, true, p.Meta)
	texts := make([]string, len(cands))
	for i, s := range cands {
		alias := ""
		if s.Format == "antigravity" || s.Harness == "agy" {
			alias = "antigravity"
		}
		texts[i] = strings.Join([]string{
			s.Name, s.Title, view.TildePath(s.Dir), strings.Join(s.Labels, " "), s.Harness, alias, s.ID,
		}, " ")
	}
	selected, _, ok := chooseItems(p.sc, func(query string) []session.Session {
		return fuzzy.Rank(strings.TrimSpace(query), cands, jumpRows, func(i int) string { return texts[i] })
	}, func(query string, shown []session.Session, menu *menuState) []string {
		return p.overlay(p.jumpBox(query, shown, menu))
	}, chooseOptions{vim: p.Config.PopupVimOn(), resetOnQuery: true})
	return selected, ok
}

func (p *picker) jumpBox(query string, shown []session.Session, menu *menuState) []string {
	inner := 64
	if m := p.sc.cols - 6; m > 0 && inner > m {
		inner = m
	}
	var body []string
	if len(shown) == 0 {
		body = append(body, view.ANSI("2", "(no match)"))
	}
	for i, s := range shown {
		name := cmp.Or(s.Name, s.Title, "(no title)")
		line := view.Clip(name, inner*2/5) + view.ANSI("2", " · "+view.Clip(view.TildePath(s.Dir), inner*2/5)+" · "+view.UpdatedAge(s, p.Meta[session.Key(s)]))
		if i == menu.cursor {
			line = "\x1b[7m" + view.Pad(view.StripANSI(line), inner) + "\x1b[0m"
		}
		body = append(body, line)
	}
	return menu.box(p.sc, inner, []string{view.ANSI("1;36", "jump ❯ ") + query + menu.filter.caret()}, body, []string{view.ANSI("2", cmp.Or(menu.filter.hint(), "type to find · enter opens · esc closes"))})
}

func (p *picker) yankSel() {
	s, ok := p.cur()
	if !ok {
		return
	}
	if !yankNative(s.ID) {
		p.sc.out.WriteString("\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(s.ID)) + "\x07")
	}
	p.notice = view.ANSI("1;36", "yanked "+s.ID)
}

func yankNative(text string) bool {
	commands := [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "--clipboard", "--input"}}
	switch runtime.GOOS {
	case "darwin":
		commands = [][]string{{"pbcopy"}}
	case "windows":
		commands = [][]string{{"clip.exe"}, {"clip"}}
	}
	for _, argv := range commands {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c := exec.CommandContext(ctx, argv[0], argv[1:]...)
		if c.Err != nil {
			cancel()
			continue
		}
		c.Stdin = strings.NewReader(text)
		err := c.Run()
		cancel()
		if err == nil {
			return true
		}
	}
	return false
}

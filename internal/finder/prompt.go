package finder

import (
	"context"
	"strings"

	"github.com/agentswitch-org/ax/internal/view"
)

func runPrompt(label, initial string) (string, error) {
	sc, err := openScreen()
	if err != nil {
		return "", err
	}
	defer sc.close()

	text, accepted := sc.editText(initial, func(text string) []string {
		return []string{
			view.Fit(view.ANSI("1;36", "  "+label), sc.cols),
			view.Fit("  ❯ "+text+"\x1b[7m \x1b[0m", sc.cols),
			view.ANSI("90", strings.Repeat("─", sc.cols)),
		}
	})
	if !accepted {
		return "", context.Canceled
	}
	return text, nil
}

func (sc *screen) editText(text string, render func(string) []string) (string, bool) {
	for {
		sc.render(render(text))
		e := <-sc.events
		if sc.acceptResize(e) {
			continue
		}
		switch e.t {
		case evRune:
			text += string(e.r)
		case evBack:
			text = dropLastRune(text)
		case evEnter:
			return text, true
		case evEsc, evCtrlC:
			return "", false
		}
	}
}

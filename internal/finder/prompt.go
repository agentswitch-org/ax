package finder

import (
	"context"
	"slices"
)

func runPrompt(label, prefix, initial string, backdrop []string) (string, error) {
	sc, err := openScreen()
	if err != nil {
		return "", err
	}
	defer sc.close()

	text, accepted := sc.editText(initial, func(text string) []string {
		return composite(slices.Clone(backdrop), sc.textBox(prefix, label, text), sc.rows, sc.cols)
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

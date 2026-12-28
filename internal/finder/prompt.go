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
	inPaste := false
	for {
		if !inPaste {
			sc.render(render(text))
		}
		e, ok := <-sc.events
		if !ok || e.t == evEOF {
			return "", false
		}
		if sc.acceptResize(e) {
			continue
		}
		if inPaste {
			switch e.t {
			case evCtrlC:
				return "", false
			case evPasteEnd:
				inPaste = false
			case evRune:
				if !isUnsafeTerminalRune(e.r) {
					text += string(e.r)
				}
			}
			continue
		}
		switch e.t {
		case evPasteStart:
			inPaste = true
		case evRune:
			if !isUnsafeTerminalRune(e.r) {
				text += string(e.r)
			}
		case evBack:
			text = dropLastRune(text)
		case evCtrl:
			if e.r == 'h' {
				text = dropLastRune(text)
			} else if e.r == 'u' {
				text = ""
			}
		case evEnter:
			return text, true
		case evEsc, evCtrlC:
			return "", false
		}
	}
}

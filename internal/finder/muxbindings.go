package finder

import (
	"fmt"

	"github.com/agentswitch-org/ax/internal/muxkeys"
)

func (p *picker) pickBindingSource(exclude, prompt string, alwaysChoose bool) (string, muxkeys.History, bool, error) {
	sources := muxkeys.AvailableSources(exclude)
	if len(sources) == 0 {
		if !alwaysChoose {
			p.notice = "No binding sources available"
		}
		return "", muxkeys.History{}, false, nil
	}
	src := sources[0]
	if alwaysChoose || len(sources) > 1 {
		pick := p.chooseView(prompt, sources)
		if pick < 0 {
			return "", muxkeys.History{}, false, nil
		}
		src = sources[pick]
	}
	h, err := muxkeys.LoadSource(src)
	return src, h, err == nil, err
}

func (p *picker) muxBindings() {
	enabled, err := muxkeys.HistoryEnabled()
	if err != nil {
		p.notice = err.Error()
		return
	}
	setting := "Turn on binding history"
	if enabled {
		setting = "Turn off binding history"
	}
	items := []string{"Binding history", setting}
	if muxkeys.TargetSupported(p.hostMux) {
		items = append([]string{"Apply keybindings from", "Test applied bindings"}, items...)
	}
	i := p.chooseView("Client keybindings", items)
	if i < 0 {
		return
	}
	switch items[i] {
	case setting:
		if err = muxkeys.SetEnabled(!enabled); err == nil {
			p.notice = "Binding history setting saved"
		}
	case "Binding history":
		if src, h, ok, loadErr := p.pickBindingSource("", "Inspect bindings from", false); loadErr != nil {
			err = loadErr
		} else if ok {
			target := p.hostMux
			if target == src {
				target = ""
			}
			p.chooseView("Bindings ("+src+")", h.Lines(target))
		}
	case "Test applied bindings":
		if src, h, ok, loadErr := p.pickBindingSource(p.hostMux, "Test bindings imported from", false); loadErr != nil {
			err = loadErr
		} else if ok {
			err = p.testMuxBindings(src, h)
		}
	case "Apply keybindings from":
		if src, h, ok, loadErr := p.pickBindingSource(p.hostMux, "Apply keybindings from", true); loadErr != nil {
			err = loadErr
		} else if ok && p.confirm("Apply "+src+" -> "+p.hostMux+"? "+h.ApplySummary(p.hostMux)) {
			if err = muxkeys.Apply(p.hostMux, h); err == nil {
				p.notice = "Applied " + src + " -> " + p.hostMux + " · " + h.ApplySummary(p.hostMux)
			}
		}
	}
	if err != nil {
		p.notice = err.Error()
	}
}

func (p *picker) testMuxBindings(source string, h muxkeys.History) error {
	for {
		t, err := muxkeys.TrialFor(p.hostMux, h)
		if err != nil {
			return err
		}
		lines := make([]string, len(t.Gestures))
		for i, g := range t.Gestures {
			lines[i] = g.Label(h.Prefix) + "  " + g.Behavior + "  " + t.Result(g)
		}
		i := p.chooseView(t.Score(h), lines)
		if i < 0 {
			return nil
		}
		b := t.Gestures[i]
		switch t.Result(b) {
		case "unsupported":
			return fmt.Errorf("%s has no native equivalent for %s", p.hostMux, b.Label(h.Prefix))
		case "not applied":
			return fmt.Errorf("apply this profile in %s before testing %s", p.hostMux, b.Label(h.Prefix))
		}
		if result := p.chooseView(b.Label(h.Prefix), []string{"Behavior matched " + source, "Behavior differed"}); result >= 0 {
			if err := muxkeys.ConfirmBehavior(p.hostMux, h, b, result == 0); err != nil {
				return err
			}
		}
	}
}

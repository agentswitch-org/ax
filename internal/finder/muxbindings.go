package finder

import (
	"fmt"

	"github.com/agentswitch-org/ax/internal/muxkeys"
)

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
	i := p.chooseView("Mux keybindings", items)
	if i < 0 {
		return
	}
	switch items[i] {
	case setting:
		err = muxkeys.SetEnabled(!enabled)
		if err == nil {
			p.notice = "Binding history setting saved"
		}
	case "Binding history":
		var h muxkeys.History
		h, err = muxkeys.Latest()
		if err == nil {
			p.chooseView("Binding history", h.Lines(p.hostMux))
		}
	case "Test applied bindings":
		var h muxkeys.History
		h, err = muxkeys.Latest()
		if err == nil {
			err = p.testMuxBindings(h)
		}
	case "Apply keybindings from":
		if p.chooseView("Apply keybindings from", []string{"tmux"}) < 0 {
			return
		}
		var h muxkeys.History
		h, err = muxkeys.Latest()
		if err == nil && p.confirm("Apply to "+p.hostMux+"? "+h.ApplySummary(p.hostMux)) {
			err = muxkeys.Apply(p.hostMux, h)
			if err == nil {
				p.notice = "Applied to " + p.hostMux + " · " + h.ApplySummary(p.hostMux)
			}
		}
	}
	if err != nil {
		p.notice = err.Error()
	}
}

func (p *picker) testMuxBindings(h muxkeys.History) error {
	for {
		t, err := muxkeys.TrialFor(p.hostMux, h)
		if err != nil {
			return err
		}
		var lines []string
		for _, g := range t.Gestures {
			lines = append(lines, g.Label(h.Prefix)+"  "+g.Behavior+"  "+t.Result(g))
		}
		i := p.chooseView(t.Score(h), lines)
		if i < 0 {
			return nil
		}
		b := t.Gestures[i]
		if t.Result(b) == "unsupported" {
			return fmt.Errorf("%s has no native equivalent for %s", p.hostMux, b.Label(h.Prefix))
		}
		if t.Result(b) == "not applied" {
			return fmt.Errorf("apply this profile in %s before testing %s", p.hostMux, b.Label(h.Prefix))
		}
		result := p.chooseView(b.Label(h.Prefix), []string{"Behavior matched tmux", "Behavior differed"})
		if result >= 0 {
			if err := muxkeys.ConfirmBehavior(p.hostMux, h, b, result == 0); err != nil {
				return err
			}
		}
	}
}

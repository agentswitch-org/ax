package finder

import (
	"time"

	"github.com/agentswitch-org/ax/internal/queryfile"
)

func (p *picker) startNativeWorksheet() {
	p.startResolvedWorksheet(queryfile.ResolveNative)
}

func (p *picker) startResolvedWorksheet(resolve func(string) (string, error)) {
	w := &p.axql
	preference := p.Config.AXQL.Editor
	if preference == "builtin" || p.sc.tty == nil || w.nvim != nil || w.terminal != nil {
		return
	}
	w.returnEditor = ""
	auto := preference == "" || preference == "auto"
	candidates := []string{preference}
	if auto {
		candidates = []string{"nvim", "vim", "vi", "nano"}
	}
	for _, name := range candidates {
		path, err := resolve(name)
		if err != nil {
			continue
		}
		g := p.geometry().editor
		if name == "nvim" {
			draft := axqlDraftState{Query: w.ed.text, Cursor: w.ed.savedInsertCursor(), SavedName: w.savedName, SQLite: !w.reviewLike, Revision: p.axqlDraftBaseRev, UpdatedAt: p.axqlDraftEditedAt}
			w.nvim, err = newNvimWorksheet(path, draft, max(12, g.w-2), max(3, g.h-1), 5*time.Second)
			if w.nvim != nil && w.nvim.initWarning {
				w.notice = "nvim init warning; check config and plugins"
			}
		} else if !w.focused {
			// Showing the review pane from results must not start a modal editor.
			w.returnEditor = name
			w.ed.enterNormal()
			return
		} else {
			w.terminal, err = newWorksheetTerminal(name, path, w.ed.text, g.w, g.h)
			if err == nil {
				// No RPC edit notifications. Revoke approvals before handing off,
				// even if the editor later writes identical text or discards it.
				p.cancelAXQLInFlight()
				w.invalidatePendingOnEdit()
				w.notice = ""
				if auto {
					w.notice = "nvim not found; check PATH"
				}
			}
		}
		if err != nil {
			// Constructors only return fixed, public diagnostics. Never display
			// subprocess output, config paths, RPC errors or worksheet text.
			w.notice = err.Error() + " · Ctrl-X external"
		}
		return
	}
	if auto {
		w.notice = "No editor found; install nvim or check PATH · Ctrl-X external"
	} else {
		w.notice = preference + " not found; check PATH · Ctrl-X external"
	}
}

func (w *axqlWorkspace) editorLabel() string {
	switch {
	case w.nvim != nil:
		return "Neovim"
	case w.terminal != nil:
		return w.terminal.name
	case w.returnEditor != "" && w.ed.mode == axqlModeNormal:
		return "builtin · i " + w.returnEditor
	default:
		return "builtin"
	}
}

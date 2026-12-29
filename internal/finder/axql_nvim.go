package finder

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/neovim/go-client/nvim"
)

//go:embed axql_nvim.lua
var axqlNvimLua string

type nvimWorksheet struct {
	client        *nvim.Nvim
	cancel        context.CancelFunc
	dir           string
	done          chan struct{}
	grid          nvimGrid
	width, height int
	selection     string
	start         int
	visual        bool
	seenEdit      int64
	initWarning   bool

	// RPC handlers run off the picker goroutine. Never call the picker from
	// them: a request can arrive while the picker is waiting for Neovim.
	mu       sync.Mutex
	saved    axqlDraftState
	name     string
	latest   string
	cursor   int
	editedAt int64
	quit     bool
	results  bool
}

type nvimSnapshot struct {
	Active    bool   `msgpack:"active"`
	Oversized bool   `msgpack:"oversized"`
	Modified  bool   `msgpack:"modified"`
	Text      string `msgpack:"text"`
	Cursor    int    `msgpack:"cursor"`
	Mode      string `msgpack:"mode"`
	Selection string `msgpack:"selection"`
	Start     int    `msgpack:"start"`
}

func (n *nvimWorksheet) write(text string, cursor int) (string, error) {
	if text != sanitizeAXQLQueryText(text) {
		return "Unsafe control character in AXQL draft", nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	// Even an explicit :write must not turn an old edit into a newer one.
	draft := axqlDraftState{Query: text, Cursor: cursor, SavedName: n.name, SQLite: n.saved.SQLite, UpdatedAt: max(n.editedAt, n.saved.UpdatedAt)}
	rev, written, err := saveAXQLDraftFile(draft, n.saved.Revision)
	if err != nil || !written {
		return "Cannot save private AXQL draft; check permissions and other pickers", nil
	}
	draft.Revision = rev
	n.saved = draft
	return "", nil
}

// Keep a recovery copy as changes happen, including edits that haven't
// triggered a redraw yet. A failed request must not revert the last edit.
func (n *nvimWorksheet) changed(text string, cursor int) error {
	n.mu.Lock()
	n.latest, n.cursor = text, cursor
	n.editedAt = nextAXQLEditTime(max(n.editedAt, n.saved.UpdatedAt))
	n.mu.Unlock()
	n.grid.signal()
	return nil
}

func nvimHighlights(text string) ([][5]any, error) {
	groups := [...]string{axql.HighlightKeyword: "Keyword", axql.HighlightLiteral: "Constant", axql.HighlightFunction: "Function", axql.HighlightEntity: "Type", axql.HighlightString: "String", axql.HighlightNumber: "Number", axql.HighlightComment: "Comment", axql.HighlightIdentifier: "Identifier", axql.HighlightOperator: "Operator", axql.HighlightPunct: "Delimiter", axql.HighlightInvalid: "Error"}
	row, start, off := 0, 0, 0
	position := func(pos int) (int, int) {
		for ; off < pos; off++ {
			if text[off] == '\n' {
				row++
				start = off + 1
			}
		}
		return row, pos - start
	}
	spans := axql.Highlight(text)
	result := make([][5]any, 0, len(spans))
	for _, span := range spans {
		if span.Kind == axql.HighlightPlain {
			continue
		}
		y, x := position(span.Span.Start)
		y2, x2 := position(span.Span.End)
		result = append(result, [5]any{y, x, y2, x2, groups[span.Kind]})
	}
	return result, nil
}

func nvimCompletions(text string, cursor int) ([]any, error) {
	res := axql.Complete(text, cursor)
	items := make([]map[string]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		label, meta := formatSuggestionParts(c)
		items = append(items, map[string]string{"word": c.InsertText, "abbr": label, "menu": meta})
	}
	return []any{res.Replace.Start, items, res.Replace.End}, nil
}

func newNvimWorksheet(path string, initial axqlDraftState, w, h int, timeout time.Duration) (*nvimWorksheet, error) {
	// An unedited :write has at most the age of the opening checkpoint.
	if initial.UpdatedAt == 0 {
		initial.UpdatedAt = time.Now().UnixNano()
	}
	dir, err := os.MkdirTemp("", "ax-nvim-*")
	if err != nil {
		return nil, errors.New("cannot create draft; check temporary directory")
	}
	ctx, cancel := context.WithCancel(context.Background())
	v, err := nvim.NewChildProcess(nvim.ChildProcessCommand(path), nvim.ChildProcessContext(ctx), nvim.ChildProcessServe(false), nvim.ChildProcessLogf(func(string, ...any) {}),
		nvim.ChildProcessArgs("--embed", "-n", "-i", "NONE",
			"-c", "autocmd VimEnter * ++once call rpcnotify(1, 'ax_ready', !empty(v:errmsg))"))
	if err != nil {
		cancel()
		os.RemoveAll(dir)
		return nil, errors.New("nvim launch failed; check executable permissions")
	}
	n := &nvimWorksheet{client: v, cancel: cancel, dir: dir, done: make(chan struct{}), saved: initial, name: initial.SavedName, latest: initial.Query, cursor: initial.Cursor, width: w, height: h,
		grid: nvimGrid{styles: make(map[int]string), wake: make(chan struct{}, 1)}}
	ready := make(chan int, 1)
	for method, handler := range map[string]any{
		"redraw":    n.grid.redraw,
		"ax_ready":  func(failed int) { ready <- failed },
		"ax_quit":   func() error { n.mu.Lock(); n.quit = true; n.mu.Unlock(); return nil },
		"ax_write":  n.write,
		"ax_change": n.changed,
		"ax_results": func(cursor int) error {
			n.mu.Lock()
			n.cursor, n.results = cursor, true
			n.mu.Unlock()
			n.grid.signal()
			return nil
		},
		"ax_highlight": nvimHighlights,
		"ax_complete":  nvimCompletions,
	} {
		if err := v.RegisterHandler(method, handler); err != nil {
			cancel()
			v.Close()
			os.RemoveAll(dir)
			return nil, errors.New("nvim RPC setup failed; check AX version")
		}
	}
	go func() { v.Serve(); close(n.done); n.grid.signal() }()
	// A broken init.lua or a plugin waiting for input must not hang ax pick.
	initialized := make(chan error, 1)
	go func() { initialized <- n.initialize(ready, initial) }()
	select {
	case err = <-initialized:
	case <-time.After(timeout):
		// A shim can leave stdout open in a descendant. Neither the RPC
		// handshake nor Serve's EOF is a reliable cancellation boundary.
		cancel()
		go v.Close()
		os.RemoveAll(dir)
		return nil, errors.New("nvim timed out; check init and plugins")
	}
	if err != nil {
		n.close()
		return nil, err
	}
	return n, nil
}

func (n *nvimWorksheet) initialize(ready <-chan int, initial axqlDraftState) error {
	// APIInfo is available before UI attach (and therefore before init.lua).
	info, err := n.client.APIInfo()
	if err != nil || len(info) != 2 {
		return errors.New("nvim RPC unavailable; check nvim --version")
	}
	meta, _ := info[1].(map[string]any)
	version, _ := meta["version"].(map[string]any)
	if err := checkNvimVersion(nvimInt(version["major"]), nvimInt(version["minor"])); err != nil {
		return err
	}
	// Keep startup diagnostics out of the grid (paths and plugin output may
	// be private) and avoid a hidden hit-enter prompt before VimEnter.
	if err := n.client.AttachUI(n.width, n.height, map[string]any{"rgb": true, "ext_linegrid": true, "ext_messages": true}); err != nil {
		return errors.New("nvim UI attach failed; check nvim --version")
	}
	select {
	case warning := <-ready:
		// Even a silent plugin probe can leave v:errmsg set. A usable
		// worksheet takes precedence over this advisory.
		n.initWarning = warning != 0
	case <-n.done:
		return errors.New("nvim exited during init; check config and plugins")
	}
	if err := n.client.ExecLua(axqlNvimLua, nil, filepath.Join(n.dir, "worksheet.axql"), initial.Query, initial.Cursor, axql.DefaultLimits().MaxQueryBytes); err != nil {
		return errors.New("nvim worksheet init failed; check axql plugins")
	}
	for _, opt := range []string{"ext_messages", "ext_cmdline"} {
		if err := n.client.SetUIOption(opt, false); err != nil {
			return errors.New("nvim UI setup failed; check nvim --version")
		}
	}
	return nil
}

func checkNvimVersion(major, minor int) error {
	if major == 0 && minor < 10 {
		return errors.New("nvim too old; install Neovim 0.10+")
	}
	return nil
}

func (n *nvimWorksheet) close() {
	n.cancel()
	select {
	case <-n.done:
		n.client.Close()
	case <-time.After(250 * time.Millisecond):
		// Close interrupts RPC but the library waits for inherited stdout.
		go n.client.Close()
	}
	os.RemoveAll(n.dir)
}

func (w *axqlWorkspace) nvimWake() <-chan struct{} {
	if w.nvim == nil {
		return nil
	}
	return w.nvim.grid.wake
}

func (p *picker) handleNvimUpdate() {
	n := p.axql.nvim
	// Keep draining the bracketed paste even if Neovim dies mid-stream.
	// evPasteEnd checks done before submitting the isolated payload.
	if p.axql.ed.inPaste {
		return
	}
	select {
	case <-n.done:
		n.mu.Lock()
		quit := n.quit
		n.mu.Unlock()
		p.stopNvim()
		if quit {
			p.closeAXQLEditor()
		} else {
			p.axql.notice = "Neovim stopped; using built-in editor (Ctrl-X external)"
		}
	default:
		n.mu.Lock()
		text, editedAt, results := n.latest, n.editedAt, n.results
		n.results = false
		n.mu.Unlock()
		p.observeNvimEdit(n, text, editedAt)
		if results && p.axql.focused && !p.axql.inFlight {
			p.jumpAXQLPane('J')
		}
	}
}

func (p *picker) observeNvimEdit(n *nvimWorksheet, text string, editedAt int64) {
	if text == p.axql.ed.text && editedAt == n.seenEdit {
		return
	}
	n.seenEdit = editedAt
	// A late preview must not reinstall a token after invalidation.
	p.cancelAXQLInFlight()
	p.axql.invalidatePendingOnEdit()
	p.axql.ed.text = text
	p.axql.errText, p.axql.errHint = "", ""
}

// AX navigation retains edits like the built-in editor. A native exit, on
// the other hand, retains only the last successful :write (or initial draft).
func (p *picker) stopNvim() {
	n := p.axql.nvim
	if n == nil {
		return
	}
	p.axql.nvim = nil
	n.close()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.quit || p.axqlDraftBaseRev != n.saved.Revision {
		p.axqlDraftBaseRev = n.saved.Revision
		p.axqlLastQuery, p.axqlLastCursor, p.axqlLastSaved = n.saved.Query, n.saved.Cursor, n.saved.SavedName
		p.axqlDraftDirty, p.axqlDraftEditedAt = false, 0
	}
	text, cursor := n.latest, n.cursor
	if n.quit {
		text, cursor = n.saved.Query, n.saved.Cursor
		p.axql.savedName = n.saved.SavedName
	}
	p.observeNvimEdit(n, text, n.editedAt)
	text = sanitizeAXQLQueryText(text)
	p.axql.ed = axqlEditor{text: text, cursor: clampByteCursor(text, cursor)}
	p.axql.ed.enterInsert()
	p.syncAXQLDraftAt(n.editedAt)
}

func (p *picker) nvimCall(call func(*nvim.Nvim) error) bool {
	n := p.axql.nvim
	timer := time.AfterFunc(2*time.Second, n.cancel)
	err := call(n.client)
	timer.Stop()
	if err == nil {
		return true
	}
	// A rejected API call (e.g. during a command or plugin callback) is
	// not a transport failure. Keep the live buffer, including unsaved edits.
	select {
	case <-n.done:
		p.handleNvimUpdate()
	default:
		p.axql.errText = "Neovim rejected the request; check mode and plugins"
	}
	return false
}

func (p *picker) nvimSnapshot() (nvimSnapshot, bool) {
	var s nvimSnapshot
	if !p.nvimCall(func(v *nvim.Nvim) error { return v.ExecLua("return _G.ax_worksheet.snapshot()", &s) }) {
		return s, false
	}
	if !s.Active || s.Oversized || s.Text != sanitizeAXQLQueryText(s.Text) || s.Selection != sanitizeAXQLQueryText(s.Selection) {
		p.axql.errText = "Use the AXQL buffer without control characters (limit 8192 bytes)"
		return s, false
	}
	n := p.axql.nvim
	n.visual = s.Mode == "V" || s.Mode == "v" || s.Mode == "\x16"
	n.selection, n.start = s.Selection, s.Start
	n.mu.Lock()
	latest, editedAt := n.latest, n.editedAt
	if latest == s.Text {
		n.cursor = s.Cursor
	}
	n.mu.Unlock()
	p.observeNvimEdit(n, latest, editedAt)
	if latest != s.Text {
		p.axql.errText = "AXQL worksheet changed; try again"
		return s, false
	}
	p.axql.ed.cursor = clampByteCursor(s.Text, s.Cursor)
	return s, true
}

func (p *picker) nvimControl(act rune) {
	if act == 'o' {
		p.loadSavedAXQLQuery()
		return
	}
	if _, ok := p.nvimSnapshot(); !ok {
		return
	}
	switch act {
	case 'r':
		p.runAXQLQuery()
	case 's':
		p.saveCurrentAXQLQuery()
	case 'q':
		if p.axqlResultsActive() {
			p.setAXQLFocus(false)
		}
	}
}

func (p *picker) nvimInput(e ev) {
	p.axql.notice = ""
	var key string
	switch e.t {
	case evRune:
		key = string(e.r)
		if e.r == '<' {
			key = "<LT>"
		}
	case evShiftEnter:
		p.nvimControl('r')
		return
	case evCtrl, evTab:
		if e.t == evTab {
			key = "<Tab>"
		} else {
			key = "<C-" + string(e.r) + ">"
		}
		if e.t == evTab && p.axqlResultsActive() || e.t == evCtrl && strings.ContainsRune("rso", e.r) {
			// Consult Neovim, not the last rendered frame: a ':' can be
			// immediately followed by Ctrl-R to paste a register into Ex.
			var mode *nvim.Mode
			if !p.nvimCall(func(v *nvim.Nvim) (err error) { mode, err = v.Mode(); return err }) {
				return
			}
			if e.t == evTab && mode.Mode == "n" && !mode.Blocking {
				p.nvimControl('q')
				return
			}
			if e.t == evCtrl && !mode.Blocking {
				switch mode.Mode {
				case "n", "i", "ic", "R", "v", "V", "\x16":
					p.nvimControl(e.r)
					return
				}
			}
		}
	case evDelete:
		key = "<Del>"
	case evHome:
		key = "<Home>"
	case evEnd:
		key = "<End>"
	case evPgUp:
		key = "<PageUp>"
	case evPgDn:
		key = "<PageDown>"
	case evCtrlC:
		key = "<C-c>"
	case evBack:
		key = "<BS>"
	case evEnter:
		key = "<CR>"
	default:
		if name := evToKey(e); name != "" {
			key = "<" + name + ">"
		}
	}
	if key != "" {
		p.nvimCall(func(v *nvim.Nvim) error {
			written, err := v.Input(key)
			if err == nil && written == 0 {
				return fmt.Errorf("Neovim input full")
			}
			if err == nil && key == "J" {
				// Process the mapping before dispatching subsequent typeahead.
				_, err = v.Mode()
			}
			return err
		})
		if key == "J" && p.axql.nvim != nil {
			p.handleNvimUpdate()
		}
	}
}

func (g *nvimGrid) currentMode() string { g.mu.Lock(); defer g.mu.Unlock(); return g.mode }

func (p *picker) nvimPaste(text string) {
	if _, ok := p.nvimSnapshot(); !ok {
		return
	}
	if len(p.axql.ed.text)+len(text) > p.axql.ed.maxBytes() {
		p.axql.errText = "Paste exceeds AXQL byte limit"
		return
	}
	p.nvimCall(func(v *nvim.Nvim) error {
		ok, err := v.Paste(text, false, -1)
		if err == nil && !ok {
			p.axql.errText = "Neovim rejected paste"
		}
		return err
	})
}

func (p *picker) nvimMouse(button, action string, row, col int) {
	p.nvimCall(func(v *nvim.Nvim) error { return v.InputMouse(button, action, "", 0, max(0, row), max(0, col)) })
}

func (p *picker) renderNvim(width, height int) []string {
	n := p.axql.nvim
	inner := max(1, width-2)
	errs := p.renderAXQLErrorLines(inner)
	if len(errs) == 0 && p.axql.notice != "" {
		errs = []string{p.axql.notice}
	}
	aux := min(max(0, height-4), len(errs))
	rows := height - 1 - aux
	w, h := max(12, inner), max(3, rows)
	if w != n.width || h != n.height {
		n.width, n.height = w, h
		if !p.nvimCall(func(v *nvim.Nvim) error { return v.TryResizeUI(w, h) }) {
			return p.renderAXQLEditorPane(width, height)
		}
	}
	out := make([]string, 0, height)
	out = append(out, p.renderAXQLHeading(width, ""))
	out = append(out, n.grid.render(inner, rows, p.axql.focused)...)
	for _, line := range errs[:aux] {
		out = append(out, " "+line)
	}
	return out
}

func (n *nvimWorksheet) badge() string {
	return "[" + strings.ToUpper(sanitizeAXQLDisplay(n.grid.currentMode())) + "]"
}

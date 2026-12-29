package finder

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/neovim/go-client/nvim"
)

func newNvimTestPicker(t *testing.T, sessions []session.Session) *picker {
	t.Helper()
	if _, err := exec.LookPath("nvim"); err != nil {
		t.Skip("Neovim not installed")
	}
	fx := newAXQLFixture(t, sessions, nil)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(fx.root, "cache"))
	t.Setenv("NVIM_APPNAME", "nvim")
	t.Setenv("LC_ALL", "C")
	for _, key := range []string{"VIMINIT", "EXINIT", "NVIM"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	version, err := exec.Command("nvim", "--version").Output()
	var major, minor int
	if err != nil {
		t.Skip("Neovim unavailable in isolated HOME")
	}
	if _, err := fmt.Sscanf(string(version), "NVIM v%d.%d", &major, &minor); err != nil || major == 0 && minor < 10 {
		t.Skip("Neovim 0.10+ required")
	}
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "nvim")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "plugin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.lua"), []byte(`vim.g.ax_test_mapping = 'zz'`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin", "query.lua"), []byte(`vim.keymap.set('i', vim.g.ax_test_mapping, 'SELECT name FROM hosts;')
vim.fn.setreg('a', 'ex_register')`), 0600); err != nil {
		t.Fatal(err)
	}
	return fx.picker
}

func openTestNvim(t *testing.T, p *picker, initial string) *nvimWorksheet {
	t.Helper()
	return openTestNvimAt(t, p, initial, len(initial))
}

func openTestNvimAt(t *testing.T, p *picker, initial string, cursor int) *nvimWorksheet {
	t.Helper()
	openInlineAXQL(p, initial)
	n, err := newNvimWorksheet("nvim", axqlDraftState{Query: initial, Cursor: cursor, Revision: p.axqlDraftBaseRev}, 98, 8, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	p.axql.nvim = n
	t.Cleanup(p.stopNvim)
	return n
}

func waitNvimFrame(t *testing.T, n *nvimWorksheet, match string) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		frame := view.StripANSI(strings.Join(n.grid.render(110, 10, true), "\n"))
		if strings.Contains(frame, match) {
			return
		}
		select {
		case <-n.grid.wake:
		case <-timer.C:
			t.Fatalf("waiting for %q, got:\n%s", match, frame)
		case <-n.done:
			t.Fatalf("Neovim exited waiting for %q: %s", match, frame)
		}
	}
}

func waitNvimCompletion(t *testing.T, n *nvimWorksheet, prefix, suffix string, visible bool, selected int) string {
	t.Helper()
	// nvim_input queues keys. A snapshot can land between Neovim
	// deleting the previous match and inserting its replacement.
	want := prefix + suffix
	deadline := time.After(3 * time.Second)
	for {
		var menu struct {
			Visible  int          `msgpack:"visible"`
			Selected int          `msgpack:"selected"`
			Global   string       `msgpack:"global"`
			Draft    nvimSnapshot `msgpack:"draft"`
		}
		if err := n.client.ExecLua(`return {visible=vim.fn.pumvisible(), draft=ax_worksheet.snapshot(),
			selected=vim.fn.complete_info({'selected'}).selected, global=vim.go.completeopt}`, &menu); err != nil {
			t.Fatal(err)
		}
		if menu.Draft.Text == want && menu.Draft.Cursor == len(prefix) && (menu.Visible == 1) == visible && menu.Selected == selected {
			return menu.Global
		}
		select {
		case <-n.grid.wake:
		case <-deadline:
			t.Fatalf("want %q at byte %d (visible=%t selected=%d), got %+v", want, len(prefix), visible, selected, menu)
		}
	}
}

func TestAXQLNvimCompletion(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "nvim", "init.lua")
	if err := os.WriteFile(path, []byte(`vim.g.ax_test_mapping = 'zz'
vim.o.completeopt = 'menu,preview,longest'
if vim.fn.exists('+autocomplete') == 1 then vim.o.autocomplete = true end`), 0600); err != nil {
		t.Fatal(err)
	}
	n := openTestNvim(t, p, "")
	check := func(want string, visible bool, selected int) {
		t.Helper()
		if global := waitNvimCompletion(t, n, want, "", visible, selected); global != "menu,preview,longest" {
			t.Fatalf("completion changed global completeopt to %q", global)
		}
	}

	if _, err := n.client.Input("SELECT u"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, "Last conversation or activity")
	check("SELECT u", true, -1)
	for _, r := range "pd" {
		p.handle(ev{t: evRune, r: r})
	}
	waitNvimFrame(t, n, "SELECT upd")
	check("SELECT upd", true, -1)
	p.handle(ev{t: evCtrl, r: 'e'})
	check("SELECT upd", false, -1)
	p.handle(ev{t: evTab})
	waitNvimFrame(t, n, "timestamp · Last conversation")
	check("SELECT upd", true, -1)
	p.handle(ev{t: evTab})
	check("SELECT updated_timestamp", true, 0)
	p.handle(ev{t: evCtrl, r: 'y'})
	check("SELECT updated_timestamp", false, -1)

	if _, err := n.client.Input(", cur"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, "CURRENT_DATE()")
	waitNvimFrame(t, n, "Returns UTC midnight")
	p.handle(ev{t: evCtrl, r: 'n'})
	check("SELECT updated_timestamp, CURRENT_DATE()", true, 0)
	p.handle(ev{t: evCtrl, r: 'n'})
	check("SELECT updated_timestamp, CURRENT_DATETIME()", true, 1)
	p.handle(ev{t: evCtrl, r: 'p'})
	check("SELECT updated_timestamp, CURRENT_DATE()", true, 0)
	p.handle(ev{t: evCtrl, r: 'e'})
	check("SELECT updated_timestamp, cur", false, -1)

	p.handle(ev{t: evRune, r: 'r'})
	waitNvimFrame(t, n, "CURRENT_DATE()")
	p.handle(ev{t: evEnter})
	check("SELECT updated_timestamp, curr\n", false, -1)
	if p.axqlResultsActive() {
		t.Fatal("Enter ran the query")
	}
}

func TestAXQLNvimCompletionReplaceSpan(t *testing.T) {
	const update = "UPDATE sessions SET status = "
	const where = " WHERE id = '1'"
	const partial = update + "'cl"
	const closed = update + "'closed'"
	const tail = "'" + where

	t.Run("accept only after selection", func(t *testing.T) {
		p := newNvimTestPicker(t, nil)
		n := openTestNvimAt(t, p, partial+tail, len(partial))
		waitNvimCompletion(t, n, partial, tail, false, -1)
		p.handle(ev{t: evTab})
		waitNvimCompletion(t, n, partial, tail, true, -1)
		p.handle(ev{t: evCtrl, r: 'y'})
		waitNvimCompletion(t, n, partial, tail, false, -1)
		preview := func() {
			t.Helper()
			p.handle(ev{t: evTab})
			waitNvimCompletion(t, n, partial, tail, true, -1)
			p.handle(ev{t: evTab})
			waitNvimCompletion(t, n, closed, tail, true, 0)
		}
		preview()
		p.handle(ev{t: evCtrl, r: 'e'})
		waitNvimCompletion(t, n, partial, tail, false, -1)
		preview()
		p.handle(ev{t: evCtrl, r: 'y'})
		waitNvimCompletion(t, n, closed, where, false, -1)
	})

	t.Run("identifier before clause", func(t *testing.T) {
		p := newNvimTestPicker(t, nil)
		const before = "SELECT '界', upd"
		const from = " FROM sessions"
		n := openTestNvimAt(t, p, before+"old"+from, len(before))
		waitNvimCompletion(t, n, before, "old"+from, false, -1)
		p.handle(ev{t: evTab})
		waitNvimCompletion(t, n, before, "old"+from, true, -1)
		p.handle(ev{t: evCtrl, r: 'n'})
		p.handle(ev{t: evCtrl, r: 'y'})
		waitNvimCompletion(t, n, "SELECT '界', updated_timestamp", from, false, -1)
	})

	t.Run("typed prefix and Unicode suffix", func(t *testing.T) {
		p := newNvimTestPicker(t, nil)
		const first = "SELECT '界';\n"
		const before = first + update + "'c"
		const after = "界''é'" + where
		n := openTestNvimAt(t, p, before+after, len(before))
		waitNvimCompletion(t, n, before, after, false, -1)
		p.handle(ev{t: evRune, r: 'l'})
		waitNvimCompletion(t, n, first+partial, after, true, -1)
		p.handle(ev{t: evCtrl, r: 'n'})
		p.handle(ev{t: evCtrl, r: 'y'})
		waitNvimCompletion(t, n, first+closed, where, false, -1)
	})

	t.Run("typing and Enter without selection", func(t *testing.T) {
		p := newNvimTestPicker(t, nil)
		n := openTestNvimAt(t, p, partial+tail, len(partial))
		waitNvimCompletion(t, n, partial, tail, false, -1)
		p.handle(ev{t: evTab})
		waitNvimCompletion(t, n, partial, tail, true, -1)
		p.handle(ev{t: evRune, r: 'o'})
		waitNvimCompletion(t, n, partial+"o", tail, true, -1)
		p.handle(ev{t: evEnter})
		waitNvimCompletion(t, n, partial+"o\n", tail, false, -1)
		if p.axqlResultsActive() {
			t.Fatal("Enter ran the query")
		}
	})

	t.Run("plugin takes over menu", func(t *testing.T) {
		p := newNvimTestPicker(t, nil)
		n := openTestNvimAt(t, p, partial+tail, len(partial))
		waitNvimCompletion(t, n, partial, tail, false, -1)
		p.handle(ev{t: evTab})
		waitNvimCompletion(t, n, partial, tail, true, -1)
		if err := n.client.ExecLua(`vim.o.completeopt = 'menuone,noselect'
			vim.fn.complete(..., {{word="'client'", user_data={source="plugin"}}})`, nil, len(update)+1); err != nil {
			t.Fatal(err)
		}
		p.handle(ev{t: evCtrl, r: 'n'})
		p.handle(ev{t: evCtrl, r: 'y'})
		waitNvimCompletion(t, n, update+"'client'", tail, false, -1)
	})
}

func TestAXQLNvimCompletionMidLine(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	const first = "SELECT '界';\n"
	const suffix = " FROM sessions"
	n := openTestNvim(t, p, first+"SELECT"+suffix)
	if _, err := n.client.Input("<Esc>0ea upd"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, "Last conversation or activity")
	for _, field := range []string{"upd", "updated_timestamp"} {
		prefix := first + "SELECT " + field
		if field != "upd" {
			p.handle(ev{t: evTab})
			p.handle(ev{t: evCtrl, r: 'y'})
			waitNvimFrame(t, n, "SELECT "+field+suffix)
		}
		if s, ok := p.nvimSnapshot(); !ok || s.Text != prefix+suffix || s.Cursor != len(prefix) {
			t.Fatalf("completion moved the cursor or changed the suffix: %+v", s)
		}
	}
	p.handle(ev{t: evShiftEnter})
	if !p.axqlResultsActive() || p.axql.focused {
		t.Fatalf("Shift-Enter after completion: %s", p.axql.errText)
	}
}

func TestAXQLNvimCompletionRunAndPaste(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	n := openTestNvim(t, p, "")
	if _, err := n.client.Input("SELECT name FROM ses"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, "AgentSwitch sessions")
	p.handle(ev{t: evPasteStart})
	for _, r := range "sions\nWHERE live" {
		if r == '\n' {
			p.handle(ev{t: evEnter})
		} else {
			p.handle(ev{t: evRune, r: r})
		}
	}
	p.handle(ev{t: evPasteEnd})
	const query = "SELECT name FROM sessions\nWHERE live"
	if s, ok := p.nvimSnapshot(); !ok || s.Text != query || s.Cursor != len(query) || p.axqlResultsActive() {
		t.Fatalf("paste while completing: %+v %s", s, p.axql.errText)
	}
	if _, err := n.client.Input(" ORDER BY name"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, "User-assigned session name")
	p.handle(ev{t: evCtrl, r: 'r'})
	if !p.axqlResultsActive() || p.axql.focused {
		t.Fatalf("Ctrl-R while completing: %s", p.axql.errText)
	}
}

func TestAXQLNvimControlPunctuation(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	n := openTestNvim(t, p, "")
	waitNvimFrame(t, n, "-- INSERT --")
	if err := n.client.ExecLua(`for _, key in ipairs({']', '^', '_'}) do vim.keymap.set('i', '<C-'..key..'>', key, {buffer=0}) end`, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range `]^_` {
		p.handle(ev{t: evCtrl, r: r})
	}
	waitNvimFrame(t, n, "]^_")
}

func TestAXQLNvimWithInspection(t *testing.T) {
	p := newNvimTestPicker(t, []session.Session{{Details: session.Details{ID: "s1", Name: "alpha", Harness: "pi"}}})
	n := openTestNvim(t, p, "")
	typeNvimQuery(t, n, "WITH x AS (SELECT id FROM sessions WHERE name LIKE '%ph%') SELECT id AS key FROM x")
	p.handle(ev{t: evCtrl, r: 'r'})
	resp, ok := p.axql.currentResp()
	if !ok || resp.Entity != "query" || len(resp.Rows) != 1 || resp.Rows[0][0] != "s1" || p.canOpenSelectedAXQLSession(resp) || p.canApplyAXQLFilter(resp) {
		t.Fatalf("Neovim CTE result: %+v err=%q", resp, p.axql.errText)
	}
}

func TestAXQLNvimLive(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	open := func(initial string) *nvimWorksheet {
		return openTestNvim(t, p, initial)
	}
	keys := func(n *nvimWorksheet, keys string) {
		t.Helper()
		if _, err := n.client.Input(keys); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(n *nvimWorksheet, match string) {
		t.Helper()
		waitNvimFrame(t, n, match)
	}
	quit := func(n *nvimWorksheet, cmd, want string) {
		t.Helper()
		keys(n, cmd+"<CR>")
		select {
		case <-n.done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not quit: %s", cmd, view.StripANSI(strings.Join(n.grid.render(110, 10, true), "\n")))
		}
		p.handleNvimUpdate()
		if p.axql.open || p.axqlLastQuery != want {
			t.Fatalf("%s: open=%v draft=%q, want %q", cmd, p.axql.open, p.axqlLastQuery, want)
		}
		if _, err := os.Stat(n.dir); !os.IsNotExist(err) {
			t.Fatalf("private state left behind: %v", err)
		}
	}
	const first = "SELECT name FROM hosts;"
	n := open("")
	keys(n, "zz")
	wait(n, first)
	p.handle(ev{t: evPasteStart})
	for _, r := range "\nSELECT '界<CR>' FROM sessions;" {
		if r == '界' {
			p.handleNvimUpdate()
		}
		if r == '\n' {
			p.handle(ev{t: evEnter})
		} else {
			p.handle(ev{t: evRune, r: r})
		}
	}
	p.handle(ev{t: evPasteEnd})
	wait(n, "界<CR>")
	if s, ok := p.nvimSnapshot(); !ok || s.Text != first+"\nSELECT '界<CR>' FROM sessions;" {
		t.Fatalf("interrupted paste: %+v", s)
	}
	if p.axqlResultsActive() {
		t.Fatal("paste ran a statement")
	}
	keys(n, "<Esc>ggV")
	wait(n, "VISUAL")
	if _, ok := p.nvimSnapshot(); !ok {
		t.Fatal(p.axql.errText)
	}
	stmts, selected, err := p.planAXQLEditorRun()
	if err != nil || !selected || len(stmts) != 1 || stmts[0].Text != "SELECT name FROM hosts" {
		t.Fatalf("selection widened: %v, selected %v, err %v", stmts, selected, err)
	}
	keys(n, "<Esc>:echo ")
	wait(n, ":echo ")
	p.handle(ev{t: evCtrl, r: 'r'})
	p.handle(ev{t: evRune, r: 'a'})
	wait(n, ":echo ex_register")
	if p.axqlResultsActive() {
		t.Fatal("Ex register ran SQL")
	}
	keys(n, "<Esc>:q<CR>")
	wait(n, "E37")
	quit(n, "<Esc>:q!", "")
	if _, exists, err := loadAXQLDraftFile(); err != nil || exists {
		t.Fatalf("discard created a draft: %v", err)
	}
	n = open("")
	keys(n, "zz<Esc>")
	wait(n, first)
	quit(n, ":wq", first)
	if saved, ok, err := loadAXQLDraftFile(); err != nil || !ok || saved.Query != first {
		t.Fatalf("saved draft: %+v %v", saved, err)
	}
	n = open(first)
	quit(n, "<Esc>:q", first)
	n = open("")
	keys(n, "zz")
	wait(n, first)
	if p.nvimCall(func(v *nvim.Nvim) error { return v.ExecLua("error('plugin rejected request')", nil) }) || p.axql.nvim != n || !strings.Contains(p.axql.errText, "rejected") || strings.Contains(p.axql.errText, "plugin rejected request") {
		t.Fatalf("failed RPC discarded the buffer or error: %q", p.axql.errText)
	}
	p.handle(ev{t: evPasteStart})
	p.handle(ev{t: evRune, r: 'x'})
	n.cancel()
	<-n.done
	p.handleNvimUpdate()
	for _, e := range []ev{{t: evCtrl, r: 'r'}, {t: evCtrlC}, {t: evRune, r: 'q'}, {t: evEnter}, {t: evPasteEnd}} {
		if p.handle(e) {
			t.Fatal("paste suffix escaped to picker")
		}
	}
	if p.axql.nvim != nil || !p.axql.open || p.axqlResultsActive() || p.axql.ed.text != first {
		t.Fatalf("lost edit or executed suffix: %q", p.axql.ed.text)
	}
}

func typeNvimQuery(t *testing.T, n *nvimWorksheet, query string) {
	t.Helper()
	waitNvimFrame(t, n, "-- INSERT --")
	if _, err := n.client.Input(query); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, query)
}

func setNvimLines(t *testing.T, n *nvimWorksheet, lines ...string) {
	t.Helper()
	if err := n.client.ExecLua(`vim.api.nvim_buf_set_lines(0, 0, -1, false, ...)`, nil, lines); err != nil {
		t.Fatal(err)
	}
}

func TestAXQLNvimWriteApproval(t *testing.T) {
	const update = "UPDATE sessions SET group = 'backend' WHERE harness = 'codex';"
	const queued = "SELECT name FROM sessions;"
	for _, action := range []string{"discard", "plugin edit", "plugin edit and revert", "unchanged"} {
		t.Run(action, func(t *testing.T) {
			p := newNvimTestPicker(t, []session.Session{{Details: session.Details{ID: "m1", Harness: "codex", Name: "one", Last: time.Now()}}})
			n := openTestNvim(t, p, "")
			waitNvimFrame(t, n, "-- INSERT --")
			if _, err := n.client.Input(update + "<CR>" + queued + "<Esc>ggVG"); err != nil {
				t.Fatal(err)
			}
			waitNvimFrame(t, n, "VISUAL LINE")
			p.nvimControl('r')
			rs := p.axql.activeResult()
			if rs == nil || rs.pendingToken == "" || !p.axql.hasQueuedStatements() {
				t.Fatalf("missing preview or queue: %v, %s", rs, p.axql.errText)
			}
			if action == "discard" {
				p.handle(ev{t: evTab})
				if !p.axql.focused {
					t.Fatal("Tab did not return to the worksheet")
				}
				if _, err := n.client.Input("<Esc>:q!<CR>"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-n.done:
				case <-time.After(3 * time.Second):
					t.Fatal("discard did not quit")
				}
				p.handleNvimUpdate()
				if p.axql.open || p.axqlLastQuery != "" {
					t.Fatal("did not restore initial draft")
				}
			}
			prompts, requests := 0, 0
			p.confirmFn = func(string) bool {
				prompts++
				if strings.HasPrefix(action, "plugin") {
					setNvimLines(t, n, queued)
					if action == "plugin edit and revert" {
						setNvimLines(t, n, update, queued)
					}
				}
				return true
			}
			run := p.AXQL
			p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
				requests++
				return run(ctx, req, write)
			}
			p.handle(ev{t: evRune, r: 'y'})
			if action == "unchanged" {
				if requests != 2 || meta.Load("m1").Group != "backend" || len(p.axql.results) != 2 {
					t.Fatalf("valid approval did not apply and resume: calls=%d err=%q", requests, p.axql.errText)
				}
				return
			}
			if (action == "discard") != (prompts == 0) || requests != 0 || rs.pendingToken != "" || p.axql.hasQueuedStatements() || meta.Load("m1").Group != "" {
				t.Fatalf("stale approval: prompts=%d requests=%d token=%q queue=%d", prompts, requests, rs.pendingToken, p.axql.remainingQueuedCount())
			}
		})
	}
}

func TestAXQLNvimDraftBeforeRemoteHandoff(t *testing.T) {
	row := session.Session{Host: "peer1", Details: session.Details{ID: "s2", Harness: "codex", Name: "remote", Last: time.Now()}}
	p := newNvimTestPicker(t, []session.Session{row})
	n := openTestNvim(t, p, "")
	const query = "SELECT name FROM sessions;"
	typeNvimQuery(t, n, query)
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{Kind: "select", Entity: "sessions", Columns: []string{"name"}, Rows: [][]any{{row.Name}}, Keys: []string{session.Key(row)}, SessionKeys: []string{session.Key(row)}, Total: 1}, nil
	}
	p.nvimControl('r')
	p.sc.events <- ev{t: evEnter}
	p.sc.events <- ev{t: evEOF}
	visited := false
	err := p.runEventLoop(nil, func(c Choice) error {
		// A successful SSH exec never reaches the event loop's defers.
		if len(c.Picked) != 1 || session.Key(c.Picked[0]) != session.Key(row) {
			t.Fatalf("wrong Session: %+v", c.Picked)
		}
		visited = true
		select {
		case <-n.done:
		default:
			t.Fatal("Neovim still running at handoff")
		}
		if _, err := os.Stat(n.dir); !os.IsNotExist(err) {
			t.Fatalf("temporary state survived handoff: %v", err)
		}
		if st, ok, err := loadAXQLDraftFile(); err != nil || !ok || st.Query != query {
			t.Fatalf("draft at handoff: %+v %v", st, err)
		}
		return nil
	})
	if err != nil || !visited {
		t.Fatalf("remote visit: %v, %s", err, p.axql.errText)
	}
}

func TestAXQLNvimConcurrentDrafts(t *testing.T) {
	// Both open after the second fixture installs its isolated state home.
	a := newAXQLFixture(t, nil, nil).picker
	b := newNvimTestPicker(t, nil)
	older := openTestNvim(t, a, "")
	newer := openTestNvim(t, b, "")
	typeNvimQuery(t, older, "SELECT name FROM hosts;")
	a.nvimControl('r')
	if !a.axqlResultsActive() {
		t.Fatal(a.axql.errText)
	}
	const latest = "SELECT status FROM hosts;"
	typeNvimQuery(t, newer, latest)
	if _, err := newer.client.Input("<Esc>:wq<CR>"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-newer.done:
	case <-time.After(3 * time.Second):
		t.Fatal("newer write did not quit")
	}
	b.handleNvimUpdate()
	if _, err := older.client.Input("<Esc>:w<CR>"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, older, "Cannot save private AXQL draft")
	if _, err := older.client.Input("<Esc>i"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, older, "-- INSERT --")
	if s, ok := a.nvimSnapshot(); !ok || !s.Modified {
		t.Fatalf("write conflict cleared modified guard: %+v", s)
	}
	a.dismissAXQLResults()
	if st, ok, err := loadAXQLDraftFile(); err != nil || !ok || st.Query != latest {
		t.Fatalf("older picker overwrote newer draft: %+v %v", st, err)
	}
}

func TestAXQLNvimGridScrollAndTerminalSafety(t *testing.T) {
	g := nvimGrid{styles: make(map[int]string)}
	g.redraw([]any{"grid_resize", []any{int64(1), int64(6), int64(2)}},
		[]any{"grid_line", []any{int64(1), int64(1), int64(0), []any{[]any{"界", int64(0)}, []any{""}, []any{"x", int64(0), int64(3)}, []any{"\x1b]52;c;bad\a"}}}},
		[]any{"grid_scroll", []any{int64(1), int64(0), int64(2), int64(0), int64(6), int64(1), int64(0)}})
	line := g.render(6, 1, false)[0]
	if strings.TrimSpace(line) != "界xxx" || view.Width(line) != 7 {
		t.Fatalf("unsafe or misaligned grid: %q", line)
	}
}

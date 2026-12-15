package finder

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func runColumnKeys(t *testing.T, p *picker, input ...ev) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc = &screen{rows: 24, cols: 80, out: out, events: make(chan ev, len(input)+1)}
	for _, e := range input {
		p.sc.events <- e
	}
	p.sc.events <- ev{t: evCtrlC}
	p.handle(ev{t: evRune, r: '\\'})
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return view.StripANSI(string(data))
}

func TestColumnPopupSearchToggleOrderAndCancel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.Config = view.WithDefaultColumns(config.Config{})
	p.Config.Columns = append(p.Config.Columns, "opened")
	p.sortCol, p.selCol = view.ColumnIndex(p.Config, "opened"), view.ColumnIndex(p.Config, "dir")
	input := decodeString(t, "cost "+strings.Repeat("\x1b[D", 30)+"\x15\r")
	frame := runColumnKeys(t, p, input...)
	if p.Config.Columns[0] != "cost" || !strings.Contains(frame, "search ❯ cost") {
		t.Fatalf("search and reorder failed: %v\n%s", p.Config.Columns, frame)
	}
	if view.ColumnKey(p.Config, p.sortCol) != "opened" || view.ColumnKey(p.Config, p.selCol) != "dir" {
		t.Fatal("reordering changed the active sort or selected column")
	}
	saved := loadPrefs()
	if len(saved.Columns) == 0 || saved.Columns[0].Key != "cost" || !saved.Columns[0].Visible {
		t.Fatalf("column changes not persisted: %+v", saved.Columns)
	}
	want := append([]string(nil), p.Config.Columns...)
	// runColumnKeys sends Ctrl-C last. The first Esc must leave the edit
	// without closing or applying the column draft.
	runColumnKeys(t, p, append(decodeString(t, "cost \x1b[C"), ev{t: evEsc})...)
	last := view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
	if !strings.Contains(last, "NORMAL") || !strings.Contains(last, "search ❯ cost") {
		t.Fatal("lost the column popup or its filter:", last)
	}
	if !reflect.DeepEqual(want, p.Config.Columns) || !reflect.DeepEqual(saved, loadPrefs()) {
		t.Fatal("cancel applied changes")
	}
	reopened := colTestPicker(nil)
	reopened.colPrefs = loadPrefs().Columns
	reopened.applySavedColLayout()
	if !reflect.DeepEqual(reopened.Config.Columns, want) {
		t.Fatalf("reopened columns = %v, want %v", reopened.Config.Columns, want)
	}
}

func TestContextColumnsSavedLayoutAndToggle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.colPrefs = []colPref{{Key: "ctx", Visible: true, Width: 4}}
	p.applySavedColLayout()
	if view.ColumnLabel(p.Config, 0) != "Ctx%" || view.ColumnIndex(p.Config, "ctx_ratio") >= 0 {
		t.Fatalf("legacy ctx should enable only percentage: %v", p.Config.Columns)
	}
	runColumnKeys(t, p, decodeString(t, "ratio \r")...)
	reopened := colTestPicker(nil)
	reopened.colPrefs = loadPrefs().Columns
	reopened.applySavedColLayout()
	if view.ColumnIndex(reopened.Config, "ctx_ratio") < 0 || view.ColumnIndex(reopened.Config, "ctx") < 0 {
		t.Fatalf("could not enable both context columns: %v", reopened.Config.Columns)
	}
	runColumnKeys(t, p, decodeString(t, "ctx% \r")...)
	if view.ColumnIndex(p.Config, "ctx_ratio") < 0 || view.ColumnIndex(p.Config, "ctx") >= 0 {
		t.Fatalf("could not show the ratio alone: %v", p.Config.Columns)
	}
}

func TestColumnPopupEmptySearchAndReset(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.Config.Columns = []string{"cost", "id"}
	frame := runColumnKeys(t, p, decodeString(t, "zzzzzz \x1b[D\x1b[C+-\x12\r")...)
	if !strings.Contains(frame, "no matching columns") {
		t.Fatal("missing empty search state")
	}
	if want := view.WithDefaultColumns(config.Config{}).Columns; !reflect.DeepEqual(p.Config.Columns, want) {
		t.Fatalf("reset = %v, want %v", p.Config.Columns, want)
	}
}

func TestColumnPopupPreviewsBeforeSaving(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{"width", "model++"},
		{"order", "model\x1b[D"},
		{"hide", "model "},
		{"show", "cost " + strings.Repeat("\x1b[D", 30)},
		{"reset", "\x12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			p := newTestPicker(nil, nil)
			p.Config.Columns = []string{"harness", "model", "title"}
			p.selCol, p.sortCol = 1, 2
			p.applyColRows(p.currentColRows())
			before, prefs := p.Config, loadPrefs()
			runColumnKeys(t, p, append(decodeString(t, tc.input), ev{t: evEsc})...)
			header := view.StripANSI(p.sc.lastFrame[p.geometry().header.y])
			base := view.StripANSI(p.frameLines()[p.geometry().header.y])
			if header == base || strings.Contains(header, "╭") {
				t.Fatalf("background header did not preview %s: %q", tc.name, header)
			}
			switch tc.name {
			case "width":
				if strings.Index(header, "Title") != strings.Index(base, "Title")+4 {
					t.Fatalf("width was not rendered: %q -> %q", base, header)
				}
			case "order":
				if strings.Index(header, "Model") >= strings.Index(header, "Harness") {
					t.Fatalf("order was not rendered: %q", header)
				}
			case "hide":
				if strings.Contains(header, "Model") {
					t.Fatalf("hidden column still rendered: %q", header)
				}
			case "show":
				if !strings.Contains(header, "Cost") {
					t.Fatalf("enabled column not rendered: %q", header)
				}
			case "reset":
				if strings.Contains(header, "Model") || !strings.Contains(header, "Session") {
					t.Fatalf("defaults were not rendered: %q", header)
				}
			}
			if !reflect.DeepEqual(before, p.Config) || !reflect.DeepEqual(prefs, loadPrefs()) || p.selCol != 1 || p.sortCol != 2 {
				t.Fatal("cancel changed the saved or active layout")
			}
		})
	}
}

func TestColumnResizeKeysPersistAndKeepAutoFitIndependent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "one", Dir: strings.Repeat("d", 55), Title: strings.Repeat("t", 52)}}}, nil)
	p.Config.Columns = []string{"dir", "title", "harness"}
	baseWidth := view.ColumnWidth(p.Config, 0)
	p.sc = &screen{rows: 24, cols: 160}
	p.selCol = 0
	p.toggleColExpand()
	p.selCol = 1
	p.toggleColExpand()
	p.handle(ev{t: evRune, r: '['})
	if p.Config.ColWidths["title"] != 50 || p.Config.ColWidths["dir"] != 55 || p.expandedCols["title"] || !p.expandedCols["dir"] {
		t.Fatalf("manual resize interfered with auto-fit: %v, %v", p.Config.ColWidths, p.expandedCols)
	}
	if dir, _ := colRowKey(p.savedColRows(), "dir"); dir.width != baseWidth {
		t.Fatalf("temporary auto-fit persisted: %+v", dir)
	}
	p.handle(ev{t: evRune, r: ']'})
	p.applyReindex(HostUpdate{Sessions: p.Sessions, Config: config.Config{Columns: []string{"dir", "title", "harness"}}})
	if p.Config.ColWidths["title"] != 52 || p.Config.ColWidths["dir"] != 55 {
		t.Fatalf("refresh lost widths: %v", p.Config.ColWidths)
	}
	reopened := colTestPicker(nil)
	reopened.colPrefs = loadPrefs().Columns
	reopened.applySavedColLayout()
	if reopened.Config.ColWidths["title"] != 52 || reopened.Config.ColWidths["dir"] != baseWidth {
		t.Fatalf("reopen lost manual widths or persisted auto-fit: %v", reopened.Config.ColWidths)
	}
	p.resizeColumn(view.ColumnWidthMax * 2)
	if p.Config.ColWidths["title"] != view.ColumnWidthMax {
		t.Fatal("widen exceeded maximum")
	}
	p.resizeColumn(-view.ColumnWidthMax * 2)
	if p.Config.ColWidths["title"] != view.ColumnWidthMin {
		t.Fatal("narrow exceeded minimum")
	}
}

func TestSpinWidthSurvivesColumnEditorAndResize(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Columns = []string{"spin", "name"}
	p.selCol, p.sortCol = 0, 1
	for _, input := range []string{"\r", "+--\r"} {
		runColumnKeys(t, p, decodeString(t, input)...)
		if header := view.StripANSI(p.sc.lastFrame[p.geometry().header.y]); !strings.HasPrefix(header, "   │Session") {
			t.Errorf("Columns preview widened spin: %q", header)
		}
		saved := loadPrefs().Columns
		if len(saved) == 0 || saved[0] != (colPref{Key: "spin", Visible: true, Width: 1}) || view.ColumnWidth(p.Config, 0) != 1 {
			t.Fatalf("Columns saved spin incorrectly: %+v, widths %v", saved, p.Config.ColWidths)
		}
		p.colPrefs = saved
		p.applySavedColLayout()
		if view.ColumnWidth(p.Config, 0) != 1 {
			t.Fatalf("spin after reload: %v", p.Config.ColWidths)
		}
	}
	p.handle(ev{t: evRune, r: '['})
	if view.ColumnWidth(p.Config, 0) != 1 {
		t.Fatal("keyboard resize widened spin")
	}
	hy := p.geometry().header.y
	pointer(p, mouseDown, 3, hy)
	pointer(p, mouseDrag, 6, hy)
	if view.ColumnWidth(p.Config, 0) != 4 {
		t.Fatal("drag did not widen spin")
	}
	pointer(p, mouseUp, 2, hy)
	if view.ColumnWidth(p.Config, 0) != 1 || loadPrefs().Columns[0].Width != 1 {
		t.Fatal("drag did not restore the one-cell minimum")
	}
}

func TestColumnPreviewPreservesDefaultWidths(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.Config.Columns = []string{"title", "harness"}
	p.sc = &screen{rows: 24, cols: 160}
	width := view.ColumnWidth(p.Config, 0)
	preview := p.columnPreview(p.currentColRows(), nil, "title")
	if view.ColumnWidth(preview.Config, 0) != width {
		t.Fatal("opening the editor shrank a default column")
	}
	p.selCol = 1
	p.resizeColumn(colWidthStep)
	if view.ColumnWidth(p.Config, 0) != width {
		t.Fatal("resizing another column shrank the title")
	}
}

func TestColumnPopupAutoFitSaveAndCancel(t *testing.T) {
	for _, end := range []evType{evEnter, evEsc, evCtrlC} {
		t.Run(string(rune('a'+end)), func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			p := newTestPicker([]session.Session{{Details: session.Details{ID: "one", Dir: strings.Repeat("d", 48)}}}, nil)
			p.Config.Columns = []string{"dir", "harness"}
			p.toggleColExpand()
			runColumnKeys(t, p, append(decodeString(t, "dir-"), ev{t: end})...)
			if end == evEnter {
				if p.Config.ColWidths["dir"] != 46 || p.expandedCols["dir"] {
					t.Fatal("saving a manual width did not replace auto-fit")
				}
			} else if p.Config.ColWidths["dir"] != 48 || !p.expandedCols["dir"] || len(loadPrefs().Columns) != 0 {
				t.Fatal("cancel changed auto-fit or persisted draft")
			}
		})
	}
}

func TestColumnPopupKeepsOneVisible(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.Config.Columns = []string{"harness"}
	frame := runColumnKeys(t, p, decodeString(t, " \r")...)
	if !slices.Equal(p.Config.Columns, []string{"harness"}) || !strings.Contains(frame, "Keep at least one column visible") {
		t.Fatalf("last column disappeared: %v\n%s", p.Config.Columns, frame)
	}
}

func TestColumnPreviewGroupedCostAndSelection(t *testing.T) {
	p := pivotPicker()
	p.groupBy = "dir"
	p.Sessions[0].Cost, p.Sessions[0].HasCost = 12, true
	p.Config.Columns = []string{"harness", "dir"}
	p.recompute()
	p.setCollapsedAll(true)
	p.sc = &screen{rows: 24, cols: 120}
	before := slices.Clone(p.matches)
	rows := p.currentColRows()
	for i := range rows {
		rows[i].visible = rows[i].visible || rows[i].key == "cost"
	}
	preview := p.columnPreview(rows, nil, "cost")
	if preview.summary.Cost != 12 || !preview.summary.ShowCost || !strings.Contains(strings.Join(preview.frameLines(), "\n"), "$12") {
		t.Fatal("grouped cost preview was not recalculated")
	}
	if p.summary.ShowCost || p.summary.Cost != 0 || !slices.Equal(before, p.matches) {
		t.Fatal("preview changed original groups or summary")
	}
}

func TestCostSummariesRequireVisibleColumn(t *testing.T) {
	p := pivotPicker()
	p.groupBy = "dir"
	p.Sessions[0].Cost, p.Sessions[0].HasCost = 12, true
	for _, show := range []bool{false, true, false} {
		p.Config = view.WithDefaultColumns(config.Config{})
		if show {
			p.Config.Columns = append(p.Config.Columns, "cost")
		}
		p.recompute()
		bar := view.StripANSI(view.Navbar("NORMAL", p.summary, "", 120))
		header := view.StripANSI(p.headerLine(p.groupRows[0], -1, 120))
		if strings.Contains(bar, "$12") != show || strings.Contains(header, "$12") != show {
			t.Fatalf("show=%v: navbar=%q header=%q", show, bar, header)
		}
	}
}

func colTestPicker(cols []string) *picker {
	return &picker{View: View{Config: config.Config{Columns: cols}}, km: keys.Build[[]string](nil)}
}

func boolPtr(b bool) *bool { return &b }

func colRowKey(rows []colRow, key string) (colRow, bool) {
	for _, r := range rows {
		if r.key == key {
			return r, true
		}
	}
	return colRow{}, false
}

func TestCurrentColRowsCoversEveryColumn(t *testing.T) {
	p := colTestPicker([]string{"harness", "model", "title"})
	rows := p.currentColRows()
	if len(rows) < len(view.AllColumns(p.Config)) {
		t.Fatalf("rows = %d, want >= %d", len(rows), len(view.AllColumns(p.Config)))
	}
	for _, k := range []string{"harness", "model", "title"} {
		r, ok := colRowKey(rows, k)
		if !ok || !r.visible {
			t.Fatalf("%s should be visible, got %+v (ok=%v)", k, r, ok)
		}
	}
	dir, ok := colRowKey(rows, "dir")
	if !ok || dir.visible {
		t.Fatalf("dir should be listed but hidden, got %+v (ok=%v)", dir, ok)
	}
}

func TestColumnToggleHidesColumn(t *testing.T) {
	p := colTestPicker([]string{"harness", "model", "title"})
	rows := p.currentColRows()
	for i := range rows {
		if rows[i].key == "model" {
			rows[i].visible = false
		}
	}
	p.setColLayout(rows)

	header := view.StripANSI(view.Columns(p.Config, 0, 0, false))
	if strings.Contains(header, "Model") {
		t.Fatalf("Model still shown after hide: %q", header)
	}
	if !strings.Contains(header, "Harness") || !strings.Contains(header, "Title") {
		t.Fatalf("expected harness+title still shown: %q", header)
	}

	for i := range rows {
		if rows[i].key == "model" {
			rows[i].visible = true
		}
	}
	p.setColLayout(rows)
	if header = view.StripANSI(view.Columns(p.Config, 0, 0, false)); !strings.Contains(header, "Model") {
		t.Fatalf("Model not restored after re-enable: %q", header)
	}
}

func TestColumnReorderChangesOrder(t *testing.T) {
	p := colTestPicker([]string{"harness", "model", "title"})
	rows := p.currentColRows()
	rows[0], rows[1] = rows[1], rows[0]
	p.setColLayout(rows)

	if p.Config.Columns[0] != "model" || p.Config.Columns[1] != "harness" {
		t.Fatalf("order not applied: %v", p.Config.Columns[:2])
	}
	header := view.StripANSI(view.Columns(p.Config, 0, 0, false))
	mi, hi := strings.Index(header, "Model"), strings.Index(header, "Harness")
	if mi < 0 || hi < 0 || mi > hi {
		t.Fatalf("Model should precede Harness: %q", header)
	}
}

func TestColumnWidthAdjustsRenderAndClamps(t *testing.T) {
	p := colTestPicker([]string{"model", "harness", "title"})
	base := view.StripANSI(view.Columns(p.Config, 0, 0, false))

	rows := p.currentColRows()
	rows[0].width += colWidthStep
	p.setColLayout(rows)
	wide := view.StripANSI(view.Columns(p.Config, 0, 0, false))
	if len(wide) != len(base)+colWidthStep {
		t.Fatalf("header width delta = %d, want %d", len(wide)-len(base), colWidthStep)
	}

	rows[0].width = view.ColumnWidthMax + 100
	rows[1].width = view.ColumnWidthMin - 100
	p.setColLayout(rows)
	if got := view.ColumnWidth(p.Config, 0); got != view.ColumnWidthMax {
		t.Fatalf("over-max not clamped: %d", got)
	}
	if got := view.ColumnWidth(p.Config, 1); got != view.ColumnWidthMin {
		t.Fatalf("under-min not clamped: %d", got)
	}
}

func TestColumnLayoutRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	want := []colPref{{Key: "harness", Visible: true, Width: 10}, {Key: "model", Visible: false, Width: 14}, {Key: "title", Visible: true, Width: 40}}
	savePrefs(uiPrefs{GroupBy: "dir", Columns: want})
	got := loadPrefs()
	if !reflect.DeepEqual(got.Columns, want) {
		t.Fatalf("columns round-trip: got %+v, want %+v", got.Columns, want)
	}

	p := &picker{colPrefs: got.Columns, collapsed: map[string]bool{}, scope: scopeWorking}
	p.saveCurrentPrefs()
	if reloaded := loadPrefs(); !reflect.DeepEqual(reloaded.Columns, want) {
		t.Fatalf("columns dropped by saveCurrentPrefs: got %+v, want %+v", reloaded.Columns, want)
	}
}

func TestApplyColRowsPersistsAndApplies(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)

	p := &picker{View: View{Config: config.Config{Columns: []string{"harness", "model", "title"}}}, km: keys.Build[[]string](nil),
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
	}
	p.recompute()
	rows := p.currentColRows()
	for i := range rows {
		if rows[i].key == "harness" {
			rows[i].visible = false
		}
	}
	p.applyColRows(rows)

	if strings.Contains(view.StripANSI(view.Columns(p.Config, 0, 0, false)), "Harness") {
		t.Fatalf("harness not hidden after apply: %v", p.Config.Columns)
	}
	saved := loadPrefs()
	h, ok := colRowKey(prefsToRows(saved.Columns), "harness")
	if !ok || h.visible {
		t.Fatalf("harness should be persisted hidden, got %+v (ok=%v)", h, ok)
	}
}

func prefsToRows(ps []colPref) []colRow {
	out := make([]colRow, len(ps))
	for i, p := range ps {
		out[i] = colRow{key: p.Key, visible: p.Visible, width: p.Width}
	}
	return out
}

func TestColumnConfigDefaultsAndReset(t *testing.T) {
	p := &picker{View: View{Config: config.Config{
		Columns: []string{"harness", "model", "title"},
		ColumnDefaults: []config.ColumnDefault{
			{Key: "title", Width: 40, Visible: boolPtr(true)},
			{Key: "id", Visible: boolPtr(true)},
			{Key: "model", Visible: boolPtr(false)},
		},
	}}, km: keys.Build[[]string](nil),
	}
	rows := p.defaultColRows()

	if rows[0].key != "title" || rows[0].width != 40 {
		t.Fatalf("title should lead at width 40, got %+v", rows[0])
	}
	if id, ok := colRowKey(rows, "id"); !ok || !id.visible {
		t.Fatalf("id should be config-visible, got %+v (ok=%v)", id, ok)
	}
	if m, ok := colRowKey(rows, "model"); !ok || m.visible {
		t.Fatalf("model should be config-hidden, got %+v (ok=%v)", m, ok)
	}

	p.setColLayout(rows)
	if p.Config.Columns[0] != "title" {
		t.Fatalf("reset order not applied: %v", p.Config.Columns)
	}
	header := view.StripANSI(view.Columns(p.Config, 0, 0, false))
	if !strings.Contains(header, "ID") {
		t.Fatalf("config-visible id missing after reset: %q", header)
	}
	if strings.Contains(header, "Model") {
		t.Fatalf("config-hidden model shown after reset: %q", header)
	}
}

func TestApplySavedColLayoutReappliesOverReload(t *testing.T) {
	p := &picker{View: View{Config: config.Config{Columns: []string{"harness", "model", "title"}}}, km: keys.Build[[]string](nil)}

	full := p.currentColRows()
	full[0], full[1] = full[1], full[0]
	var saved []colPref
	for _, r := range full {
		vis := r.key == "harness" || r.key == "title"
		w := r.width
		if r.key == "title" {
			w = 40
		}
		saved = append(saved, colPref{Key: r.key, Visible: vis, Width: w})
	}

	for i, sp := range saved {
		if sp.Key == "title" {
			saved = append([]colPref{sp}, append(saved[:i:i], saved[i+1:]...)...)
			break
		}
	}
	p.colPrefs = saved
	p.applySavedColLayout()
	if got := p.Config.Columns; len(got) != 2 || got[0] != "title" || got[1] != "harness" {
		t.Fatalf("saved layout not re-applied: %v", got)
	}
	if p.Config.ColWidths["title"] != 40 {
		t.Fatalf("saved width not applied: %d", p.Config.ColWidths["title"])
	}
	header := view.StripANSI(view.Columns(p.Config, 0, 0, false))
	if strings.Contains(header, "Model") {
		t.Fatalf("model should stay hidden after reload: %q", header)
	}

	row := view.StripANSI(view.Row(p.Config, models.DB{},
		session.Session{Details: session.Details{Harness: "claude", Title: "hello"}}, view.RowMeta{Runtime: state.Runtime{State: state.Live}}, 0))
	if !strings.Contains(row, "hello") {
		t.Fatalf("row missing title cell: %q", row)
	}
}

func TestApplySavedColLayoutNoopWithoutPrefs(t *testing.T) {
	p := colTestPicker([]string{"harness", "model", "title"})
	p.applySavedColLayout()
	if !reflect.DeepEqual(p.Config.Columns, []string{"harness", "model", "title"}) {
		t.Fatalf("cfg.Columns mutated by no-op: %v", p.Config.Columns)
	}
	if p.Config.ColWidths != nil {
		t.Fatalf("ColWidths set by no-op: %v", p.Config.ColWidths)
	}
}

func TestSavedLayoutKeepsUpdatedAndOptionalOpened(t *testing.T) {
	p := &picker{colPrefs: []colPref{
		{Key: "model", Visible: true, Width: 16},
		{Key: "age", Visible: true, Width: 4},
		{Key: "title", Visible: true, Width: 40},
	}}
	rows := p.savedColRows()
	if rows[1].key != "age" || !rows[1].visible || rows[1].label != "Updated" {
		t.Fatalf("conversation recency column changed: %+v", rows[:3])
	}
	for _, row := range rows {
		if row.key == "opened" && row.visible {
			t.Fatal("opened column should be optional")
		}
	}
	p.colPrefs = append(p.colPrefs, colPref{Key: "opened", Visible: true, Width: 11})
	for _, row := range p.savedColRows() {
		if row.key == "opened" && !row.visible {
			t.Fatal("explicitly enabled opened column was hidden")
		}
	}
}

func TestHiddenColumnOrderSurvivesResizeAndRestart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.Config.Columns = []string{"harness", "model", "title"}
	rows := p.currentColRows()
	rows[0].visible = false
	p.applyColRows(rows)
	check := func(p *picker) {
		t.Helper()
		rows := p.currentColRows()
		if rows[0].key != "harness" || rows[0].visible {
			t.Fatalf("hidden column lost its position: %+v", rows[:3])
		}
	}
	check(p)
	p.selCol = 0
	p.resizeColumn(2)
	check(p)
	reopened := colTestPicker(nil)
	reopened.colPrefs = loadPrefs().Columns
	reopened.applySavedColLayout()
	check(reopened)
	rows = reopened.currentColRows()
	rows[0].visible = true
	reopened.applyColRows(rows)
	if reopened.Config.Columns[0] != "harness" {
		t.Fatal("showing column did not restore its position")
	}
}

func TestFailedColumnSaveIsReported(t *testing.T) {
	root := t.TempDir() + "/blocked"
	if err := os.WriteFile(root, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", root)
	p := newTestPicker(nil, nil)
	p.Config.Columns = []string{"harness", "title"}
	before := append([]string(nil), p.Config.Columns...)
	rows := p.currentColRows()
	rows[0].visible = false
	if p.applyColRows(rows) || !strings.Contains(p.notice, "Cannot save view:") || !reflect.DeepEqual(before, p.Config.Columns) || len(p.colPrefs) != 0 {
		t.Fatal("failed save was reported as success or applied")
	}
}

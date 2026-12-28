package finder

import (
	"reflect"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLExternalEditorControls(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	openInlineAXQL(p, "SELECT id\nFROM sessions")
	defer p.closeAXQLEditor()
	p.handle(ev{t: evCtrl, r: 'a'})
	p.handle(ev{t: evCtrl, r: 'e'})
	if p.axql.ed.cursor != len(p.axql.ed.text) {
		t.Fatal("Ctrl-E no longer moves to end of line")
	}
	for _, mode := range []axqlEditorMode{axqlModeInsert, axqlModeNormal, axqlModeVisual} {
		switch mode {
		case axqlModeNormal:
			p.handle(ev{t: evEsc})
		case axqlModeVisual:
			p.handle(ev{t: evRune, r: 'V'})
		}
		before := p.axql.ed
		if before.mode != mode {
			t.Fatalf("mode %v, want %v", before.mode, mode)
		}
		line, _, _ := p.axqlHintBar(-1, 80)
		plain := view.StripANSI(line)
		idx := strings.Index(plain, "Ctrl-X editor")
		if idx < 0 {
			t.Fatalf("missing editor: %s", plain)
		}
		_, hit, ok := p.axqlHintBar(view.Width(plain[:idx])+1, 80)
		if !ok {
			t.Fatalf("editor not clickable: %s", plain)
		}
		for _, action := range []func() bool{
			func() bool { return p.handle(ev{t: evCtrl, r: 'x'}) },
			func() bool { return p.activateHint(hit) },
		} {
			p.axql.notice = ""
			if action() || !strings.Contains(p.axql.notice, "edit inline") || !reflect.DeepEqual(before, p.axql.ed) {
				t.Fatalf("unavailable editor lost state or guidance in mode %v: %s", mode, p.axql.notice)
			}
		}
	}
	p.handle(ev{t: evPasteStart})
	p.handle(ev{t: evCtrl, r: 'x'})
	p.handle(ev{t: evPasteEnd})
	if p.axql.notice != "" || p.axql.ed.text != "SELECT id\nFROM sessions" {
		t.Fatalf("Ctrl-X acted inside paste: %+v", p.axql)
	}
}

func TestAXQLExternalEditDraftAndApproval(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	const original = "SELECT id;\nUPDATE sessions SET name = 'old'"
	openInlineAXQL(p, original)
	defer p.closeAXQLEditor()
	if err := queryfile.Save("named", "SELECT id FROM sessions", false); err != nil {
		t.Fatal(err)
	}
	p.axql.savedName = "named"
	p.axql.ed.cursor = 1
	p.axql.ed.enterVisual()
	p.syncAXQLDraft()
	p.persistAXQLDraft()
	p.axql.results = []axqlResultSet{{pendingToken: "a"}, {pendingToken: "b"}}
	p.axql.queue = []axql.StatementSlice{{Text: "SELECT id"}}
	before := p.axql.ed
	for _, unchanged := range []string{original, "", "  \n", strings.ReplaceAll(original, "\n", "\r\n"), strings.Repeat("\t", queryfile.MaxBytes/2) + "x"} {
		p.applyAXQLExternalEdit(unchanged)
		if !reflect.DeepEqual(before, p.axql.ed) || p.axqlDraftDirty || p.axql.results[1].pendingToken != "b" || !p.axql.hasQueuedStatements() {
			t.Fatal("no-op or rejected edit disturbed selection, draft or pending confirmation")
		}
	}
	const updated = "界\nSELECT name FROM hosts;\n"
	p.applyAXQLExternalEdit(updated)
	if p.axql.ed.text != updated || p.axql.ed.mode != axqlModeInsert || p.axql.ed.cursor != 0 || p.axql.ed.hasIntentionalSelection() || !p.axqlDraftDirty || p.axqlLastQuery != updated {
		t.Fatalf("incorrect draft after external edit: %+v", p.axql.ed)
	}
	if p.axql.results[0].pendingToken != "" || p.axql.results[1].pendingToken != "" || p.axql.hasQueuedStatements() || p.axql.inFlight {
		t.Fatal("edit retained a pending approval, queued statements or executed")
	}
	p.persistAXQLDraft()
	if draft, ok, err := loadAXQLDraftFile(); err != nil || !ok || draft.Query != updated || draft.SavedName != "named" {
		t.Fatalf("draft = %+v, err = %v", draft, err)
	}
	if saved, err := queryfile.Load("named"); err != nil || saved != "SELECT id FROM sessions" {
		t.Fatalf("named query modified: %q, %v", saved, err)
	}
}

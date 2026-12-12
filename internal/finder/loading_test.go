package finder

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func loadingPicker() *picker {
	return &picker{View: View{Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:        map[string]bool{},
		visual:       -1,
		km:           keys.Build[[]string](nil),
		loading:      true,
		previewCache: map[previewID]previewResult{},
		fetching:     map[previewID]bool{},
	}
}

func TestLoadingFrameRendersSafely(t *testing.T) {
	p := loadingPicker()
	p.recompute()
	p.sc = &screen{cols: 80, rows: 24}
	lines := p.frameLines()
	if len(lines) == 0 {
		t.Fatalf("loading skeleton produced no frame")
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(view.StripANSI(joined), "loading") {
		t.Fatalf("loading skeleton should say it's loading, got:\n%s", joined)
	}
	if strings.Count(joined, loadSpinner[0]) != 1 || strings.Count(joined, "loading sessions") != 1 {
		t.Fatalf("loading feedback is duplicated:\n%s", view.StripANSI(joined))
	}
	p.loadingSince = time.Now()
	if frame := strings.Join(p.frameLines(), "\n"); strings.Contains(frame, "loading sessions") {
		t.Fatal("fast discovery flashed a loading indicator")
	}
}

func TestEmptyFrameShowsNoticeInListArea(t *testing.T) {
	p := loadingPicker()
	p.loading = false
	p.notice = "scope: working hid all 98 sessions - press t to change scope"
	p.recompute()
	p.sc = &screen{cols: 80, rows: 24}

	joined := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(joined, p.notice) {
		t.Fatalf("empty frame should show notice in the list area, got:\n%s", joined)
	}
}

func TestLoadingBlocksActionsExceptQuit(t *testing.T) {
	p := loadingPicker()
	p.recompute()

	if done := p.dispatch(keys.New); done {
		t.Fatalf("New should not end the picker while loading")
	}
	if p.choice.New {
		t.Fatalf("New should not set choice.New while loading")
	}
	if done := p.dispatch(keys.NewArgs); done {
		t.Fatalf("NewArgs should not end the picker while loading")
	}
	if !p.dispatch(keys.Quit) {
		t.Fatalf("Quit should still end the picker while loading")
	}
}

func TestApplyInitialLoadPopulatesAndClearsLoading(t *testing.T) {
	p := loadingPicker()
	p.recompute()

	sessions := []session.Session{{Details: session.Details{ID: "a", Title: "alpha"}}}
	p.applyInitialLoad(View{Sessions: sessions, Meta: map[string]view.RowMeta{"a": {}}}, true)

	if p.loading {
		t.Fatalf("loading should be false after applyInitialLoad")
	}
	if len(p.matches) != 1 {
		t.Fatalf("expected 1 match after load, got %d", len(p.matches))
	}
	if s, ok := p.cur(); !ok || s.ID != "a" {
		t.Fatalf("cursor should land on the loaded session, got %v", s)
	}
}

func TestInitialViewAppliesPreferencesAndLoadedKeys(t *testing.T) {
	for _, recordOpen := range []bool{false, true} {
		t.Run(map[bool]string{false: "preloaded", true: "discovered"}[recordOpen], func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			p := loadingPicker()
			p.openStamp = 12345
			p.colPrefs = []colPref{{Key: "name", Width: 20, Visible: true}, {Key: "harness", Width: 12, Visible: true}, {Key: "opened", Width: 15, Visible: true}}
			now := time.Now()
			p.applyInitialLoad(View{
				Config: config.Config{Layout: "side-by-side", Keys: map[string]config.StringList{"quit": {"Z"}}},
				Sessions: []session.Session{
					{Details: session.Details{ID: "older", Harness: "fixture", Last: now.Add(-time.Hour)}, LastOpened: now},
					{Details: session.Details{ID: "newer", Harness: "fixture", Last: now}, LastOpened: now.Add(-time.Hour)},
				},
			}, recordOpen)
			if p.loading || p.Meta == nil || p.km.Lookup("Z") != keys.Quit || p.layoutMode() != "side-by-side" {
				t.Fatal("initial view did not initialize loaded configuration")
			}
			if view.ColumnKey(p.Config, 0) != "name" || view.ColumnWidth(p.Config, 0) != 20 || view.ColumnKey(p.Config, p.selCol) != "age" || p.selCol != p.sortCol || !p.sortDesc {
				t.Fatalf("columns=%+v selected=%d sorted=%d descending=%t", p.Config, p.selCol, p.sortCol, p.sortDesc)
			}
			if current, ok := p.cur(); !ok || current.ID != "older" { // most recently opened, not most recently updated
				t.Fatalf("initial selection=%+v exists=%t", current, ok)
			}
			if recordOpen {
				if prefs := loadPrefs(); prefs.LastOpen != p.openStamp {
					t.Fatalf("last open=%d", prefs.LastOpen)
				}
			} else if _, err := os.Stat(prefsPath()); !os.IsNotExist(err) {
				t.Fatalf("preloaded view unexpectedly wrote preferences: %v", err)
			}
		})
	}
}

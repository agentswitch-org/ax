package keys

import (
	"slices"
	"testing"
)

func TestBuildKeepsSharedOverrideSlicesUnchanged(t *testing.T) {
	bindings := []string{"space", "ctrl-y"}
	m := Build(map[string][]string{"new": bindings, "quit": bindings})
	if !slices.Equal(bindings, []string{"space", "ctrl-y"}) {
		t.Fatalf("binding conflict mutated configuration: %q", bindings)
	}
	if len(m.Keys(New)) != 0 || m.Key(New) != "" || !slices.Equal(m.Keys(Quit), bindings) {
		t.Fatalf("conflicting explicit bindings: new=%q quit=%q", m.Keys(New), m.Keys(Quit))
	}
	if m.Lookup(" ") != Quit || m.Lookup("ctrl-y") != Quit {
		t.Fatal("displayed bindings do not execute their action")
	}
}

func TestLayoutKeysAndOverride(t *testing.T) {
	m := Build[[]string](nil)
	if m.Key(Layout) != "|" || m.Lookup("|") != Layout || m.Lookup("\\") != Columns || m.Lookup("ctrl-l") != "" {
		t.Fatal("layout and columns must have distinct plain keys")
	}
	m = Build(map[string][]string{"layout": {"ctrl-y"}})
	if m.Key(Layout) != "ctrl-y" || m.Lookup("ctrl-y") != Layout || m.Lookup("|") == Layout || m.Lookup("\\") != Columns {
		t.Fatal("layout override did not replace the defaults")
	}
}

func TestGoToTargetBindings(t *testing.T) {
	m := Build[[]string](nil)
	if m.Lookup("L") != GoToTarget || m.Lookup("H") != FocusLocations || m.Lookup("l") != ColNext || m.Lookup("M") != Move {
		t.Fatal("Target navigation shadowed an existing shortcut")
	}
	m = Build(map[string][]string{"focus_sessions": {"L"}})
	if m.Lookup("L") != FocusSessions || m.Key(GoToTarget) != "" {
		t.Fatal("default L overrode a user binding")
	}
	custom := map[string][]string{"go_to_target": {"a"}}
	if m = Build(custom); m.Lookup("a") != GoToTarget || m.Lookup("L") != "" {
		t.Fatal("custom go_to_target did not replace L")
	}
	if m = BuildWeb(custom); m.Lookup("a") != GoToTarget || m.Lookup("L") != "" {
		t.Fatal("Web ignored custom Target navigation")
	}
	if m = BuildWeb(map[string][]string{"focus_sessions": {"L"}}); m.Lookup("L") != FocusSessions || m.Key(GoToTarget) != "" {
		t.Fatal("Web Target navigation overrode a user binding")
	}
}

func TestColumnWidthKeysAndOverrides(t *testing.T) {
	m := Build[[]string](nil)
	if m.Lookup("[") != ColNarrow || m.Lookup("]") != ColWiden || m.Lookup("-") != CollapseAll || m.Lookup("=") != ExpandAll {
		t.Fatal("width shortcuts conflict with group controls")
	}
	m = Build(map[string][]string{"col_narrow": {"ctrl-h"}, "col_widen": {"ctrl-w"}})
	if m.Lookup("ctrl-h") != ColNarrow || m.Lookup("ctrl-w") != ColWiden || m.Lookup("[") == ColNarrow || m.Lookup("]") == ColWiden {
		t.Fatal("width overrides did not replace defaults")
	}
}

func TestBuildAcceptsDeprecatedGroupsKeyAlias(t *testing.T) {
	m := Build(map[string][]string{"groups": {"z"}})
	if got := m.Key(Groups); got != "z" {
		t.Fatalf("Build with deprecated %q override: Key(Groups) = %q, want %q", "groups", got, "z")
	}
	if a := m.Lookup("z"); a != Groups {
		t.Fatalf("Lookup(%q) = %q, want Groups", "z", a)
	}
}

func TestBuildPrefersRunsOverDeprecatedGroupsKey(t *testing.T) {
	m := Build(map[string][]string{"groups": {"z"}, "runs": {"ctrl-y"}})
	if got := m.Key(Groups); got != "ctrl-y" || m.Lookup("ctrl-y") != Groups {
		t.Fatalf("Key(Groups) = %q, want %q (current key wins)", got, "ctrl-y")
	}
}

func TestNativeNewDefaults(t *testing.T) {
	m := Build[[]string](nil)
	for key, want := range map[string]Action{"c": New, "C": NewArgs, "ctrl-n": "", "a": "", "e": "", "o": ToggleClosed, "O": OpenWin} {
		if got := m.Lookup(key); got != want {
			t.Fatalf("%s = %s, want %s", key, got, want)
		}
	}
	for _, action := range []Action{Groups} {
		if got := m.Key(action); got != "" {
			t.Fatalf("advanced action %s remains a default: %s", action, got)
		}
	}
}

func TestExplicitSessionKeyOverride(t *testing.T) {
	m := Build(map[string][]string{"bottom": {"c"}})
	if m.Lookup("c") != Bottom || m.Lookup("ctrl-n") != "" || m.Lookup("C") != NewArgs {
		t.Fatal("explicit key override changed other native new keys")
	}
}

func TestFiltersKeyDefaultAndOverride(t *testing.T) {
	m := Build[[]string](nil)
	if m.Key(Filters) != "f" || m.Lookup("f") != Filters {
		t.Fatalf("default Filters binding = %q / %q, want f / filters", m.Key(Filters), m.Lookup("f"))
	}
	m = Build(map[string][]string{"filters": {"F"}})
	if m.Key(Filters) != "F" || m.Lookup("F") != Filters || m.Lookup("f") != "" {
		t.Fatalf("custom Filters override failed: key=%q F=%q f=%q", m.Key(Filters), m.Lookup("F"), m.Lookup("f"))
	}
}

func TestPreviewKeysDoNotShadowListTopBottom(t *testing.T) {
	m := Build[[]string](nil)
	if a := m.Lookup("g"); a != Top {
		t.Fatalf(`Lookup("g") = %q, want Top (list go-to-top must stay intact)`, a)
	}
	if a := m.Lookup("G"); a != Bottom {
		t.Fatalf(`Lookup("G") = %q, want Bottom (list go-to-bottom must stay intact)`, a)
	}
	for key, want := range map[string]Action{
		"J":      PreviewDown,
		"K":      PreviewUp,
		"ctrl-d": PreviewHalfDown,
		"ctrl-u": PreviewHalfUp,
		"ctrl-g": PreviewTop,
		"ctrl-e": PreviewBottom,
	} {
		got := m.Lookup(key)
		if got != want {
			t.Fatalf("Lookup(%q) = %q, want %q", key, got, want)
		}
		if got == Top || got == Bottom {
			t.Fatalf("preview key %q resolves to a list row action %q", key, got)
		}
	}

	if a := m.Lookup("d"); a != HalfDown {
		t.Fatalf(`Lookup("d") = %q, want HalfDown (list half-page)`, a)
	}
	if a := m.Lookup("u"); a != HalfUp {
		t.Fatalf(`Lookup("u") = %q, want HalfUp (list half-page)`, a)
	}
}

func TestToggleArchivedDefaultKey(t *testing.T) {
	m := Build[[]string](nil)
	if a := m.Lookup("D"); a != ToggleArchived {
		t.Fatalf(`Lookup("D") = %q, want ToggleArchived`, a)
	}
	if k := m.Key(ToggleArchived); k != "D" {
		t.Fatalf("Key(ToggleArchived) = %q, want D", k)
	}
	if a := m.Lookup("X"); a != MuxFilter {
		t.Fatalf(`Lookup("X") = %q, want MuxFilter`, a)
	}
	if k := m.Key(MuxFilter); k != "X" {
		t.Fatalf("Key(MuxFilter) = %q, want X", k)
	}
}

func TestQueryDefaultKeyAndOverride(t *testing.T) {
	m := Build[[]string](nil)
	if m.Lookup(";") != Query || m.Key(Query) != ";" || m.Lookup("Q") != "" {
		t.Fatalf("unexpected query bindings: %v", m.Keys(Query))
	}
	// Existing quit key must stay untouched.
	if a := m.Lookup("q"); a != Quit {
		t.Fatalf(`Lookup("q") = %q, want Quit`, a)
	}
	m = Build(map[string][]string{"quit": {";"}})
	if m.Lookup(";") != Quit || m.Key(Query) != "" {
		t.Fatal("default query overrode user binding")
	}
	m = Build(map[string][]string{"query": {"ctrl-q"}})
	if m.Lookup("ctrl-q") != Query || m.Lookup(";") != "" {
		t.Fatal("custom query binding retained default")
	}
}

func TestDisplayedKeysExcludeShadowedDefaults(t *testing.T) {
	m := Build(map[string][]string{"quit": {"ctrl-r"}, "bottom": {"c"}})
	if m.Key(ResetView) != "" || len(m.Keys(ResetView)) != 0 {
		t.Fatal("help advertises ctrl-r for reset when it actually quits")
	}
	if m.Key(New) != "" {
		t.Fatalf("new hint should use its first effective key, got %q", m.Key(New))
	}
	for _, d := range Defs {
		for _, key := range m.Keys(d.Action) {
			if m.Lookup(NormKey(key)) != d.Action {
				t.Fatalf("help advertises %q for %q but it runs %q", key, d.Action, m.Lookup(NormKey(key)))
			}
		}
	}
}

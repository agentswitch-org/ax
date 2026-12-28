package view

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestSelectionKeepsHarnessColorAndWidth(t *testing.T) {
	s := session.Session{Details: session.Details{Harness: "codex", Name: "Inspect 界 files"}}
	row := Row(config.Config{Columns: []string{"harness", "name"}}, nil, s, RowMeta{}, 0)
	got := HighlightRow("› "+row, 80, true)
	if Width(got) != 80 || !strings.Contains(got, ANSI(hueFor("codex"), "codex")) || !strings.Contains(StripANSI(got), s.Name) {
		t.Fatalf("selection lost color, width, or text: %q", got)
	}
	if strings.Contains(got, "\x1b[7m") || !strings.HasSuffix(got, "\x1b[0m") {
		t.Fatal("selection used inverse video or leaked its style")
	}
}

func TestTranscriptStylesPreserveText(t *testing.T) {
	text := "# Result\nRead `index.go` and `界.go`.\n```diff\n-old\n+new\n```\nNormal prose"
	got := transcriptText(text)
	if StripANSI(got) != text || !strings.Contains(got, ANSI("31", "-old")) || !strings.Contains(got, ANSI("32", "+new")) || !strings.HasSuffix(got, "Normal prose") {
		t.Fatalf("transcript styling changed content or leaked: %q", got)
	}
}

func TestColorlessCodesKeepTextAttributes(t *testing.T) {
	for code, want := range map[string]string{"1;36": "1", "2;38;5;114": "2", "1;4;48;2;30;40;50;37": "1;4", "38;5;7": "", "7": "7"} {
		if got := colorlessCode(code); got != want {
			t.Fatalf("%s became %s, want %s", code, got, want)
		}
	}
}

func TestSessionActivityHasOneDefaultAnimation(t *testing.T) {
	m := RowMeta{Runtime: state.Runtime{State: state.Live, Activity: state.Working}}
	if statusCell(m, 0) != statusCell(m, 1) {
		t.Fatal("status cell duplicates the preview's animation")
	}
	if FooterState(m, 0) == FooterState(m, 1) || strings.Contains(FooterState(m, -1), spinner[0]) {
		t.Fatal("preview animation does not respect its owner")
	}
}

func TestPreviewStructureKeepsOriginalText(t *testing.T) {
	text := "> quoted text\n- a `file`\n  1. nested item\n- [x] complete\n    code()\n# Heading"
	if got := StripANSI(transcriptText(text)); got != text {
		t.Fatalf("formatting changed content: %q", got)
	}
}

func TestLightPaletteAndColorlessSelection(t *testing.T) {
	oldColor, oldLight := colorEnabled, lightBackground
	defer func() { colorEnabled, lightBackground = oldColor, oldLight }()
	colorEnabled, lightBackground = true, true
	row := HighlightRow(ANSI(hueFor("codex"), "codex"), 20, true)
	for _, code := range []string{"48;5;252", "38;5;232", "38;5;28"} {
		if !strings.Contains(row, code) {
			t.Fatalf("light selection lacks %s: %q", code, row)
		}
	}
	colorEnabled = false
	row = HighlightRow(ANSI(hueFor("codex"), "codex"), 20, true)
	if strings.Contains(row, "38;") || strings.Contains(row, "48;") || Width(row) != 20 {
		t.Fatalf("NO_COLOR failed: %q", row)
	}
	// Composite syntax styles adapt to light backgrounds and degrade to monochrome attributes under NO_COLOR.
	colorEnabled, lightBackground = true, true
	if got := paletteCode("1;38;5;75"); got != "1;38;5;25" {
		t.Fatalf("light composite bold blue = %q, want 1;38;5;25", got)
	}
	if got := paletteCode("2;3;38;5;244"); got != "2;3;38;5;242" {
		t.Fatalf("light composite comment = %q, want 2;3;38;5;242", got)
	}
	colorEnabled = false
	if got := paletteCode("1;38;5;75"); got != "1" {
		t.Fatalf("NO_COLOR composite bold blue = %q, want 1", got)
	}
	if got := paletteCode("2;3;38;5;244"); got != "2;3" {
		t.Fatalf("NO_COLOR composite comment = %q, want 2;3", got)
	}
	if got := ANSI("38;5;114", "'str'"); got != "'str'" {
		t.Fatalf("NO_COLOR plain fg style leaked escapes: %q", got)
	}
	for value, want := range map[string]bool{"15;0": false, "0;15": true, "0;7": true, "0;default;15": true, "": false} {
		if backgroundIsLight(value) != want {
			t.Fatalf("background %s", value)
		}
	}
}

func TestNavbarKeepsReleaseVersionAndControlsAtEightyColumns(t *testing.T) {
	old := build.Version
	defer func() { build.Version = old }()
	build.Version = "v0.2.1-dirty"
	line := StripANSI(Navbar("NORMAL", Metrics{Sessions: 1, Total: 2, Live: 1}, "↻ Running       Group: ↻ Directory", 80))
	for _, want := range []string{" ax v0.2.1-dirty", "1/2 sessions", "Running", "Directory"} {
		if !strings.Contains(line, want) {
			t.Fatalf("header lost %q: %q", want, line)
		}
	}
	if strings.Contains(line, "AgentSwitch") {
		t.Fatalf("header still contains legacy brand: %q", line)
	}
	if Width(line) > 80 {
		t.Fatalf("header overflowed: %q", line)
	}
}

func TestNavbarReservesVersionBeforeOptionalContent(t *testing.T) {
	old := build.Version
	defer func() { build.Version = old }()
	build.Version = "v1.2.3-rc.1"
	for _, mode := range []string{"LOADING", "NORMAL", "VISUAL", "INSERT"} {
		for _, width := range []int{Width(NavbarBrand()), 24, 40, 72} {
			line := StripANSI(Navbar(mode, Metrics{Sessions: 123, Total: 456, Live: 12}, strings.Repeat("Active ", 12), width))
			if !strings.HasPrefix(line, " ax "+build.Display()) || Width(line) > width {
				t.Fatalf("%s at %d columns: %q", mode, width, line)
			}
		}
	}
}

func TestSessionModelLabelPreservesIdentifier(t *testing.T) {
	var s session.Session
	s.ModelProvider = "example"
	s.Model = "claude-example-long-model-20261219"
	if got := SessionModelLabel(s); got != "example / "+s.Model {
		t.Fatalf("model was shortened: %q", got)
	}
}

package view

import (
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestNonAgentRowStylingAndHighlightContrast(t *testing.T) {
	oldColor, oldLight := colorEnabled, lightBackground
	defer func() { colorEnabled, lightBackground = oldColor, oldLight }()

	cfg := config.Config{Columns: []string{"harness", "name", "status", "model", "cost", "win"}}
	naSess := session.Session{
		Details:  session.Details{ID: "proc-0123456789abcdef01234567", Dir: "/work/repo", Title: "work / dev", Last: time.Now()},
		NonAgent: true,
		Process:  "nvim",
		LivePane: "%3",
	}
	naMeta := RowMeta{
		Runtime:      state.Runtime{State: state.Live},
		Locator:      "work:1.2",
		LocationPath: "work / dev",
		NonAgent:     true,
	}
	agentSess := session.Session{
		Details: session.Details{ID: "sess-1", Harness: "claude", Dir: "/work/repo", Title: "Ship fix"},
	}
	agentMeta := RowMeta{Runtime: state.Runtime{State: state.Live, Activity: state.Working}}
	histMeta := RowMeta{Runtime: state.Runtime{State: ""}, History: true}

	// Dark theme: subdued styling distinct from agent rows and history rows, readable when highlighted.
	colorEnabled, lightBackground = true, false
	naRow := Row(cfg, nil, naSess, naMeta, 0)
	agentRow := Row(cfg, nil, agentSess, agentMeta, 0)
	histRow := Row(cfg, nil, agentSess, histMeta, 0)

	if !strings.Contains(naRow, "\x1b[2;38;5;240m") {
		t.Fatalf("expected dark subdued non-agent style, got %q", naRow)
	}
	if strings.Contains(naRow, hueFor("claude")) || strings.Contains(naRow, "\x1b[2;90m") {
		t.Fatalf("non-agent row should not use agent hue or history dim code: %q", naRow)
	}
	if naRow == agentRow || naRow == histRow {
		t.Fatalf("non-agent row must be visually distinct from agent and history rows")
	}
	plain := StripANSI(naRow)
	if !strings.Contains(plain, "nvim") || !strings.Contains(plain, "pane") || strings.Contains(plain, "?") || strings.Contains(plain, "$0.00") {
		t.Fatalf("unexpected non-agent row text: %q", plain)
	}

	hlDark := HighlightRow("→ "+naRow, 100, true)
	if strings.Contains(hlDark, "\x1b[2;38;5;240m") {
		t.Fatalf("highlighted dark non-agent row retained low-contrast dim code: %q", hlDark)
	}
	if !strings.Contains(hlDark, "\x1b[38;5;249m") || Width(hlDark) != 100 {
		t.Fatalf("highlighted dark non-agent row missing readable foreground or width: %q", hlDark)
	}

	// Light theme: distinct light subdued style and readable highlight.
	lightBackground = true
	naLight := Row(cfg, nil, naSess, naMeta, 0)
	if !strings.Contains(naLight, "\x1b[2;38;5;245m") {
		t.Fatalf("expected light subdued non-agent style, got %q", naLight)
	}
	hlLight := HighlightRow("→ "+naLight, 100, true)
	if strings.Contains(hlLight, "\x1b[2;38;5;245m") || !strings.Contains(hlLight, "\x1b[38;5;240m") {
		t.Fatalf("highlighted light non-agent row missing readable contrast: %q", hlLight)
	}

	// NO_COLOR: no color escape sequences, preserves dim attribute and inverse highlight.
	colorEnabled = false
	naNoColor := Row(cfg, nil, naSess, naMeta, 0)
	if strings.Contains(naNoColor, "38;") || strings.Contains(naNoColor, "48;") || !strings.Contains(naNoColor, "\x1b[2m") {
		t.Fatalf("NO_COLOR non-agent row unexpected: %q", naNoColor)
	}
	hlNoColor := HighlightRow("→ "+naNoColor, 100, true)
	if strings.Contains(hlNoColor, "38;") || strings.Contains(hlNoColor, "48;") || strings.Contains(hlNoColor, "\x1b[2m") || Width(hlNoColor) != 100 {
		t.Fatalf("NO_COLOR highlighted non-agent row unexpected: %q", hlNoColor)
	}
}

func TestNonAgentFooterNavbarAndHelp(t *testing.T) {
	footer := StripANSI(FooterLine(RowMeta{NonAgent: true}, time.Time{}, 0))
	if footer != "non-agent pane" {
		t.Fatalf("FooterLine(non-agent) = %q, want %q", footer, "non-agent pane")
	}
	if StatusIcon(RowMeta{NonAgent: true, Unread: true, Runtime: state.Runtime{Activity: state.Working}}, 0) != "" {
		t.Fatal("StatusIcon must stay empty for non-agent panes")
	}

	nav := StripANSI(Navbar("NORMAL", Metrics{Sessions: 2, Total: 2, Live: 1, Panes: 3}, "", 100))
	if !strings.Contains(nav, "2 sessions · 1 live · 3 panes") {
		t.Fatalf("Navbar missing separate pane count: %q", nav)
	}

	km := keys.Build[[]string](nil)
	help := StripANSI(Help(km, 40, 120))
	if !strings.Contains(help, "non-agent panes") || km.Key(keys.TogglePanes) != "p" {
		t.Fatalf("Help missing TogglePanes (p): key=%q", km.Key(keys.TogglePanes))
	}
}

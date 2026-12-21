package finder

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestScreenTeardownDisablesReportingModes(t *testing.T) {
	for _, want := range []string{
		"\x1b[?1000l",
		"\x1b[?1002l",
		"\x1b[?1003l",
		"\x1b[?1006l",
		"\x1b[?1004l",
		"\x1b[?2004l",
		"\x1b[?9001l",
	} {
		if !strings.Contains(screenTeardown, want) {
			t.Errorf("screenTeardown missing reporting-mode disable %q", want)
		}
	}

	for _, want := range []string{
		"\x1b[?7h",
		"\x1b[?25h",
		"\x1b[?1049l",
	} {
		if !strings.Contains(screenTeardown, want) {
			t.Errorf("screenTeardown missing existing restore %q", want)
		}
	}
}

func TestTernPluginPickerEnvAndTSPSequences(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{"TERM_PROGRAM", "TERN_PANE", "AX_ORIGIN_TERN_PANE", "TMUX", "SSH_TTY", "SSH_CONNECTION", "SSH_CLIENT", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
			t.Setenv(k, "")
		}
	}

	t.Run("env scoping", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("TERM_PROGRAM", "tern")
		t.Setenv("TERN_PANE", "42")
		t.Setenv("AX_ORIGIN_TERN_PANE", "7")
		if !ternPluginPickerEnv() {
			t.Fatal("expected ternPluginPickerEnv() == true for valid Tern plugin tab")
		}

		for _, tc := range []struct {
			name, key, val string
		}{
			{"manual tern without origin", "AX_ORIGIN_TERN_PANE", ""},
			{"zero origin", "AX_ORIGIN_TERN_PANE", "0"},
			{"non-numeric origin", "AX_ORIGIN_TERN_PANE", "@focused"},
			{"zero pane", "TERN_PANE", "0"},
			{"non-numeric pane", "TERN_PANE", "abc"},
			{"other terminal", "TERM_PROGRAM", "WezTerm"},
			{"tmux set", "TMUX", "/tmp/tmux-501/default,1,0"}, // portable-ok: TMUX environment format
			{"ssh tty set", "SSH_TTY", "/dev/pts/0"},
			{"ssh connection set", "SSH_CONNECTION", "1.2.3.4 1 5.6.7.8 22"},
			{"ssh client set", "SSH_CLIENT", "1.2.3.4 1 22"},
			{"zellij set", "ZELLIJ", "0"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("TERM_PROGRAM", "tern")
				t.Setenv("TERN_PANE", "42")
				t.Setenv("AX_ORIGIN_TERN_PANE", "7")
				t.Setenv(tc.key, tc.val)
				if ternPluginPickerEnv() {
					t.Fatalf("expected ternPluginPickerEnv() == false when %s=%q", tc.key, tc.val)
				}
			})
		}
	})

	t.Run("framing and alt screen preservation", func(t *testing.T) {
		normal := &screen{tsp: false}
		if normal.enterSequence() != screenEnter || strings.Contains(normal.enterSequence(), "tsp;") {
			t.Fatalf("normal enter altered: %q", normal.enterSequence())
		}
		if normal.teardownSequence() != screenTeardown || strings.Contains(normal.teardownSequence(), "tsp;") {
			t.Fatalf("normal teardown altered: %q", normal.teardownSequence())
		}

		tsp := &screen{tsp: true, rows: 36}
		enter := tsp.enterSequence()
		if !strings.HasPrefix(enter, "\x1b[H\x1b_tsp;q;") {
			t.Fatalf("TSP enter prefix wrong: %q", enter)
		}
		if strings.Contains(enter, "\x1b[?1049h") || strings.Contains(enter, "\x1b_ tsp;") {
			t.Fatalf("TSP enter used alt screen or space before tsp: %q", enter)
		}
		for _, want := range []string{tspHello, tspOpen, tspFrame, "\x1b[999;1H" + strings.Repeat("\r\n", 37), "\x1b[0m\x1b[?25l\x1b[?7l\x1b[H\x1b[2J"} {
			if !strings.Contains(enter, want) {
				t.Fatalf("TSP enter missing %q", want)
			}
		}

		teardown := tsp.teardownSequence()
		if !strings.HasPrefix(teardown, "\x1b_tsp;x;{\"id\":\"ax\",\"keep\":false}\x1b\\") || strings.Contains(teardown, "\x1b[?1049l") {
			t.Fatalf("TSP teardown wrong: %q", teardown)
		}
		if !strings.Contains(teardown, reportingModeResets) {
			t.Fatalf("TSP teardown missing reportingModeResets")
		}

		for _, frame := range []string{tspHello, tspOpen, tspFrame, tspClose} {
			body, ok := strings.CutPrefix(frame, "\x1b_tsp;")
			if !ok {
				t.Fatalf("missing APC tsp prefix: %q", frame)
			}
			body, ok = strings.CutSuffix(body, "\x1b\\")
			if !ok {
				t.Fatalf("missing ST suffix: %q", frame)
			}
			_, rawJSON, ok := strings.Cut(body, ";")
			if !ok || !json.Valid([]byte(rawJSON)) {
				t.Fatalf("invalid TSP JSON in %q", frame)
			}
		}

		// Verify screen.close writes tspClose and never writes alt-screen leave.
		out, err := os.CreateTemp(t.TempDir(), "tsp-out")
		if err != nil {
			t.Fatal(err)
		}
		path := out.Name()
		sc := &screen{out: out, tsp: true, stopResize: func() {}, stopTerm: func() {}}
		sc.close()
		out.Close()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(raw); got != screenTeardownTSP {
			t.Fatalf("screen.close output = %q, want %q", got, screenTeardownTSP)
		}
	})
}

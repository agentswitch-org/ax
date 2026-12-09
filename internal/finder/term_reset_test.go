package finder

import (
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

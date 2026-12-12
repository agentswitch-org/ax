package adopt

import (
	"strings"
	"testing"
)

func TestPiWorkingWidgetAndContext(t *testing.T) {
	const rule = "────────────────────"
	foot := "\n" + rule + "\n/work (main)\n↑1.1k CH98.5% $1.133 (sub) 40.1%/272k (auto)    (provider) model • high"
	for _, tc := range []struct {
		top     string
		working bool
	}{{"response\n ⠙ Working\n\n" + rule + "\n", true}, {"── ⠸ Working ──────────────\n", true}, {"example: ⠙ Working\n\n" + rule + "\n", false}, {"⠙ Working\nunrelated output\n\n" + rule + "\n", false}, {rule + "\n⠙ Working", false}, {rule + "\n", false}} {
		w, ctx := piIndicators(tc.top + foot)
		if w != tc.working || ctx != "40.1%/272k" {
			t.Fatalf("%q: %v %q", tc.top, w, ctx)
		}
	}
	if w, ctx := piIndicators(" ⠙ Working\n\n" + rule + "\n\n" + strings.Replace(foot, rule, rule+" INSERT", 1)); !w || ctx == "" {
		t.Fatal("Pi Vim editor hid the active loader")
	}
	if w, ctx := piIndicators("⠋ Working\n" + rule); w || ctx != "" {
		t.Fatal("unanchored text looked live")
	}
}

package finder

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/keys"
)

func TestNewKeysYieldNativeChoices(t *testing.T) {
	for _, key := range []string{"c", "C", "ctrl-n"} {
		p := &picker{km: keys.Build[[]string](nil)}
		if !p.dispatch(p.km.Lookup(key)) {
			t.Fatalf("%s did not finish the picker", key)
		}
		if p.choice.New != (key != "C") || p.choice.NewArgs != (key == "C") {
			t.Fatalf("%s: %+v", key, p.choice)
		}
	}
}

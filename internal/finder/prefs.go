package finder

import (
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
)

type uiPrefs uistate.Prefs

type colPref = view.ColumnPreference

func (p uiPrefs) collapsedFor(groupBy string) map[string]bool {
	return uistate.Prefs(p).CollapsedFor(groupBy)
}

func (p uiPrefs) groupBy() string {
	return uistate.Prefs(p).EffectiveGroupBy()
}

func (p uiPrefs) locationsGroupBy() string {
	return uistate.Prefs(p).EffectiveLocationsGroupBy()
}

func prefsPath() string {
	return uistate.Path()
}

func prefsModTime() time.Time {
	fi, err := os.Stat(prefsPath())
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func loadPrefs() uiPrefs {
	return uiPrefs(uistate.Load())
}

func savePrefs(p uiPrefs) error {
	return uistate.SavePicker(uistate.Prefs(p))
}

package finder

import (
	"cmp"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

type uiPrefs struct {
	HideClosedLocations   bool                 `json:"hideClosedLocations,omitempty"`
	HideLocations         bool                 `json:"hideLocations,omitempty"`
	LocationsWidth        int                  `json:"locationsWidth,omitempty"`
	LocationsDescending   bool                 `json:"locationsDescending,omitempty"`
	StackedPreviewPercent int                  `json:"stackedPreviewPercent,omitempty"`
	SidePreviewPercent    int                  `json:"sidePreviewPercent,omitempty"`
	GroupBy               string               `json:"groupBy,omitempty"`
	Collapsed             []string             `json:"collapsed,omitempty"`
	Expanded              []string             `json:"expanded,omitempty"`
	CollapsedLocations    []string             `json:"collapsedLocations,omitempty"`
	LastSession           string               `json:"lastSession,omitempty"`
	LastTargets           map[string]string    `json:"lastTargets,omitempty"` // mux scope → selected Target key
	LastOpen              int64                `json:"lastOpen,omitempty"`
	Unread                map[string]time.Time `json:"unread,omitempty"`
	ScreenWait            map[string]time.Time `json:"screenWait,omitempty"` // first observation of an untimestamped approval
	Columns               []colPref            `json:"columns,omitempty"`
}

type colPref struct {
	Key     string `json:"key"`
	Visible bool   `json:"visible"`
	Width   int    `json:"width"`
}

func (p uiPrefs) collapsedFor(groupBy string) map[string]bool {
	set := map[string]bool{}
	if p.groupBy() != groupBy {
		return set
	}
	for _, k := range p.Expanded {
		set[k] = false
	}
	for _, k := range p.Collapsed {
		set[k] = true
	}
	return set
}

func (p uiPrefs) groupBy() string {
	if p.GroupBy == "none" {
		return ""
	}
	return cmp.Or(p.GroupBy, "dir")
}

func prefsPath() string {
	return axdir.StatePath("ui.json")
}

func loadPrefs() uiPrefs {
	var p uiPrefs
	axdir.ReadJSON(prefsPath(), &p)
	return p
}

func savePrefs(p uiPrefs) error {
	return axdir.WriteJSON(prefsPath(), p)
}

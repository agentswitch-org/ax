package uistate

import (
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/view"
)

type Prefs struct {
	HideClosedLocations   bool                    `json:"hideClosedLocations,omitempty"`
	HideLocations         bool                    `json:"hideLocations,omitempty"`
	HideNonAgentPanes     bool                    `json:"hideNonAgentPanes,omitempty"`
	LocationsWidth        int                     `json:"locationsWidth,omitempty"`
	LocationsDescending   bool                    `json:"locationsDescending,omitempty"`
	LocationsGroupBy      string                  `json:"locationsGroupBy,omitempty"`
	StackedPreviewPercent int                     `json:"stackedPreviewPercent,omitempty"`
	SidePreviewPercent    int                     `json:"sidePreviewPercent,omitempty"`
	Layout                string                  `json:"layout,omitempty"`
	WebTheme              string                  `json:"webTheme,omitempty"`
	WebThemeAuto          bool                    `json:"webThemeAuto,omitempty"`
	WebThemeRandom        bool                    `json:"webThemeRandom,omitempty"`
	WebThemeDark          string                  `json:"webThemeDark,omitempty"`
	WebThemeLight         string                  `json:"webThemeLight,omitempty"`
	GroupBy               string                  `json:"groupBy,omitempty"`
	SortCol               string                  `json:"sortCol,omitempty"`
	SortDesc              *bool                   `json:"sortDesc,omitempty"`
	Collapsed             []string                `json:"collapsed,omitempty"`
	Expanded              []string                `json:"expanded,omitempty"`
	CollapsedLocations    []string                `json:"collapsedLocations,omitempty"`
	LastSession           string                  `json:"lastSession,omitempty"`
	LastTargets           map[string]string       `json:"lastTargets,omitempty"`
	LastOpen              int64                   `json:"lastOpen,omitempty"`
	Unread                map[string]time.Time    `json:"unread,omitempty"`
	ScreenWait            map[string]time.Time    `json:"screenWait,omitempty"`
	Columns               []view.ColumnPreference `json:"columns,omitempty"`
}

type Patch struct {
	HideClosedLocations   *bool                    `json:"hideClosedLocations,omitempty"`
	HideLocations         *bool                    `json:"hideLocations,omitempty"`
	HideNonAgentPanes     *bool                    `json:"hideNonAgentPanes,omitempty"`
	LocationsWidth        *int                     `json:"locationsWidth,omitempty"`
	LocationsDescending   *bool                    `json:"locationsDescending,omitempty"`
	LocationsGroupBy      *string                  `json:"locationsGroupBy,omitempty"`
	StackedPreviewPercent *int                     `json:"stackedPreviewPercent,omitempty"`
	SidePreviewPercent    *int                     `json:"sidePreviewPercent,omitempty"`
	Layout                *string                  `json:"layout,omitempty"`
	WebTheme              *string                  `json:"webTheme,omitempty"`
	WebThemeAuto          *bool                    `json:"webThemeAuto,omitempty"`
	WebThemeRandom        *bool                    `json:"webThemeRandom,omitempty"`
	WebThemeDark          *string                  `json:"webThemeDark,omitempty"`
	WebThemeLight         *string                  `json:"webThemeLight,omitempty"`
	GroupBy               *string                  `json:"groupBy,omitempty"`
	SortCol               *string                  `json:"sortCol,omitempty"`
	SortDesc              *bool                    `json:"sortDesc,omitempty"`
	Collapsed             *[]string                `json:"collapsed,omitempty"`
	Expanded              *[]string                `json:"expanded,omitempty"`
	CollapsedLocations    *[]string                `json:"collapsedLocations,omitempty"`
	Columns               *[]view.ColumnPreference `json:"columns,omitempty"`
}

// CanonicalGroupBy normalizes persisted or configured Session grouping keys
// while keeping legacy keys ("location", "none") backward-compatible.
func CanonicalGroupBy(raw string) string {
	v := strings.TrimSpace(raw)
	switch strings.ToLower(v) {
	case "", "none":
		return ""
	case "win", "location":
		return "location"
	case "group", "run":
		return "run"
	case "host", "dir", "harness", "mux", "model", "state",
		"status", "lifecycle", "activity", "effort", "yolo", "archived":
		return strings.ToLower(v)
	}
	if tag, ok := strings.CutPrefix(v, "tag:"); ok && tag != "" {
		return "tag:" + tag
	}
	return v
}

func (p Prefs) EffectiveGroupBy() string {
	v := strings.TrimSpace(p.GroupBy)
	if strings.EqualFold(v, "none") {
		return ""
	}
	if v == "" {
		return "dir"
	}
	return CanonicalGroupBy(v)
}

func (p Prefs) EffectiveLocationsGroupBy() string {
	if p.LocationsGroupBy == "none" {
		return ""
	}
	return p.LocationsGroupBy
}

func (p Prefs) CollapsedFor(groupBy string) map[string]bool {
	set := map[string]bool{}
	if p.EffectiveGroupBy() != CanonicalGroupBy(groupBy) {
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

func Path() string {
	return axdir.StatePath("ui.json")
}

func lockPath() string {
	axdir.State()
	return axdir.StatePath("ui.lock")
}

func Load() Prefs {
	var p Prefs
	_ = axdir.ReadJSON(Path(), &p)
	return p
}

func Save(p Prefs) error {
	return axdir.WithLock(lockPath(), func() error {
		return axdir.WriteJSON(Path(), p)
	})
}

func SavePicker(p Prefs) error {
	return axdir.WithLock(lockPath(), func() error {
		cur := Load()
		p.WebTheme = cur.WebTheme
		p.WebThemeAuto = cur.WebThemeAuto
		p.WebThemeRandom = cur.WebThemeRandom
		p.WebThemeDark = cur.WebThemeDark
		p.WebThemeLight = cur.WebThemeLight
		return axdir.WriteJSON(Path(), p)
	})
}

func Update(patch Patch) (Prefs, error) {
	var updated Prefs
	err := axdir.WithLock(lockPath(), func() error {
		p := Load()
		if patch.HideClosedLocations != nil {
			p.HideClosedLocations = *patch.HideClosedLocations
		}
		if patch.HideLocations != nil {
			p.HideLocations = *patch.HideLocations
		}
		if patch.HideNonAgentPanes != nil {
			p.HideNonAgentPanes = *patch.HideNonAgentPanes
		}
		if patch.LocationsWidth != nil {
			p.LocationsWidth = *patch.LocationsWidth
		}
		if patch.LocationsDescending != nil {
			p.LocationsDescending = *patch.LocationsDescending
		}
		if patch.LocationsGroupBy != nil {
			p.LocationsGroupBy = *patch.LocationsGroupBy
		}
		if patch.StackedPreviewPercent != nil {
			p.StackedPreviewPercent = *patch.StackedPreviewPercent
		}
		if patch.SidePreviewPercent != nil {
			p.SidePreviewPercent = *patch.SidePreviewPercent
		}
		if patch.Layout != nil {
			p.Layout = *patch.Layout
		}
		if patch.WebTheme != nil {
			p.WebTheme = *patch.WebTheme
		}
		if patch.WebThemeAuto != nil {
			p.WebThemeAuto = *patch.WebThemeAuto
		}
		if patch.WebThemeRandom != nil {
			p.WebThemeRandom = *patch.WebThemeRandom
		}
		if patch.WebThemeDark != nil {
			p.WebThemeDark = *patch.WebThemeDark
		}
		if patch.WebThemeLight != nil {
			p.WebThemeLight = *patch.WebThemeLight
		}
		if patch.GroupBy != nil {
			if p.GroupBy != *patch.GroupBy && patch.Collapsed == nil && patch.Expanded == nil {
				p.Collapsed = nil
				p.Expanded = nil
			}
			p.GroupBy = *patch.GroupBy
		}
		if patch.SortCol != nil {
			p.SortCol = *patch.SortCol
		}
		if patch.SortDesc != nil {
			v := *patch.SortDesc
			p.SortDesc = &v
		}
		if patch.Collapsed != nil {
			p.Collapsed = slices.Clone(*patch.Collapsed)
		}
		if patch.Expanded != nil {
			p.Expanded = slices.Clone(*patch.Expanded)
		}
		if patch.CollapsedLocations != nil {
			p.CollapsedLocations = slices.Clone(*patch.CollapsedLocations)
		}
		if patch.Columns != nil {
			p.Columns = slices.Clone(*patch.Columns)
		}
		if err := axdir.WriteJSON(Path(), p); err != nil {
			return err
		}
		updated = p
		return nil
	})
	return updated, err
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func Equal(a, b Prefs) bool {
	return a.HideClosedLocations == b.HideClosedLocations &&
		a.HideLocations == b.HideLocations &&
		a.HideNonAgentPanes == b.HideNonAgentPanes &&
		a.LocationsWidth == b.LocationsWidth &&
		a.LocationsDescending == b.LocationsDescending &&
		a.LocationsGroupBy == b.LocationsGroupBy &&
		a.StackedPreviewPercent == b.StackedPreviewPercent &&
		a.SidePreviewPercent == b.SidePreviewPercent &&
		a.Layout == b.Layout &&
		a.WebTheme == b.WebTheme &&
		a.WebThemeAuto == b.WebThemeAuto &&
		a.WebThemeRandom == b.WebThemeRandom &&
		a.WebThemeDark == b.WebThemeDark &&
		a.WebThemeLight == b.WebThemeLight &&
		a.GroupBy == b.GroupBy &&
		a.SortCol == b.SortCol &&
		boolPtrEqual(a.SortDesc, b.SortDesc) &&
		slices.Equal(a.Collapsed, b.Collapsed) &&
		slices.Equal(a.Expanded, b.Expanded) &&
		slices.Equal(a.CollapsedLocations, b.CollapsedLocations) &&
		slices.Equal(a.Columns, b.Columns)
}

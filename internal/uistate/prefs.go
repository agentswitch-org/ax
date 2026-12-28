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

func Path() string { return axdir.StatePath("ui.json") }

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
	return axdir.WithLock(lockPath(), func() error { return axdir.WriteJSON(Path(), p) })
}

func SavePicker(p Prefs) error {
	return axdir.WithLock(lockPath(), func() error {
		cur := Load()
		p.WebTheme, p.WebThemeAuto, p.WebThemeRandom, p.WebThemeDark, p.WebThemeLight =
			cur.WebTheme, cur.WebThemeAuto, cur.WebThemeRandom, cur.WebThemeDark, cur.WebThemeLight
		return axdir.WriteJSON(Path(), p)
	})
}

func applyPtr[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

func applySlice[T any](dst, src *[]T) {
	if src != nil {
		*dst = slices.Clone(*src)
	}
}

func Update(patch Patch) (Prefs, error) {
	var updated Prefs
	err := axdir.WithLock(lockPath(), func() error {
		p := Load()
		applyPtr(&p.HideClosedLocations, patch.HideClosedLocations)
		applyPtr(&p.HideLocations, patch.HideLocations)
		applyPtr(&p.HideNonAgentPanes, patch.HideNonAgentPanes)
		applyPtr(&p.LocationsWidth, patch.LocationsWidth)
		applyPtr(&p.LocationsDescending, patch.LocationsDescending)
		applyPtr(&p.LocationsGroupBy, patch.LocationsGroupBy)
		applyPtr(&p.StackedPreviewPercent, patch.StackedPreviewPercent)
		applyPtr(&p.SidePreviewPercent, patch.SidePreviewPercent)
		applyPtr(&p.Layout, patch.Layout)
		applyPtr(&p.WebTheme, patch.WebTheme)
		applyPtr(&p.WebThemeAuto, patch.WebThemeAuto)
		applyPtr(&p.WebThemeRandom, patch.WebThemeRandom)
		applyPtr(&p.WebThemeDark, patch.WebThemeDark)
		applyPtr(&p.WebThemeLight, patch.WebThemeLight)
		if patch.GroupBy != nil {
			if p.GroupBy != *patch.GroupBy && patch.Collapsed == nil && patch.Expanded == nil {
				p.Collapsed, p.Expanded = nil, nil
			}
			p.GroupBy = *patch.GroupBy
		}
		applyPtr(&p.SortCol, patch.SortCol)
		if patch.SortDesc != nil {
			v := *patch.SortDesc
			p.SortDesc = &v
		}
		applySlice(&p.Collapsed, patch.Collapsed)
		applySlice(&p.Expanded, patch.Expanded)
		applySlice(&p.CollapsedLocations, patch.CollapsedLocations)
		applySlice(&p.Columns, patch.Columns)
		if err := axdir.WriteJSON(Path(), p); err != nil {
			return err
		}
		updated = p
		return nil
	})
	return updated, err
}

func Equal(a, b Prefs) bool {
	sortDescEq := (a.SortDesc == nil && b.SortDesc == nil) ||
		(a.SortDesc != nil && b.SortDesc != nil && *a.SortDesc == *b.SortDesc)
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
		sortDescEq &&
		slices.Equal(a.Collapsed, b.Collapsed) &&
		slices.Equal(a.Expanded, b.Expanded) &&
		slices.Equal(a.CollapsedLocations, b.CollapsedLocations) &&
		slices.Equal(a.Columns, b.Columns)
}

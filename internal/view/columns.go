package view

import (
	"maps"
	"slices"

	"github.com/agentswitch-org/ax/internal/config"
)

const (
	spinColumnWidth = 1
	ColumnWidthMin  = 2
	ColumnWidthMax  = 240
)

type ColumnPreference struct {
	Key     string `json:"key"`
	Visible bool   `json:"visible"`
	Width   int    `json:"width"`
}

type ColumnSetting struct {
	ColInfo
	Visible bool `json:"visible"`
}

func ClampColumnWidthFor(key string, w int) int {
	minimum := ColumnWidthMin
	if ColKey(key) == "spin" {
		minimum = spinColumnWidth
	}
	return min(max(w, minimum), ColumnWidthMax)
}

func ConfiguredColumns(cfg config.Config) []ColumnSetting {
	cols := WithDefaultColumns(cfg).Columns
	visible := make(map[string]bool, len(cols))
	for _, key := range cols {
		visible[ColKey(key)] = true
	}
	var rows []ColumnSetting
	for _, ci := range orderedColumns(cfg, slices.Clone(cols)) {
		rows = append(rows, ColumnSetting{ci, visible[ci.Key]})
	}
	return rows
}

func ColumnSettings(cfg config.Config, prefs []ColumnPreference, hasRemoteHosts bool) []ColumnSetting {
	var order []string
	overrides := make(map[string]config.ColumnDefault)
	if len(prefs) > 0 {
		for i, pref := range prefs {
			key := ColKey(pref.Key)
			if _, exists := overrides[key]; !exists {
				order = append(order, key)
				overrides[key] = config.ColumnDefault{Visible: &prefs[i].Visible, Width: pref.Width}
			}
		}
	} else {
		for _, cd := range cfg.ColumnDefaults {
			key := ColKey(cd.Key)
			order = append(order, key)
			overrides[key] = cd
		}
	}
	autoHost := hasRemoteHosts && overrides["host"].Visible == nil
	if autoHost {
		order = append([]string{"host"}, order...)
	}
	var rows []ColumnSetting
	for _, ci := range orderedColumns(cfg, order) {
		visible := ci.DefaultVisible || autoHost && ci.Key == "host"
		override := overrides[ci.Key]
		if override.Visible != nil {
			visible = *override.Visible
		}
		if override.Width > 0 {
			ci.Width = override.Width
		}
		ci.Width = ClampColumnWidthFor(ci.Key, ci.Width)
		rows = append(rows, ColumnSetting{ci, visible})
	}
	return rows
}

func ResolveColumns(cfg config.Config, prefs []ColumnPreference, hasRemoteHosts bool) ([]string, map[string]int) {
	if len(prefs) == 0 && len(cfg.ColumnDefaults) == 0 {
		cfg = WithDefaultColumns(cfg)
		if hasRemoteHosts {
			cfg = WithHostColumn(cfg)
		}
		cols := make([]string, len(cfg.Columns))
		for i, key := range cfg.Columns {
			cols[i] = ColKey(key)
		}
		return cols, maps.Clone(cfg.ColWidths)
	}
	rows := ColumnSettings(cfg, prefs, hasRemoteHosts)
	var cols []string
	widths := make(map[string]int, len(rows))
	for _, row := range rows {
		if row.Visible {
			cols = append(cols, row.Key)
		}
		widths[row.Key] = row.Width
	}
	return cols, widths
}

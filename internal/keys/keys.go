package keys

import "slices"

type Action string

const MuxBindings Action = "mux_bindings"

const (
	Down            Action = "down"
	Up              Action = "up"
	Top             Action = "top"
	Bottom          Action = "bottom"
	HalfDown        Action = "half_down"
	HalfUp          Action = "half_up"
	PreviewDown     Action = "preview_down"
	PreviewUp       Action = "preview_up"
	PreviewHalfDown Action = "preview_half_down"
	PreviewHalfUp   Action = "preview_half_up"
	PreviewTop      Action = "preview_top"
	PreviewBottom   Action = "preview_bottom"
	NextMatch       Action = "next_match"
	PrevMatch       Action = "prev_match"
	ColPrev         Action = "col_prev"
	ColNext         Action = "col_next"
	Sort            Action = "sort"
	ColExpand       Action = "col_expand"
	ColNarrow       Action = "col_narrow"
	ColWiden        Action = "col_widen"
	FilterColumn    Action = "filter_col"
	Jump            Action = "jump"
	JumpOrigin      Action = "jump_origin"
	Yank            Action = "yank"
	YankOrigin      Action = "yank_origin"
	Scope           Action = "scope"
	Archive         Action = "archive"
	ResetView       Action = "reset_view"
	ToggleArchived  Action = "toggle_archived"
	Machines        Action = "machines"
	Groups          Action = "runs"
	Fold            Action = "fold"
	CollapseAll     Action = "collapse_all"
	ExpandAll       Action = "expand_all"
	Filter          Action = "filter"
	Filters         Action = "filters"
	Search          Action = "search"
	Query           Action = "query"
	Mark            Action = "mark"
	Visual          Action = "visual"
	Label           Action = "label"
	Rename          Action = "rename"
	Move            Action = "move"
	OpenWin         Action = "open_window"
	GroupBy         Action = "group_by"
	Columns         Action = "columns"
	Locations       Action = "locations"
	FocusLocations  Action = "focus_locations"
	GoToTarget      Action = "go_to_target"
	FocusSessions   Action = "focus_sessions"
	Layout          Action = "layout"
	ToggleClosed    Action = "toggle_closed"
	TogglePanes     Action = "toggle_panes"
	MuxFilter       Action = "mux_filter"
	Open            Action = "open"
	OpenArgs        Action = "open_args"
	Kill            Action = "kill"
	Permissions     Action = "permissions"
	Fork            Action = "fork"
	Restore         Action = "restore"
	Backups         Action = "backups"
	New             Action = "new"
	NewArgs         Action = "new_args"
	Quit            Action = "quit"
	Help            Action = "help"
	Bind            Action = "bind"
)

type Def struct {
	Action  Action
	Group   string
	Desc    string
	Default []string
}

var Defs = []Def{
	{Locations, "view", "show or hide Locations", []string{"B"}},
	{FocusSessions, "view", "focus Sessions", nil},
	{FocusLocations, "view", "go to location", []string{"H"}},
	{GoToTarget, "view", "go to Location of highlighted Session", []string{"L"}},
	{Layout, "view", "toggle stacked / side-by-side panes", []string{"|"}},

	{ResetView, "view", "reset to unarchived top-level Sessions and expand groups", []string{"ctrl-r"}},
	{Down, "move", "move the selection down one line", []string{"j"}},
	{Up, "move", "move the selection up one line", []string{"k"}},
	{Top, "move", "jump to the first row", []string{"g"}},
	{Bottom, "move", "jump to the last row", []string{"G"}},
	{HalfDown, "move", "scroll down half a page", []string{"d"}},
	{HalfUp, "move", "scroll up half a page", []string{"u"}},
	{PreviewDown, "preview", "scroll the preview down one line", []string{"J"}},
	{PreviewUp, "preview", "scroll the preview up one line", []string{"K"}},
	{PreviewHalfDown, "preview", "scroll the preview down half a page", []string{"ctrl-d"}},
	{PreviewHalfUp, "preview", "scroll the preview up half a page", []string{"ctrl-u"}},
	{PreviewTop, "preview", "jump to the oldest line in the preview", []string{"ctrl-g"}},
	{PreviewBottom, "preview", "jump to the newest line in the preview", []string{"ctrl-e"}},
	{NextMatch, "preview", "jump to the next search match", []string{"n"}},
	{PrevMatch, "preview", "jump to the previous search match", []string{"N"}},
	{ColPrev, "sort", "select the column to the left", []string{"h", "left"}},
	{ColNext, "sort", "select the column to the right", []string{"l", "right"}},
	{Sort, "sort", "sort by the selected column, flip if already sorted", []string{"s"}},
	{ColExpand, "sort", "snap the selected column to its full content width, toggle back", []string{"z"}},
	{ColNarrow, "sort", "narrow the selected column", []string{"["}},
	{ColWiden, "sort", "widen the selected column", []string{"]"}},
	{Scope, "view", "cycle session state and subagent views; i to search", []string{"t"}},
	{Archive, "view", "cycle archived and other session states", nil},
	{Machines, "view", "filter the list by machine", []string{"m"}},
	{Groups, "view", "filter the list to the selected run", nil},
	{GroupBy, "view", "cycle grouping; i to search", []string{"b"}},
	{Columns, "view", "search columns, show or hide, reorder, resize", []string{"\\"}},
	{Fold, "view", "fold or unfold the selected group", []string{"space"}},
	{CollapseAll, "view", "collapse every group", []string{"-"}},
	{ExpandAll, "view", "expand every group", []string{"="}},
	{Filter, "search", "filter across every column as you type", []string{"i"}},
	{Filters, "view", "toggle filters, presets, and AXQL views", []string{"f"}},
	{FilterColumn, "search", "filter only the selected column as you type", []string{"I"}},
	{Jump, "search", "find and open a session across all filters", nil},
	{JumpOrigin, "move", "reveal the origin or last opened Session", []string{"."}},
	{Yank, "session", "copy selected Session IDs or the highlighted ID", []string{"y"}},
	{YankOrigin, "session", "copy the origin or last opened Session ID", []string{"Y"}},
	{Search, "search", "search the transcript text", []string{"/"}},
	{Query, "search", "switch AX / AXQL (navigation, results, free NORMAL keys)", []string{";"}},
	{Mark, "session", "mark or unmark one session and move down", []string{"V"}},
	{Visual, "session", "visual: j/k or J/K extend; repeat to mark", []string{"v"}},
	{Label, "session", "edit tags; p sets or clears the project", []string{"T"}},
	{Rename, "session", "rename the focused session", []string{"R"}},
	{ToggleArchived, "session", "archive or unarchive immediately without stopping sessions", []string{"D"}},
	{Move, "session", "managed: prefer attached Location; otherwise move to Location", []string{"M"}},
	{ToggleClosed, "view", "show or hide closed Locations and their Session history", []string{"o"}},
	{TogglePanes, "view", "show or hide live non-agent panes", []string{"p"}},
	{MuxFilter, "view", "cycle active Client filter", []string{"X"}},
	{OpenWin, "session", "reopen stopped Session's Location in background", []string{"O"}},
	{Open, "session", "join managed run or open without flags", nil},
	{OpenArgs, "session", "join managed run or resume with flags", []string{"E"}},
	{Kill, "session", "stop confirmed live sessions and archive selection", []string{"x"}},
	{Permissions, "session", "toggle YOLO on the highlighted Session", []string{"U"}},
	{Fork, "session", "fork Session to any host, harness, or model", []string{"F"}},
	{Restore, "session", "restore dead sessions into resurrected locations", []string{"r"}},
	{Backups, "view", "explore and restore session backups", []string{"W"}},

	{New, "session", "start a new session with no extra flags", []string{"c"}},
	{NewArgs, "session", "start a new session with configured flags", []string{"C"}},
	{Bind, "session", "leader key: run a configured [[bind]] command", []string{"`"}},
	{Quit, "quit", "quit the picker", []string{"q"}},
	{MuxBindings, "view", "Client keybindings", []string{"P"}},
	{Help, "quit", "show this help screen", []string{"?"}},
}

type Map struct {
	toAction map[string]Action
	toKeys   map[Action][]string
}

func Build[S ~[]string](overrides map[string]S) Map {
	return build(overrides, false)
}

// The browser has no originating terminal. Keep its existing permissions key.
func BuildWeb[S ~[]string](overrides map[string]S) Map {
	return build(overrides, true)
}

func build[S ~[]string](overrides map[string]S, web bool) Map {
	toKeys := make(map[Action][]string, len(Defs))
	explicit := map[Action]bool{}
	for _, d := range Defs {
		if web {
			switch d.Action {
			case JumpOrigin, YankOrigin:
				continue
			case Permissions:
				d.Default = []string{"Y"}
			}
		}
		ks, ok := overrides[string(d.Action)]
		if !ok && d.Action == Groups {
			ks, ok = overrides["groups"]
		}
		if ok {
			explicit[d.Action] = true
		} else {
			ks = d.Default
		}
		toKeys[d.Action] = slices.Clone(ks)
	}
	toAction := map[string]Action{}
	for _, custom := range []bool{false, true} {
		for _, d := range Defs {
			if explicit[d.Action] != custom {
				continue
			}
			for _, k := range toKeys[d.Action] {
				toAction[NormKey(k)] = d.Action
			}
		}
	}
	for action, bindings := range toKeys {
		toKeys[action] = slices.DeleteFunc(bindings, func(k string) bool { return toAction[NormKey(k)] != action })
	}

	return Map{toAction: toAction, toKeys: toKeys}
}

func NormKey(k string) string {
	if k == "space" {
		return " "
	}
	return k
}

func (m Map) Lookup(key string) Action { return m.toAction[key] }

func (m Map) Keys(a Action) []string { return m.toKeys[a] }

func (m Map) Key(a Action) string {
	if ks := m.Keys(a); len(ks) > 0 {
		return ks[0]
	}
	return ""
}

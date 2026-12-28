package ternchat

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/stencil-hq/tern/sdk/go/tern"
	"github.com/stencil-hq/tern/sdk/go/tern/ui"
)

const (
	// DefaultMaxRetainedTurns bounds how many transcript turns are retained in
	// the live TSP document so memory and frame sizes stay strictly bounded.
	DefaultMaxRetainedTurns = 160

	maxBodyRunes = 12000

	composerEditorID = "dock.composer.ed"
)

type memoSlot struct {
	hash string
	el   tern.Element
}

const (
	actSend      = "ax-send"
	actTerminal  = "ax-terminal"
	actInterrupt = "ax-interrupt"
	actPicker    = "ax-picker"
	actDetach    = "ax-detach"
)

// renderState holds all inputs needed to produce a deterministic Tern TSP View.
type renderState struct {
	SessionID string
	RunID     string
	Harness   string
	Format    string
	Dir       string
	Model     string
	Caps      tern.Caps
	Cols      int
	MaxTurns  int
	Now       time.Time

	Turns            []session.Turn
	Trimmed          bool
	LiveStatus       session.LiveStatus
	FeedEvent        *FeedEvent
	Readiness        service.ACPReadiness
	HasReadiness     bool
	HasConfirmedSeq  bool
	LastConfirmedSeq uint64
	Prompt           *service.SessionPrompt
	Ended            bool
	EndReason        string
	Reconnecting     bool
	ReconnectErr     string

	Editor         *editorState
	Sending        bool
	SendUncertain  bool
	Notice         string
	NoticeTone     ui.Tone
	NeedsTerminal  bool
	TerminalReason string
	PendingPrompt  string
	PrefixActive   bool
	CanSwitchTerm  bool
	EvictedKeys    map[string]bool
	MemoCache      map[string]memoSlot
}

type builtView struct {
	View        tern.View
	SettleKeys  []string        // stable top-level main child keys eligible for settle
	ActiveKeys  map[string]bool // retained turn keys for bounded cache pruning
	ActiveModel string
}

func (rs *renderState) build() builtView {
	now := rs.Now
	if now.IsZero() {
		now = time.Now()
	}
	maxTurns := rs.MaxTurns
	if maxTurns <= 0 {
		maxTurns = DefaultMaxRetainedTurns
	}
	turns := rs.Turns
	trimmed := rs.Trimmed
	if len(turns) > maxTurns {
		turns = turns[len(turns)-maxTurns:]
		trimmed = true
	}

	var mainNodes []tern.Element
	var settleKeys []string
	activeKeys := make(map[string]bool, len(turns))
	renderedToolIDs := map[string]bool{}
	activeModel := rs.Model

	if trimmed {
		mainNodes = append(mainNodes, rs.trimmedRule(maxTurns))
	}

	if len(turns) == 0 && rs.PendingPrompt == "" && !rs.hasLiveContent() {
		mainNodes = append(mainNodes, rs.welcomeCard())
	} else {
		seenKeys := make(map[string]int, len(turns))
		for i, turn := range turns {
			if turn.Model != "" {
				activeModel = turn.Model
			}
			for _, it := range turn.Trace {
				if it.ID != "" {
					renderedToolIDs[it.ID] = true
				}
			}
			key := stableTurnKey(turn, seenKeys)
			activeKeys[key] = true
			if rs.EvictedKeys[key] {
				continue
			}
			isLast := i == len(turns)-1
			el := rs.renderTurnMemo(key, turn, isLast)
			if el != nil {
				mainNodes = append(mainNodes, el)
				if !isLast && !turnHasRunning(turn) {
					settleKeys = append(settleKeys, key)
				}
			}
		}
	}
	if rs.MemoCache != nil {
		for k := range rs.MemoCache {
			if !activeKeys[k] {
				delete(rs.MemoCache, k)
			}
		}
	}

	// Optimistic user turn indicator between confirmed guarded send and disk echo.
	if rs.PendingPrompt != "" && !latestUserMatches(turns, rs.PendingPrompt) {
		mainNodes = append(mainNodes, rs.userBlock("pending-user", rs.PendingPrompt, true))
	}

	// Live in-flight thoughts, tools, and streaming feed output not yet persisted.
	mainNodes = append(mainNodes, rs.liveMainBlocks(now, renderedToolIDs, turns)...)

	dockNodes := rs.buildDock(now, activeModel)

	return builtView{
		View: tern.View{
			Main: tern.Nodes(mainNodes),
			Dock: tern.Nodes(dockNodes),
		},
		SettleKeys:  settleKeys,
		ActiveKeys:  activeKeys,
		ActiveModel: activeModel,
	}
}

func (rs *renderState) hasLiveContent() bool {
	if rs.LiveStatus.Thinking != "" || len(rs.LiveStatus.Active) > 0 {
		return true
	}
	if rs.FeedEvent != nil && rs.FeedEvent.Phase == "working" && strings.TrimSpace(rs.FeedEvent.Text) != "" {
		return true
	}
	return false
}

func (rs *renderState) trimmedRule(limit int) tern.Element {
	msg := fmt.Sprintf("Showing latest %d turns (older turns via ax read %s)", limit, shortID(rs.SessionID))
	if rs.Caps.HasKind(tern.KindRule) {
		return ui.Rule{
			Common:  ui.Common{Key: "trimmed", Props: map[string]any{"chatPart": "notice"}},
			Variant: ui.RuleNote,
			Icon:    ui.IconHistory,
			Label:   ui.T(msg),
		}
	}
	return ui.Text{
		Common: ui.Common{Key: "trimmed", Props: map[string]any{"chatPart": "notice"}},
		Spans:  []ui.Span{{T: msg, S: "muted"}},
	}
}

func (rs *renderState) welcomeCard() tern.Element {
	harnessLabel := cmp.Or(rs.Harness, rs.Format, "agent")
	title := fmt.Sprintf("%s · %s", harnessLabel, shortID(rs.SessionID))
	lines := []tern.Element{
		ui.Text{
			Common: ui.Common{Key: "desc"},
			Spans:  []ui.Span{{T: "AX native Tern chat — shared Session, independent composer & view.", S: "muted"}},
		},
	}
	if rs.Dir != "" {
		lines = append(lines, ui.Text{
			Common: ui.Common{Key: "dir"},
			Spans:  []ui.Span{{T: "dir ", S: "dim"}, {T: rs.Dir, S: "path"}},
		})
	}
	lines = append(lines, ui.Text{
		Common: ui.Common{Key: "keys"},
		Spans: []ui.Span{
			{T: "Enter", S: "key"}, {T: " send · ", S: "muted"},
			{T: "Shift+Enter", S: "key"}, {T: " newline · ", S: "muted"},
			{T: "Ctrl+T", S: "key"}, {T: " terminal · ", S: "muted"},
			{T: "Ctrl+S a", S: "key"}, {T: " switch · ", S: "muted"},
			{T: "Ctrl+]", S: "key"}, {T: " detach", S: "muted"},
		},
	})
	if rs.Caps.HasKind(tern.KindCard) {
		return ui.Card{
			Common:   ui.Common{Key: "welcome", Props: map[string]any{"chatPart": "welcome"}},
			Head:     ui.T(title),
			Icon:     ui.IconTerminal,
			Children: lines,
		}
	}
	return ui.Col{
		Common:   ui.Common{Key: "welcome", Props: map[string]any{"chatPart": "welcome"}},
		Gap:      ui.GapXS,
		Children: lines,
	}
}

func (rs *renderState) renderTurnMemo(key string, turn session.Turn, isLast bool) tern.Element {
	if isLast || turnHasRunning(turn) || rs.MemoCache == nil {
		return rs.renderTurn(key, turn)
	}
	sig := turnDigest(turn, rs.Caps)
	if slot, ok := rs.MemoCache[key]; ok && slot.hash == sig {
		return slot.el
	}
	el := rs.renderTurn(key, turn)
	if el == nil {
		return nil
	}
	memo := tern.Memo(el)
	rs.MemoCache[key] = memoSlot{hash: sig, el: memo}
	return memo
}

func (rs *renderState) renderTurn(key string, turn session.Turn) tern.Element {
	switch turn.Role {
	case "user":
		return rs.userBlock(key, turn.Text, false)
	case "assistant":
		return rs.assistantBlock(key, turn.Text, false)
	case "error":
		return rs.errorBlock(key, turn.Text)
	case "trace":
		return rs.traceBlock(key, turn.Trace)
	case "screen":
		// Never label raw screen output as an assistant turn.
		return rs.screenBlock(key, turn.Text)
	default:
		if strings.TrimSpace(turn.Text) == "" {
			return nil
		}
		return ui.Col{
			Common: ui.Common{Key: key, Props: map[string]any{"chatPart": "notice"}},
			Children: ui.Nodes(ui.Text{
				Common: ui.Common{Key: "txt"},
				Text:   clipRunes(turn.Text, maxBodyRunes),
			}),
		}
	}
}

func (rs *renderState) userBlock(key, text string, pending bool) tern.Element {
	body := clipRunes(text, maxBodyRunes)
	var child tern.Element
	if rs.Caps.HasKind(tern.KindMd) {
		noRun := false
		child = ui.Md{
			Common: ui.Common{Key: "md"},
			Text:   body,
			Cwd:    rs.Dir,
			Run:    &noRun,
		}
	} else {
		child = ui.Text{Common: ui.Common{Key: "txt"}, Text: body}
	}
	children := []tern.Element{child}
	if pending {
		children = append(children, ui.Text{
			Common: ui.Common{Key: "meta"},
			Spans:  []ui.Span{{T: "sent — waiting for harness echo", S: "muted"}},
		})
	}
	return ui.Col{
		Common:   ui.Common{Key: key, Tone: ui.ToneUser, Props: map[string]any{"chatPart": "prompt"}},
		Children: children,
	}
}

func (rs *renderState) assistantBlock(key, text string, streaming bool) tern.Element {
	body := clipRunes(text, maxBodyRunes)
	var child tern.Element
	if rs.Caps.HasKind(tern.KindMd) {
		child = ui.Md{
			Common: ui.Common{Key: "md"},
			Text:   body,
			Cwd:    rs.Dir,
			Stream: streaming,
		}
	} else {
		child = ui.Text{Common: ui.Common{Key: "txt"}, Text: body}
	}
	return ui.Col{
		Common:   ui.Common{Key: key, Props: map[string]any{"chatPart": "reply"}},
		Children: ui.Nodes(child),
	}
}

func (rs *renderState) errorBlock(key, text string) tern.Element {
	body := clipRunes(cmp.Or(strings.TrimSpace(text), "Harness reported an error"), maxBodyRunes)
	if rs.Caps.HasKind(tern.KindCard) {
		return ui.Card{
			Common:   ui.Common{Key: key, Tone: ui.ToneError, Props: map[string]any{"chatPart": "notice"}},
			Head:     ui.T("Error"),
			Icon:     ui.IconXCircle,
			Children: ui.Nodes(ui.Text{Common: ui.Common{Key: "txt"}, Text: body}),
		}
	}
	return ui.Text{
		Common: ui.Common{Key: key, Tone: ui.ToneError, Props: map[string]any{"chatPart": "notice"}},
		Spans:  []ui.Span{{T: "Error: ", S: "error strong"}, {T: body, S: "error"}},
	}
}

func (rs *renderState) screenBlock(key, text string) tern.Element {
	body := clipRunes(text, maxBodyRunes)
	var content tern.Element
	if rs.Caps.HasKind(tern.KindCode) {
		content = ui.Code{Common: ui.Common{Key: "code"}, Text: body, Lang: "text", Wrap: true}
	} else {
		content = ui.Text{Common: ui.Common{Key: "txt"}, Text: body}
	}
	if rs.Caps.HasKind(tern.KindCard) {
		return ui.Card{
			Common:      ui.Common{Key: key, Props: map[string]any{"chatPart": "notice"}},
			Head:        ui.T("Screen capture"),
			Icon:        ui.IconTerminal,
			Collapsible: true,
			Collapsed:   true,
			Preview:     ui.PreviewLines(6),
			Children:    ui.Nodes(content),
		}
	}
	return ui.Col{Common: ui.Common{Key: key, Props: map[string]any{"chatPart": "notice"}}, Children: ui.Nodes(content)}
}

func (rs *renderState) traceBlock(key string, items []session.TraceItem) tern.Element {
	if len(items) == 0 {
		return nil
	}
	// If all items in this trace turn are thoughts, wrap in chatPart="reply"
	// so Tern's native thought chaining and Fold thinking/Fold work apply.
	allThoughts := true
	for _, it := range items {
		if it.Kind != "thought" {
			allThoughts = false
			break
		}
	}
	var children []tern.Element
	for i, it := range items {
		subKey := traceItemKey(i, it)
		if el := rs.renderTraceItem(subKey, it, false, rs.Now); el != nil {
			children = append(children, el)
		}
	}
	if len(children) == 0 {
		return nil
	}
	if len(children) == 1 && !allThoughts {
		// Emit a single tool/agent/plan directly as a child of main so Tern's
		// Fold work groups consecutive top-level tools cleanly!
		n := children[0].Node()
		if n.Props == nil {
			n.Props = map[string]any{}
		}
		n.Props["key"] = key
		return n
	}
	props := map[string]any{}
	if allThoughts {
		props["chatPart"] = "reply"
	}
	return ui.Col{
		Common:   ui.Common{Key: key, Props: props},
		Gap:      ui.GapXS,
		Children: children,
	}
}

func (rs *renderState) renderTraceItem(key string, item session.TraceItem, live bool, now time.Time) tern.Element {
	switch item.Kind {
	case "thought":
		return rs.renderThought(key, item, live)
	case "plan":
		return rs.renderPlan(key, item)
	case "subagent":
		return rs.renderSubagent(key, item, live, now)
	default:
		return rs.renderTool(key, item, live, now)
	}
}

func (rs *renderState) renderThought(key string, item session.TraceItem, live bool) tern.Element {
	body := clipRunes(cmp.Or(item.Text, item.Summary), maxBodyRunes)
	if body == "" {
		return nil
	}
	head := "Thinking"
	if item.Summary != "" {
		head = cleanSingleLine(item.Summary, 80)
	}
	var content tern.Element
	if rs.Caps.HasKind(tern.KindMd) {
		noRun := false
		content = ui.Md{Common: ui.Common{Key: "md"}, Text: body, Stream: live, Run: &noRun}
	} else {
		content = ui.Text{Common: ui.Common{Key: "txt"}, Text: body}
	}
	props := map[string]any{"chatPart": "thought"}
	if live {
		props["live"] = true
	}
	if item.Duration > 0 {
		props["took"] = float64(item.Duration)
	}
	if rs.Caps.HasKind(tern.KindSection) {
		return ui.Section{
			Common:      ui.Common{Key: key, Props: props},
			Head:        ui.T(head),
			Collapsible: true,
			Collapsed:   !live,
			Children:    ui.Nodes(content),
		}
	}
	return ui.Col{
		Common: ui.Common{Key: key, Props: props},
		Children: ui.Nodes(
			ui.Text{Common: ui.Common{Key: "h"}, Spans: []ui.Span{{T: head, S: "muted"}}},
			content,
		),
	}
}

func (rs *renderState) renderTool(key string, item session.TraceItem, live bool, now time.Time) tern.Element {
	diff, hasDiff := extractStructuredDiff(item)
	title, target, targetKind, command := toolTitleAndTarget(item, diff.Path)

	var body []tern.Element
	if hasDiff {
		if rs.Caps.HasKind(tern.KindDiff) {
			body = append(body, ui.Diff{
				Common: ui.Common{Key: "diff"},
				Text:   clipRunes(diff.Text, maxBodyRunes),
				Path:   diff.Path,
				Mode:   ui.DiffAuto,
				Stream: live,
			})
		} else if rs.Caps.HasKind(tern.KindCode) {
			body = append(body, ui.Code{
				Common: ui.Common{Key: "diff"},
				Text:   clipRunes(diff.Text, maxBodyRunes),
				Lang:   "diff",
			})
		} else {
			body = append(body, ui.Text{Common: ui.Common{Key: "diff"}, Text: clipRunes(diff.Text, maxBodyRunes)})
		}
	} else if strings.TrimSpace(item.Input) != "" {
		inText := clipRunes(item.Input, maxBodyRunes)
		if rs.Caps.HasKind(tern.KindCode) {
			lang := "text"
			if item.Category == "cmd" {
				lang = "bash"
			}
			body = append(body, ui.Code{Common: ui.Common{Key: "in"}, Text: inText, Lang: lang, Wrap: true})
		} else {
			body = append(body, ui.Text{Common: ui.Common{Key: "in"}, Text: inText})
		}
	}

	if strings.TrimSpace(item.Output) != "" {
		outText := clipRunes(item.Output, maxBodyRunes)
		switch {
		case containsANSI(outText) && rs.Caps.HasKind(tern.KindAnsi):
			cols := rs.Cols
			if cols <= 0 {
				cols = 100
			}
			body = append(body, ui.Ansi{Common: ui.Common{Key: "out"}, Text: outText, Cols: cols, Preview: ui.PreviewLines(8)})
		case rs.Caps.HasKind(tern.KindCode):
			body = append(body, ui.Code{Common: ui.Common{Key: "out"}, Text: outText, Lang: "text", Wrap: true})
		default:
			body = append(body, ui.Text{Common: ui.Common{Key: "out"}, Text: outText})
		}
	}

	status := mapToolRunState(item.Status, live)
	collapsed := status != ui.Running && status != ui.Pending
	var meta []ui.Rich
	if hasDiff && (diff.Add > 0 || diff.Del > 0) {
		meta = append(meta, ui.T(fmt.Sprintf("+%d −%d", diff.Add, diff.Del)))
	}
	var took, age *float64
	if status == ui.Running || status == ui.Pending {
		if !item.Time.IsZero() && !now.Before(item.Time) {
			ms := float64(now.Sub(item.Time).Milliseconds())
			age = &ms
		}
	} else if item.Duration > 0 {
		ms := float64(item.Duration)
		took = &ms
	}

	if rs.Caps.HasKind(tern.KindTool) {
		props := map[string]any{}
		if command != "" {
			props["command"] = command
		}
		if !item.Time.IsZero() {
			props["at"] = float64(item.Time.UnixMilli())
		}
		if len(props) == 0 {
			props = nil
		}
		tool := ui.Tool{
			CommonWithoutTitle: ui.CommonWithoutTitle{Key: key, Props: props},
			Name:               toolIconName(item),
			Title:              ui.T(title),
			Target:             ui.T(target),
			TargetKind:         targetKind,
			Meta:               meta,
			Status:             status,
			Age:                age,
			Took:               took,
			Collapsible:        len(body) > 0,
			Collapsed:          &collapsed,
			Children:           body,
		}
		if len(body) > 0 {
			tool.Preview = ui.PreviewLines(6)
		}
		return tool
	}

	// Fallback for Tern builds lacking KindTool.
	head := title
	if target != "" {
		head += " " + target
	}
	if rs.Caps.HasKind(tern.KindCard) {
		return ui.Card{
			Common:      ui.Common{Key: key},
			Head:        ui.T(head),
			Status:      status,
			Collapsible: len(body) > 0,
			Collapsed:   collapsed,
			Children:    body,
		}
	}
	return ui.Col{
		Common:   ui.Common{Key: key},
		Children: append([]tern.Element{ui.Text{Common: ui.Common{Key: "h"}, Text: head}}, body...),
	}
}

func (rs *renderState) renderSubagent(key string, item session.TraceItem, live bool, now time.Time) tern.Element {
	if rs.Caps.HasKind(tern.KindAgent) {
		st := ui.AgentDone
		switch {
		case live || item.Status == "running":
			st = ui.AgentRunning
		case item.Status == "error":
			st = ui.AgentFailed
		case item.Status == "pending":
			st = ui.AgentPending
		}
		var stats *ui.AgentStats
		if st == ui.AgentRunning && !item.Time.IsZero() && !now.Before(item.Time) {
			ms := float64(now.Sub(item.Time).Milliseconds())
			stats = &ui.AgentStats{Age: &ms}
		} else if item.Duration > 0 {
			ms := float64(item.Duration)
			stats = &ui.AgentStats{Took: &ms}
		}
		var children []tern.Element
		if strings.TrimSpace(item.Output) != "" {
			children = append(children, ui.Text{Common: ui.Common{Key: "out"}, Text: clipRunes(item.Output, maxBodyRunes)})
		}
		collapsed := st != ui.AgentRunning
		return ui.Agent{
			Common:      ui.Common{Key: key},
			Name:        cmp.Or(item.Name, "subagent"),
			Task:        ui.T(cleanSingleLine(item.Summary, 140)),
			Status:      st,
			Stats:       stats,
			Collapsible: len(children) > 0,
			Collapsed:   &collapsed,
			Children:    children,
		}
	}
	return rs.renderTool(key, item, live, now)
}

func (rs *renderState) renderPlan(key string, item session.TraceItem) tern.Element {
	if rs.Caps.HasKind(tern.KindChecklist) && len(item.Steps) > 0 {
		return ui.Checklist{
			Common: ui.Common{Key: key},
			Mode:   ui.ChecklistFull,
			Phases: []ui.Phase{buildChecklistPhase("plan", cmp.Or(item.Summary, "Plan"), item.Steps)},
		}
	}
	return rs.renderTool(key, item, false, rs.Now)
}

func (rs *renderState) liveMainBlocks(now time.Time, renderedToolIDs map[string]bool, turns []session.Turn) []tern.Element {
	var out []tern.Element
	if strings.TrimSpace(rs.LiveStatus.Thinking) != "" {
		thought := rs.renderThought("live-thought", session.TraceItem{
			Kind:    "thought",
			Summary: "Thinking",
			Text:    rs.LiveStatus.Thinking,
		}, true)
		if thought != nil {
			out = append(out, ui.Col{
				Common:   ui.Common{Key: "live-thinking", Props: map[string]any{"chatPart": "reply"}},
				Children: ui.Nodes(thought),
			})
		}
	}
	for i, it := range rs.LiveStatus.Active {
		if it.Kind == "thought" {
			continue
		}
		if it.ID != "" && renderedToolIDs[it.ID] {
			continue
		}
		key := fmt.Sprintf("live-act-%d", i)
		if it.ID != "" {
			key = fmt.Sprintf("live-act-%s-%d", sanitizeKey(it.ID), i)
		}
		if el := rs.renderTraceItem(key, it, it.Status == "running" || it.Status == "", now); el != nil {
			out = append(out, el)
		}
	}
	if rs.FeedEvent != nil && rs.FeedEvent.Phase == "working" {
		if txt := strings.TrimSpace(rs.FeedEvent.Text); txt != "" && !latestAssistantMatches(turns, txt) {
			out = append(out, rs.assistantBlock("live-stream", rs.FeedEvent.Text, true))
		}
	}
	return out
}

func (rs *renderState) buildDock(now time.Time, activeModel string) []tern.Element {
	var dock []tern.Element

	// 1. Working / live activity row.
	if rs.isWorking() {
		dock = append(dock, rs.workingRow(now))
	}

	// 2. Live plan checklist HUD pill when steps exist.
	if len(rs.LiveStatus.Steps) > 0 && rs.Caps.HasKind(tern.KindChecklist) {
		dock = append(dock, ui.Checklist{
			Common: ui.Common{Key: "plan-hud", Props: map[string]any{"chatPart": "hud"}},
			Mode:   ui.ChecklistHUD,
			Phases: []ui.Phase{buildChecklistPhase("live-plan", "Plan", rs.LiveStatus.Steps)},
		})
	}

	// 3. Attention / approval / guard / error / ended banner.
	if banner := rs.bannerNode(); banner != nil {
		dock = append(dock, banner)
	}

	// 4. Native composer container with independent local draft editor.
	ed := rs.Editor
	if ed == nil {
		ed = &editorState{}
	}
	cursor := ed.CursorUTF16()
	sendable := rs.canSend()
	readonly := rs.Ended
	var buttons []ui.FieldButton
	sendDisabled := ui.Disabled{}
	if readonly {
		sendDisabled = ui.Because("Session ended")
	} else if !sendable {
		sendDisabled = ui.Because(rs.notSendableReason())
	} else if strings.TrimSpace(ed.Text()) == "" {
		sendDisabled = ui.Off
	}
	buttons = append(buttons, ui.FieldButton{
		Act:      actSend,
		Text:     "Send",
		Icon:     ui.IconSend,
		Variant:  ui.ButtonPrimary,
		Keys:     []string{"enter"},
		Disabled: sendDisabled,
		Busy:     rs.Sending,
	})

	editor := ui.Editor{
		Common: ui.Common{Key: "ed"},
		Field: ui.Field{
			Text:        ed.Text(),
			Cursor:      &cursor,
			Placeholder: ui.T(rs.composerPlaceholder()),
			Prompt:      []ui.Span{{T: "› ", S: "accent"}},
			Readonly:    readonly,
			Sendable:    sendable,
			Buttons:     buttons,
		},
		MaxLines: 12,
	}

	composer := ui.Col{
		Common: ui.Common{
			Key: "composer",
			Props: map[string]any{
				"composerPart":  "composer",
				"markdown":      true,
				"foldUnfocused": false,
			},
		},
		Children: ui.Nodes(editor),
	}
	dock = append(dock, composer)

	// 5. Status & controls bar.
	dock = append(dock, rs.statusBar(activeModel))
	return dock
}

func (rs *renderState) workingRow(now time.Time) tern.Element {
	label := rs.workingLabel()
	var items []tern.Element
	if rs.Caps.HasKind(tern.KindSpinner) && !rs.Caps.ReduceMotion {
		items = append(items, ui.Spinner{Common: ui.Common{Key: "sp"}, Style: ui.SpinnerStarburst})
	}
	if rs.Caps.HasKind(tern.KindShimmer) && !rs.Caps.ReduceMotion {
		items = append(items, ui.Shimmer{Common: ui.Common{Key: "lbl"}, Text: label})
	} else {
		items = append(items, ui.Text{Common: ui.Common{Key: "lbl"}, Spans: []ui.Span{{T: label, S: "accent"}}})
	}
	if rs.Caps.HasKind(tern.KindElapsed) && !rs.LiveStatus.StartedAt.IsZero() && !now.Before(rs.LiveStatus.StartedAt) {
		items = append(items, ui.Elapsed{
			Common: ui.Common{Key: "el"},
			Age:    float64(now.Sub(rs.LiveStatus.StartedAt).Milliseconds()),
		})
	}
	if rs.Caps.HasKind(tern.KindButton) && !rs.Ended {
		items = append(items, ui.Button{
			Common:  ui.Common{Key: "stop", Actions: &ui.Actions{Click: actInterrupt}},
			Text:    "Interrupt",
			Icon:    ui.IconStop,
			Keys:    []string{"ctrl+c"},
			Variant: ui.ButtonQuiet,
			Size:    ui.SizeSM,
		})
	}
	return ui.Row{
		Common:   ui.Common{Key: "working", Props: map[string]any{"chatPart": "working"}},
		Gap:      ui.GapSM,
		Align:    ui.AlignCenter,
		Children: items,
	}
}

func (rs *renderState) bannerNode() tern.Element {
	var text string
	var tone ui.Tone
	showTerminalBtn := false

	switch {
	case rs.Notice == draftExitNotice:
		text = rs.Notice
		tone = ui.ToneWarning
	case rs.Ended:
		text = cmp.Or(rs.EndReason, "Managed Session ended (view-only; press Ctrl+] to close)")
		tone = ui.ToneMuted
	case rs.NeedsTerminal:
		text = cmp.Or(rs.TerminalReason, "Harness requires native terminal interaction (approval or prompt)")
		tone = ui.ToneWarning
		showTerminalBtn = true
	case rs.SendUncertain:
		text = cmp.Or(rs.Notice, "Prompt delivery unconfirmed — open Terminal (Ctrl+T) to check before retrying")
		tone = ui.ToneWarning
		showTerminalBtn = true
	case rs.Notice != "":
		text = rs.Notice
		tone = cmp.Or(rs.NoticeTone, ui.ToneInfo)
		showTerminalBtn = strings.Contains(text, "Ctrl+T") || strings.Contains(text, "Terminal")
	case rs.HasReadiness && rs.Readiness.UnsubmittedDraft:
		text = "Another terminal has an unsent draft in the shared PTY — your local draft is preserved"
		tone = ui.ToneWarning
		showTerminalBtn = true
	case rs.HasReadiness && hasUnconfirmedInput(rs.Readiness, rs.FeedEvent, rs.HasConfirmedSeq, rs.LastConfirmedSeq):
		text = "Unconfirmed input from another terminal — press Ctrl+T to inspect and return"
		tone = ui.ToneWarning
		showTerminalBtn = true
	case rs.HasReadiness && rs.Readiness.FeedPhase == "error":
		text = "Last turn ended with a provider error — press Enter to retry or Ctrl+T for Terminal"
		tone = ui.ToneWarning
		showTerminalBtn = true
	case rs.Reconnecting:
		text = cmp.Or(rs.ReconnectErr, "Reconnecting to managed Session…")
		tone = ui.ToneInfo
	case rs.PrefixActive:
		text = "Ctrl+S prefix active — press a to switch Session, or any other key to cancel"
		tone = ui.ToneAccent
	default:
		return nil
	}

	var children []tern.Element
	icon := ui.IconInfo
	switch tone {
	case ui.ToneWarning:
		icon = ui.IconWarn
	case ui.ToneError:
		icon = ui.IconXCircle
	}
	if rs.Caps.HasKind(tern.KindIcon) {
		children = append(children, ui.Icon{Common: ui.Common{Key: "ic", Tone: tone}, Name: icon})
	}
	children = append(children, ui.Text{
		Common: ui.Common{Key: "msg", Grow: 1},
		Spans:  []ui.Span{{T: text, S: spanTone(tone)}},
	})
	if showTerminalBtn && rs.Caps.HasKind(tern.KindButton) && rs.CanSwitchTerm && !rs.Ended {
		children = append(children, ui.Button{
			Common:  ui.Common{Key: "term", Actions: &ui.Actions{Click: actTerminal}},
			Text:    "Open Terminal",
			Icon:    ui.IconTerminal,
			Keys:    []string{"ctrl+t"},
			Variant: ui.ButtonPrimary,
			Size:    ui.SizeSM,
		})
	}
	return ui.Row{
		Common:   ui.Common{Key: "banner", Tone: tone, Props: map[string]any{"chatPart": "hud"}},
		Gap:      ui.GapSM,
		Align:    ui.AlignCenter,
		Children: children,
	}
}

func (rs *renderState) statusBar(activeModel string) tern.Element {
	harnessLabel := cmp.Or(rs.Harness, rs.Format, "session")
	stateLabel, stateTone := rs.lifecycleDisplay()
	var segs []tern.Element
	segs = append(segs, ui.Seg{
		Common:   ui.Common{Key: "id"},
		Icon:     ui.IconTerminal,
		Text:     fmt.Sprintf("%s · %s", harnessLabel, shortID(rs.SessionID)),
		Priority: 10,
	})
	if activeModel != "" {
		segs = append(segs, ui.Seg{
			Common:   ui.Common{Key: "model", Props: map[string]any{"composerPart": "model"}},
			Text:     cleanSingleLine(activeModel, 32),
			Priority: 5,
		})
	}
	segs = append(segs, ui.Seg{
		Common:   ui.Common{Key: "state", Tone: stateTone},
		Text:     stateLabel,
		Priority: 9,
	})
	if !rs.Ended {
		segs = append(segs, ui.Seg{
			Common:   ui.Common{Key: "term", Actions: &ui.Actions{Click: actTerminal}},
			Icon:     ui.IconTerminal,
			Text:     "Terminal ^T",
			Side:     ui.SideRight,
			Priority: 8,
		})
	}
	segs = append(segs,
		ui.Seg{
			Common:   ui.Common{Key: "pick", Actions: &ui.Actions{Click: actPicker}},
			Icon:     ui.IconSwap,
			Text:     "Switch ^Sa",
			Side:     ui.SideRight,
			Priority: 6,
		},
		ui.Seg{
			Common:   ui.Common{Key: "detach", Actions: &ui.Actions{Click: actDetach}},
			Icon:     ui.IconLogOut,
			Text:     "Detach ^]",
			Side:     ui.SideRight,
			Priority: 7,
		},
	)
	return ui.Status{
		Common: ui.Common{
			Key: "bar",
			Props: map[string]any{
				"composerPart": "bar",
				"responsive":   true,
				"hostChips":    []string{},
			},
		},
		Children: segs,
	}
}

func (rs *renderState) isWorking() bool {
	if rs.Ended {
		return false
	}
	if rs.FeedEvent != nil && (rs.FeedEvent.Phase == "working" || rs.FeedEvent.Phase == "tool") {
		return true
	}
	if rs.LiveStatus.Phase == "working" {
		return true
	}
	if rs.HasReadiness && rs.Readiness.Runtime.Activity == state.Working {
		return true
	}
	return false
}

func (rs *renderState) workingLabel() string {
	if rs.FeedEvent != nil && rs.FeedEvent.Phase == "tool" && rs.FeedEvent.Tool != "" {
		return "Running " + rs.FeedEvent.Tool
	}
	if rs.LiveStatus.Summary != "" {
		return cleanSingleLine(rs.LiveStatus.Summary, 96)
	}
	if rs.LiveStatus.Tool != "" {
		return "Running " + rs.LiveStatus.Tool
	}
	return "Working"
}

func (rs *renderState) canSend() bool {
	if rs.Ended || rs.Sending || rs.SendUncertain || rs.NeedsTerminal || !rs.HasReadiness {
		return false
	}
	r := rs.Readiness
	if r.RunID != rs.RunID || !r.PTYReady || r.UnsubmittedDraft || r.NativePrompt {
		return false
	}
	if r.Runtime.State != state.Live || r.Runtime.Activity != state.Idle {
		return false
	}
	if r.Runtime.Waiting != "" || r.Runtime.PendingPermission {
		return false
	}
	if !feedPhaseInteractiveSendable(r.FeedPhase) {
		return false
	}
	if hasUnconfirmedInput(r, rs.FeedEvent, rs.HasConfirmedSeq, rs.LastConfirmedSeq) {
		return false
	}
	if rs.Prompt != nil {
		return false
	}
	return true
}

func (rs *renderState) notSendableReason() string {
	switch {
	case rs.Ended:
		return "Session ended"
	case rs.Sending:
		return "Sending prompt"
	case rs.SendUncertain:
		return "Delivery unconfirmed — check Terminal (Ctrl+T)"
	case rs.NeedsTerminal:
		return cmp.Or(rs.TerminalReason, "Needs terminal interaction (Ctrl+T)")
	case !rs.HasReadiness:
		return "Checking harness readiness"
	case !rs.Readiness.PTYReady:
		return "Harness PTY is still initializing"
	case rs.Readiness.UnsubmittedDraft:
		return "Another terminal has an unsent draft"
	case hasUnconfirmedInput(rs.Readiness, rs.FeedEvent, rs.HasConfirmedSeq, rs.LastConfirmedSeq):
		return "Unconfirmed terminal input — press Ctrl+T to inspect"
	case rs.isWorking():
		return "Harness is working"
	default:
		return "Harness is not ready"
	}
}

func (rs *renderState) composerPlaceholder() string {
	switch {
	case rs.Ended:
		return "Session ended (view-only)"
	case rs.NeedsTerminal:
		return "Press Ctrl+T for native prompt/approval — draft stays local"
	case rs.HasReadiness && rs.Readiness.UnsubmittedDraft:
		return "Draft stays local while another terminal has unsent input"
	case rs.isWorking():
		return "Type your next draft locally while harness works…"
	default:
		return fmt.Sprintf("Message %s… (Enter send, Shift+Enter newline, Ctrl+T terminal)", cmp.Or(rs.Harness, "agent"))
	}
}

func (rs *renderState) lifecycleDisplay() (string, ui.Tone) {
	switch {
	case rs.Ended:
		return "ended", ui.ToneMuted
	case rs.Reconnecting:
		return "reconnecting", ui.ToneInfo
	case rs.NeedsTerminal:
		return "needs terminal", ui.ToneWarning
	case rs.FeedEvent != nil && rs.FeedEvent.Phase == "error":
		return "error: " + cmp.Or(rs.FeedEvent.Error, "provider"), ui.ToneError
	case rs.HasReadiness && rs.Readiness.UnsubmittedDraft:
		return "pty draft", ui.ToneWarning
	case rs.isWorking():
		return "working", ui.ToneAccent
	case rs.HasReadiness && !rs.Readiness.PTYReady:
		return "starting", ui.TonePending
	case rs.canSend():
		return "ready", ui.ToneSuccess
	default:
		return "idle", ui.ToneMuted
	}
}

func mapToolRunState(status string, live bool) ui.RunState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running":
		return ui.Running
	case "done", "ok", "completed":
		return ui.Done
	case "error", "failed":
		return ui.Errored
	case "cancelled", "canceled":
		return ui.Cancelled
	default:
		if live {
			return ui.Running
		}
		return ui.Done
	}
}

func buildChecklistPhase(id, title string, steps []session.StatusStep) ui.Phase {
	items := make([]ui.Todo, 0, len(steps))
	for i, s := range steps {
		st := ui.TodoPending
		switch strings.ToLower(strings.TrimSpace(s.Status)) {
		case "done", "completed":
			st = ui.TodoDone
		case "in_progress", "running", "working", "active":
			st = ui.TodoActive
		case "failed", "error", "blocked":
			st = ui.TodoBlocked
		case "skipped", "dropped":
			st = ui.TodoDropped
		}
		items = append(items, ui.Todo{
			ID:     "s" + strconv.Itoa(i),
			Text:   ui.T(cleanSingleLine(s.Title, 120)),
			Status: st,
		})
	}
	return ui.Phase{ID: id, Title: ui.T(title), Items: items}
}

func spanTone(t ui.Tone) string {
	switch t {
	case ui.ToneWarning:
		return "warning"
	case ui.ToneError:
		return "error"
	case ui.ToneSuccess:
		return "success"
	case ui.ToneAccent:
		return "accent"
	case ui.ToneInfo:
		return "info"
	default:
		return "muted"
	}
}

func stableTurnKey(turn session.Turn, seen map[string]int) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|", turn.Role, turn.Time.UnixNano())
	if turn.Role == "trace" {
		for i, it := range turn.Trace {
			if i >= 4 {
				break
			}
			fmt.Fprintf(h, "%s:%s:%s|", it.Kind, it.ID, it.Name)
		}
	} else {
		sample := turn.Text
		if len(sample) > 160 {
			sample = sample[:160]
		}
		h.Write([]byte(sample))
	}
	base := "t-" + sanitizeKey(turn.Role) + "-" + hex.EncodeToString(h.Sum(nil)[:6])
	n := seen[base]
	seen[base] = n + 1
	if n == 0 {
		return base
	}
	return base + "-" + strconv.Itoa(n)
}

func traceItemKey(index int, item session.TraceItem) string {
	if item.ID != "" {
		return "i-" + sanitizeKey(item.ID) + "-" + strconv.Itoa(index)
	}
	return "i-" + sanitizeKey(item.Kind) + "-" + strconv.Itoa(index)
}

func sanitizeKey(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}

func turnHasRunning(turn session.Turn) bool {
	for _, it := range turn.Trace {
		if it.Status == "running" {
			return true
		}
	}
	return false
}

func turnDigest(turn session.Turn, caps tern.Caps) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%d|%v|%v|%v\n",
		turn.Role, turn.Model, turn.Text, turn.Time.UnixNano(),
		caps.HasKind(tern.KindTool), caps.HasKind(tern.KindDiff), caps.HasKind(tern.KindSection))
	for _, it := range turn.Trace {
		fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s|%s|%s|%d|%d\n",
			it.Kind, it.ID, it.Name, it.Category, it.Summary, it.Text, it.Input, it.Output, it.Duration, len(it.Steps))
		for _, st := range it.Steps {
			fmt.Fprintf(h, "s:%s=%s\n", st.Title, st.Status)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func latestUserMatches(turns []session.Turn, prompt string) bool {
	want := strings.TrimSpace(prompt)
	if want == "" {
		return false
	}
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "user" {
			return strings.TrimSpace(turns[i].Text) == want
		}
	}
	return false
}

func latestAssistantMatches(turns []session.Turn, text string) bool {
	want := strings.TrimSpace(text)
	if want == "" {
		return false
	}
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "assistant" {
			return strings.TrimSpace(turns[i].Text) == want
		}
		if turns[i].Role == "user" {
			return false
		}
	}
	return false
}

func clipRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	n := 0
	for i := range s {
		if n == limit {
			return strings.TrimRight(s[:i], " \t\n") + "\n… (truncated)"
		}
		n++
	}
	return s
}

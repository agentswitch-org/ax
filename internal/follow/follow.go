package follow

import (
	"context"
	"iter"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

const poll = 350 * time.Millisecond

type Event struct {
	Host    string `json:"host,omitempty"`
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Group   string `json:"group,omitempty"`
	Event   string `json:"event"`
	Cursor  int    `json:"cursor,omitempty"`
	Role    string `json:"role,omitempty"`
	Ts      string `json:"ts,omitempty"`
	Preview string `json:"preview,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

type Target struct {
	ID, Name, Group, Format, File, WaitingRe string
	Database                                 string
	Isolated                                 bool
}

func (t Target) Turns(since int) ([]session.NormTurn, int) {
	if t.Format == "opencode" && t.Database != "" {
		return session.OpenCodeTurns(t.Database, t.ID, t.Isolated, since)
	}
	return session.Turns(t.Format, t.File, since)
}

func (t Target) Cursor() int {
	_, cursor := t.Turns(0)
	return cursor
}

type Options struct {
	Since       int
	WithContent bool
	Events      map[string]bool
	PaneTail    func(id string) string
	Snap        func() map[string]live.Entry
}

func (o Options) lookup(id string) (live.Entry, bool) {
	if o.Snap != nil {
		e, ok := o.Snap()[id]
		return e, ok
	}
	return live.Lookup(id)
}

func (o Options) wants(ev string) bool {
	if o.Events == nil {
		return ev != "output"
	}
	return o.Events[ev]
}

var authRe = regexp.MustCompile(`(?i)https?://\S+|oauth|sign in|log ?in|authenticate|paste the code`)

func Stream(ctx context.Context, t Target, o Options) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		cursor := o.Since
		send := func(ev Event) bool {
			ev.ID, ev.Name, ev.Group = t.ID, t.Name, t.Group
			if ev.Cursor == 0 {
				ev.Cursor = cursor
			}
			return !o.wants(ev.Event) || ctx.Err() == nil && yield(ev)
		}
		var pending []session.NormTurn
		var lastSize int64
		var fileOffset int64
		var lastMod time.Time
		var ocReader *session.OpenCodeReader
		defer func() {
			if ocReader != nil {
				ocReader.Close()
			}
		}()
		beat := false
		tick := time.NewTicker(poll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}

			e, ok := o.lookup(t.ID)
			ending := ""
			switch {
			case ok && !live.Running(e):
				ending = "exit"
			case ok:
				beat = true
			case beat:
				ending = "exit"
			}

			var fresh []session.NormTurn
			if t.Format == "opencode" && t.Database != "" {
				if ocReader == nil {
					if r, err := session.NewOpenCodeReader(t.Database); err == nil {
						ocReader = r
					}
				}
				if ocReader != nil {
					var err error
					fresh, cursor, err = ocReader.Turns(t.ID, t.Isolated, cursor)
					if err != nil {
						ocReader.Close()
						ocReader = nil
					}
				}
				if len(fresh) > 0 {
					lastMod = time.Now()
				}
			} else if st, err := os.Stat(t.File); t.File != "" && err == nil {
				if st.Size() < fileOffset {
					fileOffset = 0
				}
				if st.Size() != lastSize || !st.ModTime().Equal(lastMod) {
					lastSize, lastMod = st.Size(), st.ModTime()
					fresh, cursor, fileOffset = session.TurnsFromOffset(t.Format, t.File, cursor, fileOffset)
				}
			}
			// Errors are terminal events, not streaming text. Emit each with
			// its own resume cursor before coalescing later output in this poll.
			for i, turn := range fresh {
				if turn.Role != "error" {
					continue
				}
				pending = nil
				ev := Event{Cursor: turn.Seq, Role: turn.Role, Ts: turn.Ts, Preview: preview(fresh[i:i+1], o.WithContent), Event: "output"}
				if !send(ev) {
					return
				}
				ev.Event = "turn"
				if !send(ev) {
					return
				}
			}
			if len(fresh) > 0 && fresh[len(fresh)-1].Role != "error" {
				pending = fresh[len(fresh)-1:]
				if !send(Event{Event: "output", Preview: preview(fresh, o.WithContent)}) {
					return
				}
			}

			if len(pending) > 0 && (ending != "" || time.Since(lastMod) >= live.Active) {
				last := pending[len(pending)-1]
				ev := Event{Event: "turn",
					Role: last.Role, Ts: last.Ts, Preview: preview(pending, o.WithContent)}
				if ending == "" {
					ev.Reason, ev.Hint = waiting(t, o)
					if ev.Reason != "" {
						ev.Event = "waiting"
					}
				}
				if !send(ev) {
					return
				}
				pending = nil
			}
			if ending != "" {
				send(Event{Event: ending})
				return
			}
		}
	}
}

func waiting(t Target, o Options) (reason, hint string) {
	if t.WaitingRe == "" || o.PaneTail == nil {
		return "", ""
	}
	re, err := regexp.Compile(t.WaitingRe)
	if err != nil {
		return "", ""
	}
	tail := o.PaneTail(t.ID)
	if !re.MatchString(tail) {
		return "", ""
	}
	if authRe.MatchString(tail) {
		return "auth", firstURL(tail)
	}
	return "input", lastLine(tail)
}

func preview(turns []session.NormTurn, withContent bool) string {
	if len(turns) == 0 {
		return ""
	}
	text := turns[len(turns)-1].Text
	if withContent {
		return strings.Join(strings.Fields(text), " ")
	}
	return view.Clip(text, 200)
}

func firstURL(s string) string {
	if m := regexp.MustCompile(`https?://\S+`).FindString(s); m != "" {
		return m
	}
	return lastLine(s)
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(s[strings.LastIndexByte(s, '\n')+1:])
}

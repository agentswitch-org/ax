package session

import (
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// OMP's public action labels are separate from its command, prompt, patch and
// reasoning fields. Decode only the display fields, even for expanded traces.
type ompBlock struct {
	Type, ID, Name, Text, Intent string
	Arguments                    struct {
		I, Intent, Title, ToolSummary, Description string
	}
}

func (b *ompBlock) action(at time.Time) TraceItem {
	a := &b.Arguments
	label := cmp.Or(strings.TrimSpace(b.Intent), strings.TrimSpace(a.I), strings.TrimSpace(a.Intent),
		strings.TrimSpace(a.Title), strings.TrimSpace(a.ToolSummary), strings.TrimSpace(a.Description))
	if label == "" {
		switch b.Name {
		case "wait":
			label = "Waiting for background work"
		case "todo":
			label = "Updating plan"
		case "eval":
			label = "Evaluating code"
		default:
			label = summarizeToolCall(b.Name, nil, "")
		}
	}
	cat := toolCategory(b.Name)
	kind := "tool"
	if cat == "subagent" {
		kind = "subagent"
	}
	return TraceItem{Kind: kind, ID: b.ID, Name: b.Name, Category: cat,
		Summary: clipStatusText(label, 92), Time: at, Status: "running"}
}

type ompJob struct {
	ID, JobID, Status string
}

type ompRecord struct {
	Type, Timestamp, CustomType string
	Message                     struct {
		messageBody
		Details struct {
			BackgroundJobs, Jobs []ompJob
		}
	}
	Details struct{ Jobs []ompJob }
}

type ompJobGroup struct {
	call    string
	pending int
	failed  bool
}

type ompActivity struct {
	*traceStream
	live    bool
	summary bool
	started time.Time
	working bool
	jobs    map[string]*ompJobGroup // job ID -> originating tool call
}

func (s *ompActivity) settleJobs(jobs []ompJob, at time.Time) {
	for _, j := range jobs {
		// wait snapshots use id, pushed async-result notifications use jobId.
		id := cmp.Or(j.JobID, j.ID)
		group := s.jobs[id]
		if group == nil {
			continue
		}
		switch j.Status {
		case "completed", "failed", "cancelled", "canceled", "aborted", "error":
		default:
			continue
		}
		delete(s.jobs, id)
		group.failed = group.failed || j.Status != "completed"
		group.pending--
		if group.pending != 0 {
			continue
		}
		s.updateByID(group.call, func(it *TraceItem) {
			it.Status = "done"
			if group.failed {
				it.Status = "error"
			}
			it.Duration = durationBetween(it.Time, at)
		})
	}
}

func (s *ompActivity) add(r *ompRecord) {
	at := parseTime(r.Timestamp)
	if r.Type == "custom_message" && r.CustomType == "async-result" {
		s.settleJobs(r.Details.Jobs, at)
		return
	}
	if r.Type != "message" {
		return
	}
	m := &r.Message
	if s.started.IsZero() {
		s.started = at
	}
	switch m.Role {
	case "user":
		s.working, s.started = true, at
		clear(s.jobs)
		if !s.live {
			s.settleRunning()
			s.addMessage("user", extractText(m.Content), at, "", nil)
		}
	case "toolResult":
		s.settleJobs(m.Details.Jobs, at)
		s.updateByID(m.ToolCallID, func(it *TraceItem) {
			if !s.live && !s.summary {
				it.Output = clipTraceBody(extractText(m.Content), maxTraceBodyBytes)
			}
			it.Status = "done"
			if m.IsError {
				it.Status = "error"
			} else if len(m.Details.BackgroundJobs) > 0 {
				if s.jobs == nil {
					s.jobs = make(map[string]*ompJobGroup)
				}
				group := &ompJobGroup{call: m.ToolCallID}
				for _, j := range m.Details.BackgroundJobs {
					if j.ID != "" {
						s.jobs[j.ID] = group
						group.pending++
						it.Status = "running"
					}
				}
			}
			if it.Status != "running" {
				it.Duration = durationBetween(it.Time, at)
			}
		})
	case "assistant":
		var tok *NormTokens
		if !s.live {
			tok = tokensPtr(m.tokens(false))
		}
		if m.PiStop == "error" || m.PiStop == "aborted" {
			s.working = false
			s.settleRunning()
			if !s.live && m.PiStop == "error" {
				rec := messageRecord{Message: m.messageBody}
				s.addMessage("error", rec.failure(false), at, m.Model, tok)
			}
			return
		}
		var blocks []ompBlock
		if len(m.Content) > 0 && m.Content[0] == '"' {
			blocks = []ompBlock{{Type: "text", Text: extractText(m.Content)}}
		} else if json.Unmarshal(m.Content, &blocks) != nil {
			return
		}
		var text []string
		flush := func() {
			if !s.live && len(text) > 0 {
				s.addMessage("assistant", strings.Join(text, "\n"), at, m.Model, tok)
				text, tok = nil, nil
			}
		}
		hasTool, hasText := false, false
		for i := range blocks {
			b := &blocks[i]
			switch b.Type {
			case "text":
				if part := strings.TrimSpace(b.Text); part != "" {
					hasText = true
					if !s.live {
						text = append(text, part)
					}
				}
			case "toolCall":
				flush()
				hasTool = true
				s.addTrace(b.action(at))
			}
		}
		flush()
		s.working = hasTool || !hasText && m.PiStop != "stop"
		if !s.working {
			s.settleRunning()
		}
	}
}

// RecentOMPTrace expands a fixed snapshot backwards instead of jumping from
// a short tail to the entire journal. Replay in order so results and async
// completions still update their originating calls across page boundaries.
func RecentOMPTrace(path string, limit int, summary bool) []Turn {
	if limit <= 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	end := info.Size()
	for window := int64(128 << 10); end > 0; window *= 4 {
		start := max(0, end-window)
		r := bufio.NewReaderSize(io.NewSectionReader(f, start, end-start), 64<<10)
		if start > 0 {
			for {
				if _, err := r.ReadSlice('\n'); err != bufio.ErrBufferFull {
					break
				}
			}
		}
		turns := readOMPTrace(r, summary)
		// A leading trace may be just the suffix of a contiguous tool group.
		if start == 0 || len(turns) > limit || len(turns) == limit && turns[0].Role != "trace" {
			return turns[max(0, len(turns)-limit):]
		}
	}
	return nil
}

func readOMPTrace(r io.Reader, summary bool) []Turn {
	s := ompActivity{traceStream: newTraceStream(), summary: summary}
	dec := newRecordDecoder[ompRecord](r)
	for dec.Next() {
		s.add(&dec.Record)
	}
	return s.finish()
}

func parseOMPLiveStatus(lines [][]byte) LiveStatus {
	s := ompActivity{traceStream: newTraceStream(), live: true}
	for _, line := range lines {
		var r ompRecord
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		if r.Type == "message" && r.Message.Role == "user" && len(s.pending) != 0 {
			s.traceStream = newTraceStream()
		}
		s.add(&r)
	}
	if !s.working {
		return LiveStatus{}
	}
	ls := LiveStatus{Phase: "thinking", Summary: "Thinking…", StartedAt: s.started, Source: "transcript"}
	// A long-running job should not disappear as newer actions finish.
	running := 0
	for i := range s.pending {
		it := &s.pending[i]
		if it.Status == "running" {
			running++
			ls.Phase, ls.Tool, ls.Summary = "working", it.Name, it.Summary
		} else if running == 0 {
			ls.Summary = it.Summary
		}
	}
	ls.Active = s.pending
	if len(s.pending) > maxLiveActiveItems {
		skip := len(s.pending) - maxLiveActiveItems
		ls.Active = s.pending[:0]
		for _, it := range s.pending {
			if skip > 0 && (it.Status != "running" || running > maxLiveActiveItems) {
				if it.Status == "running" {
					running--
				}
				skip--
				continue
			}
			ls.Active = append(ls.Active, it)
		}
	}
	return ls
}

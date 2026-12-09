package finder

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func benchmarkPicker(b *testing.B, count int, layout string) *picker {
	b.Helper()
	all := make([]session.Session, count)
	meta := make(map[string]view.RowMeta, count)
	for i := range all {
		id := fmt.Sprintf("session-%06d", i)
		all[i] = session.Session{Details: session.Details{ID: id, Harness: "claude", Name: fmt.Sprintf("parser refactor %d", i),
			Dir:   fmt.Sprintf("/projects/project-%03d", i%50),
			Title: strings.Repeat("Inspect the parser and preserve Unicode 界", 4),
			Last:  time.Now().Add(-time.Duration(i) * time.Minute)},
		}
		meta[id] = view.RowMeta{Runtime: state.Runtime{State: state.Live, Activity: state.Working}}
	}
	p := newTestPicker(all, meta)
	p.Config.Columns = []string{"harness", "name", "dir", "opened"}
	p.sc = &screen{cols: 160, rows: 44}
	p.layout = layout
	p.preview = strings.Split(strings.Repeat("\x1b[32mPreview text 界\x1b[0m\n", 200), "\n")
	p.previewStick = true
	p.recompute()
	return p
}

func BenchmarkPickerFrame(b *testing.B) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		b.Run(layout, func(b *testing.B) {
			p := benchmarkPicker(b, 2000, layout)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				p.frame++
				p.frameLines()
			}
		})
	}
}

func BenchmarkPickerFilter(b *testing.B) {
	p := benchmarkPicker(b, 2000, "stacked")
	p.mode, p.filterCol, p.filterKey = mFilter, -1, filterAllKey
	p.query = "parser"
	p.recompute()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		p.recompute()
	}
}

func BenchmarkRenderIdle(b *testing.B) {
	out, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer out.Close()
	p := benchmarkPicker(b, 2000, "stacked")
	p.sc.out = out
	frame := p.frameLines()
	p.sc.render(frame)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		p.sc.render(frame)
	}
}

func BenchmarkPickerIdleTick(b *testing.B) {
	p := benchmarkPicker(b, 2000, "stacked")
	for key, m := range p.Meta {
		m.Activity = state.Idle
		p.Meta[key] = m
	}
	p.recompute()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if p.working {
			b.Fatal("idle picker reported work")
		}
	}
}

func BenchmarkPickerAttention(b *testing.B) {
	for _, percent := range []int{0, 10, 100} {
		b.Run(fmt.Sprint(percent), func(b *testing.B) {
			p := benchmarkPicker(b, 2000, "stacked")
			matches := make([]int, len(p.Sessions))
			for i, s := range p.Sessions {
				matches[i] = i
				if i%100 < percent {
					m := p.Meta[s.ID]
					m.Waiting = "input"
					p.Meta[s.ID] = m
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				p.pinAttention(matches)
			}
		})
	}
}

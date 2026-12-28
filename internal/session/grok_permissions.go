package session

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// Grok may run tools in parallel. A resolution for another tool, or an ACP
// tool/text update, is not an answer to the outstanding permission request.
// Permission events have a tool name but no call ID; pair same-tool requests
// in order. Retain timestamps only, never tool arguments or terminal text.
type grokPermissions struct {
	stamp   axdir.FileStamp
	settled bool
	offset  int64 // through the last complete line
	pending map[string][]time.Time
	state   string
	at      time.Time
	foreign bool
	mode    GrokMode
}

func (g *grokPermissions) consume(line []byte, id string) {
	if !bytes.Contains(line, []byte("permission_")) && !bytes.Contains(line, []byte("turn_")) && !bytes.Contains(line, []byte("yolo_toggled")) {
		return
	}
	var e struct {
		Type, TS string
		Session  string `json:"session_id"`
		Tool     string `json:"tool_name"`
		YoloMode *bool  `json:"yolo_mode"`
		Enabled  *bool  `json:"enabled"`
	}
	if json.Unmarshal(line, &e) != nil {
		return
	}
	if e.Type == "turn_started" {
		g.foreign = e.Session != "" && e.Session != id
	}
	if g.foreign || (e.Session != "" && e.Session != id) {
		return
	}
	switch e.Type {
	case "permission_requested", "permission_resolved", "turn_started", "turn_ended", "yolo_toggled":
	default:
		return
	}
	at := parseTime(e.TS)
	if at.IsZero() {
		return
	}
	var mode *bool
	switch e.Type {
	case "turn_started":
		mode = e.YoloMode
	case "yolo_toggled":
		mode = e.Enabled
	}
	if mode != nil && !at.Before(g.mode.At) {
		g.mode = GrokMode{Enabled: *mode, At: at}
	}
	switch e.Type {
	case "permission_requested":
		if g.pending == nil {
			g.pending = map[string][]time.Time{}
		}
		g.pending[e.Tool] = append(g.pending[e.Tool], at)
	case "permission_resolved":
		queue := g.pending[e.Tool]
		if len(queue) <= 1 {
			delete(g.pending, e.Tool)
		} else {
			g.pending[e.Tool] = queue[1:]
		}
		g.state, g.at = "working", at
	case "turn_started", "turn_ended":
		clear(g.pending)
		g.state, g.at = "working", at
		if e.Type == "turn_ended" {
			g.state = "stop"
		}
	}
}

var grokJournals = struct {
	sync.Mutex
	files map[string]*grokPermissions
}{files: map[string]*grokPermissions{}}

type GrokMode struct {
	Enabled bool
	At      time.Time
}

// GrokTurnSignal follows the native event journal of a live, indexed Grok
// Session. Read new complete records only. The index and stream may be quiet
// the entire time an approval card is open.
func GrokTurnSignal(s Session) (string, time.Time, GrokMode) {
	dir := filepath.Dir(s.File)
	if filepath.Base(s.File) != "updates.jsonl" || filepath.Base(dir) != s.ID {
		return "", time.Time{}, GrokMode{}
	}
	path := filepath.Join(dir, "events.jsonl")
	f, err := os.Open(path)
	if err != nil {
		return "", time.Time{}, GrokMode{}
	}
	defer f.Close()
	grokJournals.Lock()
	defer grokJournals.Unlock()
	start := time.Now()
	st, err := axdir.StatOpenFile(f)
	if err != nil || !st.IsReg {
		return "", time.Time{}, GrokMode{}
	}
	g := grokJournals.files[path]
	if g == nil || !st.HasCTime || st.Dev != g.stamp.Dev || st.Ino != g.stamp.Ino ||
		st.Size < g.stamp.Size || (st.Size == g.stamp.Size && (!g.settled || st != g.stamp)) {
		if len(grokJournals.files) >= 128 {
			clear(grokJournals.files)
		}
		g = &grokPermissions{}
		grokJournals.files[path] = g
	}
	g.stamp, g.settled = st, st.SettledAt(start)
	if st.Size > g.offset {
		const maxEventLine = 2 << 20
		r := bufio.NewReaderSize(io.NewSectionReader(f, g.offset, st.Size-g.offset), 256<<10)
		var buf []byte
		var lineBytes int64
		oversize := false
		for {
			chunk, err := r.ReadSlice('\n')
			lineBytes += int64(len(chunk))
			if err == bufio.ErrBufferFull {
				if !oversize {
					if len(buf)+len(chunk) <= maxEventLine {
						buf = append(buf, chunk...)
					} else {
						buf = nil
						oversize = true
					}
				}
				continue
			}
			if err != nil {
				if err != io.EOF {
					return "", time.Time{}, GrokMode{}
				}
				break // retry an incomplete final record after the next append
			}
			if !oversize {
				line := chunk
				if len(buf) > 0 {
					if len(buf)+len(chunk) <= maxEventLine {
						line = append(buf, chunk...)
					} else {
						oversize = true
					}
				}
				if !oversize {
					g.consume(line, s.ID)
				}
			}
			g.offset += lineBytes
			buf = buf[:0]
			lineBytes = 0
			oversize = false
		}
	}
	var latest time.Time
	for _, queue := range g.pending {
		if at := queue[len(queue)-1]; at.After(latest) {
			latest = at
		}
	}
	if !latest.IsZero() {
		return "blocked", latest, g.mode
	}
	return g.state, g.at, g.mode
}

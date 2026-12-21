package convert

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
)

func SupportsWrite(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "claude", "codex", "pi", "omp", "antigravity", "agy":
		return true
	default:
		return false
	}
}

func LoadForFork(format string, source session.Session) (Conversation, error) {
	return LoadForForkTo(format, source, "")
}

// With a known compatible destination, pass through native entries without
// interpreting the contents of messages or running the portable converter.
func LoadForForkTo(format string, source session.Session, destination string) (Conversation, error) {
	norm := strings.ToLower(strings.TrimSpace(format))
	if norm == "agy" {
		norm = "antigravity"
	}
	switch norm {
	case "antigravity":
		c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
		if err := c.readAntigravitySteps(); err != nil {
			return c, err
		}
		c.sanitizeForFork()
		return c, c.validate()
	case "codex", "claude", "pi", "omp":
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			c, changed, err := loadJSONL(norm, source, destination)
			if err == nil {
				if piFormat(destination) && len(c.PiEntries) > 0 {
					return c, nil
				}
				c.sanitizeForFork()
				return c, c.validate()
			}
			lastErr = err
			if !changed || attempt == 2 {
				break
			}
			time.Sleep(120 * time.Millisecond)
		}
		return Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}, lastErr
	case "grok":
		return loadGrokForFork(source)
	case "opencode":
		return loadOpenCodeForFork(source)
	default:
		return loadFallbackTurnsForFork(norm, source)
	}
}

func loadJSONL(format string, source session.Session, destination string) (Conversation, bool, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	f, err := os.Open(source.File)
	if err != nil {
		return c, false, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return c, false, err
	}
	dec := json.NewDecoder(f)
	var multiline *multilineJSONReader
	var records []nativeRecord
	for line := 1; ; line++ {
		var r nativeRecord
		offset := dec.InputOffset()
		var dst any = &r
		if piFormat(format) {
			dst = &r.raw
		}
		err := dec.Decode(dst)
		_, badJSON := err.(*json.SyntaxError)
		if multiline == nil && badJSON {
			if _, seekErr := f.Seek(offset, io.SeekStart); seekErr != nil {
				return c, false, seekErr
			}
			multiline = newMultilineJSONReader(f)
			dec = json.NewDecoder(multiline)
			err = dec.Decode(dst)
		}
		if err == nil && r.raw != nil {
			var e piEnvelope
			err = json.Unmarshal(r.raw, &e)
			r.Type, r.ID, r.ParentID = e.Type, e.ID, e.ParentID
			if e.Type == "session" && c.Source.Dir == "" {
				c.Source.Dir = e.Cwd
			}
		}
		if err == io.EOF {
			break
		} else if err != nil {
			after, statErr := f.Stat()
			if statErr == nil && (before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime())) {
				return c, true, fmt.Errorf("source changed during fork read")
			}
			return c, false, fmt.Errorf("record %d: %w", line, err)
		}
		records = append(records, r)
	}
	if multiline != nil && multiline.Newlines > 0 {
		c.Notes["literal newlines preserved from source"] = multiline.Newlines
	}
	count := len(records)
	records, err = activeBranch(records, format)
	if err != nil {
		return c, false, err
	}
	if len(records) < count {
		c.Notes["records on inactive or rolled-back branches not forked"] = count - len(records)
	}
	if piFormat(format) && (destination == "" || piFormat(destination)) {
		c.PiEntries = nativePiEntries(records)
	}
	if !piFormat(destination) || len(c.PiEntries) == 0 {
		if err := c.readRecords(format, records); err != nil {
			return c, false, err
		}
	}
	after, err := f.Stat()
	if err != nil {
		return c, false, err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return c, true, fmt.Errorf("source changed during conversion; finish the active turn and retry")
	}
	return c, false, nil
}

func loadGrokForFork(source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	turns, _ := session.Turns("grok", source.File, 0)
	for _, t := range turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		text := t.Text
		if text == "" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, t.Ts)
		c.Messages = append(c.Messages, Message{
			Role:  t.Role,
			Model: t.Model,
			Time:  at,
			Parts: []Part{{Kind: "text", Text: text}},
		})
	}
	if len(c.Messages) > 0 {
		c.Notes["Grok tool payloads omitted during portable fork"]++
	}
	return c, c.validate()
}

func loadOpenCodeForFork(source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	if source.Database == "" {
		return c, fmt.Errorf("OpenCode session has no source database")
	}
	turns, _ := session.OpenCodeTurns(source.Database, source.ID, source.Isolated, 0)
	for _, t := range turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		text := t.Text
		if text == "" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, t.Ts)
		c.Messages = append(c.Messages, Message{
			Role:  t.Role,
			Model: t.Model,
			Time:  at,
			Parts: []Part{{Kind: "text", Text: text}},
		})
	}
	if len(c.Messages) > 0 {
		c.Notes["OpenCode tool payloads omitted during portable fork"]++
	}
	return c, c.validate()
}

func loadFallbackTurnsForFork(format string, source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	const maxFallbackTurns = 500
	turns := session.RecentTextForSession(format, source.ID, source.File, maxFallbackTurns+1, false)
	if len(turns) > maxFallbackTurns {
		turns = turns[len(turns)-maxFallbackTurns:]
		c.Losses["older turns omitted (fallback export capped at 500 turns)"]++
	}
	for _, t := range turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		text := t.Text
		if text == "" {
			continue
		}
		c.Messages = append(c.Messages, Message{
			Role:  t.Role,
			Time:  t.Time,
			Parts: []Part{{Kind: "text", Text: text}},
		})
	}
	if len(c.Messages) > 0 {
		c.Notes["portable text turns exported from "+format]++
	}
	return c, c.validate()
}

func (c *Conversation) sanitizeForFork() {
	if c.Notes == nil {
		c.Notes = map[string]int{}
	}
	callIdx := map[string]int{}
	matched := map[string]bool{}
	seenResult := map[string]bool{}
	for i, m := range c.Messages {
		if m.Role == "assistant" {
			for _, p := range m.Parts {
				if p.Kind == "call" && p.ID != "" && p.Name != "" && json.Valid(p.Arguments) && strings.HasPrefix(strings.TrimSpace(string(p.Arguments)), "{") {
					if _, dup := callIdx[p.ID]; !dup {
						callIdx[p.ID] = i
					}
				}
			}
		} else if m.Role == "tool" && m.CallID != "" {
			if ci, ok := callIdx[m.CallID]; ok && ci < i && !seenResult[m.CallID] {
				matched[m.CallID] = true
				seenResult[m.CallID] = true
			}
		}
	}

	emittedCall := map[string]bool{}
	emittedRes := map[string]bool{}
	cleaned := make([]Message, 0, len(c.Messages))
	for _, m := range c.Messages {
		if !slices.Contains([]string{"user", "assistant", "tool"}, m.Role) {
			continue
		}
		if m.Role == "tool" {
			if m.CallID == "" || !matched[m.CallID] || emittedRes[m.CallID] {
				c.Notes["unmatched tool result omitted in fork"]++
				continue
			}
			emittedRes[m.CallID] = true
		}
		parts := make([]Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			switch p.Kind {
			case "call":
				if m.Role != "assistant" || !matched[p.ID] || emittedCall[p.ID] {
					c.Notes["incomplete in-flight tool call omitted in fork"]++
					continue
				}
				if p.Custom {
					var args map[string]string
					if json.Unmarshal(p.Arguments, &args) != nil || len(args) != 1 || args["input"] == "" {
						c.Notes["incomplete in-flight tool call omitted in fork"]++
						continue
					}
				}
				emittedCall[p.ID] = true
				parts = append(parts, p)
			case "image":
				if !validImagePart(p) {
					c.Notes["invalid image omitted in fork"]++
					continue
				}
				parts = append(parts, p)
			default:
				parts = append(parts, p)
			}
		}
		if m.Role != "tool" && len(parts) == 0 {
			continue
		}
		m.Parts = parts
		cleaned = append(cleaned, m)
	}
	c.Messages = cleaned
}

func validImagePart(p Part) bool {
	if p.URL != "" {
		u, err := url.Parse(p.URL)
		return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && p.Data == ""
	}
	data, err := base64.StdEncoding.DecodeString(p.Data)
	return err == nil && len(data) > 0 && strings.HasPrefix(p.MIME, "image/")
}

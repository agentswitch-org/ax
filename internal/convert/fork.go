package convert

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func SupportsWrite(format string) bool {
	switch normFormat(format) {
	case "claude", "codex", "pi", "omp", "antigravity", "opencode", "grok":
		return true
	default:
		return false
	}
}

func LoadForFork(cfg config.Config, format string, source session.Session) (Conversation, error) {
	return LoadForForkTo(cfg, format, source, "")
}

// With a known compatible destination, pass through native entries without
// interpreting the contents of messages or running the portable converter.
func LoadForForkTo(cfg config.Config, format string, source session.Session, destination string) (Conversation, error) {
	norm := normFormat(format)
	c := newConversation(source)
	var err error
	switch norm {
	case "antigravity":
		err = c.readAntigravitySteps()
	case "grok":
		err = c.readGrok()
	case "opencode":
		err = c.readOpenCode()
	case "codex", "claude", "pi", "omp":
		c, err = loadJSONLWithRetry(norm, source, destination)
		if err == nil && piFormat(destination) && len(c.PiEntries) > 0 {
			return c, nil
		}
	default:
		return loadFallbackTurnsForFork(cfg, norm, source)
	}
	if err != nil {
		return c, err
	}
	c.sanitizeForFork()
	return c, c.validate()
}

func loadJSONLWithRetry(format string, source session.Session, destination string) (Conversation, error) {
	var lastErr error
	for attempt := range 3 {
		c, changed, err := loadJSONL(format, source, destination)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if !changed || attempt == 2 {
			break
		}
		time.Sleep(120 * time.Millisecond)
	}
	return newConversation(source), lastErr
}

func loadJSONL(format string, source session.Session, destination string) (Conversation, bool, error) {
	c := newConversation(source)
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

func loadFallbackTurnsForFork(cfg config.Config, format string, source session.Session) (Conversation, error) {
	c := newConversation(source)
	const maxFallbackTurns = 500
	turns := session.RecentTextForSessionWithConfig(cfg, format, source.ID, source.File, maxFallbackTurns+1, false)
	if len(turns) > maxFallbackTurns {
		turns = turns[len(turns)-maxFallbackTurns:]
		c.Losses["older turns omitted (fallback export capped at 500 turns)"]++
	}
	for _, t := range turns {
		if (t.Role != "user" && t.Role != "assistant") || t.Text == "" {
			continue
		}
		c.Messages = append(c.Messages, Message{Role: t.Role, Time: t.Time, Parts: []Part{{Kind: "text", Text: t.Text}}})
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
	callIdx, matched := map[string]int{}, map[string]bool{}
	for i, m := range c.Messages {
		if m.Role == "assistant" {
			for _, p := range m.Parts {
				if p.Kind == "call" && p.ID != "" && p.Name != "" && validCallArgs(p.Arguments) {
					if _, dup := callIdx[p.ID]; !dup {
						callIdx[p.ID] = i
					}
				}
			}
		} else if m.Role == "tool" && m.CallID != "" {
			if ci, ok := callIdx[m.CallID]; ok && ci < i && !matched[m.CallID] {
				matched[m.CallID] = true
			}
		}
	}

	emittedCall, emittedRes := map[string]bool{}, map[string]bool{}
	cleaned := make([]Message, 0, len(c.Messages))
	for _, m := range c.Messages {
		if !validRole(m.Role) {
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
				if validateImage(p) != nil {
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

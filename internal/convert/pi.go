package convert

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"time"
)

// Decode only the envelope for branch selection. Message schemas, tool
// payloads and harness-specific context records need not be known to AX.
type piEnvelope struct {
	Type, ID, ParentID, Cwd string
}

// A v3 entry ID is local to its Session. Keeping the original entries also
// keeps every native reference (including those unknown to AX) intact.
func nativePiEntries(records []nativeRecord) []json.RawMessage {
	if len(records) > 0 && records[0].Type == "title" {
		records = records[1:]
	}
	var header struct{ Version int }
	if len(records) == 0 || records[0].Type != "session" || json.Unmarshal(records[0].raw, &header) != nil || header.Version != 3 {
		return nil
	}
	entries := make([]json.RawMessage, 0, len(records)-1)
	for _, r := range records[1:] {
		if r.ID == "" { // Older, unlinked histories need the portable writer.
			return nil
		}
		entries = append(entries, r.raw)
	}
	return entries
}

func (c Conversation) encodeNativePi(format string, header object, now time.Time) ([]byte, int, error) {
	var out bytes.Buffer
	if format == "omp" {
		out.Write(ompTitle(cmp.Or(c.Source.Name, c.Source.Title), now))
	}
	if err := json.NewEncoder(&out).Encode(header); err != nil {
		return nil, 0, err
	}
	// A peer may supply the entries. Require one linked branch, never a
	// second Session envelope or multiple records hidden in one entry.
	seen := make(map[string]bool, len(c.PiEntries))
	parent, messages := "", 0
	for i, raw := range c.PiEntries {
		var entry piEnvelope
		if json.Unmarshal(raw, &entry) != nil || entry.Type == "" || entry.Type == "session" || entry.Type == "title" || entry.ID == "" || seen[entry.ID] || entry.ParentID != parent {
			return nil, 0, fmt.Errorf("invalid native Pi entry %d", i+1)
		}
		seen[entry.ID] = true
		parent = entry.ID
		if entry.Type == "message" {
			messages++
		}
		if bytes.ContainsAny(raw, "\r\n") {
			if err := json.Compact(&out, raw); err != nil {
				return nil, 0, err
			}
		} else {
			out.Write(raw)
		}
		out.WriteByte('\n')
	}
	if messages == 0 {
		return nil, 0, fmt.Errorf("no native conversation messages found")
	}
	return out.Bytes(), messages, nil
}

package muxkeys

import (
	"maps"
	"slices"
	"strings"
)

// Rex and Tern both expose ordered strokes, not a single prefix table. Only
// fold the dominant prefix into the IR. Never promote a mode or the tail of
// another sequence to a global shortcut.
type sequenceBinding struct {
	action string
	repeat bool
}

func sequenceHistory(source string, keys map[string]sequenceBinding, parse func(string) (Chord, bool)) History {
	h := History{Source: source, Prefix: "C-s"}
	// Both adapters expand the creation menu into native sequences. Only
	// reconstruct it when both actions still match after user overrides.
	for key, entry := range keys {
		base, ok := strings.CutSuffix(key, ">s>shift+n")
		if !ok || entry.action != "new-session" || keys[base+">w>c"].action != "new-window" {
			continue
		}
		if _, occupied := keys[base]; !occupied {
			delete(keys, key)
			delete(keys, base+">w>c")
			keys[base] = sequenceBinding{action: "which-key creation menu"}
		}
	}
	counts := make(map[string]int)
	ordered := slices.Sorted(maps.Keys(keys))
	for _, key := range ordered {
		if first, last, ok := strings.Cut(key, ">"); ok && !strings.Contains(last, ">") && keys[key].action != "" {
			if c, ok := parse(first); ok {
				if prefix, ok := FormatTmuxChord(c); ok {
					counts[prefix]++
				}
			}
		}
	}
	for _, p := range slices.Sorted(maps.Keys(counts)) {
		if counts[p] > counts[h.Prefix] {
			h.Prefix = p
		}
	}
	var profile strings.Builder
	for _, key := range ordered {
		entry := keys[key]
		b := Binding{Table: "root", Action: entry.action, Repeat: entry.repeat}
		last := key
		if first, tail, sequence := strings.Cut(key, ">"); sequence {
			p, ok := parse(first)
			prefix, valid := FormatTmuxChord(p)
			if ok && valid && prefix == h.Prefix {
				b.Table, last = "prefix", tail
			}
		}
		c, ok := parse(last)
		if ok {
			b.Key, ok = bindingChord(c)
		}
		if !ok || b.Action == "" {
			b = Binding{Table: source, Key: key, Action: "unsupported " + source + " shortcut"}
		}
		b.Signature = digest(source + ":" + key + ":" + b.Action)
		profile.WriteString(b.Signature)
		h.ConfiguredBindings = append(h.ConfiguredBindings, b)
	}
	h.ID, h.Configured = digest(profile.String()), len(h.ConfiguredBindings)
	return h
}

// Binding keys use tmux notation internally, plus a Super modifier for
// destinations that can express Command. Never drop it on a terminal mux.
func bindingChord(c Chord) (string, bool) {
	super := c.Super
	c.Super = false
	key, ok := FormatTmuxChord(c)
	if super && ok {
		key = "Super-" + key
	}
	return key, ok
}

func parseBindingChord(key string) (Chord, bool) {
	raw, super := strings.CutPrefix(key, "Super-")
	c, ok := ParseTmuxChord(raw)
	c.Super = super
	return c, ok
}

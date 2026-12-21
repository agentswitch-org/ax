package convert

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

type Part struct {
	Kind, Text, ID, Name string
	Arguments            json.RawMessage
	MIME, Data, URL      string
	Custom               bool
	Namespace            string
}

type Message struct {
	Role, Model, CallID, Tool string
	Parts                     []Part
	Time                      time.Time
	Error                     bool
}

// Compaction records the active Pi-family context boundary in portable
// message offsets, never in IDs from the original Session.
type Compaction struct {
	FirstKept, End int
	Summary        string
	TokensBefore   int
}

type Conversation struct {
	Compaction *Compaction `json:",omitempty"`
	Source     session.Session
	Messages   []Message
	Losses     map[string]int
	Notes      map[string]int
}

type Result struct {
	ID       string         `json:"id"`
	Harness  string         `json:"harness"`
	Path     string         `json:"path"`
	Messages int            `json:"messages"`
	Losses   map[string]int `json:"losses,omitempty"`
	Notes    map[string]int `json:"notes,omitempty"`
}

func Load(format string, source session.Session) (Conversation, error) {
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	if format == "antigravity" {
		err := c.readAntigravity()
		return c, err
	}
	if !slices.Contains([]string{"codex", "claude", "pi", "omp"}, format) {
		return c, fmt.Errorf("conversion from %q is not supported", format)
	}
	f, err := os.Open(source.File)
	if err != nil {
		return c, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(f)
	var multiline *multilineJSONReader
	var records []nativeRecord
	for line := 1; ; line++ {
		var r nativeRecord
		offset := dec.InputOffset()
		err := dec.Decode(&r)
		_, badJSON := err.(*json.SyntaxError)
		if multiline == nil && badJSON {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				return c, err
			}
			multiline = newMultilineJSONReader(f)
			dec = json.NewDecoder(multiline)
			err = dec.Decode(&r)
		}
		if err == io.EOF {
			break
		} else if err != nil {
			return c, fmt.Errorf("record %d: %w", line, err)
		}
		records = append(records, r)
	}
	if multiline != nil && multiline.Newlines > 0 {
		c.Notes["literal newlines preserved from source"] = multiline.Newlines
	}
	{
		count := len(records)
		records, err = activeBranch(records, format)
		if err != nil {
			return c, err
		}
		if len(records) < count {
			c.Notes["records on inactive or rolled-back branches not converted"] = count - len(records)
		}
	}
	if err := c.readRecords(format, records); err != nil {
		return c, err
	}
	after, err := f.Stat()
	if err != nil {
		return c, err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return c, fmt.Errorf("source changed during conversion; finish the active turn and retry")
	}
	return c, c.validate()
}

func (c Conversation) validate() error {
	if len(c.Messages) == 0 {
		return fmt.Errorf("no conversation messages found")
	}
	calls, complete := map[string]string{}, map[string]bool{}
	for i := range c.Messages {
		m := &c.Messages[i]
		if !slices.Contains([]string{"user", "assistant", "tool"}, m.Role) {
			return fmt.Errorf("unsupported message role %q", m.Role)
		}
		for j := range m.Parts {
			p := &m.Parts[j]
			if p.Kind == "image" {
				if p.URL != "" {
					u, err := url.Parse(p.URL)
					if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || p.Data != "" {
						return fmt.Errorf("invalid image URL")
					}
				} else if data, err := base64.StdEncoding.DecodeString(p.Data); err != nil || len(data) == 0 || !strings.HasPrefix(p.MIME, "image/") {
					return fmt.Errorf("invalid base64 image")
				}
			}
			if p.Kind == "call" {
				if m.Role != "assistant" || p.ID == "" || p.Name == "" || calls[p.ID] != "" || !json.Valid(p.Arguments) || !strings.HasPrefix(strings.TrimSpace(string(p.Arguments)), "{") {
					return fmt.Errorf("invalid or duplicate tool call %q", p.ID)
				}
				calls[p.ID] = p.Name
				if p.Custom {
					var args map[string]string
					if err := json.Unmarshal(p.Arguments, &args); err != nil || len(args) != 1 {
						return fmt.Errorf("invalid raw-input tool arguments for %q", p.ID)
					}
					var ok bool
					if p.Text, ok = args["input"]; !ok {
						return fmt.Errorf("missing raw tool input for %q", p.ID)
					}
				}
			}
		}
		if m.Role == "tool" {
			if calls[m.CallID] == "" || complete[m.CallID] {
				return fmt.Errorf("tool result %q has no matching unresolved call", m.CallID)
			}
			m.Tool, complete[m.CallID] = calls[m.CallID], true
		}
	}
	for id := range calls {
		if !complete[id] {
			return fmt.Errorf("tool call %q has no result; finish the source turn before converting", id)
		}
	}
	return nil
}

func Write(c Conversation, target config.Harness, allowLoss bool) (Result, error) {
	c.Losses, c.Notes = maps.Clone(c.Losses), maps.Clone(c.Notes)
	if c.Losses == nil {
		c.Losses = map[string]int{}
	}
	if c.Notes == nil {
		c.Notes = map[string]int{}
	}
	if len(c.Messages) > 0 {
		msgs := make([]Message, len(c.Messages))
		for i, m := range c.Messages {
			m.Parts = slices.Clone(m.Parts)
			msgs[i] = m
		}
		c.Messages = msgs
	}
	result := Result{Harness: target.Name, Messages: len(c.Messages), Losses: c.Losses, Notes: c.Notes}
	if err := c.validate(); err != nil {
		return result, err
	}
	if target.Format != "codex" {
		for _, m := range c.Messages {
			for _, p := range m.Parts {
				if p.Kind != "call" {
					continue
				}
				n, err := roundedNumbers(p.Arguments)
				if err != nil {
					return result, err
				}
				if n > 0 {
					c.Losses["destination harness rounds tool argument numbers"] += n
				}
			}
		}
	}
	if !filepath.IsAbs(c.Source.Dir) {
		return result, fmt.Errorf("source working directory is missing or not absolute; specify --dir")
	}
	root, err := targetRoot(target)
	if err != nil {
		return result, err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return result, err
	}
	result.ID = id.String()
	now := time.Now().UTC()
	if target.Format == "antigravity" {
		return c.writeAntigravity(root, result, now, allowLoss)
	}
	data, count, err := c.encode(target.Format, result.ID, now)
	result.Messages = count
	if err != nil {
		return result, err
	}
	if len(c.Losses) > 0 && !allowLoss {
		return result, fmt.Errorf("conversion would omit or change unsupported content; inspect losses and use --allow-loss to accept them")
	}
	project := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, c.Source.Dir)
	var relPath string
	switch target.Format {
	case "claude":
		relPath = filepath.Join("projects", project, result.ID+".jsonl")
	case "pi", "omp":
		clean := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
		project = "--" + clean.Replace(strings.TrimLeft(c.Source.Dir, "/\\")) + "--"
		if target.Format == "omp" {
			if home, err := os.UserHomeDir(); err == nil {
				if rel, err := filepath.Rel(home, c.Source.Dir); err == nil && filepath.IsLocal(rel) && rel != "." {
					project = "-" + clean.Replace(rel)
				}
			}
		}
		if !filepath.IsLocal(project) || strings.ContainsAny(project, "/\\\x00") {
			return result, fmt.Errorf("destination path escapes destination store root")
		}
		relPath = filepath.Join("sessions", project, now.Format("2006-01-02T15-04-05.000Z")+"_"+result.ID+".jsonl")
	case "codex":
		relPath = filepath.Join("sessions", now.Format("2006/01/02"), "rollout-"+now.Format("2006-01-02T15-04-05")+"-"+result.ID+".jsonl")
	default:
		return result, fmt.Errorf("conversion to %q is not supported", target.Format)
	}
	result.Path = filepath.Join(root, relPath)
	return result, writeFileExclusiveInRoot(root, relPath, data, 0o600)
}

func writeFileExclusiveInRoot(root, relPath string, data []byte, perm os.FileMode) error {
	if !filepath.IsLocal(relPath) || strings.ContainsRune(relPath, '\x00') {
		return fmt.Errorf("destination path escapes destination store root")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	dir := filepath.Dir(relPath)
	if dir != "." {
		if err := r.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpRel := filepath.Join(dir, ".ax-"+hex.EncodeToString(suffix[:]))
	f, err := r.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	defer r.Remove(tmpRel)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return r.Link(tmpRel, relPath)
}

func targetRoot(h config.Harness) (string, error) {
	if h.Format == "antigravity" {
		for _, store := range h.EffectiveStores() {
			if store.Xlate != "" {
				continue
			}
			if filepath.Base(store.DB) == "conversation_summaries.db" {
				return filepath.Abs(filepath.Dir(store.DB))
			}
		}
	}
	suffix := map[string]string{"claude": "/projects/*/*.jsonl", "pi": "/sessions/*/*.jsonl", "omp": "/sessions/*/*.jsonl", "codex": "/sessions/*/*/*/rollout-*.jsonl"}[h.Format]
	if suffix == "" {
		return "", fmt.Errorf("conversion to %q is not supported", h.Format)
	}
	for _, store := range h.EffectiveStores() {
		if store.Xlate != "" {
			continue
		}
		path := filepath.ToSlash(store.Glob)
		if strings.HasSuffix(path, suffix) {
			root := strings.TrimSuffix(path, suffix)
			if root != "" && !strings.ContainsAny(root, "*?[") {
				return filepath.Abs(filepath.FromSlash(root))
			}
		}
	}
	return "", fmt.Errorf("%s has no configured native destination store", h.Name)
}

func roundedNumbers(raw []byte) (int, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var data any
	if err := decoder.Decode(&data); err != nil {
		return 0, err
	}
	count := 0
	var visit func(any)
	visit = func(value any) {
		switch v := value.(type) {
		case json.Number:
			f, err := strconv.ParseFloat(v.String(), 64)
			if err != nil {
				count++
				return
			}
			if f == 0 {
				mantissa := strings.FieldsFunc(v.String(), func(r rune) bool { return r == 'e' || r == 'E' })[0]
				if strings.Trim(mantissa, "-0.") != "" {
					count++
				}
				return
			}
			original, ok := new(big.Rat).SetString(v.String())
			rounded, valid := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
			if !ok || !valid || original.Cmp(rounded) != 0 {
				count++
			}
		case []any:
			for _, item := range v {
				visit(item)
			}
		case map[string]any:
			for _, item := range v {
				visit(item)
			}
		}
	}
	visit(data)
	return count, nil
}

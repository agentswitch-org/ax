package convert

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/agentswitch-org/ax/internal/live"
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

type Conversation struct {
	// Pi and OMP share a v3 entry format. Only the Session envelope changes.
	PiEntries []json.RawMessage `json:",omitempty"`
	Source    session.Session
	Messages  []Message
	Losses    map[string]int
	Notes     map[string]int
}

type Result struct {
	ID       string         `json:"id"`
	Harness  string         `json:"harness"`
	Path     string         `json:"path"`
	Messages int            `json:"messages"`
	Losses   map[string]int `json:"losses,omitempty"`
	Notes    map[string]int `json:"notes,omitempty"`
}

var errLossDenied = errors.New("conversion would omit or change unsupported content; inspect losses and use --allow-loss to accept them")

func newConversation(source session.Session) Conversation {
	return Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
}

func normFormat(format string) string {
	norm := strings.ToLower(strings.TrimSpace(format))
	if norm == "agy" {
		return "antigravity"
	}
	return norm
}

func validRole(role string) bool {
	return role == "user" || role == "assistant" || role == "tool"
}

func validCallArgs(raw json.RawMessage) bool {
	return json.Valid(raw) && strings.HasPrefix(strings.TrimSpace(string(raw)), "{")
}

func parseDataURL(u string) (mime, data string, isData, ok bool) {
	raw, isData := strings.CutPrefix(u, "data:")
	if !isData {
		return "", "", false, false
	}
	mime, data, ok = strings.Cut(raw, ";base64,")
	return mime, data, true, ok
}

func imageDataURL(p Part) string {
	if p.URL != "" {
		return p.URL
	}
	return "data:" + p.MIME + ";base64," + p.Data
}

func (c Conversation) checkLosses(allowLoss bool) error {
	if len(c.Losses) > 0 && !allowLoss {
		return errLossDenied
	}
	return nil
}

func (c Conversation) checkOutput(target string, count int, allowLoss bool) error {
	if err := c.checkLosses(allowLoss); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("no portable messages remain for %s", target)
	}
	return nil
}

func (c Conversation) firstUserText() string {
	for _, m := range c.Messages {
		if m.Role == "user" && len(m.Parts) > 0 && m.Parts[0].Kind == "text" {
			return m.Parts[0].Text
		}
	}
	return ""
}

func (c Conversation) messageTime(m Message, now time.Time, firstAt, lastAt *time.Time) time.Time {
	at := m.Time
	if at.IsZero() {
		at = now
		c.Notes["missing message timestamp replaced with conversion time"]++
	}
	if firstAt != nil && (firstAt.IsZero() || at.Before(*firstAt)) {
		*firstAt = at
	}
	if lastAt != nil && at.After(*lastAt) {
		*lastAt = at
	}
	return at
}

func ensureDBFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		return f.Close()
	}
	if os.IsExist(err) {
		return nil
	}
	return err
}

func Load(format string, source session.Session) (Conversation, error) {
	c := newConversation(source)
	var err error
	switch format {
	case "antigravity", "agy":
		err = c.readAntigravitySteps()
	case "opencode":
		err = c.readOpenCode()
	case "grok":
		err = c.readGrok()
	case "codex", "claude", "pi", "omp":
		c, _, err = loadJSONL(format, source, "")
	default:
		return c, fmt.Errorf("conversion from %q is not supported", format)
	}
	if err != nil {
		return c, err
	}
	return c, c.validate()
}

func validateImage(p Part) error {
	if p.URL != "" {
		u, err := url.Parse(p.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || p.Data != "" {
			return fmt.Errorf("invalid image URL")
		}
	} else if data, err := base64.StdEncoding.DecodeString(p.Data); err != nil || len(data) == 0 || !strings.HasPrefix(p.MIME, "image/") {
		return fmt.Errorf("invalid base64 image")
	}
	return nil
}

func (c Conversation) validate() error {
	if len(c.Messages) == 0 {
		return fmt.Errorf("no conversation messages found")
	}
	calls, complete := map[string]string{}, map[string]bool{}
	for i := range c.Messages {
		m := &c.Messages[i]
		if !validRole(m.Role) {
			return fmt.Errorf("unsupported message role %q", m.Role)
		}
		for j := range m.Parts {
			p := &m.Parts[j]
			if p.Kind == "image" {
				if err := validateImage(*p); err != nil {
					return err
				}
			}
			if p.Kind == "call" {
				if m.Role != "assistant" || p.ID == "" || p.Name == "" || calls[p.ID] != "" || !validCallArgs(p.Arguments) {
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
	return WriteWithID(c, target, "", allowLoss)
}

// ValidSessionID checks the destination's native ID, not just path safety.
// uuid.Validate alone also accepts compact, braced and URN spellings.
func ValidSessionID(format, id string) bool {
	if format == "opencode" {
		return live.ValidOpenCodeID(id)
	}
	return len(id) == 36 && uuid.Validate(id) == nil
}

// NewSessionID allocates the ID before a writer chooses paths or related row IDs.
func NewSessionID(format string) (string, error) {
	if format == "opencode" {
		return "ses_" + rand.Text(), nil
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

// WriteWithID uses the exact planned ID or, if empty, allocates a new one.
func WriteWithID(c Conversation, target config.Harness, explicitID string, allowLoss bool) (Result, error) {
	native := len(c.PiEntries) != 0 && piFormat(target.Format)
	if native {
		// The portable projection and its conversion losses aren't used.
		c.Messages, c.Losses, c.Notes = nil, nil, nil
	}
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
	if !native {
		if err := c.validate(); err != nil {
			return result, err
		}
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
	if explicitID == "" {
		result.ID, err = NewSessionID(target.Format)
		if err != nil {
			return result, err
		}
	} else if !ValidSessionID(target.Format, explicitID) {
		return result, fmt.Errorf("invalid %s Session ID %q", target.Format, explicitID)
	} else {
		result.ID = explicitID
	}
	now := time.Now().UTC()
	switch target.Format {
	case "antigravity":
		return c.writeAntigravity(root, result, now, allowLoss)
	case "opencode":
		return c.writeOpenCode(root, result, now, allowLoss)
	case "grok":
		return c.writeGrok(root, result, now, allowLoss)
	}
	data, count, err := c.encode(target.Format, result.ID, now)
	result.Messages = count
	if err != nil {
		return result, err
	}
	if err := c.checkLosses(allowLoss); err != nil {
		return result, err
	}
	var relPath string
	switch target.Format {
	case "claude":
		project := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return '-'
		}, c.Source.Dir)
		relPath = filepath.Join("projects", project, result.ID+".jsonl")
	case "pi", "omp":
		clean := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
		project := "--" + clean.Replace(strings.TrimLeft(c.Source.Dir, "/\\")) + "--"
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
	suffix := map[string]string{
		"claude": "/projects/*/*.jsonl",
		"pi":     "/sessions/*/*.jsonl",
		"omp":    "/sessions/*/*.jsonl",
		"codex":  "/sessions/*/*/*/rollout-*.jsonl",
		"grok":   "/sessions/*/*/summary.json",
	}[h.Format]
	if suffix == "" && h.Format != "antigravity" && h.Format != "opencode" {
		return "", fmt.Errorf("conversion to %q is not supported", h.Format)
	}
	for _, store := range h.EffectiveStores() {
		if store.Xlate != "" {
			continue
		}
		switch h.Format {
		case "antigravity":
			if filepath.Base(store.DB) == "conversation_summaries.db" {
				return filepath.Abs(filepath.Dir(store.DB))
			}
		case "opencode":
			if store.DB != "" {
				return filepath.Abs(store.DB)
			}
		default:
			if root, ok := strings.CutSuffix(filepath.ToSlash(store.Glob), suffix); ok && root != "" && !strings.ContainsAny(root, "*?[") {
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

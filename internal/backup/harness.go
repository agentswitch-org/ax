package backup

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

// ExportOptions configures exporting a single session into a normalized SessionRecord.
type ExportOptions struct {
	IncludeNative bool
	IncludeMedia  bool
	MaxMediaBytes int
	NodeID        string
	Hostname      string
}

// ImportOptions configures restoring a single SessionRecord into a local harness store.
type ImportOptions struct {
	TargetHarness string            // optional override; defaults to rec.Origin.Harness
	DirOverride   string            // optional single target directory override
	RemapDirs     map[string]string // old prefix -> new prefix
	Conflict      ConflictPolicy    // skip (default), fork, or overwrite
	AllowLoss     bool              // accept canonical losses on cross-harness / non-native restore
	ForceCanon    bool              // ignore rec.Native even on same-harness restore
	DryRun        bool              // compute plan without writing to disk
	parent        *ImportResult
	guard         *overwriteGuard
}

// ImportResult reports the outcome for one restored session.
type ImportResult struct {
	OriginID   string         `json:"origin_id"`
	OriginHost string         `json:"origin_host,omitempty"`
	OriginNode string         `json:"origin_node,omitempty"`
	Harness    string         `json:"harness"`
	RestoredID string         `json:"restored_id,omitempty"`
	Status     string         `json:"status"` // "restored", "forked", "overwritten", "skipped", "would_restore", "would_fork", "would_overwrite", "error"
	UsedNative bool           `json:"used_native,omitempty"`
	Dir        string         `json:"dir,omitempty"`
	Path       string         `json:"path,omitempty"`
	Messages   int            `json:"messages,omitempty"`
	Losses     map[string]int `json:"losses,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// ExportSession extracts a normalized ax.backup.v1 SessionRecord from any
// built-in or external AX harness session without redacting or sanitizing data.
func ExportSession(cfg config.Config, h config.Harness, s session.Session, opts ExportOptions) (SessionRecord, error) {
	nodeID := opts.NodeID
	if nodeID == "" {
		nodeID = axdir.LoadOrCreateNodeID(cfg.NodeID)
	}
	hostname := opts.Hostname
	if hostname == "" {
		hostname, _ = os.Hostname()
	}

	m := meta.Load(s.ID)
	format := normalizeFormat(cmp.Or(s.Format, h.Format, s.Harness, h.Name))

	rec := SessionRecord{
		SchemaVersion: SchemaVersion,
		Origin: SessionOrigin{
			NodeID:       nodeID,
			Hostname:     hostname,
			OS:           runtime.GOOS,
			Harness:      cmp.Or(s.Harness, h.Name),
			Format:       format,
			Store:        s.Store,
			SessionID:    s.ID,
			Dir:          s.Dir,
			ParentID:     s.Parent,
			RestoredFrom: m.RestoredFrom,
		},
		Summary: s.Details,
		Created: s.Created,
		Effort:  cmp.Or(s.Effort, m.Effort),
		Meta:    m,
	}
	if rec.Summary.Harness == "" {
		rec.Summary.Harness = rec.Origin.Harness
	}
	if rec.Summary.ID == "" {
		rec.Summary.ID = s.ID
	}

	// External adapter harness (`adapter:<name>`).
	if strings.HasPrefix(format, "adapter:") {
		resp, handled, err := harness.ExportExternalSession(cfg, h, adapter.HarnessExportRequest{
			ID:            s.ID,
			File:          s.File,
			Database:      s.Database,
			IncludeNative: opts.IncludeNative,
		})
		if err != nil {
			return SessionRecord{}, fmt.Errorf("external adapter export %s/%s: %w", h.Name, s.ID, err)
		}
		if !handled {
			return SessionRecord{}, fmt.Errorf("external harness adapter %q does not advertise capability %q", h.Name, adapter.CapExport)
		}
		rec.Messages = fromAdapterMessages(resp.Messages)
		if resp.Dir != "" && rec.Origin.Dir == "" {
			rec.Origin.Dir = resp.Dir
			rec.Summary.Dir = resp.Dir
		}
		if resp.Title != "" && rec.Summary.Title == "" {
			rec.Summary.Title = resp.Title
		}
		if resp.Model != "" && rec.Summary.Model == "" {
			rec.Summary.Model = resp.Model
		}
		if !resp.Created.IsZero() && rec.Created.IsZero() {
			rec.Created = resp.Created
		}
		if !resp.Last.IsZero() && rec.Summary.Last.IsZero() {
			rec.Summary.Last = resp.Last
		}
		if opts.IncludeNative && resp.Native != nil {
			rec.Native = fromAdapterNative(resp.Native)
		}
	} else if format == "opencode" {
		db, err := openSQLite(s.Database, "ro")
		if err != nil {
			return SessionRecord{}, err
		}
		defer db.Close()
		tx, err := db.Begin()
		if err != nil {
			return SessionRecord{}, err
		}
		defer tx.Rollback()
		conv, err := convert.ReadOpenCodeSnapshot(tx, s)
		if err != nil {
			return SessionRecord{}, err
		}
		rec.Messages, rec.Losses = fromConvertMessages(conv.Messages), conv.Losses
		if opts.IncludeNative {
			rec.Native, err = captureOpenCodeRows(tx, conv.Source)
			if err != nil {
				return SessionRecord{}, err
			}
		}
	} else {
		// Built-in harness: export canonical messages without sanitization.
		conv, err := convert.LoadForBackup(format, s)
		if err != nil {
			return SessionRecord{}, fmt.Errorf("export canonical %s/%s: %w", format, s.ID, err)
		}
		rec.Messages = fromConvertMessages(conv.Messages)
		rec.Losses = conv.Losses
		if opts.IncludeNative {
			native, err := captureNative(format, s)
			if err != nil {
				return SessionRecord{}, fmt.Errorf("export native %s/%s: %w", format, s.ID, err)
			}
			rec.Native = native
		}
	}

	if !opts.IncludeMedia {
		maxBytes := opts.MaxMediaBytes
		if maxBytes <= 0 {
			maxBytes = DefaultMaxMediaBytes
		}
		ApplyMediaLimit(&rec, maxBytes)
	}
	if err := requireChildNative(rec); err != nil {
		return SessionRecord{}, err
	}
	return rec, nil
}

// ImportSession restores a single SessionRecord into a local harness store.
func ImportSession(cfg config.Config, rec SessionRecord, existing []session.Session, opts ImportOptions) ImportResult {
	res := ImportResult{
		OriginID:   rec.Origin.SessionID,
		OriginHost: rec.Origin.Hostname,
		OriginNode: rec.Origin.NodeID,
	}

	fail := func(err error) ImportResult {
		res.Status, res.Error = "error", err.Error()
		return res
	}
	conflict, err := ParseConflictPolicy(string(opts.Conflict))
	if err != nil {
		return fail(err)
	}
	targetName := cmp.Or(strings.TrimSpace(opts.TargetHarness), rec.Origin.Harness)
	targetH, ok := findHarness(cfg, targetName)
	if !ok {
		return fail(fmt.Errorf("target harness %q is not configured on this host", targetName))
	}
	res.Harness = targetH.Name
	targetFormat := normalizeFormat(cmp.Or(targetH.Format, targetH.Name))
	targetH.Format = targetFormat
	targetDir := resolveTargetDir(rec.Origin.Dir, opts.DirOverride, opts.RemapDirs)
	if !filepath.IsAbs(targetDir) || strings.ContainsRune(targetDir, 0) {
		return fail(fmt.Errorf("incompatible working directory %q; specify --remap-dir or --dir", rec.Origin.Dir))
	}
	res.Dir = targetDir
	sameHarness := normalizeFormat(rec.Origin.Format) == targetFormat
	useNative := sameHarness && !opts.ForceCanon && rec.Native != nil && normalizeFormat(rec.Native.Format) == targetFormat
	targetID := rec.Origin.SessionID
	if err := axdir.ValidateSessionID(targetID); err != nil {
		return fail(err)
	}
	if (targetFormat == "grok" || targetFormat == "antigravity") && uuid.Validate(targetID) != nil {
		targetID = uuid.NewString()
	}
	external := strings.HasPrefix(targetFormat, "adapter:")
	if !external {
		var label string
		if sameHarness && opts.TargetHarness == "" {
			label = rec.Origin.Store
		}
		targetH, err = destinationStore(targetH, label)
		if err != nil {
			return fail(err)
		}
	}
	var owner *session.Session
	plannedStatus := "restored"
	for i := range existing {
		ex := &existing[i]
		if ex.ID != targetID || ex.Host != "" {
			continue
		}
		switch conflict {
		case ConflictSkip:
			res.RestoredID, res.Status = ex.ID, "skipped"
			if !external && ex.Harness == targetH.Name && ownsSession(targetH, *ex) {
				res.Path = cmp.Or(ex.File, ex.Database)
			}
			return res
		case ConflictFork:
			targetID, plannedStatus = uuid.NewString(), "forked"
		case ConflictOverwrite:
			if owner != nil || external || ex.Harness != targetH.Name || normalizeFormat(cmp.Or(ex.Format, ex.Harness)) != targetFormat || !ownsSession(targetH, *ex) {
				return fail(fmt.Errorf("cannot overwrite %s: ambiguous or different harness/store owner", targetID))
			}
			if opts.guard == nil {
				opts.guard = &overwriteGuard{cfg: &cfg, indexed: existing}
			}
			if err := opts.guard.check(targetH, ex, false); err != nil {
				return fail(err)
			}
			owner, plannedStatus = ex, "overwritten"
		}
	}
	res.RestoredID, res.UsedNative, res.Messages = targetID, useNative, len(rec.Messages)
	res.Status = plannedStatus
	if opts.DryRun {
		res.Status = map[string]string{"restored": "would_restore", "forked": "would_fork", "overwritten": "would_overwrite"}[plannedStatus]
	}
	if owner != nil && len(rec.Messages) == 0 {
		return fail(fmt.Errorf("cannot overwrite a Session with an empty conversation"))
	}
	if linkedChild(rec.Origin.Format, rec.Summary.Subagent) && (!useNative || opts.parent == nil || opts.parent.Path == "" || opts.parent.Harness != targetH.Name) {
		return fail(fmt.Errorf("restore child %s with its native parent Session", rec.Origin.SessionID))
	}
	if external {
		if !useNative {
			res.Losses = canonicalLosses(rec)
			if len(res.Losses) > 0 && !opts.AllowLoss {
				return fail(fmt.Errorf("canonical restore would omit content; inspect losses and use --allow-loss to accept them"))
			}
		}
		if opts.DryRun {
			return res
		}
		impReq := adapter.HarnessImportRequest{
			ID:         targetID,
			Dir:        targetDir,
			Title:      cmp.Or(rec.Meta.Name, rec.Summary.Title),
			Model:      rec.Summary.Model,
			Created:    rec.Created,
			Last:       rec.Summary.Last,
			Messages:   toAdapterMessages(rec.Messages),
			OnConflict: string(conflict),
		}
		if useNative {
			impReq.Native = toAdapterNative(rec.Native)
		}
		impResp, handled, err := harness.ImportExternalSession(cfg, targetH, impReq)
		if err != nil {
			res.Status = "error"
			res.Error = err.Error()
			return res
		}
		if !handled {
			res.Status = "error"
			res.Error = fmt.Sprintf("external harness adapter %q does not advertise capability %q", targetH.Name, adapter.CapImport)
			return res
		}
		res.RestoredID = cmp.Or(impResp.ID, targetID)
		res.Path = cmp.Or(impResp.Path, impResp.Database)
		res.Messages = impResp.Messages
		res.UsedNative = impResp.UsedNative
		res.Status = plannedStatus
		if err := saveRestoredMeta(res.RestoredID, rec); err != nil {
			return fail(err)
		}
		return res
	}
	if err := restoreBuiltin(targetH, rec, owner, opts, &res); err != nil {
		return fail(err)
	}
	return res
}

func saveRestoredMeta(targetID string, rec SessionRecord) error {
	m := rec.Meta
	if m.Name == "" && rec.Summary.Name != "" {
		m.Name = rec.Summary.Name
	}
	if m.Group == "" && rec.Summary.Group != "" {
		m.Group = rec.Summary.Group
	}
	if m.Effort == "" && rec.Effort != "" {
		m.Effort = rec.Effort
	}
	if len(m.Labels) == 0 && len(rec.Summary.Labels) > 0 {
		m.Labels = slices.Clone(rec.Summary.Labels)
	}
	if !m.Archived && rec.Summary.Archived {
		m.Archived = true
		m.ArchivedAt = rec.Summary.ArchivedAt
	}
	originHost := cmp.Or(rec.Origin.Hostname, rec.Origin.NodeID, "backup")
	m.RestoredFrom = fmt.Sprintf("%s/%s/%s", originHost, rec.Origin.Harness, rec.Origin.SessionID)
	m.Updated = time.Now().UTC()
	return meta.Save(targetID, m)
}

func normalizeFormat(f string) string {
	f = strings.ToLower(strings.TrimSpace(f))
	if f == "agy" {
		return "antigravity"
	}
	return f
}

func findHarness(cfg config.Config, name string) (config.Harness, bool) {
	wantName := strings.TrimSpace(name)
	for _, h := range cfg.Harnesses {
		if wantName != "" && strings.EqualFold(h.Name, wantName) {
			return h, true
		}
	}
	return config.Harness{}, false
}

// ResolveTargetDir applies --dir override or --remap-dir prefix rules cleanly
// across POSIX and Windows path separators.
func resolveTargetDir(orig, override string, remaps map[string]string) string {
	if strings.TrimSpace(override) != "" {
		abs, err := filepath.Abs(config.ExpandHome(strings.TrimSpace(override)))
		if err == nil {
			return abs
		}
		return strings.TrimSpace(override)
	}
	// Apply longest matching prefix from remaps.
	normOrig := strings.ReplaceAll(orig, "\\", "/")
	bestOld, bestNew := "", ""
	for oldP, newP := range remaps {
		oldNorm := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(oldP), "\\", "/"), "/")
		if oldNorm == "" {
			continue
		}
		if normOrig == oldNorm || strings.HasPrefix(normOrig, oldNorm+"/") {
			if len(oldNorm) > len(bestOld) {
				bestOld = oldNorm
				bestNew = strings.TrimRight(config.ExpandHome(strings.TrimSpace(newP)), "/\\")
			}
		}
	}
	if bestOld != "" {
		rest := strings.TrimPrefix(normOrig, bestOld)
		joined := bestNew + rest
		return filepath.FromSlash(joined)
	}
	return orig
}

func fromConvertMessages(in []convert.Message) []Message {
	out := make([]Message, 0, len(in))
	for _, m := range in {
		parts := make([]Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			parts = append(parts, Part{
				Kind:      p.Kind,
				Text:      p.Text,
				ID:        p.ID,
				Name:      p.Name,
				Arguments: append(json.RawMessage(nil), p.Arguments...),
				MIME:      p.MIME,
				Data:      p.Data,
				URL:       p.URL,
				Custom:    p.Custom,
				Namespace: p.Namespace,
			})
		}
		out = append(out, Message{
			Role:   m.Role,
			Model:  m.Model,
			Time:   m.Time,
			CallID: m.CallID,
			Tool:   m.Tool,
			Error:  m.Error,
			Parts:  parts,
		})
	}
	return out
}

func canonicalLosses(rec SessionRecord) map[string]int {
	losses := make(map[string]int, len(rec.Losses))
	for k, n := range rec.Losses {
		losses[k] = n
	}
	if len(rec.OmittedMedia) > 0 {
		losses["media omitted at backup"] = len(rec.OmittedMedia)
	}
	return losses
}

func toConvertConversation(rec SessionRecord, targetDir string) convert.Conversation {
	src := session.Session{
		Details: rec.Summary,
		Format:  rec.Origin.Format,
		Created: rec.Created,
		Effort:  rec.Effort,
	}
	src.ID = rec.Origin.SessionID
	src.Dir = targetDir
	if rec.Meta.Name != "" {
		src.Name = rec.Meta.Name
	}
	msgs := make([]convert.Message, 0, len(rec.Messages))
	losses := canonicalLosses(rec)
	for _, m := range rec.Messages {
		parts := make([]convert.Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			if p.Kind != "text" && p.Kind != "image" && p.Kind != "call" {
				losses["unsupported part: "+p.Kind]++
				continue
			}
			parts = append(parts, convert.Part{
				Kind:      p.Kind,
				Text:      p.Text,
				ID:        p.ID,
				Name:      p.Name,
				Arguments: append(json.RawMessage(nil), p.Arguments...),
				MIME:      p.MIME,
				Data:      p.Data,
				URL:       p.URL,
				Custom:    p.Custom,
				Namespace: p.Namespace,
			})
		}
		msgs = append(msgs, convert.Message{
			Role:   m.Role,
			Model:  m.Model,
			Time:   m.Time,
			CallID: m.CallID,
			Tool:   m.Tool,
			Error:  m.Error,
			Parts:  parts,
		})
	}
	return convert.Conversation{
		Source:   src,
		Messages: msgs,
		Losses:   losses,
		Notes:    map[string]int{},
	}
}

// sanitizeCanonicalForWrite ensures paired tool calls and valid roles before
// invoking convert.WriteWithID (so backups captured mid-turn still restore
// cleanly when converted canonically).
func sanitizeCanonicalForWrite(c *convert.Conversation) {
	callIdx := map[string]int{}
	matched := map[string]bool{}
	seenRes := map[string]bool{}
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
			if ci, ok := callIdx[m.CallID]; ok && ci < i && !seenRes[m.CallID] {
				matched[m.CallID] = true
				seenRes[m.CallID] = true
			}
		}
	}

	emittedCall := map[string]bool{}
	emittedRes := map[string]bool{}
	cleaned := make([]convert.Message, 0, len(c.Messages))
	for _, m := range c.Messages {
		if m.Role != "user" && m.Role != "assistant" && m.Role != "tool" {
			c.Losses["unsupported role: "+m.Role]++
			continue
		}
		if m.Role == "tool" {
			if m.CallID == "" || !matched[m.CallID] || emittedRes[m.CallID] {
				c.Losses["unmatched tool result"]++
				continue
			}
			emittedRes[m.CallID] = true
		}
		parts := make([]convert.Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			if p.Kind == "call" {
				if m.Role != "assistant" || !matched[p.ID] || emittedCall[p.ID] {
					c.Losses["unmatched tool call"]++
					continue
				}
				emittedCall[p.ID] = true
			}
			parts = append(parts, p)
		}
		if m.Role != "tool" && len(parts) == 0 {
			continue
		}
		m.Parts = parts
		cleaned = append(cleaned, m)
	}
	c.Messages = cleaned
}

func fromAdapterMessages(in []adapter.BackupMessage) []Message {
	out := make([]Message, 0, len(in))
	for _, m := range in {
		parts := make([]Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			parts = append(parts, Part{
				Kind:      p.Kind,
				Text:      p.Text,
				ID:        p.ID,
				Name:      p.Name,
				Arguments: append(json.RawMessage(nil), p.Arguments...),
				MIME:      p.MIME,
				Data:      p.Data,
				URL:       p.URL,
				Custom:    p.Custom,
				Namespace: p.Namespace,
			})
		}
		var tok *Tokens
		if m.Tokens != nil {
			tok = &Tokens{
				In:         m.Tokens.In,
				Out:        m.Tokens.Out,
				CacheRead:  m.Tokens.CacheRead,
				CacheWrite: m.Tokens.CacheWrite,
			}
		}
		out = append(out, Message{
			Role:   m.Role,
			Model:  m.Model,
			Time:   m.Time,
			CallID: m.CallID,
			Tool:   m.Tool,
			Error:  m.Error,
			Tokens: tok,
			Parts:  parts,
		})
	}
	return out
}

func toAdapterMessages(in []Message) []adapter.BackupMessage {
	out := make([]adapter.BackupMessage, 0, len(in))
	for _, m := range in {
		parts := make([]adapter.BackupPart, 0, len(m.Parts))
		for _, p := range m.Parts {
			parts = append(parts, adapter.BackupPart{
				Kind:      p.Kind,
				Text:      p.Text,
				ID:        p.ID,
				Name:      p.Name,
				Arguments: append(json.RawMessage(nil), p.Arguments...),
				MIME:      p.MIME,
				Data:      p.Data,
				URL:       p.URL,
				Custom:    p.Custom,
				Namespace: p.Namespace,
			})
		}
		var tok *adapter.BackupTokens
		if m.Tokens != nil {
			tok = &adapter.BackupTokens{
				In:         m.Tokens.In,
				Out:        m.Tokens.Out,
				CacheRead:  m.Tokens.CacheRead,
				CacheWrite: m.Tokens.CacheWrite,
			}
		}
		out = append(out, adapter.BackupMessage{
			Role:   m.Role,
			Model:  m.Model,
			Time:   m.Time,
			CallID: m.CallID,
			Tool:   m.Tool,
			Error:  m.Error,
			Tokens: tok,
			Parts:  parts,
		})
	}
	return out
}

func fromAdapterNative(n *adapter.BackupNative) *NativePayload {
	if n == nil {
		return nil
	}
	files := make([]NativeFile, 0, len(n.Files))
	for _, f := range n.Files {
		files = append(files, NativeFile{Path: f.Path, ContentBase64: f.ContentBase64})
	}
	return &NativePayload{
		Format:   n.Format,
		Version:  n.Version,
		Encoding: cmp.Or(n.Encoding, "external"),
		Files:    files,
		Data:     append(json.RawMessage(nil), n.Data...),
	}
}

func toAdapterNative(n *NativePayload) *adapter.BackupNative {
	if n == nil {
		return nil
	}
	files := make([]adapter.BackupNativeFile, 0, len(n.Files))
	for _, f := range n.Files {
		files = append(files, adapter.BackupNativeFile{Path: f.Path, ContentBase64: f.ContentBase64})
	}
	return &adapter.BackupNative{
		Format:   n.Format,
		Version:  n.Version,
		Encoding: n.Encoding,
		Files:    files,
		Data:     append(json.RawMessage(nil), n.Data...),
	}
}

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
	} else {
		// Built-in harness: export canonical messages without sanitization.
		conv, err := convert.LoadForBackup(format, s)
		if err != nil {
			return SessionRecord{}, fmt.Errorf("export canonical %s/%s: %w", format, s.ID, err)
		}
		rec.Messages = fromConvertMessages(conv.Messages)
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
	return rec, nil
}

// ImportSession restores a single SessionRecord into a local harness store.
func ImportSession(cfg config.Config, rec SessionRecord, existing []session.Session, opts ImportOptions) ImportResult {
	res := ImportResult{
		OriginID:   rec.Origin.SessionID,
		OriginHost: rec.Origin.Hostname,
		OriginNode: rec.Origin.NodeID,
	}

	conflict := opts.Conflict
	if conflict == "" {
		conflict = ConflictSkip
	}

	targetName := cmp.Or(strings.TrimSpace(opts.TargetHarness), rec.Origin.Harness)
	targetH, ok := findHarness(cfg, targetName, rec.Origin.Format)
	if !ok {
		res.Harness = targetName
		res.Status = "error"
		res.Error = fmt.Sprintf("target harness %q is not configured on this host", targetName)
		return res
	}
	res.Harness = targetH.Name
	targetFormat := normalizeFormat(cmp.Or(targetH.Format, targetH.Name))

	targetDir := resolveTargetDir(rec.Origin.Dir, opts.DirOverride, opts.RemapDirs)
	res.Dir = targetDir

	sameHarness := normalizeFormat(rec.Origin.Format) == targetFormat
	useNative := sameHarness && !opts.ForceCanon && rec.Native != nil && normalizeFormat(rec.Native.Format) == targetFormat

	// Check for an existing local session with the same ID (AX keys sessions and
	// metadata globally by ID, so cross-harness ID collisions must also honor
	// the conflict policy).
	var existingMatch *session.Session
	for i := range existing {
		ex := &existing[i]
		if ex.ID == rec.Origin.SessionID {
			existingMatch = ex
			break
		}
	}

	targetID := rec.Origin.SessionID
	if targetID == "" {
		targetID = uuid.NewString()
	}
	// Grok and Antigravity require valid UUID session IDs; generate one on cross-harness restore if needed.
	if (targetFormat == "grok" || targetFormat == "antigravity") && uuid.Validate(targetID) != nil {
		targetID = uuid.NewString()
	}

	plannedStatus := "restored"
	if existingMatch != nil {
		switch conflict {
		case ConflictSkip:
			res.RestoredID = existingMatch.ID
			res.Status = "skipped"
			res.Path = cmp.Or(existingMatch.File, existingMatch.Database)
			return res
		case ConflictFork:
			targetID = uuid.NewString()
			plannedStatus = "forked"
		case ConflictOverwrite:
			plannedStatus = "overwritten"
		}
	}
	res.RestoredID = targetID
	res.UsedNative = useNative

	if opts.DryRun {
		res.Status = "would_" + strings.TrimSuffix(plannedStatus, "ed")
		switch plannedStatus {
		case "restored":
			res.Status = "would_restore"
		case "forked":
			res.Status = "would_fork"
		case "overwritten":
			res.Status = "would_overwrite"
		}
		res.Messages = len(rec.Messages)
		return res
	}

	// External adapter harness (`adapter:<name>`).
	if strings.HasPrefix(targetFormat, "adapter:") {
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
		saveRestoredMeta(res.RestoredID, rec)
		return res
	}

	// Remove existing native session on explicit overwrite.
	if existingMatch != nil && conflict == ConflictOverwrite {
		exFormat := normalizeFormat(cmp.Or(existingMatch.Format, existingMatch.Harness))
		exHarness, ok := findHarness(cfg, existingMatch.Harness, exFormat)
		if !ok {
			exHarness = targetH
		}
		if err := removeExistingSession(exFormat, exHarness, *existingMatch); err != nil {
			res.Status = "error"
			res.Error = fmt.Sprintf("overwrite cleanup failed: %v", err)
			return res
		}
	}

	// Same-harness lossless native restore.
	if useNative {
		outPath, err := restoreNative(targetFormat, targetH, rec, targetID, targetDir)
		if err != nil {
			res.Status = "error"
			res.Error = fmt.Sprintf("native restore %s/%s: %v", targetFormat, targetID, err)
			return res
		}
		res.Path = outPath
		res.Messages = len(rec.Messages)
		res.Status = plannedStatus
		saveRestoredMeta(targetID, rec)
		return res
	}

	// Canonical restore via convert.WriteWithID (works for same-harness --no-native AND cross-harness!).
	conv := toConvertConversation(rec, targetDir)
	sanitizeCanonicalForWrite(&conv)
	allowLoss := opts.AllowLoss || !sameHarness
	if !opts.AllowLoss && sameHarness {
		// Canonical-only restore of the same harness explicitly accepts minor
		// harness representation differences (e.g. Codex tool error flag).
		allowLoss = true
	}
	wres, err := convert.WriteWithID(conv, targetH, targetID, allowLoss)
	if err != nil {
		res.Status = "error"
		res.Error = fmt.Sprintf("canonical restore to %s: %v", targetH.Name, err)
		return res
	}
	res.RestoredID = wres.ID
	res.Path = wres.Path
	res.Messages = wres.Messages
	if len(wres.Losses) > 0 {
		res.Losses = wres.Losses
	}
	res.Status = plannedStatus
	saveRestoredMeta(wres.ID, rec)
	return res
}

func saveRestoredMeta(targetID string, rec SessionRecord) {
	if axdir.ValidateSessionID(targetID) != nil {
		return
	}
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
	_ = meta.Save(targetID, m)
}

func normalizeFormat(f string) string {
	f = strings.ToLower(strings.TrimSpace(f))
	if f == "agy" {
		return "antigravity"
	}
	return f
}

func findHarness(cfg config.Config, name, format string) (config.Harness, bool) {
	wantName := strings.ToLower(strings.TrimSpace(name))
	wantFmt := normalizeFormat(format)
	for _, h := range cfg.Harnesses {
		if wantName != "" && strings.EqualFold(h.Name, wantName) {
			return h, true
		}
	}
	for _, h := range cfg.Harnesses {
		if wantFmt != "" && normalizeFormat(cmp.Or(h.Format, h.Name)) == wantFmt {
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
	if orig == "" {
		if wd, err := os.Getwd(); err == nil {
			return wd
		}
		return orig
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
	if !filepath.IsAbs(orig) {
		if wd, err := os.Getwd(); err == nil {
			return wd
		}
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
	for _, m := range rec.Messages {
		parts := make([]convert.Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			if p.Kind == "thinking" {
				// Portable convert.Write accepts text/call/image; omit thinking only during portable write.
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
		Losses:   map[string]int{},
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
			continue
		}
		if m.Role == "tool" {
			if m.CallID == "" || !matched[m.CallID] || emittedRes[m.CallID] {
				continue
			}
			emittedRes[m.CallID] = true
		}
		parts := make([]convert.Part, 0, len(m.Parts))
		for _, p := range m.Parts {
			if p.Kind == "call" {
				if m.Role != "assistant" || !matched[p.ID] || emittedCall[p.ID] {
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

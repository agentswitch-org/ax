package backup

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func linkedChild(format string, sub bool) bool {
	return sub && (format == "pi" || format == "omp" || format == "grok")
}

// A portable conversation cannot reconstruct a provider's child layout.
func requireChildNative(rec SessionRecord) error {
	if !linkedChild(rec.Origin.Format, rec.Summary.Subagent) {
		return nil
	}
	if rec.Native == nil || rec.Native.Format != rec.Origin.Format || len(rec.Native.Files) == 0 {
		return fmt.Errorf("child %s requires native files; enable native backup and use --include-media for oversized attachments", rec.Origin.SessionID)
	}
	return nil
}

func sessionKey(harness, id string) string { return harness + "\x00" + id }

// Parents must be planned before children so a fork uses the new parent path
// and ID. Reject orphan selections before publishing any part of the batch.
func orderFamilies(rows []SessionSummary) ([]SessionSummary, error) {
	byID := make(map[string]int, len(rows))
	for i, s := range rows {
		k := sessionKey(s.Harness, s.SessionID)
		if _, ok := byID[k]; ok {
			byID[k] = -1
		} else {
			byID[k] = i
		}
	}
	state := make([]byte, len(rows))
	out := make([]SessionSummary, 0, len(rows))
	var visit func(int) error
	visit = func(i int) error {
		s := rows[i]
		switch state[i] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("cyclic parent of %s", s.SessionID)
		}
		state[i] = 1
		if linkedChild(s.Format, s.Subagent) {
			pi, ok := byID[sessionKey(s.Harness, s.Parent)]
			if !ok || pi < 0 || s.Parent == "" {
				return fmt.Errorf("restore child %s together with its parent %s", s.SessionID, s.Parent)
			}
			if err := visit(pi); err != nil {
				return err
			}
		}
		state[i] = 2
		out = append(out, s)
		return nil
	}
	for i := range rows {
		if err := visit(i); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Grok keeps the ownership proof in the parent's directory. Carry it with
// the child so a parent-only restore cannot create a dangling relationship.
func grokRelationship(parent session.Session, childID string) (NativeFile, error) {
	if parent.File == "" {
		return NativeFile{}, fmt.Errorf("missing Grok parent of %s", childID)
	}
	dir := filepath.Join(filepath.Dir(parent.File), "subagents")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return NativeFile{}, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rel := filepath.Join(e.Name(), "meta.json")
		raw, err := os.ReadFile(filepath.Join(dir, rel))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return NativeFile{}, err
		}
		var link struct {
			Parent string `json:"parent_session_id"`
			Child  string `json:"child_session_id"`
		}
		if json.Unmarshal(raw, &link) == nil && link.Parent == parent.ID && link.Child == childID {
			return encodeNativeFile("subagents/"+filepath.ToSlash(rel), raw), nil
		}
	}
	return NativeFile{}, fmt.Errorf("missing Grok parent record for %s", childID)
}

func patchJSONMap(raw []byte, fields map[string]string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("invalid JSON object")
	}
	for k, v := range fields {
		obj[k], _ = json.Marshal(v)
	}
	return json.Marshal(obj)
}

func stageChild(h config.Harness, rec SessionRecord, parent *ImportResult, res *ImportResult, root, stage string) error {
	rel, err := filepath.Rel(root, parent.Path)
	if err != nil || !filepath.IsLocal(rel) || parent.Status == "error" {
		return fmt.Errorf("unavailable parent %s", rec.Origin.ParentID)
	}
	if h.Format == "grok" {
		childRel, err := filepath.Rel(root, res.Path)
		if err != nil || !filepath.IsLocal(childRel) {
			return fmt.Errorf("invalid Grok child path")
		}
		summaryPath := filepath.Join(stage, childRel)
		raw, err := os.ReadFile(summaryPath)
		if err != nil {
			return err
		}
		if raw, err = patchJSONMap(raw, map[string]string{"parent_session_id": parent.RestoredID}); err != nil {
			return err
		}
		if err := os.WriteFile(summaryPath, raw, 0600); err != nil {
			return err
		}
		for _, nf := range rec.Native.Files {
			parts := strings.Split(nf.Path, "/")
			if len(parts) != 3 || parts[0] != "subagents" || parts[2] != "meta.json" {
				continue
			}
			name := parts[1]
			if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." || strings.ContainsAny(name, `\:`) {
				return fmt.Errorf("invalid Grok link path")
			}
			raw, err := base64.StdEncoding.DecodeString(nf.ContentBase64)
			if err != nil {
				return err
			}
			if raw, err = patchJSONMap(raw, map[string]string{"parent_session_id": parent.RestoredID, "child_session_id": res.RestoredID}); err != nil {
				return fmt.Errorf("invalid Grok link")
			}
			if res.RestoredID != rec.Origin.SessionID {
				name = res.RestoredID
			}
			dir := filepath.Join(stage, filepath.Dir(rel), "subagents", name)
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0600)
		}
		return fmt.Errorf("missing Grok child relationship")
	}
	name := rec.Native.Files[0].Path
	if !filepath.IsLocal(filepath.FromSlash(name)) || strings.ContainsAny(name, `\:`) {
		return fmt.Errorf("invalid child path %q", name)
	}
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid child path %q", name)
		}
	}
	if h.Format == "omp" {
		if len(parts) != 1 || !strings.HasSuffix(name, ".jsonl") {
			return fmt.Errorf("invalid OMP child path")
		}
		if res.RestoredID != rec.Origin.SessionID {
			name = res.RestoredID + ".jsonl"
		}
	} else {
		if len(parts) != 3 || !strings.HasPrefix(parts[1], "run-") || parts[2] != "session.jsonl" {
			return fmt.Errorf("invalid Pi child path")
		}
		if n, e := strconv.Atoi(strings.TrimPrefix(parts[1], "run-")); e != nil || n < 0 {
			return fmt.Errorf("invalid Pi child run")
		}
		if res.RestoredID != rec.Origin.SessionID && parent.RestoredID == rec.Origin.ParentID {
			parts[0] = res.RestoredID
			name = strings.Join(parts, "/")
		}
	}
	res.Path = filepath.Join(strings.TrimSuffix(parent.Path, ".jsonl"), filepath.FromSlash(name))
	return nil
}

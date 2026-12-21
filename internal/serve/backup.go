package serve

import (
	"net/http"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
)

func (s *Server) backupConfig() (config.Config, error) {
	if s.loadConfig != nil {
		return s.loadConfig()
	}
	return config.Load()
}

func (s *Server) handleBackupLocations(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.backupConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	locs := cfg.Backups
	if locs == nil {
		locs = []config.BackupLocation{}
	}
	harnesses := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		harnesses = append(harnesses, h.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"locations": locs,
		"harnesses": harnesses,
	})
}

func (s *Server) handleBackupList(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.backupConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	host := strings.TrimSpace(q.Get("host"))
	merged := q.Get("merged") == "1" || strings.EqualFold(q.Get("merged"), "true")

	if merged {
		rows, loc, err := backup.InspectMerged(r.Context(), cfg, from, backup.FilterOptions{
			Host:    host,
			Harness: strings.TrimSpace(q.Get("harness")),
			Dir:     strings.TrimSpace(q.Get("dir")),
			Query:   strings.TrimSpace(q.Get("query")),
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if rows == nil {
			rows = []backup.MergedSession{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"location": loc,
			"merged":   true,
			"sessions": rows,
		})
		return
	}

	fast := q.Get("fast") == "1" || strings.EqualFold(q.Get("fast"), "true")
	entries, loc, err := backup.List(r.Context(), cfg, from, host, time.Time{}, !fast)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if entries == nil {
		entries = []backup.BackupEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"location": loc,
		"merged":   false,
		"backups":  entries,
	})
}

func (s *Server) handleBackupInspect(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.backupConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	archive := strings.TrimSpace(q.Get("archive"))
	if archive == "" {
		writeError(w, http.StatusBadRequest, "archive query parameter is required")
		return
	}
	sessionID := strings.TrimSpace(q.Get("session"))
	if sessionID != "" {
		rec, m, err := backup.ReadSessionRecord(r.Context(), cfg, archive, from, sessionID, nil)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Never return raw native bytes in lightweight browser preview payload.
		hasNative := rec.Native != nil
		rec.Native = nil
		writeJSON(w, http.StatusOK, map[string]any{
			"backup_id":  m.BackupID,
			"has_native": hasNative,
			"session":    rec,
		})
		return
	}

	m, info, err := backup.Inspect(r.Context(), cfg, archive, from, backup.FilterOptions{
		Harness: strings.TrimSpace(q.Get("harness")),
		Dir:     strings.TrimSpace(q.Get("dir")),
		Query:   strings.TrimSpace(q.Get("query")),
	}, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":   info,
		"manifest": m,
	})
}

func (s *Server) handleBackupCreate(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.backupConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var req struct {
		Target          string   `json:"target"`
		ChangedOnly     bool     `json:"changed_only"`
		Sessions        []string `json:"sessions"`
		Harnesses       []string `json:"harnesses"`
		DirGlob         string   `json:"dir_glob"`
		ExcludeArchived bool     `json:"exclude_archived"`
		NoNative        bool     `json:"no_native"`
		IncludeMedia    bool     `json:"include_media"`
		MaxMediaBytes   int      `json:"max_media_bytes"`
	}
	if err := s.decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Target) == "-" {
		writeError(w, http.StatusBadRequest, "stdio target '-' is not supported over HTTP")
		return
	}
	res, err := backup.Create(r.Context(), cfg, backup.CreateOptions{
		Target:          req.Target,
		ChangedOnly:     req.ChangedOnly,
		Sessions:        req.Sessions,
		Harnesses:       req.Harnesses,
		DirGlob:         req.DirGlob,
		ExcludeArchived: req.ExcludeArchived,
		NoNative:        req.NoNative,
		IncludeMedia:    req.IncludeMedia,
		MaxMediaBytes:   req.MaxMediaBytes,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.backupConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var req struct {
		From          string            `json:"from"`
		Archive       string            `json:"archive"`
		All           bool              `json:"all"`
		Sessions      []string          `json:"sessions"`
		Harness       string            `json:"harness"`
		DirFilter     string            `json:"dir_filter"`
		Query         string            `json:"query"`
		TargetHarness string            `json:"to_harness"`
		DirOverride   string            `json:"dir"`
		RemapDirs     map[string]string `json:"remap_dirs"`
		OnConflict    string            `json:"on_conflict"`
		ForceCanon    bool              `json:"force_canonical"`
		AllowLoss     bool              `json:"allow_loss"`
		DryRun        bool              `json:"dry_run"`
	}
	if err := s.decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Archive) == "" || strings.TrimSpace(req.Archive) == "-" {
		writeError(w, http.StatusBadRequest, "valid backup archive name or URI is required")
		return
	}
	policy, err := backup.ParseConflictPolicy(req.OnConflict)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := backup.Restore(r.Context(), cfg, backup.RestoreOptions{
		From:       req.From,
		ArchiveRef: req.Archive,
		All:        req.All,
		Filter: backup.FilterOptions{
			Sessions: req.Sessions,
			Harness:  req.Harness,
			Dir:      req.DirFilter,
			Query:    req.Query,
		},
		TargetHarness: req.TargetHarness,
		DirOverride:   req.DirOverride,
		RemapDirs:     req.RemapDirs,
		Conflict:      policy,
		ForceCanon:    req.ForceCanon,
		AllowLoss:     req.AllowLoss,
		DryRun:        req.DryRun,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupVerify(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.backupConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var req struct {
		From    string `json:"from"`
		Archive string `json:"archive"`
	}
	if err := s.decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Archive) == "" || strings.TrimSpace(req.Archive) == "-" {
		writeError(w, http.StatusBadRequest, "valid backup archive name or URI is required")
		return
	}
	vr, info, err := backup.Verify(r.Context(), cfg, req.Archive, req.From, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": info,
		"verify": vr,
	})
}

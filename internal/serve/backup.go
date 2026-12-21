package serve

import (
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
)

func (s *Server) backupConfig(w http.ResponseWriter) (config.Config, bool) {
	load := s.loadConfig
	if load == nil {
		load = s.svc.LocalConfig
	}
	cfg, err := load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot load backup configuration")
		return config.Config{}, false
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		writeError(w, http.StatusForbidden, "local backups are disabled on stateless gateways")
		return config.Config{}, false
	}
	return cfg, true
}

func configuredBackup(cfg config.Config, name string) bool {
	loc, ok := cfg.BackupByName(name)
	return ok && name != "" && name != "-" && strings.TrimSpace(name) == name && !strings.ContainsAny(name, `/\\:`) && strings.TrimSpace(loc.URI) != "-" && strings.TrimSpace(loc.URI) != ""
}

// HTTP accepts only relative archive keys within a configured store. CLI
// resolution also supports paths, URI references, ID prefixes and stdio.
func configuredArchive(cfg config.Config, from, name string) bool {
	return configuredBackup(cfg, from) && strings.TrimSpace(name) == name && fs.ValidPath(name) &&
		!strings.HasPrefix(name, "~") && !strings.ContainsAny(name, "\\:\x00\r\n") &&
		filepath.IsLocal(filepath.FromSlash(name)) && strings.HasSuffix(strings.ToLower(name), backup.ArchiveExt)
}

func (s *Server) handleBackupLocations(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.backupConfig(w)
	if !ok {
		return
	}
	locs := make([]map[string]string, 0, len(cfg.Backups))
	for _, b := range cfg.Backups {
		if configuredBackup(cfg, b.Name) {
			locs = append(locs, map[string]string{"name": b.Name})
		}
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
	cfg, ok := s.backupConfig(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	if !configuredBackup(cfg, from) {
		writeError(w, http.StatusBadRequest, "a configured backup name is required")
		return
	}
	host := strings.TrimSpace(q.Get("host"))
	merged := q.Get("merged") == "1" || strings.EqualFold(q.Get("merged"), "true")

	if merged {
		rows, _, err := backup.InspectMerged(r.Context(), cfg, from, backup.FilterOptions{
			Host:    host,
			Harness: strings.TrimSpace(q.Get("harness")),
			Dir:     strings.TrimSpace(q.Get("dir")),
			Query:   strings.TrimSpace(q.Get("query")),
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, "could not read the requested backup")
			return
		}
		if rows == nil {
			rows = []backup.MergedSession{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"location": from,
			"merged":   true,
			"sessions": rows,
		})
		return
	}

	fast := q.Get("fast") == "1" || strings.EqualFold(q.Get("fast"), "true")
	entries, _, err := backup.List(r.Context(), cfg, from, host, time.Time{}, !fast)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot list configured backup location")
		return
	}
	for i := range entries {
		entries[i].Object.URI = ""
		if entries[i].Error != "" {
			entries[i].Error = "cannot read archive"
		}
	}
	if entries == nil {
		entries = []backup.BackupEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"location": from,
		"merged":   false,
		"backups":  entries,
	})
}

func (s *Server) handleBackupInspect(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.backupConfig(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	archive := strings.TrimSpace(q.Get("archive"))
	if !configuredArchive(cfg, from, archive) {
		writeError(w, http.StatusBadRequest, "configured backup name and relative .axbak object required")
		return
	}
	sessionID := strings.TrimSpace(q.Get("session"))
	if sessionID != "" {
		rec, m, err := backup.ReadSessionRecord(r.Context(), cfg, archive, from, sessionID, nil)
		if err != nil {
			writeError(w, http.StatusBadRequest, "could not read the requested backup")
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
		writeError(w, http.StatusBadRequest, "cannot read configured archive")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":   map[string]any{"name": info.Name, "size": info.Size, "mod_time": info.ModTime},
		"manifest": m,
	})
}

func (s *Server) handleBackupCreate(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.backupConfig(w)
	if !ok {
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
	if !configuredBackup(cfg, req.Target) {
		writeError(w, http.StatusBadRequest, "a configured backup name is required")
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
		writeError(w, http.StatusBadRequest, "cannot create backup at configured location")
		return
	}
	res.Location = req.Target
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.backupConfig(w)
	if !ok {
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
	if !configuredArchive(cfg, req.From, req.Archive) {
		writeError(w, http.StatusBadRequest, "configured backup name and relative .axbak object required")
		return
	}
	if req.DirOverride != "" || len(req.RemapDirs) > 0 {
		writeError(w, http.StatusBadRequest, "use the local CLI to remap working directories")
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
		Conflict:      policy,
		ForceCanon:    req.ForceCanon,
		AllowLoss:     req.AllowLoss,
		DryRun:        req.DryRun,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot restore: check the archive and select unique Sessions with their parents, or choose Restore Full")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupVerify(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.backupConfig(w)
	if !ok {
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
	if !configuredArchive(cfg, req.From, req.Archive) {
		writeError(w, http.StatusBadRequest, "configured backup name and relative .axbak object required")
		return
	}
	vr, info, err := backup.Verify(r.Context(), cfg, req.Archive, req.From, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read configured archive")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": map[string]any{"name": info.Name, "size": info.Size, "mod_time": info.ModTime},
		"verify": vr,
	})
}

package serve

import (
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
)

func (s *Server) backups(w http.ResponseWriter) (service.Backups, bool) {
	ops, err := s.svc.Backups()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot load backup configuration")
		return service.Backups{}, false
	}
	if strings.EqualFold(strings.TrimSpace(ops.Config.Mux), "none") {
		writeError(w, http.StatusForbidden, "local backups are disabled on stateless gateways")
		return service.Backups{}, false
	}
	return ops, true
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

func backupObjectMeta(info backup.ObjectInfo) map[string]any {
	return map[string]any{"name": info.Name, "size": info.Size, "mod_time": info.ModTime}
}

func backupFilterFromQuery(q map[string][]string, includeHost bool) backup.FilterOptions {
	get := func(k string) string {
		if vs := q[k]; len(vs) > 0 {
			return strings.TrimSpace(vs[0])
		}
		return ""
	}
	f := backup.FilterOptions{Harness: get("harness"), Dir: get("dir"), Query: get("query")}
	if includeHost {
		f.Host = get("host")
	}
	return f
}

func (s *Server) decodeBackupJSON(w http.ResponseWriter, r *http.Request, dst any) (service.Backups, bool) {
	ops, ok := s.backups(w)
	if !ok {
		return service.Backups{}, false
	}
	if err := s.decodeJSON(r, dst); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return service.Backups{}, false
	}
	return ops, true
}

func (s *Server) handleBackupLocations(w http.ResponseWriter, r *http.Request) {
	ops, ok := s.backups(w)
	if !ok {
		return
	}
	locs := make([]map[string]string, 0, len(ops.Config.Backups))
	for _, b := range ops.Config.Backups {
		if configuredBackup(ops.Config, b.Name) {
			locs = append(locs, map[string]string{"name": b.Name})
		}
	}
	harnesses := make([]string, 0, len(ops.Config.Harnesses))
	for _, h := range ops.Config.Harnesses {
		harnesses = append(harnesses, h.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"locations": locs, "harnesses": harnesses})
}

func (s *Server) handleBackupList(w http.ResponseWriter, r *http.Request) {
	ops, ok := s.backups(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	if !configuredBackup(ops.Config, from) {
		writeError(w, http.StatusBadRequest, "a configured backup name is required")
		return
	}
	host := strings.TrimSpace(q.Get("host"))
	if queryBoolFold(q, "merged") {
		rows, _, err := backup.InspectMerged(r.Context(), ops.Config, from, backupFilterFromQuery(q, true))
		if err != nil {
			writeError(w, http.StatusBadRequest, "could not read the requested backup")
			return
		}
		if rows == nil {
			rows = []backup.MergedSession{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"location": from, "merged": true, "sessions": rows})
		return
	}
	entries, _, err := backup.List(r.Context(), ops.Config, from, host, time.Time{}, !queryBoolFold(q, "fast"))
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
	writeJSON(w, http.StatusOK, map[string]any{"location": from, "merged": false, "backups": entries})
}

func (s *Server) handleBackupInspect(w http.ResponseWriter, r *http.Request) {
	ops, ok := s.backups(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	from, archive := strings.TrimSpace(q.Get("from")), strings.TrimSpace(q.Get("archive"))
	if !configuredArchive(ops.Config, from, archive) {
		writeError(w, http.StatusBadRequest, "configured backup name and relative .axbak object required")
		return
	}
	if sessionID := strings.TrimSpace(q.Get("session")); sessionID != "" {
		rec, m, err := backup.ReadSessionRecord(r.Context(), ops.Config, archive, from, sessionID, nil)
		if err != nil {
			writeError(w, http.StatusBadRequest, "could not read the requested backup")
			return
		}
		// Never return raw native bytes in lightweight browser preview payload.
		hasNative := rec.Native != nil
		rec.Native = nil
		writeJSON(w, http.StatusOK, map[string]any{"backup_id": m.BackupID, "has_native": hasNative, "session": rec})
		return
	}
	m, info, err := backup.Inspect(r.Context(), ops.Config, archive, from, backupFilterFromQuery(q, false), nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read configured archive")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": backupObjectMeta(info), "manifest": m})
}

func (s *Server) handleBackupCreate(w http.ResponseWriter, r *http.Request) {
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
	ops, ok := s.decodeBackupJSON(w, r, &req)
	if !ok {
		return
	}
	if !configuredBackup(ops.Config, req.Target) {
		writeError(w, http.StatusBadRequest, "a configured backup name is required")
		return
	}
	res, err := ops.Create(r.Context(), backup.CreateOptions{
		Target: req.Target, ChangedOnly: req.ChangedOnly, Sessions: req.Sessions, Harnesses: req.Harnesses,
		DirGlob: req.DirGlob, ExcludeArchived: req.ExcludeArchived, NoNative: req.NoNative,
		IncludeMedia: req.IncludeMedia, MaxMediaBytes: req.MaxMediaBytes,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot create backup at configured location")
		return
	}
	res.Location = req.Target
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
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
	ops, ok := s.decodeBackupJSON(w, r, &req)
	if !ok {
		return
	}
	if !configuredArchive(ops.Config, req.From, req.Archive) {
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
	res, err := ops.Restore(r.Context(), backup.RestoreOptions{
		From: req.From, ArchiveRef: req.Archive, All: req.All,
		Filter:        backup.FilterOptions{Sessions: req.Sessions, Harness: req.Harness, Dir: req.DirFilter, Query: req.Query},
		TargetHarness: req.TargetHarness, Conflict: policy, ForceCanon: req.ForceCanon, AllowLoss: req.AllowLoss, DryRun: req.DryRun,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot restore: check the archive and select unique Sessions with their parents, or choose Restore Full")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From    string `json:"from"`
		Archive string `json:"archive"`
	}
	ops, ok := s.decodeBackupJSON(w, r, &req)
	if !ok {
		return
	}
	if !configuredArchive(ops.Config, req.From, req.Archive) {
		writeError(w, http.StatusBadRequest, "configured backup name and relative .axbak object required")
		return
	}
	vr, info, err := ops.Verify(r.Context(), req.Archive, req.From, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read configured archive")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": backupObjectMeta(info), "verify": vr})
}

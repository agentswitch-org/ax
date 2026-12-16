package serve

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/service"
)

const (
	maxUploadFilesPerReq = 10
	maxMultipartOverhead = 1 << 20
	mediaSandboxCSP      = "default-src 'none'; sandbox"
)

type uploadAttachmentResponse struct {
	service.AttachmentResult
	PreviewURL string `json:"preview_url,omitempty"`
}

func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	id := ""
	if strings.TrimSpace(r.PathValue("id")) != "" {
		id = requestSessionKey(r)
	}
	r.Body = http.MaxBytesReader(w, r.Body, service.MaxAttachmentBytes+maxMultipartOverhead)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "upload failed or exceeds 20 MiB limit")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	headers := r.MultipartForm.File["file"]
	if len(headers) == 0 {
		writeError(w, http.StatusBadRequest, "missing multipart field \"file\"")
		return
	}
	if len(headers) > maxUploadFilesPerReq {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("at most %d files per upload", maxUploadFilesPerReq))
		return
	}

	results := make([]uploadAttachmentResponse, 0, len(headers))
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed to read uploaded file")
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, service.MaxAttachmentBytes+1))
		_ = f.Close()
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed to read uploaded file")
			return
		}
		if int64(len(data)) > service.MaxAttachmentBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "file exceeds 20 MiB limit")
			return
		}
		res, err := s.svc.SaveSessionAttachment(r.Context(), id, fh.Filename, fh.Header.Get("Content-Type"), data)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		item := uploadAttachmentResponse{AttachmentResult: res}
		if res.Kind != "file" && id != "" {
			item.PreviewURL = buildSessionMediaURL(id, res.Path)
		}
		results = append(results, item)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"attachments": results})
}

func buildSessionMediaURL(sessionKey, filePath string) string {
	host, rawID, isPeer := strings.Cut(sessionKey, "/")
	q := url.Values{}
	q.Set("path", filePath)
	if isPeer {
		q.Set("host", host)
		return "/api/v1/sessions/" + url.PathEscape(rawID) + "/media?" + q.Encode()
	}
	return "/api/v1/sessions/" + url.PathEscape(sessionKey) + "/media?" + q.Encode()
}

func (s *Server) handleSessionMedia(w http.ResponseWriter, r *http.Request) {
	id := requestSessionKey(r)
	rawPath := r.URL.Query().Get("path")
	mf, err := s.svc.OpenSessionMedia(r.Context(), id, rawPath)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	defer func() { _ = mf.Close() }()

	w.Header().Set("Content-Security-Policy", mediaSandboxCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", mf.ContentType)
	w.Header().Set("Cache-Control", "private, max-age=60")
	safeDispName := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, filepath.Base(mf.Name))
	if safeDispName == "" {
		safeDispName = "media"
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", safeDispName))

	if mf.File != nil {
		http.ServeContent(w, r, mf.Name, mf.ModTime, mf.File)
		return
	}
	http.ServeContent(w, r, mf.Name, mf.ModTime, bytes.NewReader(mf.Data))
}

package serve

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/service"
)

const (
	maxUploadFilesPerReq = 10
	maxMultipartOverhead = 1 << 20
	mediaSandboxCSP      = "default-src 'none'; sandbox"
	mediaPDFCSP          = "default-src 'none'; frame-ancestors 'self'"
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
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds %d MiB limit", service.MaxAttachmentBytes>>20))
			return
		}
		writeError(w, http.StatusBadRequest, "invalid multipart upload request")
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

	batch := make([]service.AttachmentUpload, 0, len(headers))
	var totalBytes int64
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
		if len(data) == 0 {
			writeError(w, http.StatusBadRequest, "empty attachment is not allowed")
			return
		}
		if int64(len(data)) > service.MaxAttachmentBytes {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file exceeds %d MiB limit", service.MaxAttachmentBytes>>20))
			return
		}
		totalBytes += int64(len(data))
		if totalBytes > service.MaxAttachmentBytes {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("total upload exceeds %d MiB limit", service.MaxAttachmentBytes>>20))
			return
		}
		batch = append(batch, service.AttachmentUpload{
			Name: fh.Filename,
			MIME: fh.Header.Get("Content-Type"),
			Data: data,
		})
	}

	saved, err := s.svc.SaveSessionAttachments(r.Context(), id, batch)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	results := make([]uploadAttachmentResponse, 0, len(saved))
	mediaID := id
	if mediaID != "" {
		mediaID = s.svc.CanonicalSessionKey(mediaID)
	}
	for _, res := range saved {
		out := uploadAttachmentResponse{AttachmentResult: res}
		if res.Kind != "file" && mediaID != "" {
			out.PreviewURL = buildSessionMediaURL(mediaID, res.Path)
		}
		results = append(results, out)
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

func parseMediaOpenOptions(r *http.Request) service.MediaOpenOptions {
	opts := service.MediaOpenOptions{
		MetaOnly:  r.Method == http.MethodHead,
		Thumbnail: r.URL.Query().Get("thumbnail") == "1",
	}
	// ServeContent may ignore Range when the supplied validator is stale.
	if r.Header.Get("If-Range") != "" {
		return opts
	}
	rawRange := strings.TrimSpace(r.Header.Get("Range"))
	if !strings.HasPrefix(rawRange, "bytes=") {
		return opts
	}
	spec := strings.TrimSpace(strings.TrimPrefix(rawRange, "bytes="))
	if spec == "" || strings.Contains(spec, ",") {
		return opts
	}
	a, b, ok := strings.Cut(spec, "-")
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if !ok || a == "" {
		return opts
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return opts
	}
	end := int64(-1)
	if b != "" {
		parsedEnd, err := strconv.ParseInt(b, 10, 64)
		if err != nil || parsedEnd < start {
			return opts
		}
		end = parsedEnd
	}
	opts.HasRange = true
	opts.RangeStart = start
	opts.RangeEnd = end
	return opts
}

func (s *Server) handleSessionMedia(w http.ResponseWriter, r *http.Request) {
	id := requestSessionKey(r)
	rawPath := r.URL.Query().Get("path")
	mf, err := s.svc.OpenSessionMediaWithOptions(r.Context(), id, rawPath, parseMediaOpenOptions(r))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	defer func() { _ = mf.Close() }()

	if mf.Kind == "pdf" {
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Content-Security-Policy", mediaPDFCSP)
	} else {
		w.Header().Set("Content-Security-Policy", mediaSandboxCSP)
	}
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
		http.ServeContent(w, r, mf.Name, mf.ModTime, io.NewSectionReader(mf.File, 0, mf.Size))
		return
	}
	if mf.Reader != nil {
		http.ServeContent(w, r, mf.Name, mf.ModTime, mf.Reader)
		return
	}
	http.ServeContent(w, r, mf.Name, mf.ModTime, bytes.NewReader(mf.Data))
}

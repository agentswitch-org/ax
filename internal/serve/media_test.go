package serve

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeepLinkRoutesAndAttachmentsAndMedia(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	srv, _, _, _ := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	for _, u := range []string{"/s/s1", "/s/worker-a/s1", "/target?session_id=$1&window_id=@2"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatalf("GET %s = %d csp=%q", u, rec.Code, rec.Header().Get("Content-Security-Policy"))
		}
	}

	qlRec := httptest.NewRecorder()
	srv.ServeHTTP(qlRec, httptest.NewRequest(http.MethodGet, "/s/s1?mode=pty&token="+tok, nil))
	if qlRec.Code != http.StatusSeeOther || qlRec.Header().Get("Location") != "/s/s1?mode=pty" {
		t.Fatalf("query login redirect = %d loc=%q, want 303 /s/s1?mode=pty", qlRec.Code, qlRec.Header().Get("Location"))
	}

	escRec := httptest.NewRecorder()
	srv.ServeHTTP(escRec, httptest.NewRequest(http.MethodGet, "/s/abc%231?token="+tok, nil))
	if escRec.Code != http.StatusSeeOther || escRec.Header().Get("Location") != "/s/abc%231" {
		t.Fatalf("escaped login redirect = %d loc=%q, want 303 /s/abc%%231", escRec.Code, escRec.Header().Get("Location"))
	}

	malformedReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/attachments", strings.NewReader("not-multipart"))
	malformedReq.Header.Set("Content-Type", "text/plain")
	malformedReq.Header.Set("Authorization", "Bearer "+tok)
	malformedRec := httptest.NewRecorder()
	srv.ServeHTTP(malformedRec, malformedReq)
	if malformedRec.Code != http.StatusBadRequest {
		t.Fatalf("malformed multipart = %d, want 400", malformedRec.Code)
	}

	var partialBuf bytes.Buffer
	pmw := multipart.NewWriter(&partialBuf)
	p1, _ := pmw.CreateFormFile("file", "first.png")
	_, _ = p1.Write([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"))
	_, _ = pmw.CreateFormFile("file", "empty.png")
	_ = pmw.Close()
	partialReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/attachments", bytes.NewReader(partialBuf.Bytes()))
	partialReq.Header.Set("Content-Type", pmw.FormDataContentType())
	partialReq.Header.Set("Authorization", "Bearer "+tok)
	partialRec := httptest.NewRecorder()
	srv.ServeHTTP(partialRec, partialReq)
	if partialRec.Code != http.StatusBadRequest {
		t.Fatalf("batch with empty file = %d, want 400", partialRec.Code)
	}
	if entries, _ := os.ReadDir(filepath.Join(stateDir, "ax", "uploads")); len(entries) != 0 {
		t.Fatalf("failed batch left staged uploads behind: %d", len(entries))
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "diagram.png")
	if err != nil {
		t.Fatal(err)
	}
	pngData := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsample")
	if _, err := fw.Write(pngData); err != nil {
		t.Fatal(err)
	}
	pfw, err := mw.CreateFormFile("file", "report.pdf")
	if err != nil {
		t.Fatal(err)
	}
	pdfData := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n")
	if _, err := pfw.Write(pdfData); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	unauthReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/attachments", bytes.NewReader(buf.Bytes()))
	unauthReq.Header.Set("Content-Type", mw.FormDataContentType())
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth upload = %d, want 401", unauthRec.Code)
	}

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/attachments", bytes.NewReader(buf.Bytes()))
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+tok)
	upRec := httptest.NewRecorder()
	srv.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("POST attachments = %d %s", upRec.Code, upRec.Body.String())
	}

	var parsed struct {
		Attachments []uploadAttachmentResponse `json:"attachments"`
	}
	if err := json.Unmarshal(upRec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Attachments) != 2 || parsed.Attachments[0].PreviewURL == "" || parsed.Attachments[1].Kind != "pdf" {
		t.Fatalf("unexpected upload response: %+v", parsed.Attachments)
	}

	mediaReq := httptest.NewRequest(http.MethodGet, parsed.Attachments[0].PreviewURL, nil)
	mediaReq.Header.Set("Authorization", "Bearer "+tok)
	mediaRec := httptest.NewRecorder()
	srv.ServeHTTP(mediaRec, mediaReq)
	if mediaRec.Code != http.StatusOK {
		t.Fatalf("GET media = %d %s", mediaRec.Code, mediaRec.Body.String())
	}
	if mediaRec.Header().Get("Content-Security-Policy") != mediaSandboxCSP || mediaRec.Header().Get("X-Frame-Options") != "DENY" || mediaRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("unexpected png headers: csp=%q xfo=%q ct=%q", mediaRec.Header().Get("Content-Security-Policy"), mediaRec.Header().Get("X-Frame-Options"), mediaRec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(mediaRec.Body.Bytes(), pngData) {
		t.Fatalf("media bytes mismatch: got %d want %d", mediaRec.Body.Len(), len(pngData))
	}

	pdfReq := httptest.NewRequest(http.MethodGet, parsed.Attachments[1].PreviewURL, nil)
	pdfReq.Header.Set("Authorization", "Bearer "+tok)
	pdfRec := httptest.NewRecorder()
	srv.ServeHTTP(pdfRec, pdfReq)
	if pdfRec.Code != http.StatusOK || pdfRec.Header().Get("X-Frame-Options") != "SAMEORIGIN" || pdfRec.Header().Get("Content-Security-Policy") != mediaPDFCSP {
		t.Fatalf("unexpected pdf headers: code=%d xfo=%q csp=%q", pdfRec.Code, pdfRec.Header().Get("X-Frame-Options"), pdfRec.Header().Get("Content-Security-Policy"))
	}

	badMediaReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/s1/media?path=/etc/passwd", nil)
	badMediaReq.Header.Set("Authorization", "Bearer "+tok)
	badMediaRec := httptest.NewRecorder()
	srv.ServeHTTP(badMediaRec, badMediaReq)
	if badMediaRec.Code != http.StatusBadRequest {
		t.Fatalf("non-media file request = %d, want 400", badMediaRec.Code)
	}

	roSrv, _, _, _ := newTestServer(t, true)
	roReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/attachments", bytes.NewReader(buf.Bytes()))
	roReq.Header.Set("Content-Type", mw.FormDataContentType())
	roReq.Header.Set("Authorization", "Bearer "+tok)
	roRec := httptest.NewRecorder()
	roSrv.ServeHTTP(roRec, roReq)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("read-only upload = %d, want 403", roRec.Code)
	}
}

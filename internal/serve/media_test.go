package serve

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeepLinkRoutesAndAttachmentsAndMedia(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	srv, _, _, _ := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	for _, u := range []string{"/s/s1", "/s/worker-a/s1", "/target?session_id=$1&window_id=@2"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatalf("GET %s = %d csp=%q", u, rec.Code, rec.Header().Get("Content-Security-Policy"))
		}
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
	if len(parsed.Attachments) != 1 || parsed.Attachments[0].PreviewURL == "" || parsed.Attachments[0].Kind != "image" {
		t.Fatalf("unexpected upload response: %+v", parsed.Attachments)
	}

	mediaReq := httptest.NewRequest(http.MethodGet, parsed.Attachments[0].PreviewURL, nil)
	mediaReq.Header.Set("Authorization", "Bearer "+tok)
	mediaRec := httptest.NewRecorder()
	srv.ServeHTTP(mediaRec, mediaReq)
	if mediaRec.Code != http.StatusOK {
		t.Fatalf("GET media = %d %s", mediaRec.Code, mediaRec.Body.String())
	}
	if mediaRec.Header().Get("Content-Security-Policy") != mediaSandboxCSP || mediaRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("unexpected media headers: csp=%q ct=%q", mediaRec.Header().Get("Content-Security-Policy"), mediaRec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(mediaRec.Body.Bytes(), pngData) {
		t.Fatalf("media bytes mismatch: got %d want %d", mediaRec.Body.Len(), len(pngData))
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

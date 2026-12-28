package serve

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/service"
)

type draftDocument struct {
	Version uint64 `json:"version"`
	Text    string `json:"text"`
}

// All token logins have the same subject, even after credential rotation.
// Bind the store to the token too, without placing credentials in paths.
func draftToken(auth Authenticator) string {
	switch a := auth.(type) {
	case *TokenAuthenticator:
		return a.fingerprint()
	case *ChainAuthenticator:
		for _, provider := range a.providers {
			if fp := draftToken(provider); fp != "" {
				return fp
			}
		}
	}
	return ""
}

func (s *Server) draftOwner(id Identity) string {
	var token string
	if id.Provider == "token" {
		token = draftToken(s.auth)
	}
	return fmt.Sprintf("%q:%q:%q", id.Provider, id.Subject, token)
}

// A tab can keep running after a different login replaces its cookies. The
// browser pins that login, while storage is shared across the user's devices.
func (s *Server) loginScope(id Identity) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s.draftOwner(id)+"\x00"+id.SessionNonce)))
}

func (s *Server) checkDraftScope(w http.ResponseWriter, r *http.Request) bool {
	id, _ := IdentityFromContext(r.Context())
	if scope := r.Header.Get("X-AX-Draft-Scope"); scope != "" && scope != s.loginScope(id) {
		writeRequestError(w, r, http.StatusUnauthorized, "login changed")
		return false
	}
	return true
}

func (id Identity) canUseDrafts() bool {
	return id.Subject != "" && id.Provider != ""
}

func (s *Server) handleDraft(w http.ResponseWriter, r *http.Request) {
	if !s.checkDraftScope(w, r) {
		return
	}
	id, _ := IdentityFromContext(r.Context())
	if !id.canUseDrafts() {
		writeError(w, http.StatusForbidden, "drafts require an identified user")
		return
	}
	if strings.Contains(r.PathValue("id"), "/") && r.URL.Query().Has("host") {
		writeError(w, http.StatusBadRequest, "specify the Session host only once")
		return
	}
	var input struct {
		Version *uint64 `json:"version"`
		Text    *string `json:"text"`
	}
	if r.Method == http.MethodPut {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodySize))
		dec.DisallowUnknownFields()
		if dec.Decode(&input) != nil || input.Version == nil || input.Text == nil || dec.Decode(new(any)) != io.EOF {
			writeError(w, http.StatusBadRequest, "expected draft version and text")
			return
		}
		if len(*input.Text) > service.MaxDraftBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "draft exceeds 64 KiB")
			return
		}
	}
	key, err := s.svc.DraftKey(r.Context(), requestSessionKey(r))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(s.draftOwner(id)+"\x00"+key)))
	path := filepath.Join(axdir.StatePath("drafts"), name)
	var doc draftDocument
	read := func() error {
		err := axdir.ReadJSON(path, &doc)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	status := http.StatusOK
	if input.Version == nil {
		err = read()
	} else {
		// Serialize the compare and rename across gateway processes. Keep an
		// empty document on clear so stale devices cannot resurrect a draft.
		axdir.State("drafts")
		err = axdir.WithLock(path+".lock", func() error {
			if err := read(); err != nil {
				return err
			}
			if doc.Version != *input.Version {
				status = http.StatusConflict
				return nil
			}
			doc.Version++
			doc.Text = *input.Text
			return axdir.WriteJSON(path, doc)
		})
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "draft storage unavailable")
		return
	}
	writeJSON(w, status, doc)
}

package service

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const (
	axqlCursorVersion      = 1
	axqlCursorPrefix       = "axqlc1."
	axqlCursorDomain       = "ax-axql-cursor-v1:"
	axqlConfirmVersion     = 1
	axqlConfirmPrefix      = "axqlu1."
	axqlConfirmDomain      = "ax-axql-confirm-v1:"
	axqlMaxConfirmFiles    = 256
	axqlConfirmRetainAfter = 10 * time.Minute
)

// Bind the requested scope before scanning, even if All currently has only local rows.
func axqlQueryHash(req AXQLRequest) string {
	h := sha256.New()
	if req.ClientScope != "" {
		// A login change, even on a shared gateway, invalidates both HTTP
		// continuations and approvals. Do not put a principal in the token.
		h.Write([]byte("axql-http-v1\x00"))
		writeHashStr(h, req.ClientScope)
		writeHashStr(h, req.Query)
	} else {
		writeHashStr(h, strings.TrimSpace(req.Query))
	}
	writeHashStr(h, req.Peer)
	if host := strings.TrimSpace(req.Host); host != "" {
		h.Write([]byte{3})
		writeHashStr(h, host)
	}
	if req.LocalOnly {
		h.Write([]byte{1})
	}
	if req.OwnerHistory {
		h.Write([]byte{2})
	}
	if th := strings.TrimSpace(req.transcriptHost); th != "" {
		h.Write([]byte{4})
		writeHashStr(h, th)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func axqlStateDir(sub ...string) string {
	parts := append([]string{"axql"}, sub...)
	return axdir.State(parts...)
}

func axqlStatePath(sub ...string) string {
	parts := append([]string{"axql"}, sub...)
	return axdir.StatePath(parts...)
}

// loadOrCreateAXQLHMACKey loads or atomically creates a 256-bit state-local
// signing key so cursors and confirmation tokens can be verified across
// separate CLI processes sharing the same AX state directory.
func loadOrCreateAXQLHMACKey() ([]byte, error) {
	keyPath := filepath.Join(axqlStateDir(), "hmac.key")
	if raw, err := os.ReadFile(keyPath); err == nil {
		if key, decErr := decodeAXQLKey(raw); decErr == nil {
			return key, nil
		}
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, fmt.Errorf("generate axql signing key: %w", err)
	}
	encoded := []byte(hex.EncodeToString(secret[:]) + "\n")
	err := axdir.WriteFileExclusive(keyPath, encoded, 0o600)
	if err == nil {
		return secret[:], nil
	}
	if !os.IsExist(err) {
		return nil, fmt.Errorf("persist axql signing key: %w", err)
	}
	raw, readErr := os.ReadFile(keyPath)
	if readErr != nil {
		return nil, fmt.Errorf("read axql signing key: %w", readErr)
	}
	return decodeAXQLKey(raw)
}

func loadExistingAXQLHMACKey() ([]byte, error) {
	raw, err := os.ReadFile(axqlStatePath("hmac.key"))
	if err != nil {
		return nil, err
	}
	return decodeAXQLKey(raw)
}

func decodeAXQLKey(raw []byte) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) < 32 {
		return nil, errors.New("corrupt axql signing key")
	}
	return key, nil
}

// Strict requires zero unused bits in the final base64url character.
var axqlTokenEncoding = base64.RawURLEncoding.Strict()

func signAXQLToken(domain, prefix string, payload any) (string, error) {
	key, err := loadOrCreateAXQLHMACKey()
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	b64Body := axqlTokenEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(domain))
	mac.Write([]byte(b64Body))
	sig := axqlTokenEncoding.EncodeToString(mac.Sum(nil))
	return prefix + b64Body + "." + sig, nil
}

func verifyAXQLToken(token, domain, prefix string, dst any) error {
	rest, ok := strings.CutPrefix(token, prefix)
	if !ok || rest == "" {
		return errors.New("invalid token prefix")
	}
	// Even strict base64 decoding ignores CR and LF. Tokens are single-line.
	b64Body, b64Sig, ok := strings.Cut(rest, ".")
	if !ok || b64Body == "" || b64Sig == "" || strings.ContainsRune(b64Sig, '.') || strings.ContainsAny(rest, "\r\n") {
		return errors.New("malformed token structure")
	}
	key, err := loadExistingAXQLHMACKey()
	if err != nil {
		return errors.New("signing key unavailable")
	}
	gotSig, err := axqlTokenEncoding.DecodeString(b64Sig)
	if err != nil || len(gotSig) != sha256.Size {
		return errors.New("malformed token signature")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(domain))
	mac.Write([]byte(b64Body))
	wantSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, wantSig) {
		return errors.New("invalid token signature")
	}
	body, err := axqlTokenEncoding.DecodeString(b64Body)
	if err != nil {
		return errors.New("malformed token payload")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid token payload")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("trailing token payload")
	}
	return nil
}

type axqlCursorPayload struct {
	Version       int    `json:"v"`
	SnapID        string `json:"id,omitempty"`
	Entity        string `json:"e"`
	QueryHash     string `json:"q"`
	ScopeHash     string `json:"sc"`
	SnapHash      string `json:"sn"`
	PinnedNowNano int64  `json:"t"`
	ExpiresAtNano int64  `json:"x"`
	Offset        int    `json:"o"`
	PageSize      int    `json:"p"`
}

func encodeAXQLCursor(p axqlCursorPayload) (string, error) {
	return signAXQLToken(axqlCursorDomain, axqlCursorPrefix, p)
}

func decodeAXQLCursor(token string) (axqlCursorPayload, error) {
	var p axqlCursorPayload
	if err := verifyAXQLToken(token, axqlCursorDomain, axqlCursorPrefix, &p); err != nil {
		return axqlCursorPayload{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "invalid or stale axql paging cursor", nil, nil, err)
	}
	if p.Version != axqlCursorVersion || p.Entity == "" || p.QueryHash == "" || p.ScopeHash == "" || p.SnapHash == "" ||
		p.PinnedNowNano <= 0 || p.ExpiresAtNano <= 0 || p.Offset < 0 || p.PageSize < 1 || p.PageSize > MaxAXQLPageSize ||
		(p.SnapID != "" && !validAXQLNonce(p.SnapID)) {
		return axqlCursorPayload{}, newAXQLError(AXQLErrStaleCursor, ErrAXQLStaleCursor, "invalid or stale axql paging cursor", nil, nil, nil)
	}
	return p, nil
}

type axqlConfirmPayload struct {
	Version       int    `json:"v"`
	Nonce         string `json:"n"`
	QueryHash     string `json:"q"`
	ScopeHash     string `json:"sc"`
	PlanHash      string `json:"p"`
	ExpiresAtNano int64  `json:"x"`
}

type axqlPlacementPin struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"`
	RunID             string `json:"run_id,omitempty"`
	RunPID            int    `json:"run_pid,omitempty"`
	PaneID            string `json:"pane_id,omitempty"`
	PanePID           int    `json:"pane_pid,omitempty"`
	PaneLocationKey   string `json:"pane_location_key,omitempty"`
	AttachedTargetKey string `json:"attached_target_key,omitempty"`
	Archived          bool   `json:"archived,omitempty"`
}

type axqlConfirmRecord struct {
	Nonce               string             `json:"nonce"`
	Action              string             `json:"action,omitempty"`
	QueryHash           string             `json:"query_hash"`
	ScopeHash           string             `json:"scope_hash"`
	PlanHash            string             `json:"plan_hash"`
	TargetIDs           []string           `json:"target_ids,omitempty"`
	OrderedTargets      []axqlPlacementPin `json:"ordered_targets,omitempty"`
	DestinationMux      string             `json:"destination_mux,omitempty"`
	DestinationInstance string             `json:"destination_instance,omitempty"`
	DestinationParentID string             `json:"destination_parent_id,omitempty"`
	DestinationName     string             `json:"destination_name,omitempty"`
	DestinationScopeSig string             `json:"destination_scope_sig,omitempty"`
	PeerNodes           map[string]string  `json:"peer_nodes,omitempty"`
	ExpiresAtNano       int64              `json:"expires_at_nano"`
	Consumed            bool               `json:"consumed"`
}

func encodeAXQLConfirm(p axqlConfirmPayload) (string, error) {
	return signAXQLToken(axqlConfirmDomain, axqlConfirmPrefix, p)
}

func decodeAXQLConfirm(token string) (axqlConfirmPayload, error) {
	var p axqlConfirmPayload
	if err := verifyAXQLToken(token, axqlConfirmDomain, axqlConfirmPrefix, &p); err != nil {
		return axqlConfirmPayload{}, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "invalid or stale axql confirmation token", nil, nil, err)
	}
	if p.Version != axqlConfirmVersion || !validAXQLNonce(p.Nonce) || p.QueryHash == "" || p.ScopeHash == "" || p.PlanHash == "" || p.ExpiresAtNano <= 0 {
		return axqlConfirmPayload{}, newAXQLError(AXQLErrStaleConfirm, ErrAXQLStaleConfirm, "invalid or stale axql confirmation token", nil, nil, nil)
	}
	return p, nil
}

func validAXQLNonce(nonce string) bool {
	if len(nonce) != 32 {
		return false
	}
	_, err := hex.DecodeString(nonce)
	return err == nil
}

func safeAXQLKey(key string) bool {
	if key == "" || len(key) > 256 || !utf8.ValidString(key) || !noControlChars(key) || strings.HasPrefix(key, "-") {
		return false
	}
	return axdir.ValidateSessionID(key) == nil
}

func newAXQLNonce() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func axqlConfirmLockPath() string {
	return filepath.Join(axqlStateDir(), "confirm.lock")
}

func axqlConfirmRecordPath(nonce string) string {
	return filepath.Join(axqlStateDir("confirms"), nonce+".json")
}

func mintAXQLConfirm(queryHash, scopeHash, planHash string, targetIDs []string, peerNodes map[string]string, now time.Time) (string, time.Time, error) {
	sortedTargets := slices.Clone(targetIDs)
	slices.Sort(sortedTargets)
	sortedTargets = slices.Compact(sortedTargets)
	return mintAXQLConfirmRecord(axqlConfirmRecord{
		Action:    axqlArchiveAction,
		QueryHash: queryHash,
		ScopeHash: scopeHash,
		PlanHash:  planHash,
		TargetIDs: sortedTargets,
		PeerNodes: peerNodes,
	}, now)
}

func mintAXQLConfirmRecord(rec axqlConfirmRecord, now time.Time) (string, time.Time, error) {
	nonce, err := newAXQLNonce()
	if err != nil {
		return "", time.Time{}, err
	}
	expiresAt := now.Add(AXQLConfirmTTL)
	rec.Nonce = nonce
	rec.ExpiresAtNano = expiresAt.UnixNano()
	rec.Consumed = false
	token, err := encodeAXQLConfirm(axqlConfirmPayload{
		Version:       axqlConfirmVersion,
		Nonce:         nonce,
		QueryHash:     rec.QueryHash,
		ScopeHash:     rec.ScopeHash,
		PlanHash:      rec.PlanHash,
		ExpiresAtNano: expiresAt.UnixNano(),
	})
	if err != nil {
		return "", time.Time{}, err
	}
	err = axdir.WithLock(axqlConfirmLockPath(), func() error {
		pruneAXQLConfirmsLocked(now)
		return axdir.WriteJSON(axqlConfirmRecordPath(nonce), rec)
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// loadPendingAXQLConfirmLocked verifies that the nonce exists, has never been
// consumed (blocking replay), is unexpired, and matches the signed payload.
// Caller must hold axqlConfirmLockPath().
func loadPendingAXQLConfirmLocked(tok axqlConfirmPayload, now time.Time) (axqlConfirmRecord, error) {
	var rec axqlConfirmRecord
	if err := axdir.ReadJSON(axqlConfirmRecordPath(tok.Nonce), &rec); err != nil {
		return axqlConfirmRecord{}, newAXQLError(
			AXQLErrStaleConfirm,
			ErrAXQLStaleConfirm,
			"confirmation token is unknown, expired, or already invalidated; re-run preview",
			nil, nil, err,
		)
	}
	if rec.Consumed {
		return axqlConfirmRecord{}, newAXQLError(
			AXQLErrStaleConfirm,
			ErrAXQLStaleConfirm,
			"confirmation token has already been used; re-run preview before applying again",
			nil, nil, nil,
		)
	}
	if rec.ExpiresAtNano != tok.ExpiresAtNano || now.UnixNano() >= tok.ExpiresAtNano {
		return axqlConfirmRecord{}, newAXQLError(
			AXQLErrStaleConfirm,
			ErrAXQLStaleConfirm,
			"confirmation token has expired; re-run preview",
			nil, nil, nil,
		)
	}
	if subtle.ConstantTimeCompare([]byte(rec.PlanHash), []byte(tok.PlanHash)) != 1 ||
		subtle.ConstantTimeCompare([]byte(rec.QueryHash), []byte(tok.QueryHash)) != 1 ||
		subtle.ConstantTimeCompare([]byte(rec.ScopeHash), []byte(tok.ScopeHash)) != 1 {
		return axqlConfirmRecord{}, newAXQLError(
			AXQLErrStaleConfirm,
			ErrAXQLStaleConfirm,
			"confirmation token does not match recorded preview plan",
			nil, nil, nil,
		)
	}
	return rec, nil
}

func consumeAXQLConfirmLocked(rec axqlConfirmRecord) error {
	rec.Consumed = true
	return axdir.WriteJSON(axqlConfirmRecordPath(rec.Nonce), rec)
}

func pruneAXQLConfirmsLocked(now time.Time) {
	dir := axqlStateDir("confirms")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileAge struct {
		path    string
		expires int64
	}
	var kept []fileAge
	cutoff := now.Add(-axqlConfirmRetainAfter).UnixNano()
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(dir, name)
		var rec axqlConfirmRecord
		if err := axdir.ReadJSON(p, &rec); err != nil || rec.ExpiresAtNano < cutoff {
			_ = os.Remove(p)
			continue
		}
		kept = append(kept, fileAge{path: p, expires: rec.ExpiresAtNano})
	}
	if len(kept) <= axqlMaxConfirmFiles {
		return
	}
	slices.SortFunc(kept, func(a, b fileAge) int {
		if a.expires < b.expires {
			return -1
		}
		if a.expires > b.expires {
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
	for _, item := range kept[:len(kept)-axqlMaxConfirmFiles] {
		_ = os.Remove(item.path)
	}
}

func readAXQLEpoch() uint64 {
	raw, err := os.ReadFile(axqlStatePath("epoch"))
	if err != nil {
		return 0
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func bumpAXQLEpochLocked() uint64 {
	next := readAXQLEpoch() + 1
	_ = axdir.WriteFileAtomic(filepath.Join(axqlStateDir(), "epoch"), []byte(strconv.FormatUint(next, 10)+"\n"), 0o600)
	return next
}

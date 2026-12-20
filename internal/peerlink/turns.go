package peerlink

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
)

// TurnsBasis is one immutable, bounded history window per relay connection.
// It is never a source of freshness: the owner reads the Session on every
// request and explicitly identifies which turns still match, even if the
// window slid forward. Live status is always sent separately and in full.
type TurnsBasis struct {
	request TurnsReq
	expires time.Time
	data    []byte
	keys    []byte
}

func NewTurnsBasis(req TurnsReq, res TurnsRes) *TurnsBasis {
	if res.ResolvedID != "" || len(res.Turns) == 0 || len(res.Turns) > 500 {
		return nil
	}
	data, err := json.Marshal(res.Turns)
	if err != nil || len(data) < 8192 || len(data) > 2<<20 {
		return nil
	}
	req.KnownTurns = nil
	return &TurnsBasis{request: req, expires: time.Now().Add(time.Minute), data: data, keys: turnKeys(res.Turns)}
}

func turnKeys(turns []session.Turn) []byte {
	keys := make([]byte, 0, len(turns)*sha256.Size)
	for _, turn := range turns {
		data, err := json.Marshal(turn)
		if err != nil {
			return nil
		}
		hash := sha256.Sum256(data)
		keys = append(keys, hash[:]...)
	}
	return keys
}

func (b *TurnsBasis) Match(req TurnsReq) []byte {
	if b == nil || time.Now().After(b.expires) || b.request.SessionID != req.SessionID || b.request.Limit != req.Limit ||
		b.request.TraceSummary != req.TraceSummary || b.request.IncludeTools != req.IncludeTools || b.request.HistoryOnly != req.HistoryOnly {
		return nil
	}
	return b.keys
}

// OmitKnownPrefix only emits a delta in response to an explicit offer. An
// older gateway or connector continues to exchange ordinary full responses.
func (r *TurnsRes) OmitKnownPrefix(known []byte) {
	if len(known) == 0 || len(known)%sha256.Size != 0 || len(known) > 500*sha256.Size || len(r.Turns) == 0 || r.ResolvedID != "" {
		return
	}
	keys := turnKeys(r.Turns)
	for start := 0; start < len(known); start += sha256.Size {
		length := 0
		for length < len(keys) && start+length < len(known) && bytes.Equal(keys[length:length+sha256.Size], known[start+length:start+length+sha256.Size]) {
			length += sha256.Size
		}
		if length > 0 {
			r.ReuseFrom, r.ReuseCount = start/sha256.Size, length/sha256.Size
			r.Turns = r.Turns[r.ReuseCount:]
			return
		}
	}
}

func (r TurnsRes) Unchanged(req TurnsReq) bool {
	return r.ReuseCount > 0 && r.ReuseFrom == 0 && len(r.Turns) == 0 && r.ReuseCount == len(req.KnownTurns)/sha256.Size
}

func (b *TurnsBasis) Restore(req TurnsReq, res *TurnsRes) error {
	if res.ReuseCount == 0 && res.ReuseFrom == 0 {
		return nil
	}
	var old []session.Turn
	if b == nil || len(req.KnownTurns) == 0 || !bytes.Equal(req.KnownTurns, b.keys) || res.ResolvedID != "" || res.ReuseFrom < 0 || res.ReuseCount <= 0 ||
		res.ReuseCount > req.Limit-len(res.Turns) || json.Unmarshal(b.data, &old) != nil || res.ReuseFrom > len(old)-res.ReuseCount {
		return errors.New("invalid peer history window")
	}
	res.Turns = append(old[res.ReuseFrom:res.ReuseFrom+res.ReuseCount], res.Turns...)
	return nil
}

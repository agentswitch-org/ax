package peerlink

import (
	"reflect"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
)

func TestTurnsBasis(t *testing.T) {
	a := session.Turn{Role: "user", Text: "a"}
	b := session.Turn{Role: "assistant", Text: strings.Repeat("b", 9000)}
	c := session.Turn{Role: "trace", Trace: []session.TraceItem{{ID: "c", Summary: "read"}}}
	d := session.Turn{Role: "assistant", Text: "d"}
	failure := session.Turn{Role: "error", Text: "provider limit"}
	req := TurnsReq{SessionID: "s", Limit: 4, IncludeTools: true, TraceSummary: true}
	basis := NewTurnsBasis(req, TurnsRes{Turns: []session.Turn{a, b, c}})
	req.KnownTurns = basis.Match(req)
	for _, tc := range []struct {
		turns  []session.Turn
		reused int
	}{
		{[]session.Turn{a, b, c}, 3},
		{[]session.Turn{a, b, c, d}, 3},
		{[]session.Turn{b, failure, failure, d}, 1},
		{[]session.Turn{b, c, d}, 2},
		{[]session.Turn{a, b, d}, 2},
		{[]session.Turn{a}, 1},
		{[]session.Turn{d}, 0},
		{nil, 0},
	} {
		res := TurnsRes{Turns: tc.turns, LiveStatus: session.LiveStatus{Phase: "working"}}
		res.OmitKnownPrefix(req.KnownTurns)
		if res.ReuseCount != tc.reused || basis.Restore(req, &res) != nil || !reflect.DeepEqual(tc.turns, res.Turns) || res.LiveStatus.Phase != "working" {
			t.Fatalf("reused %d of %d, expected %d and original turns with fresh status", res.ReuseCount, len(tc.turns), tc.reused)
		}
	}
	if basis.Restore(req, &TurnsRes{ReuseFrom: 2, ReuseCount: 2}) == nil || basis.Restore(req, &TurnsRes{ReuseCount: -1}) == nil {
		t.Fatal("accepted invalid history window")
	}
	other := req
	other.SessionID = "different"
	if basis.Match(other) != nil {
		t.Fatal("reused across Sessions")
	}
	other = req
	other.TraceSummary = false
	if basis.Match(other) != nil {
		t.Fatal("reused summary for full request")
	}
	alias := TurnsRes{Turns: []session.Turn{a, b, c}, ResolvedID: "new"}
	alias.OmitKnownPrefix(req.KnownTurns)
	if alias.ReuseCount != 0 || NewTurnsBasis(req, alias) != nil {
		t.Fatal("reused across an identity change")
	}
}

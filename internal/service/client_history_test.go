package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestLocalClientHistoryInventory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := axdir.StatePath("clients", fmt.Sprintf("%x.json", sha256.Sum256([]byte("pi\x00Case"))))
	origin := broker.ClientOrigin{Kind: "web", ID: "abcd", Location: "private"}
	history := broker.ClientRegistry{ClientCount: 33, ConnectedCount: 1, LastVisit: &broker.ClientEvent{ClientOrigin: origin, Type: "visit", RunID: "private", At: time.Unix(10, 0)}}
	for i := range history.ClientCount {
		origin.ID = fmt.Sprintf("%032x", i)
		history.Clients = append(history.Clients, broker.ClientRecord{ClientOrigin: origin, PID: 1234, Connected: true})
	}
	write := func() {
		t.Helper()
		if err := axdir.WriteJSON(path, history); err != nil {
			t.Fatal(err)
		}
	}
	write()
	var svc Service
	row := SessionView{Key: "Case", Details: session.Details{ID: "Case", Harness: "pi"}}
	rows := []SessionView{row, row, row, row, row, row}
	rows[1].Host, rows[1].Key = "peer", "peer/Case"
	rows[2].Harness = "omp"
	rows[3].Key, rows[3].ID = "case", "case"
	rows[4].NonAgent = true
	rows[5].ObservedOnly = true
	snap := Snapshot{Sessions: rows}
	svc.addClientHistory(&snap, true)
	if rows[0].ClientHistory != nil || snap.Sessions[0].ClientHistory == nil {
		t.Fatal("inventory missing history or modified a shared Location layout")
	}
	for _, other := range snap.Sessions[1:] {
		if other.ClientHistory != nil {
			t.Fatalf("history crossed identities: %+v", other)
		}
	}
	data, err := json.Marshal(snap.Sessions[0])
	var out struct {
		History struct {
			Count     int                   `json:"client_count"`
			Truncated bool                  `json:"truncated"`
			Clients   []broker.ClientOrigin `json:"clients"`
		} `json:"client_history"`
	}
	if err != nil || json.Unmarshal(data, &out) != nil || out.History.Count != 33 || !out.History.Truncated || len(out.History.Clients) != 32 || out.History.Clients[0].ID != history.Clients[1].ID {
		t.Fatalf("bad bounded history: %s (%v)", data, err)
	}
	for _, forbidden := range []string{"private", "connected", "pid", "last_interaction"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("unexpected %q in %s", forbidden, data)
		}
	}
	first := Snapshot{Sessions: snap.Sessions[:1]}
	next := Snapshot{Sessions: []SessionView{row}}
	svc.addClientHistory(&next, false)
	if len(diffSnapshots(&first, &next)) != 0 {
		t.Fatal("unchanged history triggered an event")
	}
	history.LastInteraction = &broker.ClientEvent{ClientOrigin: origin, Type: "send", At: time.Unix(20, 0)}
	write()
	svc.addClientHistory(&next, false)
	events := diffSnapshots(&first, &next)
	if len(events) != 1 || events[0].Type != EventSessionUpdated || events[0].Session.ClientHistory.LastInteraction == nil || first.Sessions[0].ClientHistory.LastInteraction != nil {
		t.Fatalf("missing independent interaction update: %+v", events)
	}
}

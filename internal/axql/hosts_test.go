package axql_test

import (
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestHostsSchemaAndCompletion(t *testing.T) {
	spec, ok := axql.Schema().Entity("hosts")
	if !ok || !spec.ReadOnly {
		t.Fatal(spec)
	}
	for _, tc := range []struct {
		q, field string
		pos      int
	}{{"SELECT * FROM ho", "hosts", 16}, {"SELECT first FROM hosts", "first_seen", 12}, {"SELECT h.la FROM hosts AS h", "last_seen", 11}} {
		c := axql.Complete(tc.q, tc.pos)
		if !slices.Contains(candidateLabels(c), tc.field) {
			t.Fatalf("%s: %v", tc.q, candidateLabels(c))
		}
	}
	if _, err := axql.Parse("UPDATE hosts SET status = 'closed' WHERE name='local'"); err == nil {
		t.Fatal("accepted host mutation")
	}
	now := time.Unix(1700000000, 0).UTC()
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Now: now, Hosts: []axql.Row{{"name": "local", "status": "local", "configured": true, "id": "l"}, {"name": "past", "status": "disconnected", "configured": false, "id": "p", "last_seen": now.Add(-48 * time.Hour)}}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := axql.Eval(t.Context(), snap, "SELECT name FROM hosts WHERE NOT configured AND last_seen < CURRENT_DATE()-1", axql.RunOptions{})
	if err != nil || len(res.Rows) != 1 || res.Rows[0].SourceKey != "p" || res.Rows[0].Values[0] != "past" {
		t.Fatalf("%+v %v", res, err)
	}
}

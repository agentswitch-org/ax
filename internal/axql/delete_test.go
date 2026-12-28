package axql_test

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestDeleteRequiresExactPositiveIdentity(t *testing.T) {
	for _, query := range []string{
		"DELETE FROM sessions", "DELETE FROM sessions WHERE true", "DELETE FROM sessions WHERE live = false",
		"DELETE FROM sessions WHERE id = id", "DELETE FROM sessions WHERE id LIKE %prefix%",
		"DELETE FROM sessions WHERE id IN ('one', id)", "DELETE FROM sessions WHERE id = 'one' OR true",
		"DELETE FROM sessions WHERE NOT (id = 'one')", "DELETE FROM sessions WHERE id NOT IN ('one')",
		"DELETE FROM sessions WHERE id = 'peer/one'", "DELETE FROM sessions WHERE id = ''",
		"DELETE FROM sessions WHERE id = 'one' LIMIT 1", "DELETE FROM sessions WHERE id = 'one' ORDER BY id",
		"DELETE FROM sessions ON 'peer' WHERE id = 'one'", "DELETE FROM locations WHERE path = 'work'",
		"DELETE FROM hosts WHERE id = 'host:local'", "DELETE FROM messages WHERE id = 'one'",
		"DELETE FROM session_locations WHERE id = 'one'", "DELETE FROM host_summary WHERE id = 'one'",
		"DELETE FROM sessions WHERE id = 'one'; DELETE FROM sessions WHERE id = 'two'",
	} {
		if _, err := axql.Parse(query); err == nil {
			t.Errorf("accepted %q", query)
		}
	}
	snap, err := axql.NewSnapshot(axql.SnapshotInput{Sessions: []axql.Row{
		{"id": "one", "live": false}, {"id": "two", "live": true}, {"id": "three", "live": false},
	}})
	if err != nil {
		t.Fatal(err)
	}
	const query = `delete from sessions as s where (not s.live) AND s.id IN ('one', 'two');`
	res, err := axql.Eval(t.Context(), snap, query, axql.RunOptions{})
	if err != nil || res.Kind != axql.StmtDelete || res.TotalMatched != 1 || res.Update.Targets[0].SourceKey != "one" {
		t.Fatalf("target selection: %+v %v", res, err)
	}
	if _, err := axql.Eval(t.Context(), snap, query, axql.RunOptions{PageLimit: 1}); err == nil {
		t.Fatal("paged DELETE")
	}
	const prefix = "DELETE FROM "
	if got := candidateLabels(axql.Complete(prefix, len(prefix))); !slices.Equal(got, []string{"locations", "sessions"}) {
		t.Fatalf("DELETE entities: %v", got)
	}
}

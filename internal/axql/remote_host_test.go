package axql_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axql"
)

func TestOnHostParsingAndWithoutTargetHost(t *testing.T) {
	cases := []struct {
		name         string
		query        string
		wantHost     string
		wantStripped string
	}{
		{
			name:         "create_no_on",
			query:        "CREATE LOCATION 'work'",
			wantHost:     "",
			wantStripped: "CREATE LOCATION 'work'",
		},
		{
			name:         "create_on_host",
			query:        "CREATE LOCATION 'work' ON 'box'",
			wantHost:     "box",
			wantStripped: "CREATE LOCATION 'work'",
		},
		{
			name:         "create_on_host_mux_semi",
			query:        "CREATE LOCATION 'tmux::work' on ' box-1 ';",
			wantHost:     "box-1",
			wantStripped: "CREATE LOCATION 'tmux::work';",
		},
		{
			name:         "create_on_local",
			query:        "CREATE LOCATION 'work' ON 'local'",
			wantHost:     "local",
			wantStripped: "CREATE LOCATION 'work'",
		},
		{
			name:         "create_on_host_parenthesized",
			query:        "CREATE LOCATION 'work' ON ('box')",
			wantHost:     "box",
			wantStripped: "CREATE LOCATION 'work'",
		},
		{
			name:         "create_on_host_double_parens_semi",
			query:        "CREATE LOCATION 'work' ON (('box'));",
			wantHost:     "box",
			wantStripped: "CREATE LOCATION 'work';",
		},
		{
			name:         "update_on_host_parenthesized",
			query:        "UPDATE sessions SET group = 'x' ON ('box') WHERE id = 'box/1'",
			wantHost:     "box",
			wantStripped: "UPDATE sessions SET group = 'x' WHERE id = 'box/1'",
		},
		{
			name:         "update_status_on_host",
			query:        "UPDATE sessions SET status = 'archived' ON 'box' WHERE id = 'box/s1'",
			wantHost:     "box",
			wantStripped: "UPDATE sessions SET status = 'archived' WHERE id = 'box/s1'",
		},
		{
			name:         "update_meta_multi_on_host",
			query:        "UPDATE sessions SET group = 'ops', labels = 'env=prod', archived = TRUE ON 'west' WHERE harness = 'claude';",
			wantHost:     "west",
			wantStripped: "UPDATE sessions SET group = 'ops', labels = 'env=prod', archived = TRUE WHERE harness = 'claude';",
		},
		{
			name:         "update_place_order_limit_on_host",
			query:        "UPDATE sessions SET location = 'tmux::work' ON 'east' ORDER BY created_timestamp ASC LIMIT 5",
			wantHost:     "east",
			wantStripped: "UPDATE sessions SET location = 'tmux::work' ORDER BY created_timestamp ASC LIMIT 5",
		},
		{
			name:         "update_place_where_order_limit_on_host",
			query:        "UPDATE sessions SET location = 'work' ON 'east' WHERE harness = 'pi' ORDER BY updated_timestamp DESC LIMIT 3",
			wantHost:     "east",
			wantStripped: "UPDATE sessions SET location = 'work' WHERE harness = 'pi' ORDER BY updated_timestamp DESC LIMIT 3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := axql.Parse(tc.query)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.query, err)
			}
			if got := q.TargetHost(); got != tc.wantHost {
				t.Fatalf("TargetHost() = %q, want %q", got, tc.wantHost)
			}
			stripped := q.WithoutTargetHost()
			if stripped != tc.wantStripped {
				t.Fatalf("WithoutTargetHost() = %q, want %q", stripped, tc.wantStripped)
			}
			re, err := axql.Parse(stripped)
			if err != nil {
				t.Fatalf("re-parse stripped %q: %v", stripped, err)
			}
			if re.TargetHost() != "" {
				t.Fatalf("re-parsed stripped query still has TargetHost=%q", re.TargetHost())
			}
		})
	}

	// Contextual ON must not break SELECT column aliases named "on".
	if _, err := axql.Parse("SELECT id AS on FROM sessions"); err != nil {
		t.Fatalf("SELECT alias 'on' broke: %v", err)
	}
}

func TestOnHostValidationDiagnostics(t *testing.T) {
	semanticCases := []struct {
		name  string
		query string
	}{
		{"empty_create", "CREATE LOCATION 'work' ON ''"},
		{"whitespace_create", "CREATE LOCATION 'work' ON '   '"},
		{"null_create", "CREATE LOCATION 'work' ON NULL"},
		{"slash_create", "CREATE LOCATION 'work' ON 'a/b'"},
		{"backslash_create", `CREATE LOCATION 'work' ON E'a\\b'`},
		{"control_newline", `CREATE LOCATION 'work' ON E'box\n1'`},
		{"control_tab", `CREATE LOCATION 'work' ON E'box\t1'`},
		{"internal_space", "CREATE LOCATION 'work' ON 'my box'"},
		{"leading_dash", "CREATE LOCATION 'work' ON '-box'"},
		{"too_long", "CREATE LOCATION 'work' ON '" + strings.Repeat("a", 65) + "'"},
		{"ident_not_string", "CREATE LOCATION 'work' ON box"},
		{"update_empty", "UPDATE sessions SET status = 'archived' ON '' WHERE id = '1'"},
		{"update_slash", "UPDATE sessions SET group = 'x' ON 'a/b' WHERE id = '1'"},
		{"update_control", `UPDATE sessions SET group = 'x' ON E'a\rb' WHERE id = '1'`},
	}

	for _, tc := range semanticCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := axql.Parse(tc.query)
			if err == nil {
				t.Fatalf("expected error for %q", tc.query)
			}
			ae, ok := axql.AsError(err)
			if !ok || len(ae.Diagnostics) == 0 {
				t.Fatalf("expected structured *axql.Error for %q, got %v", tc.query, err)
			}
			if ae.Diagnostics[0].Kind != axql.DiagSemantic {
				t.Fatalf("%q: diag kind = %q, want %q (full: %v)", tc.query, ae.Diagnostics[0].Kind, axql.DiagSemantic, err)
			}
		})
	}

	// Non-string literal rejected with DiagType.
	if _, err := axql.Parse("CREATE LOCATION 'work' ON 42"); err == nil {
		t.Fatal("expected error for non-string ON literal")
	} else if ae, ok := axql.AsError(err); !ok || len(ae.Diagnostics) == 0 || ae.Diagnostics[0].Kind != axql.DiagType {
		t.Fatalf("expected DiagType for numeric ON, got %v", err)
	}

	// Syntax rejections: missing host, duplicate ON, ON on SELECT, ON after WHERE.
	for _, bad := range []string{
		"CREATE LOCATION 'work' ON",
		"CREATE LOCATION 'work' ON ;",
		"UPDATE sessions SET group = 'x' ON WHERE id = '1'",
		"CREATE LOCATION 'work' ON 'a' ON 'b'",
		"UPDATE sessions SET group = 'x' ON 'a' ON 'b' WHERE id = '1'",
		"SELECT * FROM sessions ON 'box'",
		"UPDATE sessions SET group = 'x' WHERE id = '1' ON 'box'",
	} {
		if _, err := axql.Parse(bad); err == nil {
			t.Fatalf("expected syntax error for %q", bad)
		}
	}
}

func TestOnHostCompletion(t *testing.T) {
	r1 := axql.Complete("CREATE LOCATION 'work' O", len("CREATE LOCATION 'work' O"))
	if !slices.Equal(candidateLabels(r1), []string{"ON"}) {
		t.Fatalf("CREATE LOCATION ON prefix completion = %v, want [ON]", candidateLabels(r1))
	}
	applied, ok := applyCompletion("CREATE LOCATION 'work' O", r1, "ON")
	if !ok || applied != "CREATE LOCATION 'work' ON" {
		t.Fatalf("CREATE LOCATION ON apply = %q (ok=%v)", applied, ok)
	}

	r2 := axql.Complete("CREATE LOCATION 'work' ON ", len("CREATE LOCATION 'work' ON "))
	if r2.Context != "target_host" || len(r2.Candidates) != 0 {
		t.Fatalf("after CREATE LOCATION ON: %+v", r2)
	}

	r3 := axql.Complete("UPDATE sessions SET group = 'x', name = 'y' ", len("UPDATE sessions SET group = 'x', name = 'y' "))
	if !slices.Equal(candidateLabels(r3), []string{"ON", "WHERE"}) {
		t.Fatalf("after multi-SET: %v, want [ON WHERE]", candidateLabels(r3))
	}

	r4 := axql.Complete("UPDATE sessions SET group = 'x' ON ", len("UPDATE sessions SET group = 'x' ON "))
	if r4.Context != "target_host" || len(r4.Candidates) != 0 {
		t.Fatalf("after UPDATE ON: %+v", r4)
	}

	r5 := axql.Complete("UPDATE sessions SET location = 'work' ON 'box' WHERE harness = 'pi' ", len("UPDATE sessions SET location = 'work' ON 'box' WHERE harness = 'pi' "))
	if !slices.Contains(candidateLabels(r5), "ORDER BY") {
		t.Fatalf("expected ORDER BY after placement ON+WHERE, got %v", candidateLabels(r5))
	}
}

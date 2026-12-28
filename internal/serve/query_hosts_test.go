package serve

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestAXQLHTTPHosts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const token = "axql-hosts-test-token-0123456789abcdef"
	cfg := config.Config{NodeID: "here", Mux: "none", Hosts: []config.Host{{Name: "current", Transport: "ssh hidden-address"}}}
	rep := wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "hidden-identity", Hostname: "hidden-hostname"}
	if err := service.RecordHostReport(cfg, config.Host{Name: "retired"}, rep, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := service.RecordHostReport(cfg, config.Host{Name: "removed"}, wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "private-node"}, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
		if h.Name != "current" {
			t.Error(h.Name)
		}
		return rep, nil
	}})
	const q = "SELECT * FROM hosts;"
	page, err := svc.AXQL(t.Context(), service.AXQLRequest{Query: q, PageSize: 1, OwnerHistory: true}, true)
	if err != nil || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	srv, err := New(Options{Token: token, Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1:7742/api/v1/query"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		text := w.Body.String()
		if w.Code != status {
			t.Fatalf("%s %d %s", body, w.Code, text)
		}
		for _, secret := range []string{"retired", "removed", "2023-11-14", "hidden-", "private-node"} {
			if strings.Contains(text, secret) {
				t.Fatalf("leak: %s", text)
			}
		}
		return text
	}
	for _, query := range []string{q, "SELECT name,status,first_seen,last_seen FROM hosts ORDER BY last_seen DESC;"} {
		body := call("POST", "", fmt.Sprintf(`{"query":%q}`, query), 200)
		if !strings.Contains(body, `"current","online"`) || !strings.Contains(body, `"local","local"`) {
			t.Fatal(body)
		}
	}
	if body := call("POST", "", `{"query":"SELECT * FROM hosts;","local_only":true}`, 200); strings.Contains(body, "current") {
		t.Fatal(body)
	}
	call("POST", "", `{"query":"SELECT * FROM hosts;","owner_history":true}`, 400)
	call("POST", "", fmt.Sprintf(`{"query":%q,"cursor":%q}`, q, page.NextCursor), 409)
	if schema := call("GET", "/schema", "", 200); !strings.Contains(schema, `"hosts"`) || !strings.Contains(schema, `"last_seen"`) {
		t.Fatal(schema)
	}
	if complete := call("POST", "/complete", `{"query":"SELECT * FROM ho"}`, 200); !strings.Contains(complete, `"hosts"`) {
		t.Fatal(complete)
	}
	cfg.Hosts = nil
	if body := call("POST", "", `{"query":"SELECT * FROM hosts;"}`, 200); strings.Contains(body, "current") {
		t.Fatal(body)
	}
}

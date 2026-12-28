//go:build darwin || linux

package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/service"
)

func TestWebLaunchAndTerminalAttribution(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	const installation = "0123456789abcdef0123456789abcdef"
	const token = "test-secret-token-0123456789abcdef"
	launch := httptest.NewRequest("POST", "/api/v1/sessions", strings.NewReader(fmt.Sprintf(`{"harness":"claude","dir":%q}`, t.TempDir())))
	launch.Header.Set("Authorization", "Bearer "+token)
	launch.Header.Set("X-AX-Web-Client", installation)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, launch)
	if w.Code >= 300 || len(fm.opened) != 1 {
		t.Fatalf("launch: %d %s", w.Code, w.Body)
	}
	var joined broker.ClientOrigin
	srv.planSessionTerm = func(ctx context.Context, _ string, _ service.TerminalOptions) (service.TerminalPlan, error) {
		joined = broker.ClientOriginFrom(ctx)
		return service.TerminalPlan{}, errors.New("stop before upgrade")
	}
	req := httptest.NewRequest("GET", "/api/v1/sessions/s1/terminal?ax_client="+installation, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	srv.ServeHTTP(httptest.NewRecorder(), req)
	if joined.Kind != "web" || joined.ID == "" || !strings.Contains(fm.opened[0], caller.Ref(broker.WithClientOrigin(t.Context(), joined))) {
		t.Fatalf("launch and join differ: %+v, %s", joined, fm.opened[0])
	}
	for _, private := range []string{installation, token, launch.RemoteAddr} {
		if strings.Contains(fm.opened[0], private) {
			t.Fatal("private request data reached the launch command")
		}
	}
}

package serve

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSSEShutdownJoinsIndex(t *testing.T) {
	for _, path := range []string{"/api/v1/events", "/api/v1/sessions/saved/events"} {
		t.Run(path, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			nextRoot := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				indexing, release := make(chan struct{}), make(chan struct{})
				svc := service.New(service.Options{
					Mux:        mux.New("none"),
					LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
					IndexSessions: func(config.Config) []session.Session {
						close(indexing)
						<-release
						return nil
					},
				})
				const token = "test-secret-token-0123456789abcdef"
				srv, err := New(Options{Service: svc, Token: token})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, "GET", path, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				done := make(chan struct{})
				go func() {
					srv.ServeHTTP(httptest.NewRecorder(), req)
					close(done)
				}()
				<-indexing
				cancel()
				synctest.Wait()
				select {
				case <-done:
					t.Error("handler returned with a live index read")
				default:
				}
				// A canceled inventory poll must not continue into node ID creation.
				t.Setenv("XDG_STATE_HOME", nextRoot)
				close(release)
				<-done
				synctest.Wait()
				if _, err := os.Stat(filepath.Join(nextRoot, "ax", "node-id")); !os.IsNotExist(err) {
					t.Errorf("stale snapshot touched the next state root: stat error = %v", err)
				}
			})
		})
	}
}

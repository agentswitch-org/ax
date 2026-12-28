//go:build darwin || linux

package mux

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/wire"
)

// Exercise re-exec and physical viewer proof with this test binary, not an
// installed ax or any existing supervisor, terminal server or agent.
func TestMain(m *testing.M) {
	var err error
	switch {
	case filepath.Base(os.Args[0]) == "ssh":
		err = rexFixtureSSH()
	case len(os.Args) == 2 && os.Args[1] == "__ax_supervise":
		err = testcmd.RunOwned(broker.Serve)
	case len(os.Args) > 2 && os.Args[1] == "__ax_fixture":
		// Full-binary tests cannot change how ax supervises real Sessions.
		// End the fixture harness instead, preserving the supervisor's PTY.
		err = testcmd.RunHarness(func(ctx context.Context) error {
			cmd := exec.CommandContext(ctx, os.Args[2], os.Args[3:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			return cmd.Run()
		})
	case len(os.Args) == 4 && os.Args[1] == "__ax_view":
		err = broker.Attach(context.Background(), os.Args[2], os.Args[3], nil)
	case len(os.Args) == 2 && os.Args[1] == "help":
		_, err = fmt.Println("  ax --wrap ")
	case len(os.Args) == 2 && os.Args[1] == "__ax_handoff_dir":
		var dir string
		dir, err = SplitHandoffDir(true)
		if err == nil {
			_, err = fmt.Println(dir)
		}
	case len(os.Args) == 7 && os.Args[1] == "__ax_peer_view":
		err = ExecPeerPopupView(os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6])
	case len(os.Args) == 6 && os.Args[1] == "__ax_peer_attach":
		err = ExecPeerSplitAttach(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
	default:
		os.Exit(m.Run())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// No network or user SSH configuration. Keep the transport PID and argv
// intact while the fixture joins a separate, private broker as the peer.
func rexFixtureSSH() error {
	root := filepath.Dir(os.Args[0])
	if err := os.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer")); err != nil {
		return err
	}
	if len(os.Args) >= 6 &&
		(slices.Equal(os.Args[1:5], []string{"-t", "fixture", "env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'"}) ||
			slices.Equal(os.Args[1:5], []string{"-t", "fixture", "'ax'", "'attach'"})) {
		fmt.Printf("PEER-ATTACH %s\n", strings.Join(os.Args[5:], " "))
		_, _ = io.Copy(os.Stdout, os.Stdin)
		return nil
	}
	info, ok := broker.Lookup("fixture")
	if len(os.Args) == 8 && ok && slices.Equal(os.Args[1:7], []string{"-t", "fixture", "'ax'", "'__ax_view'", "'fixture'", "'" + info.RunID + "'"}) {
		return broker.AttachPopup(context.Background(), info.ID, info.RunID, strings.Trim(os.Args[7], "'"), nil)
	}
	if !strings.Contains(strings.Join(os.Args, " "), "list") {
		if !ok {
			return fmt.Errorf("no fixture peer")
		}
		return fmt.Errorf("unexpected fixture transport")
	}
	// Both discovery and revalidation can ask for --all. Only hold the
	// response once the private server actually contains the SSH tab.
	hold := filepath.Join(root, "hold")
	if _, err := os.Stat(hold); err == nil {
		sid := os.Getenv("AX_REX_ORIGIN_SESSION")
		r := currentRex()
		view, _, err := r.placeView(Location{Instance: r.generation, SessionID: sid})
		if err != nil {
			return err
		}
		if len(view.Windows) == 2 {
			for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
				if _, err := os.Stat(hold); os.IsNotExist(err) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "report"))
	if err != nil {
		return err
	}
	var rep wire.Report
	if err := json.Unmarshal(data, &rep); err != nil {
		return err
	}
	if ok && slices.Contains(os.Args, "'--popup-viewers'") && len(rep.Sessions) > 0 {
		rep.Sessions[0].PopupSources = &info.PopupSources
	}
	return json.NewEncoder(os.Stdout).Encode(rep)
}

func managedFixture(t *testing.T, root string) broker.Info {
	t.Helper()
	testcmd.OwnSupervisors(t)
	info, err := broker.Start(context.Background(), broker.Spec{ID: "fixture", Harness: "fixture", Dir: root, Argv: []string{"/bin/sh", "-c", "echo POPUP-READY; exec /bin/cat"}, Env: os.Environ(), Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func checkManagedFocus(t *testing.T, info broker.Info, pid int) {
	t.Helper()
	r := broker.LookupClients(t.Context(), info.Harness, info.ID, info.RunID)
	if r == nil || r.LastInteraction != nil || (r.LastVisit == nil) != (pid == 0) {
		t.Fatalf("unexpected activity for viewer %d: %+v", pid, r)
	}
	if pid != 0 && (r.LastVisit.PID != pid || r.LastVisit.RunID != info.RunID || r.LastVisit.Kind != "tty") {
		t.Fatalf("wrong visit: %+v, want physical viewer %d", r.LastVisit, pid)
	}
}

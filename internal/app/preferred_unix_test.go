//go:build darwin || linux

package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/google/uuid"
)

func TestManagedPreferredTargetMove(t *testing.T) {
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables isolated tmux")
	}
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='tmux'\n")
	socket := "ax-pref-" + uuid.NewString()
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	defer func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() }()
	origin := run("-f", "/dev/null", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}", "/bin/cat")
	t.Setenv("TMUX", run("display-message", "-p", "#{socket_path},#{pid},0"))
	t.Setenv("TMUX_PANE", origin)
	info, err := broker.Start(t.Context(), broker.Spec{ID: uuid.NewString(), Harness: "fixture", Format: "fixture", Dir: home, Argv: []string{"/bin/cat"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), info.ID, info.RunID)
	wait := func(n int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			now, ok := broker.Lookup(info.ID)
			if ok && now.RunID == info.RunID && len(now.Clients) == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected %d viewers, got %+v", n, now)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	snapshot := func() string {
		return run("list-panes", "-a", "-F", "#{session_id}:#{window_id}:#{pane_id}:#{pane_pid}:#{window_active}:#{pane_active}:#{window_layout}:#{@ax_session}")
	}
	unchanged := func(before string, clients []int) {
		t.Helper()
		now, ok := broker.Lookup(info.ID)
		if !ok || now.RunID != info.RunID || now.PID != info.PID || !slices.Equal(now.Clients, clients) || snapshot() != before {
			t.Fatal("Move changed the run, attachments, native layout, pane identity or focus")
		}
	}
	a := App{mux: mux.New("tmux")}
	svc := service.New(service.Options{Mux: a.mux})
	v := a.listView("", retention.All, false)
	if len(v.Sessions) != 1 || !v.Sessions[0].Managed || len(v.Inventory.LiveSessions) != 0 {
		t.Fatal("expected a headless managed run")
	}
	homeTarget := v.Inventory.Origin
	before := snapshot()
	if _, err := svc.MoveSessionAtRun(t.Context(), info.ID, homeTarget, info.RunID); err == nil || !strings.Contains(err.Error(), "ax attach") {
		t.Fatalf("headless exact Move: %v", err)
	}
	if _, failed := svc.MoveSelected(t.Context(), v.Config, v.Sessions, v.Sessions, mux.Location{Session: "Review"}); failed[info.ID] == nil {
		t.Fatal("headless picker accepted a new Target")
	}
	if err := svc.MoveLive(t.Context(), v.Config, v.Sessions, info.ID, "review", mux.Location{}); err == nil {
		t.Fatal("headless CLI accepted a new parent")
	}
	unchanged(before, nil)

	// Attach independently of Move. The first selection was headless and
	// must still be valid for the same run once the destination is attached.
	first := run("new-window", "-d", "-t", "work:", "-n", "first", "-P", "-F", "#{pane_id}", self(), "__ax_view", info.ID, info.RunID)
	wait(1)
	if err := svc.MoveLive(t.Context(), v.Config, v.Sessions, info.ID, "tmux::work", mux.Location{}); err != nil {
		t.Fatal(err)
	}
	v = a.listView("", retention.All, false)
	firstTarget := v.Targets.Native[info.ID].Location
	if !firstTarget.IsTarget() || firstTarget.Key() == homeTarget.Key() {
		t.Fatal("did not select the attached child of work")
	}
	one := v.Sessions
	second := run("new-session", "-d", "-s", "ax-review", "-n", "second", "-P", "-F", "#{pane_id}", self(), "__ax_view", info.ID, info.RunID)
	wait(2)
	t.Setenv("TMUX_PANE", second)
	t.Setenv("AX_ORIGIN_TMUX_PANE", second)
	v = a.listView("", retention.All, false)
	rep := listReport(v)
	if len(rep.Sessions) != 1 || len(rep.Sessions[0].LocationKeys) != 2 || v.OriginKey() != info.ID || v.Inventory.LiveSessions[info.ID].ID != second ||
		rep.Sessions[0].PreferredLocationKey != firstTarget.Key() || v.Targets.Native[info.ID].ID != first {
		t.Fatal("caller displaced preference or hid another attachment")
	}
	other := v.Inventory.LiveSessions[info.ID].Location
	check := func(want string, count int) {
		t.Helper()
		got, err := svc.Inspect(t.Context(), info.ID, service.InspectOptions{ReadOnly: true})
		if err != nil || got.RunID != info.RunID || got.PreferredLocationKey != want || len(got.LocationKeys) != count || want != "" && !slices.Contains(got.LocationKeys, want) || got.Capabilities.Send {
			t.Fatalf("inspect: %+v, %v; want %q", got, err, want)
		}
	}
	before = snapshot()
	clients := v.Sessions[0].ManagedRun.Clients
	if placed, failed := svc.MoveSelected(t.Context(), v.Config, one, v.Sessions, other); len(failed) != 0 || placed != other {
		t.Fatalf("new attachment rejected: %+v, %v", placed, failed)
	}
	check(other.Key(), 2)
	for _, stale := range []string{"", "expired"} {
		if _, err := svc.MoveSessionAtRun(t.Context(), info.ID, firstTarget, stale); err == nil {
			t.Fatal("accepted a stale Web selection")
		}
	}
	for _, bad := range []mux.Location{
		homeTarget,
		{Instance: homeTarget.Instance, SessionID: homeTarget.SessionID},
		{Instance: homeTarget.Instance, SessionID: "$99999", Session: "work"},
		{Instance: homeTarget.Instance, SessionID: homeTarget.SessionID, WindowID: "@99999", Window: homeTarget.Window},
		{Instance: homeTarget.Instance, Session: "work", WindowID: homeTarget.WindowID},
	} {
		if _, err := svc.MoveSessionAtRun(t.Context(), info.ID, bad, info.RunID); err == nil {
			t.Fatalf("accepted missing, unattached or stale address: %+v", bad)
		}
	}
	check(other.Key(), 2)
	if placed, err := svc.MoveSessionAtRun(t.Context(), info.ID, firstTarget, info.RunID); err != nil || placed != firstTarget {
		t.Fatalf("exact Move: %+v, %v", placed, err)
	}
	check(firstTarget.Key(), 2)
	oldExit := exitFn
	t.Cleanup(func() { exitFn = oldExit })
	cli := func(success bool, flag, value string) {
		t.Helper()
		code := 0
		exitFn = func(c int) { code = c }
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout(t, func() { a.Move([]string{info.ID, flag, value}) })
		})
		if success && (code != 0 || !strings.Contains(stdout, "preferred Location") || stderr != "") ||
			!success && (code == 0 || stdout != "" || stderr == "") {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q", flag, code, stdout, stderr)
		}
	}
	cli(true, "--to", "review")
	svc = service.New(service.Options{Mux: a.mux}) // separate CLI observation
	check(other.Key(), 2)
	cli(true, "--location-json", fmt.Sprintf(`{"instance":%q,"session_id":%q,"window_id":%q}`, firstTarget.Instance, firstTarget.SessionID, firstTarget.WindowID))
	svc = service.New(service.Options{Mux: a.mux})
	check(firstTarget.Key(), 2)
	cli(false, "--location-json", `{"session_id":"$0"}`)
	cli(false, "--to", "not-attached")
	unchanged(before, clients)

	third := run("new-window", "-d", "-t", "ax-review:", "-n", "third", "-P", "-F", "#{pane_id}", self(), "__ax_view", info.ID, info.RunID)
	wait(3)
	before = snapshot()
	now, _ := broker.Lookup(info.ID)
	cli(false, "--to", "review")
	svc = service.New(service.Options{Mux: a.mux})
	check(firstTarget.Key(), 3)
	unchanged(before, now.Clients)
	run("kill-pane", "-t", third)
	run("kill-pane", "-t", first)
	wait(1)
	check("", 1)
	before = snapshot()
	if _, failed := svc.MoveSelected(t.Context(), v.Config, v.Sessions, v.Sessions, firstTarget); failed[info.ID] == nil {
		t.Fatal("rerouted a vanished Target")
	}
	if err := svc.MoveLive(t.Context(), v.Config, v.Sessions, info.ID, "", other); err != nil {
		t.Fatalf("loss of an unrelated attachment invalidated the run: %v", err)
	}
	check(other.Key(), 1)
	unchanged(before, clients[1:])
	run("kill-pane", "-t", second)
	wait(0)
	before = snapshot()
	if err := svc.MoveLive(t.Context(), v.Config, v.Sessions, info.ID, "", other); err == nil {
		t.Fatal("recreated a disappeared attachment")
	}
	unchanged(before, nil)
}

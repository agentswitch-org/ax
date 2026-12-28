//go:build darwin || linux

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/google/uuid"
)

func registryFor(t *testing.T, i Info) *ClientRegistry {
	t.Helper()
	r := LookupClients(t.Context(), i.Harness, i.ID, i.RunID)
	if r == nil || len(r.Clients) != r.ClientCount {
		t.Fatalf("missing or inconsistent registry: %+v", r)
	}
	return r
}

func TestRegistryLifetimeAndVisits(t *testing.T) {
	spec := isolate(t)
	ctx := WithClientOrigin(t.Context(), ClientOrigin{Kind: "cli", ID: "private-source"})
	i, err := Start(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Stop(context.Background(), i.ID, i.RunID) })
	first := registryFor(t, i)
	if first.ClientCount != 1 || first.Creator == nil || first.Creator.PID != os.Getpid() || first.Creator.Kind != "cli" || first.Creator.ID == "private-source" || first.LastVisit != nil || first.LastInteraction != nil {
		t.Fatalf("unexpected launch: %+v creator=%+v", first, first.Creator)
	}
	browser := WithClientOrigin(t.Context(), ClientOrigin{Kind: "web", ID: "private-browser", Location: "tab:2"})
	join := func() *Client {
		t.Helper()
		c, err := Open(browser, i.ID, i.RunID, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		until(t, c, "ready")
		return c
	}
	a, b := join(), join()
	a.Close()
	if err := b.Resize(90, 30); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"\x1b[<6", "4;2;3M", "\x1b[6;2~", "\x1b[I", "\x1b]10;rgb:ffff", "/ffff/ffff\a", "\x1b[?62;1c"} {
		if _, err := b.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Readiness(ctx, i.ID, i.RunID); err != nil {
		t.Fatal(err)
	}
	visit := registryFor(t, i)
	if visit.ConnectedCount != 1 || visit.ClientCount != 2 || !visit.Clients[1].Connected || visit.LastVisit == nil || visit.LastVisit.Location != "tab:2" || visit.LastVisit.ID != visit.Clients[1].ID || visit.LastInteraction != nil {
		t.Fatalf("passive traffic: %+v interaction=%+v", visit, visit.LastInteraction)
	}
	if _, err := b.Write([]byte("private-input\r")); err != nil {
		t.Fatal(err)
	}
	last := registryFor(t, i).LastInteraction
	if last == nil || last.ID != visit.LastVisit.ID || last.PID != os.Getpid() || last.Type != "input" || last.RunID != i.RunID || last.At.Before(visit.LastVisit.At) {
		t.Fatalf("viewer input: %+v", last)
	}
	b.Close()
	eventually(t, func() bool { return registryFor(t, i).ConnectedCount == 0 })
	c := join()
	back := registryFor(t, i)
	if back.ClientCount != 2 || back.LastVisit.ID != last.ID || !back.LastVisit.At.After(last.At) || *back.LastInteraction != *last {
		t.Fatalf("revisit reset interaction: %+v", back)
	}
	c.Close()
	if err := Send(ctx, i.ID, i.RunID, "private-prompt", false, false); err != nil {
		t.Fatal(err)
	}
	staged := registryFor(t, i)
	if staged.LastInteraction.Type != "stage" || staged.LastInteraction.ID != first.Creator.ID || staged.ClientCount != 2 || *staged.LastVisit != *back.LastVisit {
		t.Fatalf("staged: %+v", staged)
	}
	if err := Stop(ctx, i.ID, i.RunID); err != nil {
		t.Fatal(err)
	}
	if r := LookupClients(ctx, "other", i.ID, ""); r != nil {
		t.Fatalf("client history crossed harnesses: %+v", r)
	}
	stopped := LookupClients(ctx, spec.Harness, i.ID, "")
	if stopped == nil || stopped.ConnectedCount != 0 || stopped.Clients[1].Connected || *stopped.LastInteraction != *staged.LastInteraction {
		t.Fatalf("stopped history: %+v", stopped)
	}
	data, err := os.ReadFile(registryPath(i.Harness, i.ID))
	if err != nil || strings.Contains(string(data), "private-") {
		t.Fatalf("registry missing or leaked client source or input: %v", err)
	}
	second := start(t, spec)
	r := registryFor(t, second)
	if second.RunID == i.RunID || *r.Creator != *first.Creator || r.ClientCount != 3 || r.ConnectedCount != 0 || *r.LastVisit != *back.LastVisit || *r.LastInteraction != *staged.LastInteraction {
		t.Fatalf("restart: %+v", r)
	}
	if err := Send(ctx, second.ID, second.RunID, "submit", true, false); err != nil {
		t.Fatal(err)
	}
	if e := registryFor(t, second).LastInteraction; e.Type != "send" || e.RunID != second.RunID || e.ID != first.Creator.ID {
		t.Fatalf("new run: %+v", e)
	}
}

func TestRegistryGuardedInputAndRefusals(t *testing.T) {
	i, _ := startReadyHarness(t, "raw-bp", "")
	eventually(t, func() bool {
		st, err := Readiness(t.Context(), i.ID, i.RunID)
		return err == nil && st.PTYReady()
	})
	ctx := WithClientOrigin(t.Context(), ClientOrigin{Kind: "acp", ID: "editor"})
	seq, err := SendReady(ctx, i.ID, i.RunID, "prompt", 0)
	if err != nil {
		t.Fatal(err)
	}
	sent := registryFor(t, i)
	if sent.LastInteraction == nil || sent.LastInteraction.Kind != "acp" || sent.LastInteraction.Type != "send" || sent.LastVisit != nil || sent.ClientCount != 2 {
		t.Fatalf("guarded send: %+v", sent)
	}
	other := WithClientOrigin(ctx, ClientOrigin{Kind: "http", ID: "rejected"})
	if _, err := SendReady(other, i.ID, i.RunID, "reject", 0); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
	if _, err := InterruptReady(other, i.ID, i.RunID, 0); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
	if c, err := Open(other, "wrong", i.RunID, 80, 24); err == nil {
		c.Close()
		t.Fatal("opened wrong Session")
	}
	if err := Send(other, "wrong", i.RunID, "reject", true, false); err == nil {
		t.Fatal("sent to wrong Session")
	}
	if r := registryFor(t, i); r.ClientCount != 2 || *r.LastInteraction != *sent.LastInteraction || r.LastVisit != nil {
		t.Fatalf("refusal recorded as activity: %+v", r)
	}
	if _, err := InterruptReady(ctx, i.ID, i.RunID, seq); err != nil {
		t.Fatal(err)
	}
	if e := registryFor(t, i).LastInteraction; e.ID != sent.LastInteraction.ID || e.Type != "interrupt" || e.PID != os.Getpid() {
		t.Fatalf("interrupt actor: %+v", e)
	}
	for n, kind := range []string{"mcp", "http"} {
		client := WithClientOrigin(ctx, ClientOrigin{Kind: kind, ID: "shared-source"})
		for range 2 {
			if err := Send(client, i.ID, i.RunID, "message", true, false); err != nil {
				t.Fatal(err)
			}
		}
		if r := registryFor(t, i); r.ClientCount != 3+n || r.LastInteraction.Kind != kind || r.LastInteraction.Type != "send" {
			t.Fatalf("transport identity: %+v", r)
		}
	}
}

func TestRegistryNativeViewerIdentityAndOwnership(t *testing.T) {
	spec := isolate(t)
	spec.Harness = "omp"
	i := start(t, spec)
	if err := live.StartOMP(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	report := func(id string) {
		t.Helper()
		if err := axdir.WriteFileAtomic(routePath(i.PID), []byte(i.ID+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report(i.ID)
	defer report(i.ID)
	for _, key := range []string{"HERDR_SOCKET_PATH", "ZELLIJ_PANE_ID", "HC_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	cmd, tty := launchViewer(t, i, "TERM_PROGRAM=tern", "TERN_PANE_SOCKET=/private/example.sock", "TERN_PANE=4", "TERN_WINDOW_KEY=w1")
	until(t, tty, "ready")
	visit := registryFor(t, i).LastVisit
	if visit == nil || visit.Kind != "tty" || visit.PID != cmd.Process.Pid || !strings.Contains(visit.Location, "/pane:4/window:w1") || strings.Contains(visit.Location, "example.sock") {
		t.Fatalf("native attribution: %+v", visit)
	}
	tty.WriteString("ok\r")
	until(t, tty, "<ok>")
	eventually(t, func() bool {
		r := LookupClients(t.Context(), i.Harness, i.ID, "")
		return r != nil && r.LastInteraction != nil && r.LastInteraction.ID == visit.ID
	})
	last := registryFor(t, i).LastInteraction
	report("")
	tty.WriteString("gap\r")
	until(t, tty, "<gap>")
	if pids, err := PhysicalViewers(t.Context()); err != nil || !slices.Equal(pids, []int{cmd.Process.Pid}) {
		t.Fatalf("physical viewer lost during identity gap: %v, %v", pids, err)
	}
	if LookupClients(t.Context(), i.Harness, i.ID, i.RunID) != nil {
		t.Fatal("identity gap returned live client history")
	}
	next := i
	next.ID = uuid.NewString()
	report(next.ID)
	r := registryFor(t, next)
	if r.Creator != nil || r.LastInteraction != nil || r.LastVisit != nil || r.ConnectedCount != 1 || r.Clients[0].ID != visit.ID {
		t.Fatalf("switched client history: %+v", r)
	}
	report(i.ID)
	if r = registryFor(t, i); *r.LastInteraction != *last || *r.LastVisit != *visit {
		t.Fatalf("input during ownership loss: %+v", r)
	}
	tty.WriteString("\x1d")
	drainViewer(t, cmd, tty, true)
	eventually(t, func() bool {
		pids, err := PhysicalViewers(t.Context())
		return err == nil && len(pids) == 0
	})
}

func TestRegistryPhysicalConnectionVisits(t *testing.T) {
	for _, key := range []string{"HERDR_SOCKET_PATH", "ZELLIJ_PANE_ID", "HC_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	spec := isolate(t)
	spec.LaunchKey = uuid.NewString()
	spec.Argv[2] = `echo scroll-mark; n=1; while [ "$n" -le 32 ]; do echo "row-$n"; n=$((n+1)); done; ` + spec.Argv[2]
	i := start(t, spec)
	cmd, tty := launchViewerArgs(t, []string{"__ax_run", i.LaunchKey, i.ID, i.Harness, i.Format, i.RunID}, "AX_PENDING_VISIT="+i.LaunchKey, "REX_BLOCK=launch")
	until(t, tty, "ready")
	pid := cmd.Process.Pid
	joined, ok := Lookup(i.ID)
	if !ok || len(joined.Clients) != 1 || joined.Clients[0] != pid {
		t.Fatalf("missing private viewer: %+v", joined)
	}
	first := registryFor(t, i).LastVisit
	if first == nil || first.PID != pid || first.RunID != i.RunID || first.Kind != "tty" {
		t.Fatalf("wrong Rex launch actor: %+v", first)
	}
	tty.WriteString("\x1b[5;2~")
	until(t, tty, "scroll-mark")
	tty.WriteString("\x1b[1;2F")
	until(t, tty, "ready")
	if r := registryFor(t, i); *r.LastVisit != *first || r.LastInteraction != nil {
		t.Fatalf("scroll changed activity: %+v", r)
	}
	tty.WriteString("hello\r")
	until(t, tty, "<hello>")
	last := registryFor(t, i).LastInteraction
	if last == nil || last.PID != pid {
		t.Fatalf("missing physical input: %+v", last)
	}
	// A second terminal records its own visit. An old visit request must
	// not be able to redirect that record to the first connection.
	other, dst := launchViewer(t, i, "REX_BLOCK=other")
	until(t, dst, "<hello>")
	second := registryFor(t, i)
	if second.ConnectedCount != 2 || second.LastVisit.PID != other.Process.Pid || second.LastVisit.ID == first.ID || *second.LastInteraction != *last {
		t.Fatalf("second terminal join: %+v", second)
	}
	_, rep := viewerHandshake(t, i, "visit", i.ID)
	if rep.Error == "" {
		t.Fatal("accepted a visit for another connection")
	}
	if r := registryFor(t, i); *r.LastVisit != *second.LastVisit || *r.LastInteraction != *last {
		t.Fatalf("rejected visit changed activity: %+v", r)
	}
	dst.WriteString("shared\r")
	until(t, tty, "<shared>")
	r := registryFor(t, i)
	if *r.LastVisit != *second.LastVisit || r.LastInteraction.PID != other.Process.Pid || r.LastInteraction.ID != second.LastVisit.ID {
		t.Fatalf("second terminal input misattributed: %+v", r)
	}
	tty.WriteString("\x1d")
	drainViewer(t, cmd, tty, true)
	dst.WriteString("\x1d")
	drainViewer(t, other, dst, true)
	eventually(t, func() bool { return registryFor(t, i).ConnectedCount == 0 })
	again, next := launchViewer(t, i, "REX_BLOCK=other")
	until(t, next, "<shared>")
	if after := registryFor(t, i); after.LastVisit.PID != again.Process.Pid || after.LastVisit.ID != r.LastInteraction.ID || *after.LastInteraction != *r.LastInteraction {
		t.Fatalf("rejoin did not preserve interaction: %+v", after)
	}
	next.WriteString("\x1d")
	drainViewer(t, again, next, true)
}

// Inspect the actual wire reply from a foreground PTY, not the subset a
// current client decodes. Include a former handle as an older client could.
func viewerHandshake(t *testing.T, i Info, op, id string) (int, reply) {
	t.Helper()
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"Op": op, "ID": id, "RunID": i.RunID, "Viewport": true, "ViewerHandle": 2,
		"Origin": ClientOrigin{Kind: "tty", ID: "fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd, tty := launchViewerArgs(t, []string{"handshake", filepath.Join(dir, i.RunID+".sock"), string(req)})
	data := drainViewer(t, cmd, tty, true)
	var rep reply // the old client must still be able to decode this
	if err := json.Unmarshal([]byte(data), &rep); err != nil {
		t.Fatal(err)
	}
	if op == "tty" || op == "open" {
		dec := json.NewDecoder(strings.NewReader(data))
		dec.DisallowUnknownFields()
		var ack struct {
			Info     struct{ ID, RunID string }
			Viewport bool
			Error    string
		}
		if err := dec.Decode(&ack); err != nil {
			t.Fatalf("unexpected viewer metadata: %v", err)
		}
	}
	return cmd.Process.Pid, rep
}

func TestViewerHandshakeIsolation(t *testing.T) {
	spec := isolate(t)
	spec.LaunchKey = uuid.NewString()
	i := start(t, spec)
	first, tty := launchViewer(t, i)
	until(t, tty, "ready")
	for _, op := range []string{"tty", "open"} {
		pid, got := viewerHandshake(t, i, op, i.ID)
		if got.Error != "" || got.Info.ID != i.ID || got.Info.RunID != i.RunID || got.Viewport != (op == "tty") {
			t.Fatalf("%s handshake: %+v", op, got)
		}
		v := registryFor(t, i).LastVisit
		if v == nil || v.PID != pid || v.RunID != i.RunID {
			t.Fatalf("%s visit: %+v", op, v)
		}
		if _, bad := viewerHandshake(t, i, op, "wrong"); bad.Error == "" || bad.Info.ID != "" || *registryFor(t, i).LastVisit != *v {
			t.Fatalf("stale %s handshake: %+v", op, bad)
		}
	}
	if now, ok := Lookup(i.ID); !ok || now.LaunchKey != i.LaunchKey || len(now.Clients) != 1 || now.Clients[0] != first.Process.Pid {
		t.Fatalf("AX discovery lost the original terminal: %+v", now)
	}
	tty.WriteString("\x1d")
	drainViewer(t, first, tty, true)
}

func TestPopupRejectsLegacySupervisor(t *testing.T) {
	spec := isolate(t)
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	run := strings.Repeat("b", 32)
	l, err := net.Listen("unix", filepath.Join(dir, run+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			defer c.Close()
			var req request
			if err = readMessage(c, &req); err == nil {
				err = writeMessage(c, result(Info{ID: spec.ID, RunID: run}, nil))
			}
		}
		done <- err
	}()
	c, _, err := connectReply(t.Context(), dir, request{Op: "tty", ID: spec.ID, RunID: run, PopupSource: strings.Repeat("a", 64)})
	if c != nil || !errors.Is(err, errStale) {
		t.Fatalf("accepted legacy reply without source: %v %v", c, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestViewerLegacySupervisorReply(t *testing.T) {
	spec := isolate(t)
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	run := strings.Repeat("b", 32)
	l, err := net.Listen("unix", filepath.Join(dir, run+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(ioTimeout))
		var req request
		if err = readMessage(c, &req); err == nil {
			err = writeMessage(c, map[string]any{
				"Info":      map[string]any{"ID": spec.ID, "RunID": run, "Clients": []int{10}, "ViewerHandles": []int{1}},
				"LaunchKey": "old", "Viewport": true,
			})
		}
		if err == nil {
			err = writeFrame(c, []byte("ready"))
		}
		done <- err
	}()
	c, ack, err := connectReply(t.Context(), dir, request{Op: "tty", ID: spec.ID, RunID: run, Viewport: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !ack.Viewport || len(ack.Info.Clients) != 0 || ack.LaunchKey != "" || ack.Info.LaunchKey != "" {
		t.Fatalf("retained peer routing metadata: %+v", ack)
	}
	if frame, err := readFrame(c); err != nil || string(frame) != "ready" {
		t.Fatalf("legacy stream: %q, %v", frame, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRegistryLegacyOwner(t *testing.T) {
	spec := isolate(t)
	i := Info{ID: spec.ID, RunID: strings.Repeat("a", 32), Harness: spec.Harness}
	calls := legacySocket(t, i.RunID, i)
	if err := axdir.WriteJSON(registryPath(i.Harness, i.ID), &ClientRegistry{LastVisit: &ClientEvent{Type: "visit", RunID: "previous"}}); err != nil {
		t.Fatal(err)
	}
	var index ClientHistoryIndex
	index.Refresh()
	if r := index.Lookup(i.Harness, i.ID); r == nil || r.LastVisit == nil || r.LastVisit.RunID != "previous" || calls.Load() != 0 {
		t.Fatalf("historical hints depended on a live probe: %+v, calls=%d", r, calls.Load())
	}
	if r := LookupClients(t.Context(), i.Harness, i.ID, i.RunID); r != nil {
		t.Fatalf("invented history from old supervisor: %+v", r)
	}
}

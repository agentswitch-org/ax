//go:build darwin || linux

package mux

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/creack/pty"
)

func setupStoppedAndPeerFixtures(t *testing.T, root, cfgHead string) (stoppedID string, peerHost config.Host, peerLive broker.Info, writeReport func(livePeer bool)) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stoppedID = "10000000-0000-4000-8000-0000000000aa"
	workDir := filepath.Join(root, "work")
	must(os.MkdirAll(workDir, 0700))
	sessDir := filepath.Join(root, "sessions")
	must(os.MkdirAll(sessDir, 0700))
	must(os.WriteFile(filepath.Join(sessDir, stoppedID+".jsonl"),
		[]byte(fmt.Sprintf(`{"type":"user","cwd":%q,"message":{"content":"StoppedLocalFixture"},"timestamp":"2026-12-25T00:00:00Z"}`+"\n", workDir)), 0600))
	must(meta.Save(stoppedID, meta.Meta{Labels: []string{"project=othergroup"}}))

	// Hard-link (or copy across filesystems) os.Args[0] as "ssh" so macOS
	// p_comm reports "ssh", matching Rex's p.Cmd == "ssh" foreground check.
	sshPath := filepath.Join(root, "ssh")
	if err := os.Link(os.Args[0], sshPath); err != nil {
		binBytes, readErr := os.ReadFile(os.Args[0])
		must(readErr)
		must(os.WriteFile(sshPath, binBytes, 0700))
	}
	peerHost = config.Host{Name: "peer", Transport: sshPath + " fixture", Shell: "posix"}

	cfg := cfgHead + fmt.Sprintf(`mux_group='project'
[[harness]]
name='claude'
format='claude'
glob=[%q]
args='--configured-flag'
resume_argv=%s
[[host]]
name='peer'
transport='%s fixture'
shell='posix'
`, filepath.Join(sessDir, "*.jsonl"), fixtureArgv(t, "/bin/sh", "-c", `printf "STOPPED_ARGS=%s READY\n" "$*"; exec /bin/cat`, "fixture"), sshPath)
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfg), 0600))

	// Start the private peer managed fixture under an isolated peer state dir.
	origState := os.Getenv("XDG_STATE_HOME")
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer"))
	peerLive = managedFixture(t, root)
	t.Setenv("XDG_STATE_HOME", origState)

	writeReport = func(livePeer bool) {
		t.Helper()
		var report string
		if livePeer {
			report = fmt.Sprintf(`{"schema_version":9,"node_id":"private-peer","sessions":[{"id":"fixture","harness":"fixture","state":"live","managed":true,"managed_run_id":%q}]}`, peerLive.RunID)
		} else {
			report = `{"schema_version":9,"node_id":"private-peer","sessions":[{"id":"peer-stopped","harness":"claude","title":"PeerStoppedFixture","state":"stopped","dir":"/tmp"}]}`
		}
		must(os.WriteFile(filepath.Join(root, "report"), []byte(report), 0600))
	}
	return stoppedID, peerHost, peerLive, writeReport
}

func lookupPeerBroker(t *testing.T, root, id string) (broker.Info, bool) {
	t.Helper()
	prev, had := os.LookupEnv("XDG_STATE_HOME")
	_ = os.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer"))
	info, ok := broker.Lookup(id)
	if had {
		_ = os.Setenv("XDG_STATE_HOME", prev)
	} else {
		_ = os.Unsetenv("XDG_STATE_HOME")
	}
	return info, ok
}

// TestSplitHandoffPeerProtocolAndGuards exercises real zsh + ax.zsh with the
// fixed PEER_VIEW and PEER_ATTACH actions, endpoint/scope/validation guards,
// BUSY draft protection, ABORT-on-revalidate, and clean detach back to zsh.
func TestSplitHandoffPeerProtocolAndGuards(t *testing.T) {
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.MkdirTemp("/tmp", "ax-sh-peer-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	cfgPath := filepath.Join(root, "ax.toml")
	t.Setenv("AX_CONFIG", cfgPath)
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(os.Args[0], filepath.Join(binDir, "ax")))
	writeZshRC(t, root)

	sshPath := filepath.Join(root, "ssh")
	must(os.Symlink(os.Args[0], sshPath))
	peerHost := config.Host{Name: "peer", Transport: sshPath + " fixture", Shell: "posix"}
	relHost := config.Host{Name: "rel", Transport: "./ssh fixture", Shell: "posix"}
	rawHost := config.Host{Name: "raw", Transport: sshPath + " fixture", RawArgv: true}
	cfgText := fmt.Sprintf(`offline=true
auto_stores=false
[[host]]
name='peer'
transport='%s fixture'
shell='posix'
[[host]]
name='rel'
transport='./ssh fixture'
shell='posix'
[[host]]
name='raw'
transport='%s fixture'
raw_argv=true
`, sshPath, sshPath)
	must(os.WriteFile(cfgPath, []byte(cfgText), 0600))

	// Direct guard tests on ExecPeerPopupView / ExecPeerSplitAttach before spawning zsh.
	ep := RemoteEndpointTag(peerHost)
	scope := sha256.Sum256([]byte(peerHost.Name + "\x00" + ep))
	goodSrc := hex.EncodeToString(scope[:16]) + strings.Repeat("a", 32)
	goodRun := strings.Repeat("b", 32)
	if err := ExecPeerPopupView("missing", "fixture", goodRun, goodSrc, ep); !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("unknown host allowed: %v", err)
	}
	if err := ExecPeerPopupView("peer", "fixture", goodRun, goodSrc, "0000000000000000"); !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("mismatched endpoint allowed: %v", err)
	}
	if err := ExecPeerPopupView("peer", "fixture", goodRun, strings.Repeat("f", 64), ep); !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("mismatched source scope allowed: %v", err)
	}
	if err := ExecPeerPopupView("rel", "fixture", goodRun, goodSrc, RemoteEndpointTag(relHost)); !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("relative-path transport allowed: %v", err)
	}
	if err := ExecPeerSplitAttach("raw", "fixture", "clean", RemoteEndpointTag(rawHost)); err == nil {
		t.Fatal("raw_argv transport allowed")
	}
	if err := ExecPeerSplitAttach("peer", "fixture", "invalid-mode", ep); !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("invalid mode allowed: %v", err)
	}
	if err := ExecPeerSplitAttach("peer", "fixture", "clean", "deadbeefdeadbeef"); !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("changed endpoint allowed on PEER_ATTACH: %v", err)
	}

	// Start private peer broker.
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer"))
	peerInfo := managedFixture(t, root)
	t.Setenv("XDG_STATE_HOME", root)

	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })

	server := "/tmp/ax-peer-unit,4242"
	cmd := exec.Command(zshBin, "-i")
	cmd.Dir = root
	cmd.Env = []string{
		"HOME=" + root, "ZDOTDIR=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root,
		"AX_CONFIG=" + cfgPath, "PATH=" + binDir + ":/usr/bin:/bin", "TERM=xterm-256color",
		"TMUX=" + server + ",0", "TMUX_PANE=%7",
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 32})
	must(err)
	cap := &ptyCapture{}
	go func() { _, _ = io.Copy(cap, ptmx) }()
	t.Cleanup(func() {
		ptmx.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	shellPID := cmd.Process.Pid
	sockPath := filepath.Join(handoffDir, strconv.Itoa(shellPID)+".sock")
	waitSocketState(t, sockPath, true)
	waitText := func(substr string) {
		t.Helper()
		for until := time.Now().Add(5 * time.Second); ; {
			if strings.Contains(cap.String(), substr) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("timeout waiting for %q; output:\n%s", substr, cap.String())
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	waitText("ZSH_READY>")

	origin := splitOrigin{Mux: "tmux", Server: server, Origin: "%7", RootPID: shellPID, FgPID: shellPID}
	sendRaw := func(peer bool, commit []string) (string, error) {
		t.Helper()
		uc, reader, _, _, ready, err := probeSplitHandoff(origin, peer)
		if !ready || err != nil {
			t.Fatalf("probe(peer=%v) failed: ready=%v err=%v", peer, ready, err)
		}
		defer uc.Close()
		_ = uc.SetDeadline(time.Now().Add(time.Second))
		must(writeSplitLines(uc, commit...))
		return readSplitLine(reader)
	}

	// 1. Malformed PEER_VIEW / PEER_ATTACH commits are rejected cleanly by ax.zsh.
	for _, bad := range [][]string{
		{"PEER_VIEW", "-bad", "fixture", peerInfo.RunID, goodSrc, ep},
		{"PEER_VIEW", "peer", "fixture", "nothex", goodSrc, ep},
		{"PEER_VIEW", "peer", "fixture", peerInfo.RunID, "short", ep},
		{"PEER_VIEW", "peer", "fixture", peerInfo.RunID, goodSrc, "badep"},
		{"PEER_ATTACH", "peer", "fixture", "bogus", ep},
		{"PEER_ATTACH", "peer", "-flag", "clean", ep},
		{"PEER_ATTACH", "peer", "fixture", "clean", "bad"},
	} {
		if got, err := sendRaw(true, bad); err != nil || got != "REJECT" {
			t.Fatalf("commit %v = (%q, %v), want (REJECT, nil)", bad, got, err)
		}
	}
	// Unknown verb under PROBE_PEER and peer verb smuggled under local PROBE are closed immediately.
	if got, err := sendRaw(true, []string{"EXEC", "echo", "pwned"}); err == nil && got != "REJECT" {
		t.Fatalf("unknown verb allowed: (%q, %v)", got, err)
	}
	if got, err := sendRaw(false, []string{"PEER_VIEW", "peer", "fixture", peerInfo.RunID, goodSrc, ep}); err == nil && got != "REJECT" {
		t.Fatalf("PEER_VIEW smuggled under local PROBE allowed: (%q, %v)", got, err)
	}
	// Wrong origin on PROBE_PEER replies REJECT_ORIGIN and fails closed.
	wrongOrigin := origin
	wrongOrigin.Origin = "%999"
	if uc, _, _, _, ready, err := probeSplitHandoff(wrongOrigin, true); !ready || !errors.Is(err, errSplitHandoffRejected) {
		if uc != nil {
			_ = uc.Close()
		}
		t.Fatalf("wrong origin PROBE_PEER = (ready=%v, err=%v), want (true, errSplitHandoffRejected)", ready, err)
	}

	// 2. Live peer managed visit via PEER_VIEW:
	verifyPeer := func() (map[string]bool, error) {
		cur, ok := lookupPeerBroker(t, root, "fixture")
		if !ok {
			return nil, errors.New("peer missing")
		}
		out := make(map[string]bool, len(cur.PopupSources))
		for _, s := range cur.PopupSources {
			out[s] = true
		}
		return out, nil
	}
	visit, err := managedPopupCommand(peerInfo.ID, peerInfo.RunID, peerHost, verifyPeer)
	must(err)

	// 2a. Pretyped draft -> BUSY fallback (false, nil), draft untouched.
	_, err = ptmx.WriteString("echo KEEP_PEER_DRAFT")
	must(err)
	waitText("echo KEEP_PEER_DRAFT")
	if handled, err := trySplitHandoff(origin, visit, splitHandoffHooks{}); handled || err != nil {
		t.Fatalf("draft should return (false, nil), got handled=%v err=%v", handled, err)
	}
	_, err = ptmx.WriteString("\r")
	must(err)
	waitText("KEEP_PEER_DRAFT\r")
	waitSocketState(t, sockPath, true)

	// 2b. Revalidate failure aborts cleanly without executing SSH.
	if handled, err := trySplitHandoff(origin, visit, splitHandoffHooks{
		Revalidate: func() error { return errors.New("stale revalidate") },
	}); !handled || err == nil {
		t.Fatalf("expected abort error, got handled=%v err=%v", handled, err)
	}

	// 2c. Successful PEER_VIEW handoff joins private peer broker, then Ctrl-] returns zsh.
	cap.Reset()
	confirmed := 0
	handled, err := trySplitHandoff(origin, visit, splitHandoffHooks{
		Confirm: func(pid int) error { confirmed = pid; return nil },
	})
	if !handled || err != nil || confirmed <= 1 {
		t.Fatalf("PEER_VIEW handoff failed: handled=%v err=%v pid=%d", handled, err, confirmed)
	}
	waitText("POPUP-READY")
	if cur, ok := lookupPeerBroker(t, root, "fixture"); !ok || !slices.Contains(cur.Clients, confirmed) {
		t.Fatalf("peer broker missing split viewer %d: %+v", confirmed, cur)
	}
	_, err = ptmx.WriteString("\x1d")
	must(err)
	waitText("ZSH_READY>")
	waitSocketState(t, sockPath, true)

	// 3. Stopped peer attach via PEER_ATTACH (Enter clean vs E args).
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"clean", "PEER-ATTACH 'peer-stopped' '--args' ''"},
		{"args", "PEER-ATTACH 'peer-stopped'\r"},
	} {
		cap.Reset()
		argv, err := resolvePeerAttachArgv(peerHost, "peer-stopped", tc.mode)
		must(err)
		req := splitPeerAttach{host: peerHost, id: "peer-stopped", mode: tc.mode, endpoint: ep, argv: argv}
		confirmed = 0
		handled, fgPID, err := trySplitPeerAttach(origin, req, splitHandoffHooks{
			Confirm: func(pid int) error { confirmed = pid; return nil },
		})
		if !handled || err != nil || fgPID <= 1 || confirmed != fgPID {
			t.Fatalf("PEER_ATTACH %s failed: handled=%v err=%v pid=%d/%d", tc.mode, handled, err, fgPID, confirmed)
		}
		waitText(tc.want)
		// Send Ctrl-D (EOF) to exit fake ssh back to zsh prompt.
		_, err = ptmx.WriteString("\x04")
		must(err)
		waitText("ZSH_READY>")
		waitSocketState(t, sockPath, true)
	}

	// 4. Endpoint mutation in ax.toml between discovery and commit fails closed
	// for both PEER_VIEW and PEER_ATTACH without launching SSH.
	changedCfg := fmt.Sprintf("offline=true\nauto_stores=false\n[[host]]\nname='peer'\ntransport='%s other-host'\nshell='posix'\n", sshPath)
	must(os.WriteFile(cfgPath, []byte(changedCfg), 0600))
	if handled, err := trySplitHandoff(origin, visit, splitHandoffHooks{}); !handled || !errors.Is(err, errViewerChanged) {
		t.Fatalf("changed endpoint PEER_VIEW = (handled=%v, err=%v), want (true, errViewerChanged)", handled, err)
	}
	argv, err := resolvePeerAttachArgv(peerHost, "peer-stopped", "clean")
	must(err)
	if handled, fgPID, err := trySplitPeerAttach(origin, splitPeerAttach{host: peerHost, id: "peer-stopped", mode: "clean", endpoint: ep, argv: argv}, splitHandoffHooks{}); !handled || fgPID != 0 || !errors.Is(err, errViewerChanged) {
		t.Fatalf("changed endpoint PEER_ATTACH = (handled=%v, pid=%d, err=%v), want (true, 0, errViewerChanged)", handled, fgPID, err)
	}
	waitSocketState(t, sockPath, true)
}

// TestSplitHandoffOldZshHookCompatibility verifies safe handling when a split
// shell still has the pre-peer (a9ad71c4) ax.zsh hook sourced:
// - local VIEW continues to land in-place cleanly
// - peer PEER_VIEW and PEER_ATTACH on a valid origin fall back safely (false, nil)
// - peer visits with a mismatched origin still fail closed.
func TestSplitHandoffOldZshHookCompatibility(t *testing.T) {
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.MkdirTemp("/tmp", "ax-sh-oldhook-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	cfgPath := filepath.Join(root, "ax.toml")
	t.Setenv("AX_CONFIG", cfgPath)
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(os.Args[0], filepath.Join(binDir, "ax")))
	sshPath := filepath.Join(root, "ssh")
	must(os.Symlink(os.Args[0], sshPath))
	peerHost := config.Host{Name: "peer", Transport: sshPath + " fixture", Shell: "posix"}
	must(os.WriteFile(cfgPath, []byte(fmt.Sprintf("offline=true\nauto_stores=false\n[[host]]\nname='peer'\ntransport='%s fixture'\nshell='posix'\n", sshPath)), 0600))

	// Source ax.zsh and replace Phase 1/2 handlers with the exact pre-peer
	// (a9ad71c4) PROBE/VIEW-only protocol implementation.
	oldRC := fmt.Sprintf(`PS1='ZSH_READY> '
source %s
_ax_sh_read_commit() {
  emulate -L zsh
  local fd=$1 buf='' chunk='' nl=$'\n' reads=0 rem=0 stripped=''
  _ax_sh_lines=()
  while (( reads < 8 )); do
    (( reads++ ))
    rem=$(( 256 - ${#buf} ))
    (( rem <= 0 )) && return 1
    sysread -s "$rem" -t 2 -i "$fd" chunk 2>/dev/null || return 1
    [[ $chunk == *$'\0'* ]] && return 1
    buf+=$chunk
    stripped=${buf//[^$nl]/}
    if (( ${#stripped} >= 1 )) && [[ ${buf%%%%$nl*} != 'VIEW' ]]; then return 1; fi
    if (( ${#stripped} > 3 )); then return 1; fi
    if (( ${#stripped} == 3 )); then
      [[ ${buf[-1]} == $nl ]] || return 1
      local rest=$buf
      while [[ $rest == *$nl* ]]; do _ax_sh_lines+=( "${rest%%%%$nl*}" ); rest=${rest#*$nl}; done
      [[ -z $rest && ${#_ax_sh_lines} == 3 && ${_ax_sh_lines[1]} == 'VIEW' ]] && return 0
      return 1
    fi
  done
  return 1
}
_ax_sh_on_socket() {
  emulate -L zsh
  [[ $$ == $sysparams[pid] ]] || return 0
  if [[ -n ${2:-} ]]; then _ax_sh_close; return 0; fi
  local lfd=$1 cfd=''
  zsocket -a "$lfd" 2>/dev/null || return 0
  cfd=$REPLY
  if ! _ax_sh_read_frame "$cfd" 1024 8 1; then _ax_sh_close_fd "$cfd"; return 0; fi
  local proto=${_ax_sh_lines[1]} op=${_ax_sh_lines[2]} req_mux=${_ax_sh_lines[3]}
  local req_server=${_ax_sh_lines[4]} req_win=${_ax_sh_lines[5]} req_origin=${_ax_sh_lines[6]}
  local req_uid=${_ax_sh_lines[7]} req_pid=${_ax_sh_lines[8]}
  if [[ $proto != 'AX-SPLIT-HANDOFF-1' || $op != 'PROBE' || $req_uid != $EUID || $req_pid != $sysparams[pid] ]] ||
     ! _ax_sh_origin_matches "$req_mux" "$req_server" "$req_win" "$req_origin"; then
    print -u "$cfd" -- 'REJECT' 2>/dev/null
    _ax_sh_close_fd "$cfd"
    return 0
  fi
  if ! _ax_sh_idle; then print -u "$cfd" -- 'BUSY' 2>/dev/null; _ax_sh_close_fd "$cfd"; return 0; fi
  if ! print -u "$cfd" -- 'READY' 2>/dev/null; then _ax_sh_close_fd "$cfd"; return 0; fi
  if ! _ax_sh_read_commit "$cfd"; then _ax_sh_close_fd "$cfd"; return 0; fi
  local id=${_ax_sh_lines[2]} run=${_ax_sh_lines[3]}
  if ! _ax_sh_valid_id "$id" || ! _ax_sh_valid_hex "$run" 32; then
    print -u "$cfd" -- 'REJECT' 2>/dev/null; _ax_sh_close_fd "$cfd"; return 0
  fi
  if ! _ax_sh_idle; then print -u "$cfd" -- 'BUSY' 2>/dev/null; _ax_sh_close_fd "$cfd"; return 0; fi
  if ! print -u "$cfd" -- 'ACCEPTED' 2>/dev/null; then _ax_sh_close_fd "$cfd"; return 0; fi
  _ax_sh_close_fd "$cfd"
  _ax_sh_close
  zle -I
  AX_PENDING_VISIT=$run command "$_ax_sh_bin" '__ax_view' "$id" "$run" </dev/tty >/dev/tty 2>/dev/tty
  _ax_sh_open
  zle -R
}
`, quoteShellArgv([]string{zshIntegrationPath(t)}))
	must(os.WriteFile(filepath.Join(root, ".zshrc"), []byte(oldRC), 0600))

	localInfo := managedFixture(t, root)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer"))
	peerInfo := managedFixture(t, root)
	t.Setenv("XDG_STATE_HOME", root)

	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })

	server := "/tmp/ax-oldhook,4343"
	cmd := exec.Command(zshBin, "-i")
	cmd.Dir = root
	cmd.Env = []string{
		"HOME=" + root, "ZDOTDIR=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root,
		"AX_CONFIG=" + cfgPath, "PATH=" + binDir + ":/usr/bin:/bin", "TERM=xterm-256color",
		"TMUX=" + server + ",0", "TMUX_PANE=%7",
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 32})
	must(err)
	cap := &ptyCapture{}
	go func() { _, _ = io.Copy(cap, ptmx) }()
	t.Cleanup(func() {
		ptmx.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	shellPID := cmd.Process.Pid
	sockPath := filepath.Join(handoffDir, strconv.Itoa(shellPID)+".sock")
	waitSocketState(t, sockPath, true)
	waitText := func(substr string) {
		t.Helper()
		for until := time.Now().Add(5 * time.Second); ; {
			if strings.Contains(cap.String(), substr) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("timeout waiting for %q; output:\n%s", substr, cap.String())
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	waitText("ZSH_READY>")

	origin := splitOrigin{Mux: "tmux", Server: server, Origin: "%7", RootPID: shellPID, FgPID: shellPID}
	verifyPeer := func() (map[string]bool, error) {
		cur, ok := lookupPeerBroker(t, root, "fixture")
		if !ok {
			return nil, errors.New("peer missing")
		}
		out := make(map[string]bool, len(cur.PopupSources))
		for _, s := range cur.PopupSources {
			out[s] = true
		}
		return out, nil
	}
	peerVisit, err := managedPopupCommand(peerInfo.ID, peerInfo.RunID, peerHost, verifyPeer)
	must(err)
	ep := RemoteEndpointTag(peerHost)
	attachArgv, err := resolvePeerAttachArgv(peerHost, "peer-stopped", "clean")
	must(err)
	attachReq := splitPeerAttach{host: peerHost, id: "peer-stopped", mode: "clean", endpoint: ep, argv: attachArgv}

	// 1. Peer visits against an old hook in the valid origin safely fall back (false, nil).
	if handled, err := trySplitHandoff(origin, peerVisit, splitHandoffHooks{}); handled || err != nil {
		t.Fatalf("old hook PEER_VIEW should fall back safely, got handled=%v err=%v", handled, err)
	}
	if handled, fgPID, err := trySplitPeerAttach(origin, attachReq, splitHandoffHooks{}); handled || fgPID != 0 || err != nil {
		t.Fatalf("old hook PEER_ATTACH should fall back safely, got handled=%v pid=%d err=%v", handled, fgPID, err)
	}

	// 2. Peer visits against an old hook with WRONG origin still fail closed.
	wrongOrigin := origin
	wrongOrigin.Origin = "%999"
	if handled, err := trySplitHandoff(wrongOrigin, peerVisit, splitHandoffHooks{}); !handled || !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("old hook wrong-origin PEER_VIEW = (handled=%v, err=%v), want (true, errSplitHandoffRejected)", handled, err)
	}
	if handled, _, err := trySplitPeerAttach(wrongOrigin, attachReq, splitHandoffHooks{}); !handled || !errors.Is(err, errSplitHandoffRejected) {
		t.Fatalf("old hook wrong-origin PEER_ATTACH = (handled=%v, err=%v), want (true, errSplitHandoffRejected)", handled, err)
	}

	// 3. Local VIEW against the old hook STILL succeeds cleanly after peer fallbacks!
	localVisit, err := managedPopupCommand(localInfo.ID, localInfo.RunID, config.Host{}, nil)
	must(err)
	cap.Reset()
	if handled, err := trySplitHandoff(origin, localVisit, splitHandoffHooks{}); !handled || err != nil {
		t.Fatalf("old hook local VIEW failed: handled=%v err=%v", handled, err)
	}
	waitText("POPUP-READY")
	_, err = ptmx.WriteString("\x1d")
	must(err)
	waitText("ZSH_READY>")
	waitSocketState(t, sockPath, true)
}

// TestTmuxSplitStoppedAndPeerWorkflows verifies real tmux 3.8 + zsh + built ax:
// - stopped local resume in popup split (Enter clean vs E args, single harness)
// - stopped local busy split & unsplit fallback to calling session (not mux_group)
// - direct inline `ax pick` split (inline) vs unsplit (calling session / reuse) & `ax attach` inline
// - peer live managed popup split (PEER_VIEW) + later unsplit reuse of that split
// - peer stopped popup split (PEER_ATTACH Enter vs E) + busy fallback to calling session.
func TestTmuxSplitStoppedAndPeerWorkflows(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TMUX") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TMUX=1 and AX_TEST_BINARY")
	}
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	binary, err := tmuxExecutable()
	if err != nil {
		t.Skip("requires tmux")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	clearMuxHost(t)
	root, err := os.MkdirTemp("/tmp", "ax-tm-wf-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "TMUX_TMPDIR", "TMPDIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("ZDOTDIR", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	must(os.Mkdir(filepath.Join(root, "bin"), 0700))
	must(os.Symlink(ax, filepath.Join(root, "bin", "ax")))
	must(os.Symlink(binary, filepath.Join(root, "bin", "tmux")))
	writeZshRC(t, root)

	stoppedID, _, peerLive, writeReport := setupStoppedAndPeerFixtures(t, root,
		"offline=true\nauto_stores=false\nmux='tmux'\ndefault_location='all'\n")
	writeReport(false) // Initially stopped local test (also keeps peer report valid)

	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })

	cmd := func(args ...string) *exec.Cmd {
		c := exec.Command(binary, append([]string{"-S", filepath.Join(root, "private"), "-f", "/dev/null"}, args...)...)
		c.Dir = root
		c.Env = []string{
			"HOME=" + root, "ZDOTDIR=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root,
			"XDG_RUNTIME_DIR=" + root, "AX_CONFIG=" + filepath.Join(root, "ax.toml"),
			"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin", "SHELL=" + zshBin, "TERM=xterm-256color",
			"TMUX_TMPDIR=" + root, "TMPDIR=" + root,
		}
		return c
	}
	tm := func(args ...string) string {
		t.Helper()
		out, err := cmd(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = cmd("kill-server").Run() })

	tm("new-session", "-ds", "source", "-x", "150", "-y", "40", zshBin+" -i")
	tm("set", "-g", "prefix", "C-s")
	tm("set", "-g", "default-shell", zshBin)
	tm("set", "-g", "default-command", zshBin+" -i")

	attachCmd := cmd("attach", "-t", "source")
	terminal, err := pty.StartWithSize(attachCmd, &pty.Winsize{Cols: 150, Rows: 40})
	must(err)
	cap := &ptyCapture{}
	go func() { _, _ = io.Copy(cap, terminal) }()
	t.Cleanup(func() { terminal.Close(); _ = attachCmd.Process.Kill(); _ = attachCmd.Wait() })

	key := func(s string) {
		t.Helper()
		_, err := terminal.WriteString(s)
		must(err)
	}
	wait := func(label string, ready func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); !ready(); {
			if time.Now().After(until) {
				text := cap.String()
				t.Fatalf("timeout: %s; jobs=%q sessions=%q panes=%q\n%s", label, tm("show-messages", "-J"),
					tm("list-sessions", "-F", "#{session_name}"),
					tm("list-panes", "-s", "-t", "source", "-F", "#{window_id} #{pane_id} #{pane_pid}"),
					text[max(0, len(text)-2500):])
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	focused := func() []string {
		return strings.Fields(tm("list-clients", "-t", "source", "-F", "#{session_id} #{window_id} #{pane_id} #{pane_pid}"))
	}
	wait("attached", func() bool { return len(focused()) == 4 })
	unsplitWin, unsplitPane := focused()[1], focused()[2]
	waitZshArmed := func(pane string) int {
		t.Helper()
		var pid int
		wait("zsh armed "+pane, func() bool {
			raw := tm("display-message", "-p", "-t", pane, "#{pane_pid}")
			p, err := strconv.Atoi(raw)
			if err != nil || p <= 1 {
				return false
			}
			pid = p
			_, err = os.Lstat(filepath.Join(handoffDir, strconv.Itoa(p)+".sock"))
			return err == nil
		})
		return pid
	}
	waitZshArmed(unsplitPane)

	openPopup := func(filter string) {
		t.Helper()
		tm("bind", "a", "display-popup", "-E", "-d", "#{pane_current_path}", "-h", "85%", "-w", "90%",
			"exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick")
		offset := len(cap.String())
		key("\x13a")
		wait("popup "+filter, func() bool { return strings.Contains(cap.String()[offset:], filter) })
		key("i" + filter + "\r")
		time.Sleep(60 * time.Millisecond)
	}
	waitPopupClosed := func() {
		t.Helper()
		wait("popup closed", func() bool { return !strings.Contains(tm("show-messages", "-J"), "ax pick") })
	}
	winCount := func() int { return len(strings.Split(tm("list-windows", "-t", "source", "-F", "#{window_id}"), "\n")) }
	onlySourceSession := func() {
		t.Helper()
		if got := tm("list-sessions", "-F", "#{session_name}"); got != "source" {
			t.Fatalf("foreground stopped resume leaked into another tmux session: %q", got)
		}
	}
	stopLocal := func() {
		t.Helper()
		if info, ok := broker.Lookup(stoppedID); ok {
			must(broker.Stop(t.Context(), info.ID, info.RunID))
		}
		wait("local broker stopped", func() bool { _, ok := broker.Lookup(stoppedID); return !ok })
	}

	// Build a fresh split window [splitA, splitB].
	splitInfo := strings.Fields(tm("new-window", "-t", "source:", "-P", "-F", "#{window_id} #{pane_id}", zshBin+" -i"))
	splitWin, splitA := splitInfo[0], splitInfo[1]
	waitZshArmed(splitA)
	splitB := tm("split-window", "-h", "-t", splitA, "-P", "-F", "#{pane_id}", zshBin+" -i")
	waitZshArmed(splitB)
	baseWins := winCount()

	// 1a. Stopped local resume via popup in splitB (Enter -> clean args, lands in splitB, single harness).
	openPopup("StoppedLocalFixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("stopped Enter did not land in splitB: got=%v want=%s.%s wins=%d/%d", got, splitWin, splitB, winCount(), baseWins)
	}
	wait("clean args output", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "STOPPED_ARGS= READY") })
	if strings.Contains(tm("capture-pane", "-pt", splitB), "--configured-flag") {
		t.Fatalf("Enter leaked configured args: %s", tm("capture-pane", "-pt", splitB))
	}
	if runs := broker.List(); len(runs) != 1 || runs[0].ID != stoppedID || len(runs[0].Clients) != 1 {
		t.Fatalf("expected 1 supervised run and 1 client: %+v", runs)
	}
	onlySourceSession()
	key("\x1d")
	waitZshArmed(splitB)
	stopLocal()

	// 1b. Stopped local resume via popup in splitB (E -> applies configured args, lands in splitB).
	openPopup("StoppedLocalFixture")
	key("E")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("stopped E did not land in splitB: got=%v want=%s.%s wins=%d/%d", got, splitWin, splitB, winCount(), baseWins)
	}
	wait("configured args output", func() bool {
		return strings.Contains(tm("capture-pane", "-pt", splitB), "STOPPED_ARGS=--configured-flag READY")
	})
	if runs := broker.List(); len(runs) != 1 || runs[0].ID != stoppedID || len(runs[0].Clients) != 1 {
		t.Fatalf("expected 1 supervised run after E: %+v", runs)
	}
	key("\x1d")
	waitZshArmed(splitB)
	stopLocal()

	// 1b2. Another window whose cwd matches StoppedLocalFixture's workDir must NOT
	// trigger directory recovery ("Resume in") when invoking normal Enter from splitB.
	cwdWin := tm("new-window", "-d", "-t", "source:", "-c", filepath.Join(root, "work"), "-P", "-F", "#{window_id}", zshBin+" -i")
	openPopup("StoppedLocalFixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins+1 {
		t.Fatalf("verified split triggered cwd recovery instead of splitB: got=%v want=%s.%s wins=%d/%d", got, splitWin, splitB, winCount(), baseWins+1)
	}
	wait("splitB cwd-bypass ready", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "STOPPED_ARGS= READY") })
	key("\x1d")
	waitZshArmed(splitB)
	stopLocal()
	tm("kill-window", "-t", "source:"+cwdWin)

	// 1c. Busy splitB (pretyped draft) falls back to new window in calling `source` session (NOT mux_group!).
	key("echo TMUX_STOPPED_DRAFT")
	wait("draft typed", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "echo TMUX_STOPPED_DRAFT") })
	openPopup("StoppedLocalFixture")
	key("\r")
	waitPopupClosed()
	newWin := focused()[1]
	newPane := focused()[2]
	if newWin == splitWin || winCount() != baseWins+1 {
		t.Fatalf("busy split did not open new window in source: focused=%v wins=%d/%d", focused(), winCount(), baseWins+1)
	}
	wait("fallback window ready", func() bool { return strings.Contains(tm("capture-pane", "-pt", newPane), "STOPPED_ARGS= READY") })
	onlySourceSession()
	// Verify draft in splitB remained untouched.
	tm("select-window", "-t", "source:"+splitWin)
	tm("select-pane", "-t", splitB)
	key("\r")
	wait("draft intact", func() bool { return strings.Count(tm("capture-pane", "-pt", splitB), "TMUX_STOPPED_DRAFT") >= 2 })
	waitZshArmed(splitB)
	tm("kill-window", "-t", "source:"+newWin)
	stopLocal()

	// 2. Direct inline `ax pick` in splitB (stopped Enter clean & E configured args -> stay inline),
	// then unsplit (stopped E -> new window in source, and live with 0 viewers -> new window in source).
	key("ax pick\r")
	wait("direct split picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "StoppedLocalFixture") })
	key("iStoppedLocalFixture\r")
	time.Sleep(60 * time.Millisecond)
	key("\r")
	wait("direct split inline stopped Enter", func() bool {
		cur, ok := broker.Lookup(stoppedID)
		return ok && len(cur.Clients) == 1 && strings.Contains(tm("capture-pane", "-pt", splitB), "STOPPED_ARGS= READY")
	})
	if strings.Contains(tm("capture-pane", "-pt", splitB), "--configured-flag") || winCount() != baseWins {
		t.Fatalf("direct split Enter leaked args or opened window: wins=%d/%d out=%s", winCount(), baseWins, tm("capture-pane", "-pt", splitB))
	}
	key("\x1d")
	waitZshArmed(splitB)
	stopLocal()

	key("ax pick\r")
	wait("direct split picker E", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "StoppedLocalFixture") })
	key("iStoppedLocalFixture\r")
	time.Sleep(60 * time.Millisecond)
	key("E")
	wait("direct split inline stopped E", func() bool {
		cur, ok := broker.Lookup(stoppedID)
		return ok && len(cur.Clients) == 1 && strings.Contains(tm("capture-pane", "-pt", splitB), "STOPPED_ARGS=--configured-flag READY")
	})
	if winCount() != baseWins {
		t.Fatalf("direct split stopped E opened extra window: %d != %d", winCount(), baseWins)
	}
	key("\x1d")
	waitZshArmed(splitB)
	stopLocal()

	// Direct inline `ax pick` in unsplit window (stopped E -> opens new window in calling `source` session with configured args).
	tm("select-window", "-t", "source:"+unsplitWin)
	key("ax pick\r")
	wait("direct unsplit picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", unsplitPane), "StoppedLocalFixture") })
	key("iStoppedLocalFixture\r")
	time.Sleep(60 * time.Millisecond)
	key("E")
	wait("direct unsplit opened new window", func() bool { return winCount() == baseWins+1 && focused()[1] != unsplitWin })
	directWin, directPane := focused()[1], focused()[2]
	wait("direct unsplit ready", func() bool {
		return strings.Contains(tm("capture-pane", "-pt", directPane), "STOPPED_ARGS=--configured-flag READY")
	})
	onlySourceSession()
	// Now kill the viewer window (leaving 0 viewers on the live supervised run) and verify
	// unsplit direct `ax pick` on a LIVE session with 0 viewers opens a NEW window in `source`
	// instead of attaching inline in unsplitPane.
	tm("kill-window", "-t", "source:"+directWin)
	wait("0 clients on live run", func() bool { cur, ok := broker.Lookup(stoppedID); return ok && len(cur.Clients) == 0 })
	tm("select-window", "-t", "source:"+unsplitWin)
	waitZshArmed(unsplitPane)
	key("ax pick\r")
	wait("direct unsplit live picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", unsplitPane), "StoppedLocalFixture") })
	key("iStoppedLocalFixture\r")
	time.Sleep(60 * time.Millisecond)
	key("\r")
	wait("direct unsplit live opened new window", func() bool {
		cur, ok := broker.Lookup(stoppedID)
		return ok && len(cur.Clients) == 1 && winCount() == baseWins+1 && focused()[1] != unsplitWin
	})
	liveWin := focused()[1]
	onlySourceSession()
	waitZshArmed(unsplitPane)
	tm("kill-window", "-t", "source:"+liveWin)
	stopLocal()

	// 3. Peer live managed via tmux popup split (PEER_VIEW) + later unsplit reuse of that split!
	writeReport(true)
	tm("select-window", "-t", "source:"+splitWin)
	tm("select-pane", "-t", splitB)
	waitZshArmed(splitB)
	openPopup("fixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("peer live popup did not land in splitB: got=%v wins=%d/%d", got, winCount(), baseWins)
	}
	wait("peer live in splitB", func() bool {
		cur, ok := lookupPeerBroker(t, root, peerLive.ID)
		return ok && len(cur.Clients) == 1 && strings.Contains(tm("capture-pane", "-pt", splitB), "POPUP-READY")
	})
	peerClient := func() int { cur, _ := lookupPeerBroker(t, root, peerLive.ID); return cur.Clients[0] }()
	// From idle sibling splitA (popup + direct) and unsplit window, Enter MUST
	// reuse splitB (no 2nd SSH viewer!).
	tm("select-pane", "-t", splitA)
	openPopup("fixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("idle splitA popup did not reuse split-hosted peer viewer: got=%v want=%s.%s", got, splitWin, splitB)
	}
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("idle splitA popup duplicated peer viewer: %+v", cur)
	}
	tm("select-pane", "-t", splitA)
	key("ax pick\r")
	wait("splitA direct peer live picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitA), "fixture") })
	key("ifixture\r")
	time.Sleep(60 * time.Millisecond)
	key("\r")
	wait("splitA direct peer live reuse", func() bool {
		got := focused()
		return len(got) == 4 && got[1] == splitWin && got[2] == splitB
	})
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("splitA direct reuse duplicated peer viewer: %+v", cur)
	}
	waitZshArmed(splitA)
	tm("select-window", "-t", "source:"+unsplitWin)
	openPopup("fixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("unsplit popup did not reuse split-hosted peer viewer: got=%v want=%s.%s", got, splitWin, splitB)
	}
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("unsplit reuse duplicated peer viewer: %+v", cur)
	}
	key("\x1d")
	wait("peer detached", func() bool { cur, ok := lookupPeerBroker(t, root, peerLive.ID); return ok && len(cur.Clients) == 0 })
	waitZshArmed(splitB)

	// 4. Peer stopped via tmux popup split (PEER_ATTACH Enter clean vs E args) +
	// reuse from idle sibling splitA (popup + direct) and unsplit + busy fallback.
	writeReport(false)
	openPopup("PeerStoppedFixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("peer stopped Enter missed splitB: got=%v wins=%d/%d", got, winCount(), baseWins)
	}
	wait("peer stopped clean", func() bool {
		return strings.Contains(tm("capture-pane", "-pt", splitB), "PEER-ATTACH 'peer-stopped' '--args' ''")
	})
	tm("select-pane", "-t", splitA)
	openPopup("PeerStoppedFixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("idle splitA popup did not reuse split-hosted stopped peer SSH viewer: got=%v want=%s.%s", got, splitWin, splitB)
	}
	tm("select-pane", "-t", splitA)
	key("ax pick\r")
	wait("splitA direct peer stopped picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitA), "PeerStoppedFixture") })
	key("iPeerStoppedFixture\r")
	time.Sleep(60 * time.Millisecond)
	key("\r")
	wait("splitA direct peer stopped reuse", func() bool {
		got := focused()
		return len(got) == 4 && got[1] == splitWin && got[2] == splitB
	})
	waitZshArmed(splitA)
	tm("select-window", "-t", "source:"+unsplitWin)
	openPopup("PeerStoppedFixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("unsplit popup did not reuse split-hosted stopped peer SSH viewer: got=%v want=%s.%s", got, splitWin, splitB)
	}
	key("\x04")
	waitZshArmed(splitB)

	openPopup("PeerStoppedFixture")
	key("E")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("peer stopped E missed splitB: got=%v wins=%d/%d", got, winCount(), baseWins)
	}
	wait("peer stopped args", func() bool {
		out := tm("capture-pane", "-pt", splitB)
		return strings.Contains(out, "PEER-ATTACH 'peer-stopped'\n") || strings.HasSuffix(strings.TrimSpace(out), "PEER-ATTACH 'peer-stopped'")
	})
	key("\x04")
	waitZshArmed(splitB)

	// Busy split fallback for peer stopped opens a new window in calling `source` session.
	key("echo KEEP_PEER_TMUX")
	wait("peer draft typed", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "echo KEEP_PEER_TMUX") })
	openPopup("PeerStoppedFixture")
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] == splitWin || winCount() != baseWins+1 {
		t.Fatalf("busy peer stopped did not open new window in source: got=%v wins=%d/%d", got, winCount(), baseWins+1)
	}
	onlySourceSession()
}

// TestRexSplitStoppedAndPeerWorkflows verifies real isolated Rex + zsh + built ax
// for stopped local resume (split Enter/E + busy fallback to calling session +
// direct split/unsplit), peer live managed split + unsplit reuse, and peer stopped
// split + unsplit reuse.
func TestRexSplitStoppedAndPeerWorkflows(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_REX_VIEWERS=1 and AX_TEST_BINARY")
	}
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	rex, err := rexcli.LookPath()
	if err != nil {
		t.Skip("requires rex")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Dir(rex)+":/usr/bin:/bin")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	root, source, r := privateRexViewer(t)
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(ax, filepath.Join(binDir, "ax")))
	writeZshRC(t, root)
	t.Setenv("ZDOTDIR", root)
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))

	stoppedID, _, peerLive, writeReport := setupStoppedAndPeerFixtures(t, root,
		"offline=true\nauto_stores=false\nmuxes=['rex','tmux']\ndefault_location='all'\n")
	writeReport(false)

	lua, err := os.ReadFile("../muxkeys/rex.lua")
	must(err)
	init := fmt.Appendf(nil, "local config={command=%q,keys={[\"ctrl+s>a\"]={action=\"ax_pick\"}}}\n", ax)
	must(os.WriteFile(filepath.Join(root, "init.lua"), append(init, lua...), 0600))
	must(r.call("server.config_reload", nil, nil))

	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })
	loc := Location{Instance: r.generation, SessionID: source.ID, WindowID: source.Initial[0].ID}

	var last string
	wait := func(label string, fn func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); !fn(); {
			if time.Now().After(until) {
				v, _, _ := r.placeView(loc)
				t.Fatalf("timeout: %s: %+v\n%s", label, v, last)
			}
			time.Sleep(35 * time.Millisecond)
		}
	}
	capture := func(block string) string {
		out, _ := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "capture", "-s", block, "-b", block, "--trim", "--unwrap").CombinedOutput()
		return string(out)
	}
	screen := func(block, text string) {
		t.Helper()
		wait(text, func() bool { last = capture(block); return strings.Contains(last, text) })
	}
	key := func(block, k string) { t.Helper(); must(r.run(t.Context(), nil, nil, "send-key", "-b", block, k)) }
	sendText := func(block, s string) { t.Helper(); must(r.run(t.Context(), nil, nil, "send", "-b", block, "--", s)) }
	blockProc := func(block string) (int, int) {
		t.Helper()
		var p struct {
			Child, Foreground rexProcess
			LastExit          any `json:"last_exit"`
		}
		if err := r.call("com.superlogical.terminal.process", map[string]string{"session_id": source.ID, "block_id": block}, &p); err != nil || p.LastExit != nil {
			return 0, 0
		}
		return p.Child.PID, p.Foreground.PID
	}
	waitZshArmed := func(block string) int {
		t.Helper()
		var fg int
		wait("rex zsh armed "+block, func() bool {
			ch, pfg := blockProc(block)
			fg = pfg
			if fg <= 1 {
				last = fmt.Sprintf("block=%s child=%d fg=%d screen=%q", block, ch, fg, capture(block))
				return false
			}
			if _, err := os.Lstat(filepath.Join(handoffDir, strconv.Itoa(fg)+".sock")); err != nil {
				last = fmt.Sprintf("block=%s child=%d fg=%d sockErr=%v screen=%q", block, ch, fg, err, capture(block))
				return false
			}
			return true
		})
		return fg
	}
	zshOpts := func() map[string]any {
		return map[string]any{
			"shell": "none", "login": false, "cwd": root,
			"command": []string{zshBin, "-i"},
			"env": map[string]string{
				"HOME": root, "ZDOTDIR": root, "XDG_STATE_HOME": root, "XDG_CONFIG_HOME": root,
				"AX_CONFIG": os.Getenv("AX_CONFIG"), "PATH": binDir + ":" + filepath.Dir(rex) + ":/usr/bin:/bin",
				"TERM": "xterm-256color", "REX_SERVER": r.endpoint,
			},
		}
	}
	openPopup := func(from, filter string) (string, Location, func()) {
		t.Helper()
		must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": from}, nil))
		v, _, err := r.placeView(loc)
		must(err)
		winLoc := loc
		winLoc.WindowID = v.Active
		const launch = `assert(rex.call("client.key",{session_id=rex.session_id,block_id=rex.block_id,prefix={"ctrl+s"},
key={key="key_a",mods="",consumed_mods="",text="a",unshifted_codepoint=97,composing=false,action="press"}}).handled)
rex.sleep(15)`
		client := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "do", "-s", source.ID, "-b", from, "-e", launch)
		client.Stderr = os.Stderr
		must(client.Start())
		stop := func() { _ = client.Process.Kill(); _ = client.Wait() }
		var popup string
		wait("Ctrl-s a popup", func() bool {
			_, w, _ := r.placeView(winLoc)
			popup = w.Focused
			return popup != "" && popup != from
		})
		screen(popup, filter)
		sendText(popup, "i"+filter)
		key(popup, "enter")
		time.Sleep(60 * time.Millisecond)
		return popup, winLoc, stop
	}
	waitPopupGone := func(popup string, winLoc Location) {
		t.Helper()
		wait("popup gone", func() bool {
			_, w, err := r.placeView(winLoc)
			if err == nil && w.contains(popup) {
				last = capture(popup)
				return false
			}
			return err == nil && !w.contains(popup)
		})
	}
	stopLocal := func() {
		t.Helper()
		if info, ok := broker.Lookup(stoppedID); ok {
			must(broker.Stop(t.Context(), info.ID, info.RunID))
		}
		wait("local broker stopped", func() bool { _, ok := broker.Lookup(stoppedID); return !ok })
	}

	// Create an unsplit zsh window and a split zsh window [splitA, splitB].
	var unsplitWin rexCreatedWindow
	must(r.call("session.new_window", map[string]any{"session_id": source.ID, "focus": true, "layout": rexShellLayout(zshOpts())}, &unsplitWin))
	unsplitBlock := unsplitWin.Blocks[0]
	waitZshArmed(unsplitBlock)

	var splitWin rexCreatedWindow
	must(r.call("session.new_window", map[string]any{"session_id": source.ID, "focus": true, "layout": rexShellLayout(zshOpts())}, &splitWin))
	splitA := splitWin.Blocks[0]
	waitZshArmed(splitA)
	var splitBRes rexCreatedWindow
	must(r.call("session.new_split", map[string]any{"session_id": source.ID, "anchor_id": splitA, "direction": "horizontal", "side": "after", "focus": true, "layout": rexShellLayout(zshOpts())}, &splitBRes))
	splitB := splitBRes.Blocks[0]
	waitZshArmed(splitB)

	viewBefore, _, err := r.placeView(loc)
	must(err)
	baseWins := len(viewBefore.Windows)

	// 1a. Stopped local resume in Rex popup split (Enter clean args).
	popup, winLoc, stop := openPopup(splitB, "StoppedLocalFixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	screen(splitB, "STOPPED_ARGS= READY")
	if strings.Contains(capture(splitB), "--configured-flag") {
		t.Fatalf("Rex stopped Enter leaked configured args: %s", capture(splitB))
	}
	v, _, err := r.placeView(loc)
	must(err)
	if len(v.Windows) != baseWins || v.Active != splitWin.ID {
		t.Fatalf("Rex stopped Enter did not land in split window: %+v", v)
	}
	key(splitB, "ctrl+]")
	waitZshArmed(splitB)
	stopLocal()

	// 1b. Stopped local resume in Rex popup split (E configured args).
	popup, winLoc, stop = openPopup(splitB, "StoppedLocalFixture")
	key(popup, "shift+e")
	waitPopupGone(popup, winLoc)
	stop()
	screen(splitB, "STOPPED_ARGS=--configured-flag READY")
	key(splitB, "ctrl+]")
	waitZshArmed(splitB)
	stopLocal()

	// 1c. Busy splitB falls back to new tab in calling `source` Rex session (not mux_group).
	sendText(splitB, "echo REX_STOPPED_DRAFT")
	screen(splitB, "echo REX_STOPPED_DRAFT")
	popup, winLoc, stop = openPopup(splitB, "StoppedLocalFixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	wait("new tab in calling Rex session", func() bool {
		cur, _, err := r.placeView(loc)
		return err == nil && len(cur.Windows) == baseWins+1 && cur.Active != splitWin.ID
	})
	curView, _, err := r.placeView(loc)
	must(err)
	fallbackWin := curView.Active
	_, fw, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: fallbackWin})
	must(err)
	screen(fw.Focused, "STOPPED_ARGS= READY")
	stopLocal()
	// Confirm only 1 Rex session exists (no arbitrary `othergroup` session created).
	var sessList struct{ Sessions []struct{ ID string } }
	must(r.call("session.list", nil, &sessList))
	if len(sessList.Sessions) != 1 {
		t.Fatalf("foreground stopped resume created another Rex session: %+v", sessList.Sessions)
	}
	// Confirm draft in splitB is still intact.
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitB}, nil))
	key(splitB, "enter")
	wait("rex draft intact", func() bool { return strings.Count(capture(splitB), "REX_STOPPED_DRAFT") >= 2 })
	waitZshArmed(splitB)

	// 2. Direct inline `ax pick` in splitB (stopped Enter clean & E args -> stay inline),
	// then unsplitBlock (stopped E -> new tab in source, live with 0 viewers -> new tab in source).
	sendText(splitB, "ax pick")
	key(splitB, "enter")
	screen(splitB, "StoppedLocalFixture")
	sendText(splitB, "iStoppedLocalFixture")
	key(splitB, "enter")
	time.Sleep(60 * time.Millisecond)
	key(splitB, "enter")
	screen(splitB, "STOPPED_ARGS= READY")
	key(splitB, "ctrl+]")
	waitZshArmed(splitB)
	stopLocal()

	sendText(splitB, "ax pick")
	key(splitB, "enter")
	screen(splitB, "StoppedLocalFixture")
	sendText(splitB, "iStoppedLocalFixture")
	key(splitB, "enter")
	time.Sleep(60 * time.Millisecond)
	key(splitB, "shift+e")
	screen(splitB, "STOPPED_ARGS=--configured-flag READY")
	key(splitB, "ctrl+]")
	waitZshArmed(splitB)
	stopLocal()

	curView, _, err = r.placeView(loc)
	must(err)
	winsBeforeDirect := len(curView.Windows)
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": unsplitBlock}, nil))
	sendText(unsplitBlock, "ax pick")
	key(unsplitBlock, "enter")
	screen(unsplitBlock, "StoppedLocalFixture")
	sendText(unsplitBlock, "iStoppedLocalFixture")
	key(unsplitBlock, "enter")
	time.Sleep(60 * time.Millisecond)
	key(unsplitBlock, "shift+e")
	wait("direct unsplit opened Rex tab", func() bool {
		cv, _, err := r.placeView(loc)
		return err == nil && len(cv.Windows) == winsBeforeDirect+1 && cv.Active != unsplitWin.ID
	})
	curView, _, err = r.placeView(loc)
	must(err)
	_, dw, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: curView.Active})
	must(err)
	screen(dw.Focused, "STOPPED_ARGS=--configured-flag READY")
	// Detach that tab (leaving 0 viewers on the live supervised run) and confirm direct
	// unsplit `ax pick` opens a NEW tab in calling `source` Rex session (not inline!).
	key(dw.Focused, "ctrl+]")
	wait("rex 0 clients after detach", func() bool {
		cv, _, err := r.placeView(loc)
		cur, ok := broker.Lookup(stoppedID)
		return err == nil && len(cv.Windows) == winsBeforeDirect && ok && len(cur.Clients) == 0
	})
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": unsplitBlock}, nil))
	waitZshArmed(unsplitBlock)
	sendText(unsplitBlock, "ax pick")
	key(unsplitBlock, "enter")
	screen(unsplitBlock, "StoppedLocalFixture")
	sendText(unsplitBlock, "iStoppedLocalFixture")
	key(unsplitBlock, "enter")
	time.Sleep(60 * time.Millisecond)
	key(unsplitBlock, "enter")
	wait("direct unsplit live opened Rex tab", func() bool {
		cv, _, err := r.placeView(loc)
		cur, ok := broker.Lookup(stoppedID)
		return err == nil && len(cv.Windows) == winsBeforeDirect+1 && cv.Active != unsplitWin.ID && ok && len(cur.Clients) == 1
	})
	waitZshArmed(unsplitBlock)
	stopLocal()

	// 3. Peer live managed via Rex popup split (PEER_VIEW) + later unsplit reuse of that split!
	writeReport(true)
	wait("direct unsplit tab closed after stopLocal", func() bool {
		cv, _, err := r.placeView(loc)
		return err == nil && len(cv.Windows) == winsBeforeDirect
	})
	winsNow := winsBeforeDirect
	popup, winLoc, stop = openPopup(splitB, "fixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	screen(splitB, "POPUP-READY")
	wait("rex peer live client", func() bool {
		cur, ok := lookupPeerBroker(t, root, peerLive.ID)
		return ok && len(cur.Clients) == 1
	})
	peerClient := func() int { cur, _ := lookupPeerBroker(t, root, peerLive.ID); return cur.Clients[0] }()
	// Idle sibling splitA (popup + direct) and unsplit popup MUST reuse splitB!
	popup, winLoc, stop = openPopup(splitA, "fixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	v, _, err = r.placeView(loc)
	must(err)
	_, sw, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: splitWin.ID})
	must(err)
	if len(v.Windows) != winsNow || v.Active != splitWin.ID || sw.Focused != splitB {
		t.Fatalf("Rex idle splitA popup did not reuse split-hosted peer live viewer: active=%s focused=%s want %s/%s", v.Active, sw.Focused, splitWin.ID, splitB)
	}
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("Rex idle splitA reuse duplicated peer viewer: %+v", cur)
	}
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitA}, nil))
	sendText(splitA, "ax pick")
	key(splitA, "enter")
	screen(splitA, "fixture")
	sendText(splitA, "ifixture")
	key(splitA, "enter")
	time.Sleep(60 * time.Millisecond)
	key(splitA, "enter")
	wait("rex splitA direct peer live reuse", func() bool {
		_, w, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: splitWin.ID})
		return err == nil && w.Focused == splitB
	})
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("Rex splitA direct reuse duplicated peer viewer: %+v", cur)
	}
	waitZshArmed(splitA)
	popup, winLoc, stop = openPopup(unsplitBlock, "fixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	v, _, err = r.placeView(loc)
	must(err)
	_, sw, err = r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: splitWin.ID})
	must(err)
	if len(v.Windows) != winsNow || v.Active != splitWin.ID || sw.Focused != splitB {
		t.Fatalf("Rex unsplit popup did not reuse split-hosted peer live viewer: active=%s focused=%s want %s/%s", v.Active, sw.Focused, splitWin.ID, splitB)
	}
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("Rex unsplit reuse duplicated peer viewer: %+v", cur)
	}
	key(splitB, "ctrl+]")
	wait("rex peer detached", func() bool { cur, ok := lookupPeerBroker(t, root, peerLive.ID); return ok && len(cur.Clients) == 0 })
	waitZshArmed(splitB)

	// 4. Peer stopped via Rex popup split (PEER_ATTACH Enter) + later reuse of that split!
	writeReport(false)
	popup, winLoc, stop = openPopup(splitB, "PeerStoppedFixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	screen(splitB, "PEER-ATTACH 'peer-stopped' '--args' ''")
	// Unsplit popup from another window recognizes the split-hosted stopped
	// SSH viewer (no duplicate window); headless Rex reports no connected app.
	popup, winLoc, stop = openPopup(unsplitBlock, "PeerStoppedFixture")
	key(popup, "enter")
	screen(popup, "no connected Rex app")
	key(popup, "q")
	waitPopupGone(popup, winLoc)
	stop()
	v, _, err = r.placeView(loc)
	must(err)
	if len(v.Windows) != winsNow {
		t.Fatalf("Rex unsplit popup created duplicate window for split-hosted stopped SSH viewer: %+v", v)
	}
	// From idle sibling splitA (popup + direct) AND busy splitA, VisitRexSSH
	// reuses and focuses splitB directly without touching splitA's shell/draft.
	popup, winLoc, stop = openPopup(splitA, "PeerStoppedFixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	v, _, err = r.placeView(loc)
	must(err)
	_, sw, err = r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: splitWin.ID})
	must(err)
	if len(v.Windows) != winsNow || v.Active != splitWin.ID || sw.Focused != splitB {
		t.Fatalf("Rex idle splitA popup did not reuse split-hosted stopped peer SSH viewer: active=%s focused=%s want %s/%s", v.Active, sw.Focused, splitWin.ID, splitB)
	}
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitA}, nil))
	sendText(splitA, "ax pick")
	key(splitA, "enter")
	screen(splitA, "PeerStoppedFixture")
	sendText(splitA, "iPeerStoppedFixture")
	key(splitA, "enter")
	time.Sleep(60 * time.Millisecond)
	key(splitA, "enter")
	wait("rex splitA direct peer stopped reuse", func() bool {
		_, w, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: splitWin.ID})
		return err == nil && w.Focused == splitB
	})
	waitZshArmed(splitA)
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitA}, nil))
	sendText(splitA, "echo BUSY_SPLITA")
	screen(splitA, "echo BUSY_SPLITA")
	popup, winLoc, stop = openPopup(splitA, "PeerStoppedFixture")
	key(popup, "enter")
	waitPopupGone(popup, winLoc)
	stop()
	v, _, err = r.placeView(loc)
	must(err)
	_, sw, err = r.placeView(Location{Instance: r.generation, SessionID: source.ID, WindowID: splitWin.ID})
	must(err)
	if len(v.Windows) != winsNow || v.Active != splitWin.ID || sw.Focused != splitB {
		t.Fatalf("Rex same-window popup did not reuse split-hosted stopped peer SSH viewer: active=%s focused=%s want %s/%s", v.Active, sw.Focused, splitWin.ID, splitB)
	}
	key(splitB, "ctrl+c")
	waitZshArmed(splitB)
}

// TestTernSplitStoppedAndPeerWorkflows verifies real isolated Tern + zsh + built ax
// for stopped local resume (split Enter/E + busy fallback to calling session +
// direct split/unsplit), peer live managed split + unsplit reuse, and peer stopped
// split + unsplit reuse.
func TestTernSplitStoppedAndPeerWorkflows(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TERN_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TERN_VIEWERS=1 and AX_TEST_BINARY")
	}
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	exe, err := exec.LookPath("tern")
	if err != nil {
		t.Skip("requires tern")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	clearMuxHost(t)
	root, err := os.MkdirTemp("/tmp", "ax-tn-wf-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	socket := filepath.Join(root, "daemon.sock")
	cfgPath := filepath.Join(root, "ax.toml")
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(ax, filepath.Join(binDir, "ax")))
	writeZshRC(t, root)
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TMUX_TMPDIR", "TMPDIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("ZDOTDIR", root)
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("TERN_CONFIG_DIR", filepath.Join(root, "tern"))
	t.Setenv("TERN_DAEMON_SOCKET", socket)
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))

	stoppedID, _, peerLive, writeReport := setupStoppedAndPeerFixtures(t, root,
		"offline=true\nauto_stores=false\nmux='tern'\ndefault_location='all'\nmux_binding_history=false\n")
	writeReport(false)

	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })

	server := exec.Command(exe, "daemon", "--socket", socket)
	server.Dir = root
	server.Env = []string{
		"HOME=" + root, "ZDOTDIR=" + root, "PATH=" + binDir + ":/usr/bin:/bin", "SHELL=" + zshBin,
		"TMPDIR=" + root, "TERN_DAEMON_SOCKET=" + socket, "TERN_CONFIG_DIR=" + os.Getenv("TERN_CONFIG_DIR"),
		"XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root, "AX_CONFIG=" + cfgPath,
	}
	must(server.Start())
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop", "--socket", socket)
		stop.Env = server.Env
		if stop.Run() != nil {
			_ = server.Process.Kill()
		}
		_ = server.Wait()
	})
	tm := ternMux{socket: socket, exe: exe}
	var last string
	wait := func(label string, ready func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); !ready(); {
			if time.Now().After(until) {
				t.Fatalf("timeout: %s\n%s", label, last)
			}
			time.Sleep(35 * time.Millisecond)
		}
	}
	wait("private daemon", func() bool { _, err := tm.instance(); return err == nil })
	action := func(verb string, args ...string) ternResult {
		t.Helper()
		r, err := tm.action(verb, args...)
		must(err)
		return r
	}
	snapshot := func() *ternSnapshot {
		t.Helper()
		s, err := tm.snapshot()
		must(err)
		return s
	}
	screen := func(block uint64, text string) {
		t.Helper()
		wait(text, func() bool {
			raw, err := tm.output(t.Context(), "capture", ternID(block))
			must(err)
			last = string(raw)
			return strings.Contains(last, text)
		})
	}
	command := func(marker string, args ...string) []string {
		cmd := []string{"--cwd", root, "--", "/usr/bin/env",
			"HOME=" + root, "ZDOTDIR=" + root, "AX_CONFIG=" + cfgPath,
			"XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root,
			"AX_ORIGIN_TERN_PANE=" + marker, "PATH=" + binDir + ":/usr/bin:/bin", "TERN_EXE=" + exe}
		return append(cmd, args...)
	}
	waitZshArmed := func(block uint64) int {
		t.Helper()
		var fg int
		wait("tern zsh armed", func() bool {
			p := tm.managedProcess(block)
			if p.Foreground.PID <= 1 {
				return false
			}
			fg = p.Foreground.PID
			_, err := os.Lstat(filepath.Join(handoffDir, strconv.Itoa(fg)+".sock"))
			return err == nil
		})
		return fg
	}
	tabsCount := func(s *ternSnapshot, sid uint64) int {
		parent, _, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(sid)})
		must(err)
		return len(parent.Tabs)
	}
	stopLocal := func() {
		t.Helper()
		if info, ok := broker.Lookup(stoppedID); ok {
			must(broker.Stop(t.Context(), info.ID, info.RunID))
		}
		wait("local broker stopped", func() bool { _, ok := broker.Lookup(stoppedID); return !ok })
	}

	unsplit := action("new", append([]string{"session", "Source"}, command("", zshBin, "-i")...)...)
	waitZshArmed(unsplit.Block)
	splitA := action("new", append([]string{"tab", ternID(unsplit.Session)}, command("", zshBin, "-i")...)...)
	action("focus", ternID(splitA.Block))
	waitZshArmed(splitA.Block)
	splitB := action("split", append([]string{ternID(splitA.Block), "right"}, command("", zshBin, "-i")...)...)
	action("focus", ternID(splitB.Block))
	waitZshArmed(splitB.Block)
	baseTabs := tabsCount(snapshot(), unsplit.Session)

	openPopup := func(from ternResult, filter string) ternResult {
		t.Helper()
		origin := ternID(from.Block)
		action("focus", origin)
		popup := action("split", append([]string{origin, "right"}, command(origin, ax, "pick")...)...)
		action("pip", ternID(popup.Block), "--over", origin, "--corner", "tr")
		action("focus", ternID(popup.Block))
		screen(popup.Block, filter)
		action("send", ternID(popup.Block), "text", "i"+filter)
		action("send", ternID(popup.Block), "keys", "enter")
		time.Sleep(60 * time.Millisecond)
		return popup
	}
	waitPopupClosed := func(from, popup ternResult) {
		t.Helper()
		wait("tern popup closed", func() bool {
			s := snapshot()
			if !s.ids[popup.Block] {
				return true
			}
			_, cur, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(unsplit.Session), WindowID: ternID(from.Tab)})
			must(err)
			for _, b := range cur.Blocks {
				if b.ID == popup.Block && b.Exited != nil {
					if *b.Exited != 0 || tm.managedPID(b.ID) != 0 {
						t.Fatalf("picker failed: %+v", b)
					}
					return true
				}
			}
			if raw, err := tm.output(t.Context(), "capture", ternID(popup.Block)); err == nil {
				last = string(raw)
			}
			return false
		})
		if snapshot().ids[popup.Block] {
			action("close", ternID(popup.Block))
		}
	}

	// 1a. Stopped local resume in Tern popup split (Enter clean args).
	popup := openPopup(splitB, "StoppedLocalFixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(splitB, popup)
	screen(splitB.Block, "STOPPED_ARGS= READY")
	raw, _ := tm.output(t.Context(), "capture", ternID(splitB.Block))
	if strings.Contains(string(raw), "--configured-flag") {
		t.Fatalf("Tern stopped Enter leaked configured args: %s", raw)
	}
	after := snapshot()
	if shown, _ := after.shownBlock(); shown != splitB || tabsCount(after, unsplit.Session) != baseTabs {
		t.Fatalf("Tern stopped Enter missed splitB: shown=%+v tabs=%d/%d", shown, tabsCount(after, unsplit.Session), baseTabs)
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	waitZshArmed(splitB.Block)
	stopLocal()

	// 1b. Stopped local resume in Tern popup split (E configured args).
	popup = openPopup(splitB, "StoppedLocalFixture")
	action("send", ternID(popup.Block), "keys", "shift+e")
	waitPopupClosed(splitB, popup)
	screen(splitB.Block, "STOPPED_ARGS=--configured-flag READY")
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	waitZshArmed(splitB.Block)
	stopLocal()

	// 1c. Busy splitB falls back to new tab in calling `Source` Tern session (not mux_group).
	action("send", ternID(splitB.Block), "text", "echo TERN_STOPPED_DRAFT")
	screen(splitB.Block, "echo TERN_STOPPED_DRAFT")
	popup = openPopup(splitB, "StoppedLocalFixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(splitB, popup)
	after = snapshot()
	shown, _ := after.shownBlock()
	if shown.Session != unsplit.Session || shown.Tab == splitB.Tab || tabsCount(after, unsplit.Session) != baseTabs+1 || len(after.Sessions) != 1 {
		t.Fatalf("Tern busy split fallback failed: shown=%+v sessions=%d tabs=%d/%d", shown, len(after.Sessions), tabsCount(after, unsplit.Session), baseTabs+1)
	}
	screen(shown.Block, "STOPPED_ARGS= READY")
	stopLocal()
	action("focus", ternID(splitB.Block))
	action("send", ternID(splitB.Block), "keys", "enter")
	wait("tern draft intact", func() bool {
		out, _ := tm.output(t.Context(), "capture", ternID(splitB.Block))
		return strings.Count(string(out), "TERN_STOPPED_DRAFT") >= 2
	})
	waitZshArmed(splitB.Block)

	// 2. Direct inline `ax pick` in splitB (stopped Enter clean & E args -> stay inline),
	// then unsplit (stopped E -> new tab in Source, live with 0 viewers -> new tab in Source).
	tabsNow := tabsCount(snapshot(), unsplit.Session)
	action("send", ternID(splitB.Block), "text", "ax pick")
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "StoppedLocalFixture")
	action("send", ternID(splitB.Block), "text", "iStoppedLocalFixture")
	action("send", ternID(splitB.Block), "keys", "enter")
	time.Sleep(60 * time.Millisecond)
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "STOPPED_ARGS= READY")
	if tabsCount(snapshot(), unsplit.Session) != tabsNow {
		t.Fatalf("direct split stopped opened extra Tern tab")
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	waitZshArmed(splitB.Block)
	stopLocal()

	action("send", ternID(splitB.Block), "text", "ax pick")
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "StoppedLocalFixture")
	action("send", ternID(splitB.Block), "text", "iStoppedLocalFixture")
	action("send", ternID(splitB.Block), "keys", "enter")
	time.Sleep(60 * time.Millisecond)
	action("send", ternID(splitB.Block), "keys", "shift+e")
	screen(splitB.Block, "STOPPED_ARGS=--configured-flag READY")
	if tabsCount(snapshot(), unsplit.Session) != tabsNow {
		t.Fatalf("direct split stopped E opened extra Tern tab")
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	waitZshArmed(splitB.Block)
	stopLocal()

	action("focus", ternID(unsplit.Block))
	action("send", ternID(unsplit.Block), "text", "ax pick")
	action("send", ternID(unsplit.Block), "keys", "enter")
	screen(unsplit.Block, "StoppedLocalFixture")
	action("send", ternID(unsplit.Block), "text", "iStoppedLocalFixture")
	action("send", ternID(unsplit.Block), "keys", "enter")
	time.Sleep(60 * time.Millisecond)
	action("send", ternID(unsplit.Block), "keys", "shift+e")
	wait("direct unsplit opened Tern tab", func() bool {
		s := snapshot()
		sh, _ := s.shownBlock()
		return sh.Session == unsplit.Session && sh.Tab != unsplit.Tab && tabsCount(s, unsplit.Session) == tabsNow+1
	})
	directTab, _ := snapshot().shownBlock()
	screen(directTab.Block, "STOPPED_ARGS=--configured-flag READY")
	// Detach viewer (0 clients on live run) and confirm direct unsplit `ax pick`
	// opens a NEW tab in calling `Source` Tern session rather than staying inline.
	action("send", ternID(directTab.Block), "keys", "ctrl+]")
	wait("tern 0 clients after detach", func() bool { cur, ok := broker.Lookup(stoppedID); return ok && len(cur.Clients) == 0 })
	action("close", ternID(directTab.Block))
	action("focus", ternID(unsplit.Block))
	waitZshArmed(unsplit.Block)
	tabsBeforeLive := tabsCount(snapshot(), unsplit.Session)
	action("send", ternID(unsplit.Block), "text", "ax pick")
	action("send", ternID(unsplit.Block), "keys", "enter")
	screen(unsplit.Block, "StoppedLocalFixture")
	action("send", ternID(unsplit.Block), "text", "iStoppedLocalFixture")
	action("send", ternID(unsplit.Block), "keys", "enter")
	time.Sleep(60 * time.Millisecond)
	action("send", ternID(unsplit.Block), "keys", "enter")
	wait("direct unsplit live opened Tern tab", func() bool {
		s := snapshot()
		sh, _ := s.shownBlock()
		cur, ok := broker.Lookup(stoppedID)
		return ok && len(cur.Clients) == 1 && sh.Session == unsplit.Session && sh.Tab != unsplit.Tab && tabsCount(s, unsplit.Session) == tabsBeforeLive+1
	})
	waitZshArmed(unsplit.Block)
	stopLocal()

	// 3. Peer live managed via Tern popup split (PEER_VIEW) + later unsplit reuse of that split!
	writeReport(true)
	tabsNow = tabsCount(snapshot(), unsplit.Session)
	popup = openPopup(splitB, "fixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(splitB, popup)
	screen(splitB.Block, "POPUP-READY")
	wait("tern peer live client", func() bool {
		cur, ok := lookupPeerBroker(t, root, peerLive.ID)
		return ok && len(cur.Clients) == 1
	})
	peerClient := func() int { cur, _ := lookupPeerBroker(t, root, peerLive.ID); return cur.Clients[0] }()
	popup = openPopup(splitA, "fixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(splitA, popup)
	after = snapshot()
	if sh, _ := after.shownBlock(); sh != splitB || tabsCount(after, unsplit.Session) != tabsNow {
		t.Fatalf("Tern idle splitA popup did not reuse split-hosted peer live viewer: shown=%+v want=%+v tabs=%d/%d", sh, splitB, tabsCount(after, unsplit.Session), tabsNow)
	}
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("Tern idle splitA reuse duplicated peer viewer: %+v", cur)
	}
	action("focus", ternID(splitA.Block))
	action("send", ternID(splitA.Block), "text", "ax pick")
	action("send", ternID(splitA.Block), "keys", "enter")
	screen(splitA.Block, "fixture")
	action("send", ternID(splitA.Block), "text", "ifixture")
	action("send", ternID(splitA.Block), "keys", "enter")
	time.Sleep(60 * time.Millisecond)
	action("send", ternID(splitA.Block), "keys", "enter")
	wait("tern splitA direct peer live reuse", func() bool {
		sh, _ := snapshot().shownBlock()
		return sh == splitB
	})
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("Tern splitA direct reuse duplicated peer viewer: %+v", cur)
	}
	waitZshArmed(splitA.Block)
	popup = openPopup(unsplit, "fixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(unsplit, popup)
	after = snapshot()
	if sh, _ := after.shownBlock(); sh != splitB || tabsCount(after, unsplit.Session) != tabsNow {
		t.Fatalf("Tern unsplit popup did not reuse split-hosted peer live viewer: shown=%+v want=%+v tabs=%d/%d", sh, splitB, tabsCount(after, unsplit.Session), tabsNow)
	}
	if cur, ok := lookupPeerBroker(t, root, peerLive.ID); !ok || !slices.Equal(cur.Clients, []int{peerClient}) {
		t.Fatalf("Tern unsplit reuse duplicated peer viewer: %+v", cur)
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	wait("tern peer detached", func() bool { cur, ok := lookupPeerBroker(t, root, peerLive.ID); return ok && len(cur.Clients) == 0 })
	waitZshArmed(splitB.Block)

	// 4. Peer stopped via Tern popup split (PEER_ATTACH Enter) + later reuse from
	// idle sibling splitA (popup + direct) and unsplit!
	writeReport(false)
	popup = openPopup(splitB, "PeerStoppedFixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(splitB, popup)
	screen(splitB.Block, "PEER-ATTACH 'peer-stopped' '--args' ''")
	popup = openPopup(splitA, "PeerStoppedFixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(splitA, popup)
	after = snapshot()
	if sh, _ := after.shownBlock(); sh != splitB || tabsCount(after, unsplit.Session) != tabsNow {
		t.Fatalf("Tern idle splitA popup did not reuse split-hosted stopped peer SSH viewer: shown=%+v want=%+v tabs=%d/%d", sh, splitB, tabsCount(after, unsplit.Session), tabsNow)
	}
	action("focus", ternID(splitA.Block))
	action("send", ternID(splitA.Block), "text", "ax pick")
	action("send", ternID(splitA.Block), "keys", "enter")
	screen(splitA.Block, "PeerStoppedFixture")
	action("send", ternID(splitA.Block), "text", "iPeerStoppedFixture")
	action("send", ternID(splitA.Block), "keys", "enter")
	time.Sleep(60 * time.Millisecond)
	action("send", ternID(splitA.Block), "keys", "enter")
	wait("tern splitA direct peer stopped reuse", func() bool {
		sh, _ := snapshot().shownBlock()
		return sh == splitB
	})
	waitZshArmed(splitA.Block)
	popup = openPopup(unsplit, "PeerStoppedFixture")
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupClosed(unsplit, popup)
	after = snapshot()
	if sh, _ := after.shownBlock(); sh != splitB || tabsCount(after, unsplit.Session) != tabsNow {
		t.Fatalf("Tern unsplit popup did not reuse split-hosted stopped peer SSH viewer: shown=%+v want=%+v tabs=%d/%d", sh, splitB, tabsCount(after, unsplit.Session), tabsNow)
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+d")
	waitZshArmed(splitB.Block)
}

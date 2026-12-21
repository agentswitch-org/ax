//go:build unix

package update

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
}

func fakeSSH(t *testing.T) (config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":/bin:/usr/bin")
	t.Setenv("AX_OFFLINE", "")
	t.Setenv("AX_RELEASE_TAG", "")
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("FIXTURE", dir)
	put(t, os.Getenv("AX_CONFIG"), `auto_update = false
auto_update_hosts = ["lab", "lab", ""]
[[host]]
name = "lab"
transport = "ssh -tt example"
ax = "/home/test/.local/bin/ax"
`)
	put(t, filepath.Join(dir, "ssh"), `#!/bin/sh
set -eu
for last do :; done
case " $* " in
  *' -tt '*|*' -t '*) exit 11;;
  *' -T '*'BatchMode=yes'*'StrictHostKeyChecking=yes'*' example '*) ;;
  *) exit 12;;
esac
printf '%s\n' "$last" >> "$FIXTURE/calls"
case "$last" in
  "'/home/test/.local/bin/ax' 'version' '--json'") cat "$FIXTURE/version";;
  "'/home/test/.local/bin/ax' '--receive-update'")
    cat > "$FIXTURE/transfer"
    cp "$FIXTURE/next" "$FIXTURE/version"
    printf '{"version":"v1.1.0"}' ;;
  *) exit 13;;
esac
`)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

func TestAutomaticChecksOnceAndNeverSendsToLegacy(t *testing.T) {
	cfg, dir := fakeSSH(t)
	put(t, filepath.Join(dir, "version"), "ax v1.0.0-12-gabcdef0 (abcdef0, built yesterday)\n")
	Automatic()
	Automatic()
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || bytes.Count(calls, []byte("--json")) != 1 || bytes.Contains(calls, []byte("receive")) || due(cfg, time.Now()) || !bytes.Contains(axlog.Dump(), []byte("predates")) {
		t.Fatalf("automatic: %v calls %s log %s", err, calls, axlog.Dump())
	}
	r, err := run(t.Context(), releaseClient(t, []byte("unused"), ""), cfg, options{check: true, host: "lab"})
	if err != nil || r.Status != "unmanaged" || r.Current.Version != "v1.0.0-12-gabcdef0" || r.Latest != "v1.1.0" {
		t.Fatalf("legacy check: %+v %v", r, err)
	}
}

func TestSSHAutomaticWorksWithoutGHAndEnforcesOptInAttestation(t *testing.T) {
	cfg, dir := fakeSSH(t)
	i := installed()
	writeInfo := func(file string) {
		if err := axdir.WriteJSON(filepath.Join(dir, file), i); err != nil {
			t.Fatal(err)
		}
	}
	payload := archive(t, "ax")
	client := releaseClient(t, payload, hash(payload))
	opt := options{host: "lab", automatic: true}
	i.Paused = "v1.1.0"
	writeInfo("version")
	if r, err := run(t.Context(), client, cfg, opt); err != nil || r.Status != "held" {
		t.Fatalf("rollback hold: %+v %v", r, err)
	}
	i.Paused = ""
	writeInfo("version")
	i.Version = "v1.1.0"
	writeInfo("next")

	// With opt-in attestation enabled, missing or failing gh blocks transfer.
	put(t, filepath.Join(dir, "gh"), `#!/bin/sh
set -eu
[ -f "$3" ]
[ "$1 $2" = "attestation verify" ]
shift 3
[ "$*" = '--hostname github.com --repo agentswitch-org/ax --signer-workflow agentswitch-org/ax/.github/workflows/release.yml --source-ref refs/heads/master --deny-self-hosted-runners' ]
[ -f "$FIXTURE/verified" ]
`)
	attestOpt := options{host: "lab", automatic: true, attest: true}
	if _, err := run(t.Context(), client, cfg, attestOpt); err == nil || !strings.Contains(err.Error(), "attestation") {
		t.Fatalf("failed attestation: %v", err)
	}
	path := filepath.Join(dir, "transfer")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unverified transfer")
	}

	// Default automatic update succeeds without gh (digest + checksums.txt + smoke).
	if err := os.Remove(filepath.Join(dir, "gh")); err != nil {
		t.Fatal(err)
	}
	if r, err := run(t.Context(), client, cfg, opt); err != nil || r.Status != "updated" || r.Current.Version != "v1.1.0" {
		t.Fatalf("default auto update without gh: %+v %v", r, err)
	}
	data, err := os.ReadFile(path)
	header, body, ok := bytes.Cut(data, []byte{'\n'})
	var req transfer
	if err != nil || !ok || json.Unmarshal(header, &req) != nil || req.From != installed() || req.To != "v1.1.0" || req.Digest != hash(payload) || req.Size != len(payload) || !bytes.Equal(payload, body) {
		t.Fatalf("transfer: %+v %v", req, err)
	}
	if r, err := run(t.Context(), client, cfg, opt); err != nil || r.Status != "current" {
		t.Fatalf("repeat: %+v %v", r, err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || strings.Count(string(calls), "--receive-update") != 1 || strings.Count(string(calls), "--json") != 5 {
		t.Fatalf("unexpected SSH calls: %s %v", calls, err)
	}
}

func TestBatchSSHUpdateSharesArchiveCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":/bin:/usr/bin")
	t.Setenv("AX_OFFLINE", "")
	t.Setenv("AX_RELEASE_TAG", "")
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("FIXTURE", dir)
	put(t, os.Getenv("AX_CONFIG"), `
[[host]]
name = "one"
transport = "ssh host-one"
ax = "/home/test/.local/bin/ax"

[[host]]
name = "two"
transport = "ssh host-two"
ax = "/home/test/.local/bin/ax"
`)
	put(t, filepath.Join(dir, "ssh"), `#!/bin/sh
set -eu
host=""
for a in "$@"; do
  case "$a" in
    host-one|host-two) host="$a";;
  esac
done
for last do :; done
case "$last" in
  "'/home/test/.local/bin/ax' 'version' '--json'") cat "$FIXTURE/$host-version";;
  "'/home/test/.local/bin/ax' '--receive-update'")
    cat > /dev/null
    cp "$FIXTURE/next" "$FIXTURE/$host-version"
    printf '{"version":"v1.1.0"}' ;;
  *) exit 13;;
esac
`)
	old := installed()
	next := installed()
	next.Version = "v1.1.0"
	for _, f := range []string{"host-one-version", "host-two-version"} {
		if err := axdir.WriteJSON(filepath.Join(dir, f), old); err != nil {
			t.Fatal(err)
		}
	}
	if err := axdir.WriteJSON(filepath.Join(dir, "next"), next); err != nil {
		t.Fatal(err)
	}
	payload := archive(t, "ax")
	baseClient := releaseClient(t, payload, hash(payload))
	dlCount := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, ".tar.gz") {
			dlCount++
		}
		return baseClient.Transport.RoundTrip(req)
	})}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := runBatch(client, cfg, options{channel: "stable", allHosts: true, json: true}, &out, io.Discard)
	if code != 0 {
		t.Fatalf("batch exit %d: %s", code, out.String())
	}
	var br batchResult
	if err := json.Unmarshal(out.Bytes(), &br); err != nil || !br.OK || len(br.Results) != 2 {
		t.Fatalf("batch json: %v %s", err, out.String())
	}
	if dlCount != 1 {
		t.Fatalf("archive downloaded %d times across 2 identical hosts, want 1", dlCount)
	}
}

func TestChangedHostPreventsTransfer(t *testing.T) {
	cfg, dir := fakeSSH(t)
	h := cfg.Hosts[0]
	put(t, os.Getenv("AX_CONFIG"), `[[host]]
name = "lab"
transport = "ssh different"
`)
	if _, err := send(t.Context(), h, transfer{From: installed(), Rollback: true}, nil); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed host: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("contacted a changed host")
	}
}

func TestStandaloneRequiresDirectPrivatePath(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".local", "bin", "ax")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, path, "fixture")
	i := installed()
	if got := advice(i, path, path, home); (got == "") != (os.Geteuid() != 0) {
		t.Fatalf("standalone: %q", got)
	}
	// Custom AX_INSTALL_DIR owned by the user is supported.
	custom := filepath.Join(home, "bin", "ax")
	if err := os.MkdirAll(filepath.Dir(custom), 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, custom, "fixture")
	if got := advice(i, custom, custom, home); (got == "") != (os.Geteuid() != 0) {
		t.Fatalf("custom dir: %q", got)
	}
	// Symlinked $HOME ancestor works when the binary itself is not a symlink.
	symHome := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(home, symHome); err != nil {
		t.Fatal(err)
	}
	invokedViaSymHome := filepath.Join(symHome, ".local", "bin", "ax")
	if got := advice(i, path, invokedViaSymHome, symHome); (got == "") != (os.Geteuid() != 0) {
		t.Fatalf("symlinked home ancestor: %q", got)
	}
	// Direct symlink to the binary itself is still rejected.
	link := filepath.Join(home, "other")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if advice(i, path, link, home) == "" {
		t.Fatal("resolved a symlink")
	}
	if err := os.Link(path, link+"2"); err != nil {
		t.Fatal(err)
	}
	if advice(i, path, path, home) == "" {
		t.Fatal("accepted hard links")
	}
	if err := os.Remove(link + "2"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if advice(i, path, path, home) == "" {
		t.Fatal("accepted writable bin directory")
	}

	// Linux User Private Group parsing allows sole-user groups and rejects shared groups.
	etcGroup := "root:x:0:\nstaff:x:20:alice,bob\nalice:x:1000:\nbob:x:1001:bob\nshared:x:1002:alice,carol\n"
	if !groupEntryIsSoleUser(etcGroup, "alice", "alice") || !groupEntryIsSoleUser(etcGroup, "bob", "bob") {
		t.Fatal("rejected valid user private group")
	}
	if groupEntryIsSoleUser(etcGroup, "staff", "alice") || groupEntryIsSoleUser(etcGroup, "shared", "shared") || groupEntryIsSoleUser(etcGroup, "missing", "missing") {
		t.Fatal("accepted non-private group")
	}
}

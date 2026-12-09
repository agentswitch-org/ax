package app

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestTransportArgvWarnsSshHostNoShell(t *testing.T) {
	h := config.Host{Name: "win-noshell", Transport: "ssh box01"}
	stderr := captureStderr(t, func() {
		transportArgv(h, transportStream, "list", "--json")
	})
	if !strings.Contains(stderr, `"win-noshell"`) ||
		!strings.Contains(stderr, "no shell set") ||
		!strings.Contains(stderr, `pwsh`) {
		t.Fatalf("expected a missing-shell warning naming the host, got: %q", stderr)
	}
}

func TestTransportArgvWarnsOncePerHost(t *testing.T) {
	h := config.Host{Name: "win-once", Transport: "ssh box01"}
	first := captureStderr(t, func() { transportArgv(h, transportStream, "list") })
	second := captureStderr(t, func() { transportArgv(h, transportStream, "list") })
	if first == "" {
		t.Fatalf("expected a warning on first use, got none")
	}
	if second != "" {
		t.Fatalf("expected no repeat warning on second use, got: %q", second)
	}
}

func TestTransportArgvNoWarnShellSet(t *testing.T) {
	h := config.Host{Name: "win-pwsh", Transport: "ssh box01", Shell: "pwsh"}
	stderr := captureStderr(t, func() {
		transportArgv(h, transportStream, "list")
	})
	if stderr != "" {
		t.Fatalf("host with shell set must not warn, got: %q", stderr)
	}
}

func TestShellWarnLoggedDuringPicker(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := config.Host{Name: "win-logged", Transport: "ssh box01"}
	restore := logShellWarnings()
	during := captureStderr(t, func() { transportArgv(h, transportStream, "list", "--json") })
	if during != "" {
		t.Fatalf("warning must not reach stderr while the picker is up, got: %q", during)
	}

	after := captureStderr(t, restore)
	if after != "" {
		t.Fatalf("picker teardown must write nothing to stderr, got: %q", after)
	}
	logged := string(axlog.Dump())
	if !strings.Contains(logged, `"win-logged"`) || !strings.Contains(logged, "no shell set") {
		t.Fatalf("expected the warning in the ax log, got: %q", logged)
	}
}

func TestShellWarnRestoredAfterPicker(t *testing.T) {
	logShellWarnings()()
	h := config.Host{Name: "win-restored", Transport: "ssh box01"}
	stderr := captureStderr(t, func() { transportArgv(h, transportStream, "list") })
	if !strings.Contains(stderr, "no shell set") {
		t.Fatalf("expected the warning on stderr after restore, got: %q", stderr)
	}
}

func TestTransportArgvNoWarnNonSsh(t *testing.T) {
	raw := config.Host{Name: "k8s-raw", Transport: "kubectl exec -n ns pod --", RawArgv: true}
	stderr := captureStderr(t, func() {
		transportArgv(raw, transportStream, "list")
	})
	if stderr != "" {
		t.Fatalf("raw_argv transport must not warn, got: %q", stderr)
	}

	nonSsh := config.Host{Name: "docker-noshell", Transport: "docker exec box"}
	stderr = captureStderr(t, func() {
		transportArgv(nonSsh, transportStream, "list")
	})
	if stderr != "" {
		t.Fatalf("non-ssh transport must not warn, got: %q", stderr)
	}
}

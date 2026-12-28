package caller

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
)

func TestCallerIdentityAcrossHandoffs(t *testing.T) {
	t.Setenv(Env, "")
	ctx := t.Context()
	cli := Ref(CLI(ctx))
	if !strings.HasPrefix(cli, "cli.") || cli != Ref(CLI(ctx)) || cli == Ref(Stdio(ctx, "mcp")) {
		t.Fatalf("unstable CLI caller: %q", cli)
	}
	const installation = "0123456789abcdef0123456789abcdef"
	web := Ref(HTTP(ctx, installation))
	if !strings.HasPrefix(web, "web.") || strings.Contains(web, installation) || web == Ref(HTTP(ctx, strings.Repeat("1", 32))) {
		t.Fatalf("non-opaque or shared Web ID: %q", web)
	}
	for _, via := range []string{"ssh", "relay"} {
		remote := Remote(ctx, web, via)
		t.Setenv(Env, LaunchEnv(remote))
		if got := CLI(ctx); Ref(got) != web || broker.ClientOriginFrom(got).Location != via {
			t.Fatalf("mux lost %s caller: %+v", via, broker.ClientOriginFrom(got))
		}
	}
	t.Setenv(Env, "ssh:"+web)
	if Ref(CLI(ctx)) != web || Ref(SSHReceiver(ctx)) != web {
		t.Fatal("SSH action and viewer disagree")
	}
}

func TestCallerUntrustedFields(t *testing.T) {
	ctx := t.Context()
	for _, invalid := range []string{"", "user@example.org", "1.2.3.4", strings.Repeat("z", 32), "web." + strings.Repeat("a", 32) + ":injected", "tty." + strings.Repeat("a", 32)} {
		if got := Ref(HTTP(ctx, invalid)); got != Ref(HTTP(ctx, "")) || !strings.HasPrefix(got, "http.") {
			t.Fatalf("invalid browser ID became an actor: %q", got)
		}
		if got := Ref(Remote(ctx, invalid, "relay")); got != Ref(Remote(ctx, "", "relay")) || !strings.HasPrefix(got, "rpc.") {
			t.Fatalf("invalid peer ID became an actor: %q", got)
		}
	}
	t.Setenv(Env, "ssh:untrusted")
	if got := Ref(SSHReceiver(ctx)); !strings.HasPrefix(got, "ssh.") {
		t.Fatalf("legacy SSH fallback: %q", got)
	}
}

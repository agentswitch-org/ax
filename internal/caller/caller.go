// Package caller supplies diagnostic attribution, never authentication or routing.
package caller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/broker"
)

// The managed launcher strips AX_ORIGIN_* before starting the harness.
const Env = "AX_ORIGIN_CLIENT"

func origin(kind, seed string) broker.ClientOrigin {
	sum := sha256.Sum256([]byte(kind + "\x00" + seed))
	return broker.ClientOrigin{Kind: kind, ID: hex.EncodeToString(sum[:16])}
}

func process(kind string, pid int) broker.ClientOrigin {
	host, _ := os.Hostname()
	return origin(kind, host+"\x00"+strconv.Itoa(pid))
}

// CLI groups invocations by the parent shell, not the short-lived ax process.
// A mux command may instead carry the initiating application across exec.
func CLI(ctx context.Context) context.Context {
	value := os.Getenv(Env)
	if ref, ok := strings.CutPrefix(value, "ssh:"); ok {
		return Remote(ctx, ref, "ssh")
	}
	ref, via, _ := strings.Cut(value, ":")
	if o, ok := parse(ref); ok && (via == "" || via == "ssh" || via == "relay") {
		o.Location = via
		return withVerifiedOrigin(broker.WithClientOrigin(ctx, o), VerifiedOrigin{Verified: true})
	}
	return withVerifiedOrigin(broker.WithClientOrigin(ctx, process("cli", os.Getppid())), VerifiedOrigin{Verified: true})
}

// Stdio identifies one bridge process, not a client-supplied name or request ID.
func Stdio(ctx context.Context, kind string) context.Context {
	vo := VerifiedOrigin{Verified: true}
	if kind == "mcp" || kind == "acp" {
		vo.Origin = "automation"
	}
	return withVerifiedOrigin(broker.WithClientOrigin(ctx, process(kind, os.Getpid())), vo)
}

func HTTP(ctx context.Context, installation string) context.Context {
	o := origin("http", "")
	if validID(installation) {
		o = origin("web", installation)
	}
	// Never trust HTTP request headers (such as X-AX-Web-Client) for sender-origin attribution.
	return withVerifiedOrigin(broker.WithClientOrigin(ctx, o), VerifiedOrigin{Verified: true})
}

func validID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

func parse(ref string) (broker.ClientOrigin, bool) {
	kind, id, _ := strings.Cut(ref, ".")
	switch kind {
	case "cli", "web", "http", "mcp", "acp", "rpc", "ssh":
		if validID(id) {
			return broker.ClientOrigin{Kind: kind, ID: id}, true
		}
	}
	return broker.ClientOrigin{}, false
}

// Ref is the complete optional wire format. No free-form locations cross hosts.
func Ref(ctx context.Context) string {
	o := broker.ClientOriginFrom(ctx)
	if o.Kind == "" {
		return ""
	}
	ref := o.Kind + "." + o.ID
	if _, ok := parse(ref); !ok {
		return ""
	}
	return ref
}

func LaunchEnv(ctx context.Context) string {
	ref := Ref(ctx)
	switch via := broker.ClientOriginFrom(ctx).Location; via {
	case "ssh", "relay":
		ref += ":" + via
	}
	return ref
}

// Remote preserves the logical actor across route changes. The supervisor
// hashes IDs before storage. An older sender identifies only its transport.
func Remote(ctx context.Context, ref, transport string) context.Context {
	o, ok := parse(ref)
	if !ok && transport == "relay" {
		o = origin("rpc", "")
	} else if !ok {
		o = origin("ssh", "")
	}
	o.Location = transport
	return withVerifiedOrigin(broker.WithClientOrigin(ctx, o), VerifiedOrigin{Verified: true})
}

// SSHReceiver is for the dedicated stage and terminal pipe endpoints.
func SSHReceiver(ctx context.Context) context.Context {
	ref, _ := strings.CutPrefix(os.Getenv(Env), "ssh:")
	return Remote(ctx, ref, "ssh")
}

// SSH prefixes a quoted remote command without adding CLI flags that older
// peers might reject or interpret as input. Only use on shell-based SSH.
func SSH(ctx context.Context, first, shell string) string {
	ref := Ref(ctx)
	if ref == "" {
		return first
	}
	if shell == "pwsh" {
		return "$env:" + Env + "='ssh:" + ref + "'; " + first
	}
	return "env " + Env + "=ssh:" + ref + " " + first
}

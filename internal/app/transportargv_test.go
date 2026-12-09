package app

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestTransportArgvQuotesPerHostShell(t *testing.T) {
	inject := `x="';calc;#"`

	t.Run("pwsh host uses doubled-quote escaping", func(t *testing.T) {
		h := config.Host{Name: "box01", Transport: "ssh box01", Shell: "pwsh"}
		argv, err := transportArgv(h, transportStream, "send", inject)
		if err != nil {
			t.Fatal(err)
		}
		got := argv[len(argv)-1]

		if strings.Contains(got, `'\''`) {
			t.Fatalf("pwsh host quoted with POSIX escape %q (injection vector)", got)
		}
		if want := `''';calc;#"'`; !strings.HasSuffix(got, `;calc;#"'`) || !strings.HasPrefix(got, `'x="''`) {
			t.Fatalf("pwsh host quoted %q, want doubled-quote form ending like %q", got, want)
		}

		if idx := strings.Index(got, ";calc"); idx == 0 {
			t.Fatalf("pwsh host left ;calc unquoted in %q", got)
		}
	})

	t.Run("default host uses POSIX escaping", func(t *testing.T) {
		h := config.Host{Name: "vm", Transport: "ssh vm"}
		argv, err := transportArgv(h, transportStream, "send", inject)
		if err != nil {
			t.Fatal(err)
		}
		got := argv[len(argv)-1]
		if !strings.Contains(got, `'\''`) {
			t.Fatalf("posix host should use '\\'' escaping, got %q", got)
		}

		if strings.HasPrefix(got, `'x="''`) {
			t.Fatalf("posix host emitted pwsh doubled-quote form %q", got)
		}
	})

	t.Run("raw_argv host passes argv verbatim", func(t *testing.T) {
		h := config.Host{Name: "pod", Transport: "kubectl exec pod --", RawArgv: true}
		argv, err := transportArgv(h, transportStream, "send", inject)
		if err != nil {
			t.Fatal(err)
		}
		got := argv[len(argv)-1]
		if got != inject {
			t.Fatalf("raw_argv host altered arg: got %q, want verbatim %q", got, inject)
		}
	})

	t.Run("raw_argv overrides pwsh shell", func(t *testing.T) {
		h := config.Host{Name: "x", Transport: "t --", RawArgv: true, Shell: "pwsh"}
		argv, err := transportArgv(h, transportStream, "send", inject)
		if err != nil {
			t.Fatal(err)
		}
		if got := argv[len(argv)-1]; got != inject {
			t.Fatalf("raw_argv should win over shell=pwsh: got %q, want %q", got, inject)
		}
	})
}

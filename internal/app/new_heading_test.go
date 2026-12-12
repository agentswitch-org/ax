package app

import (
	"context"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/view"
)

type headingFinder struct {
	finder.Finder
	prompt, heading string
}

func (f *headingFinder) Choose(prompt, heading string, _, _ []string) (string, string, error) {
	f.prompt, f.heading = prompt, heading
	return "", "", context.Canceled
}

func (*headingFinder) PromptPath(_ string, prefix string) (string, error) {
	if prefix == "❯ " {
		return "", nil
	}
	return "review", nil
}

func TestNewSessionDialogsIdentifyDestination(t *testing.T) {
	isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\n")
	for _, tc := range []struct {
		dst  mux.Location
		want string
	}{
		{mux.Location{}, "New session"}, {mux.Location{SessionID: "s", Session: "Orchard"}, "New session in Orchard / review"},
		{mux.Location{SessionID: "s", Session: "Orchard", WindowID: "w", Window: "ax-pi"}, "New session in Orchard / ax-pi"},
		{mux.Location{SessionID: "s", WindowID: "w"}, "New session in s / w"},
	} {
		for _, multi := range []bool{false, true} {
			f := &headingFinder{}
			a := App{find: f, mux: &recordingWindowMux{}}
			hosts := []view.HostStatus{{Name: "local", State: view.HostLocal}}
			prompt := "Harness ❯ "
			if multi {
				hosts = append(hosts, view.HostStatus{Name: "box", State: view.HostOnline})
				prompt = "Host ❯ "
			}
			if err := a.newSession(config.Config{Mux: "herdr-app"}, finder.Choice{Hosts: hosts, NewLocation: tc.dst}); err != context.Canceled || f.heading != tc.want || f.prompt != prompt {
				t.Fatalf("got %q %q, %v; want %q %q", f.heading, f.prompt, err, tc.want, prompt)
			}
		}
	}
}

package mux

import (
	"os"
	"testing"
)

func TestRexLayoutShellOwnership(t *testing.T) {
	login := rexProcess{Name: "login", PID: 100}
	shell := rexProcess{Name: "zsh", PID: 101, UID: os.Getuid()}
	helper := rexProcess{Name: "bash", PID: 102, UID: os.Getuid()}
	for _, tc := range []struct {
		name      string
		child, fg rexProcess
		ancestors []rexProcess
		want      bool
	}{
		{"direct", shell, shell, nil, true},
		{"login", login, shell, []rexProcess{login}, true},
		{"starting", login, login, nil, false},
		{"unverified parent", login, shell, nil, false},
		{"profile command", login, helper, []rexProcess{shell, login}, false},
		{"nested shell", shell, helper, []rexProcess{shell}, false},
		{"changed parent", login, shell, []rexProcess{{Name: "login", PID: 201}}, false},
	} {
		p := rexShellProcess{Child: tc.child, Foreground: tc.fg, Ancestors: tc.ancestors}
		if p.ownsTerminal() != tc.want {
			t.Errorf("%s: want foreground owner = %v", tc.name, tc.want)
		}
	}
}

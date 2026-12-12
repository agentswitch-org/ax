package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/muxkeys"
)

func bindingCommand(args []string) error {
	if len(args) == 2 && args[0] == "desktop" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if args[1] != "pick" && args[1] != "new" {
			return errors.New("unknown AX launcher")
		}
		return mux.RunDesktopPicker(exe, args[1])
	}
	if len(args) == 0 || args[0] == "status" {
		target := mux.DetectedName()
		switch len(args) {
		case 0, 1:
			if !muxkeys.TargetSupported(target) {
				target = ""
			}
		case 2:
			target = args[1]
			if !muxkeys.TargetSupported(target) {
				return fmt.Errorf("unknown binding target %q", target)
			}
		default:
			return errors.New("use ax bindings status [herdr|herdr-app]")
		}
		h, err := muxkeys.Latest()
		if err != nil {
			return err
		}
		fmt.Println(strings.Join(h.Lines(target), "\n"))
		if target == "" {
			return nil
		}
		t, err := muxkeys.TrialFor(target, h)
		if err != nil {
			return err
		}
		fmt.Println(t.Score(h))
		for _, g := range t.Gestures {
			fmt.Printf("%s  %s  %s\n", g.Label(h.Prefix), g.Behavior, t.Result(g))
		}
		return nil
	}
	switch strings.Join(args, " ") {
	case "host":
		fmt.Println(mux.DetectedName())
		return nil
	case "on", "off":
		return muxkeys.SetEnabled(args[0] == "on")
	case "launcher tmux":
		return muxkeys.Launcher("tmux")
	case "launcher herdr-app":
		return muxkeys.Launcher("herdr-app")
	case "launcher herdr":
		return muxkeys.Launcher("herdr")
	case "apply tmux", "apply tmux herdr", "apply tmux herdr-app":
		h, err := muxkeys.Latest()
		if err != nil {
			return err
		}
		target := mux.DetectedName()
		if len(args) == 3 {
			target = args[2]
		}
		if err := muxkeys.Apply(target, h); err != nil {
			return err
		}
		fmt.Println(target + ": " + h.ApplySummary(target))
		return nil
	}
	if len(args) == 3 && args[0] == "navigate" {
		return mux.NavigateHerdr(args[1], args[2])
	}
	return errors.New("use status [herdr|herdr-app], apply tmux [herdr|herdr-app], launcher tmux|herdr|herdr-app, on or off")
}

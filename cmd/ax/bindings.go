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
			return errors.New("unknown ax launcher")
		}
		return mux.RunDesktopPicker(exe, args[1])
	}
	if len(args) == 0 || args[0] == "status" {
		source := "tmux"
		target := mux.DetectedName()
		switch len(args) {
		case 0, 1:
			if !muxkeys.TargetSupported(target) {
				target = ""
			}
			if target == source {
				if avail := muxkeys.AvailableSources(target); len(avail) > 0 {
					source = avail[0]
				}
			}
		case 2:
			target = args[1]
			if !muxkeys.TargetSupported(target) {
				return fmt.Errorf("unknown binding target %q (use %s)", target, strings.Join(muxkeys.SupportedBackends(), ", "))
			}
		case 3:
			source, target = args[1], args[2]
			if !muxkeys.SourceSupported(source) {
				return fmt.Errorf("unknown binding source %q (use %s)", source, strings.Join(muxkeys.SupportedBackends(), ", "))
			}
			if !muxkeys.TargetSupported(target) {
				return fmt.Errorf("unknown binding target %q (use %s)", target, strings.Join(muxkeys.SupportedBackends(), ", "))
			}
		default:
			return errors.New("use ax bindings status [[FROM] TO]")
		}
		h, err := muxkeys.LoadSource(source)
		if err != nil {
			return err
		}
		fmt.Println(strings.Join(h.Lines(target), "\n"))
		if target == "" || target == source {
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
	switch args[0] {
	case "host":
		if len(args) != 1 {
			break
		}
		fmt.Println(mux.DetectedName())
		return nil
	case "on", "off":
		if len(args) != 1 {
			break
		}
		return muxkeys.SetEnabled(args[0] == "on")
	case "launcher":
		if len(args) == 2 && muxkeys.TargetSupported(args[1]) {
			return muxkeys.Launcher(args[1])
		}
	case "apply":
		if (len(args) == 2 || len(args) == 3) && muxkeys.SourceSupported(args[1]) {
			source := args[1]
			target := mux.DetectedName()
			if len(args) == 3 {
				target = args[2]
			}
			if !muxkeys.TargetSupported(target) {
				return fmt.Errorf("unknown binding target %q (use %s)", target, strings.Join(muxkeys.SupportedBackends(), ", "))
			}
			if source == target {
				return fmt.Errorf("source and target Clients are both %q", target)
			}
			h, err := muxkeys.LoadSource(source)
			if err != nil {
				return err
			}
			for _, line := range h.Limits(target) {
				fmt.Println(line)
			}
			if err := muxkeys.Apply(target, h); err != nil {
				return err
			}
			fmt.Printf("%s -> %s: %s\n", source, target, h.ApplySummary(target))
			if target == "tern" {
				fmt.Println("For bare Ctrl-J/K, choose AgentSwitch: Enable Ctrl-J/K navigation in Tern’s command palette.")
			}
			return nil
		}
	case "navigate":
		if len(args) == 3 {
			return mux.NavigateHerdr(args[1], args[2])
		}
	}
	return fmt.Errorf("use status [[FROM] TO], apply FROM [TO], launcher TARGET, on or off (Clients: %s)", strings.Join(muxkeys.SupportedBackends(), ", "))
}

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/service"
)

func (a App) Inspect(args []string) {
	a.sessionCommand("inspect", args)
}

func (a App) Respond(args []string) {
	a.sessionCommand("respond", args)
}

func (a App) sessionCommand(verb string, args []string) {
	svc := service.New(service.Options{Mux: a.mux})
	if err := runSessionCommand(context.Background(), svc, verb, args, os.Stdout); err != nil {
		exitf(1, "ax %s: %v", verb, err)
	}
}

func runSessionCommand(ctx context.Context, svc *service.Service, verb string, args []string, w io.Writer) error {
	var asJSON bool
	var reply service.PromptResponse
	flags := map[string]any{"--json": &asJSON}
	if verb == "respond" {
		flags["--run-id"] = &reply.RunID
		flags["--prompt-id"] = &reply.PromptID
		flags["--challenge"] = &reply.Challenge
		flags["--choice"] = &reply.Choice
	}
	host, args, _, err := routeHostErr(args, func(arg string) bool {
		_, takesValue := flags[arg].(*string)
		return takesValue
	}, false)
	if err != nil {
		return err
	}
	pos, err := parseFlags(args, flags, true)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" || strings.Contains(pos[0], "/") {
		return fmt.Errorf("expected a full Session ID or host/id")
	}
	key := pos[0]
	if host != "" && host != "local" {
		key = host + "/" + key
	}
	if verb == "respond" {
		receipt, err := svc.Respond(caller.CLI(ctx), key, reply)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(w).Encode(receipt)
		}
		_, err = fmt.Fprintf(w, "Answered %s: %s\n", receipt.PromptID, receipt.Choice)
		return err
	}
	out, err := svc.Inspect(ctx, key, service.InspectOptions{Terminal: true})
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(w).Encode(out)
	}
	fmt.Fprintf(w, "Session: %q (%q)\nLifecycle: %s\n", out.Key, out.Harness, out.Lifecycle)
	if out.State != "" {
		fmt.Fprintf(w, "State: %q (activity: %q, waiting: %q)\n", out.State, out.Activity, out.Waiting)
	}
	if out.Managed {
		fmt.Fprintf(w, "Managed run: %q\n", out.RunID)
		if out.Supervisor != nil {
			sup := out.Supervisor.Version
			if out.Supervisor.Commit != "" {
				sup += " (" + out.Supervisor.Commit + ")"
			}
			fmt.Fprintf(w, "Supervisor: %q\n", sup)
		} else {
			fmt.Fprintln(w, "Supervisor: unknown (legacy)")
		}
	}
	if out.Viewers != nil {
		fmt.Fprintf(w, "Native viewers: %d\n", *out.Viewers)
	}
	fmt.Fprintf(w, "Locations: %q\n", out.LocationKeys)
	if out.PreferredLocationKey != "" {
		fmt.Fprintf(w, "Preferred Location: %q\n", out.PreferredLocationKey)
	}
	if out.Prompt != nil {
		fmt.Fprint(w, "Prompt: ")
		if err := json.NewEncoder(w).Encode(out.Prompt); err != nil {
			return err
		}
	}
	fmt.Fprint(w, "Capabilities: ")
	return json.NewEncoder(w).Encode(out.Capabilities)
}

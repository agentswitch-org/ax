package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
)

func runAdapterCommand(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		adapterUsage(stdout)
		return 0
	}
	switch args[0] {
	case "list":
		return adapterListCommand(cfg, args[1:], stdout, stderr)
	case "probe":
		return adapterProbeCommand(cfg, args[1:], stdout, stderr)
	case "check":
		return adapterCheckCommand(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "ax adapter: unknown subcommand %q\n", args[0])
		adapterUsage(stderr)
		return 2
	}
}

func adapterUsage(w io.Writer) {
	fmt.Fprint(w, `ax adapter: inspect and validate built-in and external adapters

  ax adapter list [--json]
                          list built-in harness and Client adapters and configured plugins
  ax adapter probe [name] [--json]
                          probe configured plugins or a named built-in Client (e.g. rex)
  ax adapter check [--json] <client>
                          read the live inventory of a built-in Client without launching
  ax adapter check [--timeout D] [--json] <exec> [args...]
                          run the read-only JSON-RPC conformance suite on an executable
`)
}

type adapterListJSON struct {
	BuiltinHarnesses []builtinHarnessInfo `json:"builtin_harnesses"`
	BuiltinMuxes     []string             `json:"builtin_muxes"`
	External         []externalAdapterRow `json:"external"`
}

type builtinHarnessInfo struct {
	Name         string               `json:"name"`
	Format       string               `json:"format"`
	Capabilities []adapter.Capability `json:"capabilities"`
}

type externalAdapterRow struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Enabled   bool     `json:"enabled"`
	Exec      []string `json:"exec"`
	TimeoutMS int      `json:"timeout_ms,omitempty"`
}

func adapterListCommand(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	if code, done := parseCLI(cliSpec{
		name:  "ax adapter list",
		bools: map[string]func(){"--json": setBool(&asJSON)},
		help:  adapterUsage,
	}, args, stdout, stderr); done {
		return code
	}
	payload := adapterListJSON{
		BuiltinMuxes: mux.BuiltinNames(),
		External:     make([]externalAdapterRow, 0, len(cfg.Adapters)),
	}
	for _, b := range harness.Builtins() {
		payload.BuiltinHarnesses = append(payload.BuiltinHarnesses, builtinHarnessInfo{
			Name: b.Name(), Format: b.Format(), Capabilities: b.Capabilities(),
		})
	}
	for _, a := range cfg.Adapters {
		payload.External = append(payload.External, externalAdapterRow{
			Name: a.Name, Kind: a.Kind, Enabled: a.IsEnabled(), Exec: a.Exec, TimeoutMS: a.TimeoutMS,
		})
	}
	if asJSON {
		_ = encodeJSON(stdout, payload)
		return 0
	}

	fmt.Fprintln(stdout, "Built-in harness adapters:")
	for _, h := range payload.BuiltinHarnesses {
		caps := make([]string, len(h.Capabilities))
		for i, c := range h.Capabilities {
			caps[i] = string(c)
		}
		fmt.Fprintf(stdout, "  %-12s format=%-12s caps=%s\n", h.Name, h.Format, strings.Join(caps, ","))
	}
	fmt.Fprintf(stdout, "\nBuilt-in Client adapters:\n  %s\n\nConfigured external adapters:\n", strings.Join(payload.BuiltinMuxes, ", "))
	if len(payload.External) == 0 {
		fmt.Fprintln(stdout, "  (none; add [[adapter]] blocks in config.toml)")
		return 0
	}
	for _, a := range payload.External {
		state := "enabled"
		if !a.Enabled {
			state = "disabled"
		}
		fmt.Fprintf(stdout, "  %-14s kind=%-8s %-8s exec=%s\n", a.Name, a.Kind, state, strings.Join(a.Exec, " "))
	}
	return 0
}

type probeReport struct {
	Name            string               `json:"name"`
	Kind            string               `json:"kind"`
	OK              bool                 `json:"ok"`
	ProtocolVersion int                  `json:"protocol_version,omitempty"`
	Version         string               `json:"version,omitempty"`
	Available       bool                 `json:"available"`
	Product         string               `json:"product,omitempty"`
	Reason          string               `json:"reason,omitempty"`
	Capabilities    []adapter.Capability `json:"capabilities,omitempty"`
	Error           string               `json:"error,omitempty"`
}

func checkBuiltinMux(name string, check, asJSON bool, stdout io.Writer) int {
	cfg := config.Config{Mux: name}
	m := mux.ProbeForInventory(mux.NewForConfig(cfg), cfg)
	rep := probeReport{Name: name, Kind: adapter.KindMux, Product: name}
	if !m.Active() {
		rep.Reason = "no active local " + name + " server"
	} else if inspector, ok := m.(mux.Inspector); !ok {
		rep.Reason = "inventory unavailable"
	} else if _, err := inspector.Inventory(); err != nil {
		rep.Error = err.Error()
	} else {
		rep.Available, rep.OK = true, true
	}
	if asJSON {
		if check {
			_ = json.NewEncoder(stdout).Encode(rep)
		} else {
			_ = json.NewEncoder(stdout).Encode([]probeReport{rep})
		}
	} else if rep.OK {
		fmt.Fprintf(stdout, "OK   %s built-in Client inventory\n", name)
	} else {
		fmt.Fprintf(stdout, "FAIL %s: %s%s\n", name, rep.Reason, rep.Error)
	}
	if !rep.OK {
		return 1
	}
	return 0
}

func adapterProbeCommand(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	filter := ""
	if code, done := parseCLI(cliSpec{
		name:      "ax adapter probe",
		bools:     map[string]func(){"--json": setBool(&asJSON)},
		help:      adapterUsage,
		singlePos: &filter,
	}, args, stdout, stderr); done {
		return code
	}
	var targets []config.Adapter
	for _, a := range cfg.Adapters {
		if a.IsEnabled() && (filter == "" || a.Name == filter) {
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		if filter != "none" && slices.Contains(mux.BuiltinNames(), filter) {
			return checkBuiltinMux(filter, false, asJSON, stdout)
		}
		if filter != "" {
			fmt.Fprintf(stderr, "ax adapter probe: no built-in Client or enabled adapter named %q\n", filter)
			return 1
		}
		if asJSON {
			fmt.Fprintln(stdout, "[]")
		} else {
			fmt.Fprintln(stdout, "No enabled external adapters configured.")
		}
		return 0
	}

	reports := make([]probeReport, 0, len(targets))
	failed := false
	for _, a := range targets {
		rep := probeReport{Name: a.Name, Kind: a.Kind}
		timeout := time.Duration(a.TimeoutMS) * time.Millisecond
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		client := adapter.NewClient(adapter.Spec{Name: a.Name, Exec: a.Exec, Env: a.Env, Timeout: timeout})
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		if desc, err := client.Describe(ctx); err != nil {
			rep.Error, failed = err.Error(), true
		} else {
			rep.ProtocolVersion, rep.Version, rep.Capabilities = desc.ProtocolVersion, desc.Version, desc.Capabilities
			var probe adapter.ProbeResponse
			if err := client.Call(ctx, adapter.MethodProbe, nil, &probe); err != nil {
				rep.Error, failed = err.Error(), true
			} else {
				rep.Available, rep.Product, rep.Reason, rep.OK = probe.Available, probe.Product, probe.Reason, probe.Available
				if !probe.Available {
					failed = true
				}
			}
		}
		cancel()
		_ = client.Close()
		reports = append(reports, rep)
	}

	if asJSON {
		_ = encodeJSON(stdout, reports)
	} else {
		for _, r := range reports {
			switch {
			case r.OK:
				fmt.Fprintf(stdout, "OK   %-14s kind=%-8s proto=v%d ver=%s product=%s\n", r.Name, r.Kind, r.ProtocolVersion, r.Version, r.Product)
			case r.Error != "":
				fmt.Fprintf(stdout, "FAIL %-14s kind=%-8s error=%s\n", r.Name, r.Kind, r.Error)
			default:
				fmt.Fprintf(stdout, "UNAV %-14s kind=%-8s reason=%s\n", r.Name, r.Kind, r.Reason)
			}
		}
	}
	if failed {
		return 1
	}
	return 0
}

func adapterCheckCommand(args []string, stdout, stderr io.Writer) int {
	// A literal -- always selects the external JSON-RPC conformance path.
	if len(args) == 1 || len(args) == 2 && slices.Contains(args, "--json") {
		name := args[0]
		if len(args) == 2 && name == "--json" {
			name = args[1]
		}
		if name != "none" && slices.Contains(mux.BuiltinNames(), name) {
			return checkBuiltinMux(name, true, len(args) == 2, stdout)
		}
	}
	asJSON := false
	timeout := 5 * time.Second
	var execArgv []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(execArgv) > 0 {
			execArgv = append(execArgv, arg)
			continue
		}
		if raw, ok := takeFlagValue(args, &i, "--timeout"); ok {
			d, valid := parsePositiveDuration(raw)
			if !valid {
				fmt.Fprintf(stderr, "ax adapter check: invalid --timeout %q\n", raw)
				return 2
			}
			timeout = d
			continue
		}
		switch {
		case arg == "--":
			execArgv = append(execArgv, args[i+1:]...)
			i = len(args)
		case arg == "--json":
			asJSON = true
		case arg == "-h" || arg == "--help":
			adapterUsage(stdout)
			return 0
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax adapter check: unknown flag %q\n", arg)
			return 2
		default:
			execArgv = append(execArgv, config.ExpandHome(arg))
		}
	}
	if len(execArgv) == 0 {
		fmt.Fprintln(stderr, "ax adapter check: specify an adapter executable")
		adapterUsage(stderr)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout*3)
	defer cancel()
	res, err := adapter.Check(ctx, adapter.Spec{Name: execArgv[0], Exec: execArgv, Timeout: timeout})
	if asJSON {
		out := struct {
			OK     bool                `json:"ok"`
			Result adapter.CheckResult `json:"result"`
			Error  string              `json:"error,omitempty"`
		}{OK: err == nil, Result: res}
		if err != nil {
			out.Error = err.Error()
		}
		_ = encodeJSON(stdout, out)
		if err != nil {
			return 1
		}
		return 0
	}
	if err != nil {
		for _, c := range res.Checks {
			fmt.Fprintf(stdout, "PASS %s\n", c)
		}
		fmt.Fprintf(stderr, "FAIL %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Adapter %q v%s (protocol v%d, kinds=%s)\n",
		res.Describe.Name, res.Describe.Version, res.Describe.ProtocolVersion, strings.Join(res.Describe.Kinds, ","))
	for _, c := range res.Checks {
		fmt.Fprintf(stdout, "PASS %s\n", c)
	}
	return 0
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
)

func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

type valueFlag struct {
	names []string
	apply func(string)
	check func(string) error
}

func strFlag(name string, dst *string) valueFlag {
	return valueFlag{names: []string{name}, apply: func(v string) { *dst = v }}
}

func strFlagAliases(dst *string, names ...string) valueFlag {
	return valueFlag{names: names, apply: func(v string) { *dst = v }}
}

func appendFlag(name string, dst *[]string) valueFlag {
	return valueFlag{names: []string{name}, apply: func(v string) { *dst = append(*dst, v) }}
}

func fnFlag(name string, apply func(string)) valueFlag {
	return valueFlag{names: []string{name}, apply: apply}
}

func checkFlag(name string, check func(string) error) valueFlag {
	return valueFlag{names: []string{name}, check: check}
}

func durationFlag(name, errLabel string, dst *time.Duration) valueFlag {
	return checkFlag(name, func(raw string) error {
		d, ok := parsePositiveDuration(raw)
		if !ok {
			return fmt.Errorf("invalid %s %q", errLabel, raw)
		}
		*dst = d
		return nil
	})
}

func (f valueFlag) set(v string) error {
	if f.check != nil {
		return f.check(v)
	}
	if f.apply != nil {
		f.apply(v)
	}
	return nil
}

// takeFlagValue parses `--flag VALUE` or `--flag=VALUE` (and short aliases
// without `=`) when a value is present. Trailing `--flag` without a following
// value returns matched=false so callers preserve unknown-flag fallthrough.
func takeFlagValue(args []string, i *int, names ...string) (string, bool) {
	v, matched, missing := takeRequiredFlagValue(args, i, names...)
	if !matched || missing {
		return "", false
	}
	return v, true
}

// takeRequiredFlagValue parses `--flag VALUE` or `--flag=VALUE` (and short
// aliases without `=`), reporting missing=true when a standalone flag token has
// no following argument.
func takeRequiredFlagValue(args []string, i *int, names ...string) (val string, matched, missing bool) {
	arg := args[*i]
	for _, name := range names {
		if arg == name {
			if *i+1 >= len(args) {
				return "", true, true
			}
			*i++
			return args[*i], true, false
		}
		if strings.HasPrefix(name, "--") && strings.HasPrefix(arg, name+"=") {
			return strings.TrimPrefix(arg, name+"="), true, false
		}
	}
	return "", false, false
}

func matchFlags(args []string, i *int, specs []valueFlag, required bool) (matched, missing bool, err error) {
	for _, spec := range specs {
		v, ok, miss := takeRequiredFlagValue(args, i, spec.names...)
		if !ok {
			continue
		}
		if miss {
			if required {
				return true, true, nil
			}
			return false, false, nil
		}
		return true, false, spec.set(v)
	}
	return false, false, nil
}

func matchValueFlags(args []string, i *int, specs []valueFlag) bool {
	matched, _, _ := matchFlags(args, i, specs, false)
	return matched
}

func matchRequiredValueFlags(args []string, i *int, specs []valueFlag) (matched, missing bool) {
	matched, missing, _ = matchFlags(args, i, specs, true)
	return matched, missing
}

type cliSpec struct {
	name           string
	values         []valueFlag
	bools          map[string]func()
	requiredValues bool
	help           func(io.Writer)
	helpWord       bool   // accept bare "help" in addition to -h/--help
	usageOnErr     bool   // print help(stderr) on unknown flag / unexpected argument
	unknownWord    string // defaults to "flag"
	singlePos      *string
	pos            *[]string
}

func setBool(dst *bool) func() { return func() { *dst = true } }

// parseCLI parses common flag-and-positional CLI specs into caller variables.
// done=true means help was printed (code 0) or an error was written (code 2).
func parseCLI(spec cliSpec, args []string, stdout, stderr io.Writer) (code int, done bool) {
	unknownWord := spec.unknownWord
	if unknownWord == "" {
		unknownWord = "flag"
	}
	fail := func(format string, a ...any) (int, bool) {
		fmt.Fprintf(stderr, "%s: "+format+"\n", append([]any{spec.name}, a...)...)
		if spec.usageOnErr && spec.help != nil {
			spec.help(stderr)
		}
		return 2, true
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if spec.help != nil && (arg == "-h" || arg == "--help" || (spec.helpWord && arg == "help")) {
			spec.help(stdout)
			return 0, true
		}
		if matched, missing, err := matchFlags(args, &i, spec.values, spec.requiredValues); matched {
			if missing {
				fmt.Fprintf(stderr, "%s: %s requires a value\n", spec.name, arg)
				return 2, true
			}
			if err != nil {
				fmt.Fprintf(stderr, "%s: %v\n", spec.name, err)
				return 2, true
			}
			continue
		}
		if fn := spec.bools[arg]; fn != nil {
			fn()
			continue
		}
		if (spec.singlePos == nil && spec.pos == nil) || strings.HasPrefix(arg, "-") {
			return fail("unknown %s %q", unknownWord, arg)
		}
		if spec.singlePos != nil {
			if *spec.singlePos != "" {
				return fail("unexpected argument %q", arg)
			}
			*spec.singlePos = arg
		} else {
			*spec.pos = append(*spec.pos, arg)
		}
	}
	return 0, false
}

func parsePositiveDuration(raw string) (time.Duration, bool) {
	d, err := time.ParseDuration(raw)
	return d, err == nil && d > 0
}

func parseLocationJSON(raw string) (*service.TargetLocation, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var parsed service.TargetLocation
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("invalid --location-json: %w", err)
	}
	return &parsed, nil
}

func encodeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

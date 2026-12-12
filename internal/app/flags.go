package app

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

func parseFlags(args []string, flags map[string]any, strict bool) ([]string, error) {
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		target, ok := flags[arg]
		var inlineVal string
		hasInline := false
		flagName := arg
		if !ok && strings.HasPrefix(arg, "--") {
			if k, v, eq := strings.Cut(arg, "="); eq {
				if t, found := flags[k]; found {
					target, ok, flagName, inlineVal, hasInline = t, true, k, v, true
				}
			}
		}
		if !ok {
			if strict && strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("unknown flag %q", arg)
			}
			rest = append(rest, arg)
			continue
		}
		switch p := target.(type) {
		case *bool:
			if hasInline {
				b, err := strconv.ParseBool(inlineVal)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", flagName, err)
				}
				*p = b
			} else {
				*p = true
			}
			continue
		case func():
			if hasInline {
				return nil, fmt.Errorf("%s does not take a value", flagName)
			}
			p()
			continue
		}
		var value string
		if hasInline {
			value = inlineVal
		} else {
			i++
			if i == len(args) {
				return nil, fmt.Errorf("%s needs a value", flagName)
			}
			value = args[i]
		}
		var err error
		switch p := target.(type) {
		case *string:
			*p = value
		case **string:
			v := value
			*p = &v
		case *[]string:
			*p = append(*p, value)
		case *int:
			*p, err = strconv.Atoi(value)
		case *time.Duration:
			*p, err = time.ParseDuration(value)
		default:
			return nil, fmt.Errorf("unsupported flag definition for %s", flagName)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", flagName, err)
		}
	}
	return rest, nil
}

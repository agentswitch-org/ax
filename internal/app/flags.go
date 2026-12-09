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
		target, ok := flags[arg]
		if !ok {
			if strict && strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("unknown flag %q", arg)
			}
			rest = append(rest, arg)
			continue
		}
		switch p := target.(type) {
		case *bool:
			*p = true
			continue
		case func():
			p()
			continue
		}
		i++
		if i == len(args) {
			return nil, fmt.Errorf("%s needs a value", arg)
		}
		value := args[i]
		var err error
		switch p := target.(type) {
		case *string:
			*p = value
		case **string:
			*p = &value
		case *[]string:
			*p = append(*p, value)
		case *int:
			*p, err = strconv.Atoi(value)
		case *time.Duration:
			*p, err = time.ParseDuration(value)
		default:
			return nil, fmt.Errorf("unsupported flag definition for %s", arg)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", arg, err)
		}
	}
	return rest, nil
}

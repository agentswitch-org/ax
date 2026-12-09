package app

import (
	"github.com/agentswitch-org/ax/internal/config"
)

func loadConfig() config.Config {
	cfg, err := config.Load()
	exitOnError(err, 1, "ax:")
	return cfg
}

func (a App) Config(args []string) {
	if len(args) == 0 {
		exitf(2, "ax config: need a subcommand (status | stores)")
		return
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		a.configStatus(rest)
	case "stores":
		a.configStores(rest)
	case "sync", "rollback", "export-profile", "apply-profile":
		exitf(2, "ax config: fleet configuration is retired; edit config.toml directly")
	default:
		exitf(2, "ax config: unknown subcommand %q (want status | stores)", sub)
		return
	}
}

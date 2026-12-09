package config

import (
	_ "embed"
	"slices"

	"github.com/BurntSushi/toml"
)

//go:embed harnesses.toml
var harnessDefinitions string

var bundledHarnesses = func() []Harness {
	var cfg Config
	if _, err := toml.Decode(harnessDefinitions, &cfg); err != nil {
		panic(err)
	}
	return cfg.Harnesses
}()

func defaultHarnesses() []Harness {
	out := slices.Clone(bundledHarnesses)
	for i := range out {
		out[i].Glob = slices.Clone(out[i].Glob)
		out[i].DB = slices.Clone(out[i].DB)
		out[i].ResumeArgv = slices.Clone(out[i].ResumeArgv)
		out[i].LaunchArgv = slices.Clone(out[i].LaunchArgv)
	}
	return out
}

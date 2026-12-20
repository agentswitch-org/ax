package build

import (
	"runtime/debug"
	"strings"
)

// Only the release pipeline sets Distribution to "release". A version alone
// cannot distinguish a release from go install or a build at a tagged commit.
var Distribution = "source"

var Version = "dev"

func Display() string {
	if Version == "dev" {
		return Version
	}
	return "v" + strings.TrimPrefix(Version, "v")
}

var Commit string
var Date string

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		applyInfo(info)
	}
}

func applyInfo(info *debug.BuildInfo) {
	modified := false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			if Commit == "" {
				Commit = setting.Value[:min(12, len(setting.Value))]
			}
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if Version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		Version = strings.TrimPrefix(info.Main.Version, "v")
		if info.Main.Path == "github.com/agentswitch-org/ax" && info.Main.Sum != "" {
			Distribution = "go"
		}
	}
	if modified && Commit != "" && !strings.HasSuffix(Commit, "-dirty") {
		Commit += "-dirty"
	}
}

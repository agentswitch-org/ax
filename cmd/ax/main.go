package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/dirs"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/muxkeys"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/skill"
	"github.com/agentswitch-org/ax/internal/update"
	"golang.org/x/term"
)

var appCommands = map[string]func(app.App, []string){
	"new":       func(a app.App, args []string) { a.New(newArgs(args)) },
	"kill":      app.App.Kill,
	"list":      app.App.List,
	"current":   app.App.Current,
	"attach":    app.App.Attach,
	"preview":   app.App.Preview,
	"search":    app.App.Search,
	"convert":   app.App.Convert,
	"archive":   app.App.Archive,
	"unarchive": app.App.Unarchive,
	"tag":       app.App.Tag,
	"read":      app.App.Read,
	"send":      app.App.Send,
	"move":      app.App.Move,
	"metrics":   app.App.Metrics,
	"host":      app.App.Host,
	"config":    app.App.Config,
	"hook":      app.App.Hook,
	"hookstate": app.App.HookState,
	"media":     app.App.Media,
}

var retiredCommands = map[string]bool{
	"run": true, "coordinate": true, "runs": true, "result": true, "wait": true,
	"ask": true, "reply": true, "restart": true, "continue": true, "prune": true,
	"await-close": true, "reap-worker": true, "fence-check": true, "check": true,
}

func main() {
	defer adapter.CloseAll()
	// Reading or installing the guide needs no AX config, mux, or session store.
	if len(os.Args) > 1 && os.Args[1] == "skill" {
		os.Exit(skill.Run(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 2 && os.Args[1] == "adapter" && (os.Args[2] == "check" || os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help") {
		os.Exit(runAdapterCommand(config.Config{}, os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 2 && os.Args[1] == "serve" && (os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help" || os.Args[2] == "hash-password") {
		os.Exit(runServeCommand(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 2 && os.Args[1] == "connect" && (os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help") {
		os.Exit(runConnectCommand(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 2 && os.Args[1] == "mcp" && (os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help") {
		os.Exit(runMCPCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 2 && os.Args[1] == "restore" && (os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help") {
		printRestoreUsage(os.Stdout)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "backup" && (len(os.Args) == 2 || os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help") {
		printBackupUsage(os.Stdout)
		return
	}

	rawArgs := os.Args[1:]
	if len(rawArgs) > 0 && rawArgs[0] == "__ax_omp_reopen" {
		if len(rawArgs) != 1 {
			os.Exit(1)
		}
		nonce, err := app.ReopenOMP()
		if err != nil {
			os.Exit(1)
		}
		fmt.Print(nonce)
		return
	}
	if len(rawArgs) == 2 && rawArgs[0] == "version" && rawArgs[1] == "--json" {
		if err := json.NewEncoder(os.Stdout).Encode(update.Current()); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(rawArgs) == 1 && rawArgs[0] == "--receive-update" {
		os.Exit(update.Receive(os.Stdin, os.Stdout))
	}
	if len(rawArgs) > 0 && rawArgs[0] == "update" {
		os.Exit(update.Run(rawArgs[1:], os.Stdout, os.Stderr))
	}
	if len(rawArgs) == 1 && rawArgs[0] == "__ax_auto_update" {
		update.Automatic()
		return
	}
	if len(rawArgs) == 1 && rawArgs[0] == "__ax_mux_refresh" {
		if err := muxkeys.Refresh(); err != nil {
			fmt.Fprintln(os.Stderr, "ax binding refresh:", err)
			os.Exit(1)
		}
		return
	}
	if len(rawArgs) > 0 && rawArgs[0] == "__ax_mux_binding" {
		if err := muxkeys.Record(rawArgs); err != nil {
			fmt.Fprintln(os.Stderr, "ax binding:", err)
			os.Exit(1)
		}
		return
	}

	if len(rawArgs) == 1 {
		switch rawArgs[0] {
		case "version", "--version":
			printVersion()
			return
		case "help", "-h", "--help":
			usage()
			return
		case "log":
			os.Stdout.Write(axlog.Dump())
			return
		}
	}
	if len(rawArgs) >= 2 && isKnownVerb(rawArgs[0]) && (rawArgs[1] == "--help" || rawArgs[1] == "-h") {
		usage()
		return
	}

	if err := app.RefreshOMPRoute(); err != nil {
		axlog.Printf("omp extension refresh: %v", err)
	}
	cfg, err := config.Load()
	if err == nil {
		harness.SetConfiguredAdapters(cfg.Adapters)
		mux.SetConfiguredAdapters(cfg.Adapters)
	}
	if len(rawArgs) > 0 && rawArgs[0] == "__ax_permissions" {
		if err == nil {
			err = (app.App{}).ResumePermissions(cfg, rawArgs[1:])
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax: permissions:", err)
			detachedPreStop := os.Getenv("AX_PERMISSIONS_DETACHED") == "1" && app.IsPermissionPreStop(err)
			if !detachedPreStop && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) {
				fmt.Fprint(os.Stderr, "Press Enter to dismiss. ")
				fmt.Scanln()
			}
			os.Exit(1)
		}
		return
	}
	if len(rawArgs) > 0 && (rawArgs[0] == "__ax_pi_launch" || rawArgs[0] == "__ax_omp_launch") {
		if err == nil {
			if rawArgs[0] == "__ax_omp_launch" {
				err = app.ExecOMPLaunch(cfg, rawArgs[1:])
			} else {
				err = app.ExecPiLaunch(rawArgs[1:])
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax: harness launch:", err)
			os.Exit(1)
		}
		return
	}
	if len(rawArgs) > 0 && rawArgs[0] == "__ax_permissions_exec" {
		if err == nil {
			err = (app.App{}).ExecPermissions(cfg, rawArgs[1:])
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax: permissions:", err)
			os.Exit(1)
		}
		return
	}
	action, name, args := classifyCmd(rawArgs, cfg)
	verbHelp := action == actionVerb && len(args) > 0 && (args[0] == "--help" || args[0] == "-h")
	if err != nil && !verbHelp && name != "help" && name != "--help" && name != "-h" && name != "version" && name != "--version" && name != "log" {
		fmt.Fprintln(os.Stderr, "ax: config:", err)
		os.Exit(1)
	}
	needsBindingSync := action == actionPick || (action == actionVerb && (name == "pick" || (name == "bindings" && (len(args) == 0 || args[0] != "off"))))
	if err == nil && needsBindingSync && term.IsTerminal(int(os.Stdin.Fd())) {
		if err := muxkeys.Sync(cfg.MuxBindingHistory == nil || *cfg.MuxBindingHistory); err != nil {
			fmt.Fprintln(os.Stderr, "ax: mux binding history:", err)
		}
	}
	m := mux.NewForConfig(cfg)
	popupVim := cfg.PopupVimOn()
	// The initiating picker can override this one remote `new` invocation.
	if name == "new" && len(args) > 0 && (args[0] == "--popup-vim=false" || args[0] == "--popup-vim=true") {
		popupVim, args = args[0] == "--popup-vim=true", args[1:]
	}
	a := app.New(app.Deps{Find: finder.New(m, popupVim), Mux: m, Dirs: dirs.New()})

	switch action {
	case actionPick:
		if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
			update.Start(cfg)
		}
		a.Pick()
	case actionHarness, actionDefault:
		a.LaunchNative(name, args)
	case actionExtension:
		if tryExtension(name, args) {
			return
		}

		fmt.Fprintf(os.Stderr, "ax: exec ax-%s failed\n", name)
		os.Exit(1)
	case actionUnknown:
		if retiredCommands[name] {
			fmt.Fprintf(os.Stderr, "ax: %q was removed with coordinator and worker management; use ax pick, ax new, or ax attach\n", name)
			os.Exit(2)
		}
		if v := nearVerb(name); v != "" {
			fmt.Fprintf(os.Stderr, "ax: unknown command %q; did you mean %q?\n", name, v)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "ax: unknown command %q; set default_harness in config to run a prompt directly, or use ax <harness> \"<prompt>\"\n", name)
		usage()
		os.Exit(2)
	case actionVerb:

		if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
			usage()
			return
		}
		if name == "new" && hasLeadingFlag(args, "--detach") {
			code := runDetachedNew(cfg, m, args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		}
		if name == "new" && hasLeadingFlag(args, "--parent") {
			fmt.Fprintln(os.Stderr, "ax new: --parent requires --detach")
			os.Exit(2)
		}
		if name == "attach" && hasAttachFlag(args, "--detach") {
			code := runDetachedAttach(cfg, m, args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		}
		if name == "permissions" {
			code := runPermissionsCommand(cfg, m, args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		}
		if name == "fork" {
			code := runForkCommand(cfg, m, args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		}
		if name == "restore" {
			code := runRestoreCommand(cfg, m, args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		}
		if name == "backup" {
			code := runBackupCommand(cfg, args, os.Stdin, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		}

		if run := appCommands[name]; run != nil {
			run(a, args)
			return
		}
		switch name {
		case "pick":
			a.Pick()
		case "serve":
			code := runServeCommand(args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		case "connect":
			code := runConnectCommand(args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		case "mcp":
			code := runMCPCommand(args, os.Stdin, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		case "adapter":
			code := runAdapterCommand(cfg, args, os.Stdout, os.Stderr)
			adapter.CloseAll()
			os.Exit(code)
		case "bindings":
			if err := bindingCommand(args); err != nil {
				fmt.Fprintln(os.Stderr, "ax bindings:", err)
				os.Exit(1)
			}
		case "log":
			os.Stdout.Write(axlog.Dump())
		case "models":
			app.UpdateModels(cfg, args)
		case "version", "--version":
			printVersion()
		case "help", "-h", "--help":
			usage()
		}
	}
}

func printVersion() {
	v := "ax " + build.Display()
	detail := []string{}
	if build.Commit != "" {
		detail = append(detail, build.Commit)
	}
	if build.Date != "" {
		detail = append(detail, "built "+build.Date)
	}
	if len(detail) > 0 {
		v += " (" + strings.Join(detail, ", ") + ")"
	}
	fmt.Println(v)
}

func tryExtension(cmd string, args []string) bool {
	if cmd == "" || strings.ContainsAny(cmd, `/\`) {
		return false
	}
	path, err := exec.LookPath("ax-" + cmd)
	if err != nil {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	argv := append([]string{path}, args...)
	if err := execReplace(path, argv, extensionEnv(os.Environ(), self)); err != nil {
		fmt.Fprintf(os.Stderr, "ax: exec %s: %v\n", path, err)
		os.Exit(1)
	}
	return true
}

func extensionEnv(env []string, self string) []string {
	return shell.MergeEnv(env, []string{"AX=" + self})
}

type dispatchAction int

const (
	actionPick dispatchAction = iota
	actionVerb
	actionHarness
	actionExtension
	actionDefault
	actionUnknown
)

func classifyCmd(args []string, cfg config.Config) (action dispatchAction, name string, finalArgs []string) {
	cmd := "pick"
	rest := args
	if len(args) > 0 && (!strings.HasPrefix(args[0], "-") || isKnownVerb(args[0])) {
		cmd, rest = args[0], args[1:]
	}
	if cmd == "pick" {
		return actionPick, "", rest
	}
	if retiredCommands[cmd] {
		return actionUnknown, cmd, rest
	}
	if isKnownVerb(cmd) {
		return actionVerb, cmd, rest
	}
	for _, h := range cfg.Harnesses {
		if h.Name == cmd {
			return actionHarness, cmd, rest
		}
	}
	if cmd == "antigravity" {
		for _, h := range cfg.Harnesses {
			if h.Format == "antigravity" {
				return actionHarness, h.Name, rest
			}
		}
	}
	if !strings.ContainsAny(cmd, `/\`) {
		if _, err := exec.LookPath("ax-" + cmd); err == nil {
			return actionExtension, cmd, rest
		}
	}
	if cfg.DefaultHarness != "" {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			if v := nearVerb(cmd); v != "" {
				return actionUnknown, cmd, rest
			}
		}
		return actionDefault, cfg.DefaultHarness, append([]string{cmd}, rest...)
	}
	return actionUnknown, cmd, rest
}

func nearVerb(cmd string) string {
	if len(cmd) < 3 {
		return ""
	}
	for _, v := range []string{
		"pick", "new", "list", "current", "attach", "restore", "preview", "search", "kill", "permissions",
		"archive", "unarchive", "tag", "read", "send", "move", "convert",
		"metrics", "host", "config", "hook", "media", "skill", "adapter", "serve", "connect", "mcp", "bindings",
		"backup", "log", "models", "update", "version", "help",
	} {
		if editDistanceAtMost1(cmd, v) {
			return v
		}
	}
	return ""
}

func editDistanceAtMost1(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > 1 {
		return false
	}
	for i := range len(a) {
		if a[i] != b[i] {
			if len(a) == len(b) {
				return a[i+1:] == b[i+1:]
			}
			return a[i:] == b[i+1:]
		}
	}
	return true
}

func isKnownVerb(cmd string) bool {
	if cmd == "skill" || appCommands[cmd] != nil {
		return true
	}
	switch cmd {
	case "pick", "permissions", "fork", "restore", "backup", "adapter", "serve", "connect", "mcp", "bindings", "log", "models", "update", "version", "--version", "help", "-h", "--help":
		return true
	}
	return false
}

func newArgs(args []string) (name string, withArgs bool, explicit []string) {
	if len(args) > 0 && args[0] == "--with-args" {
		withArgs = true
		args = args[1:]
	}
	if len(args) == 0 {
		return "", withArgs, nil
	}
	if len(args) > 1 {
		return args[0], withArgs, args[1:]
	}
	return args[0], withArgs, nil
}

func usage() {
	fmt.Print(`ax: discover, search, and resume harness sessions

  ax [pick]               open the session picker
  ax new [--with-args] [harness [flags...]]
                          choose a directory and start a native session
  ax new --detach --dir <path> [--parent ID] [--host H] [--model M] [--yolo] [--target T] [--location-json JSON] [--json] <harness> [-- <args...>]
                          start a native session detached in the host multiplexer
                          --parent: label a delegated worker ax.parent=ID (full Session ID)
                          to disable, set tag_delegates = false under [advanced] in config.toml
  ax <harness> [args...]   launch the native harness in this terminal
  ax "prompt"             use default_harness with the supplied prompt
  ax attach [--host H] [--detach] <id> [--args FLAGS] [--yolo] [--restore-target]
                          focus a running pane, or resume in this terminal or detached
  ax restore [--dry-run] [--here|--session S|--target T] [--snapshot|--dismiss] [--json]
                          restore dead sessions into resurrected mux targets in place
  ax backup create|list|inspect|restore|verify|browse ...
                          back up, discover, explore, and restore normalized sessions (file://, s3://, sftp://, -)

  ax permissions [--host H] <id> on|off
                          toggle YOLO permission mode on a saved session
  ax current [--last] [--yank] [--json]
                          print the current pane's Session ID; optionally fall back to last opened or copy
  ax list [--run R] [--json] [--federated|--hosts] [--all|--archived]
                          list sessions; include remote hosts or archived history
  ax search <query> [--json]
                          search transcript content, returning ranked matches
  ax preview <id>          print the session preview
  ax convert <id> --to <harness> [--dir <path>] [--allow-loss] [--json]
                          create a native session with the original history
  ax fork [--host SRC] <id> [--to-host DST] [--to HARNESS] [--dir PATH] [--model MODEL] [--name NAME] [--yolo] [--no-launch] [--json]
                          fork a session to any host, harness, directory, and model
  ax read [--host H] <id>
                          read turns (--since N, --limit N, --format json|text)
                          --follow streams updates (--active, --from-now,
                          --with-content, --timeout D, --events LIST)
  ax send [--host H] [--stdin] [--interrupt] [--no-enter] <id> [--] [TEXT]
                          send input through the session's multiplexer
  ax kill [--host H] <id>...
                          stop selected sessions
  ax archive [--host H] [--force] <id>...
                          hide sessions without deleting their transcripts
  ax unarchive [--host H] <id>...
                          restore archived sessions
  ax tag <id> [--name N] [--run R|--group R] [--add-label k=v] [--rm-label k=v]
                          rename, group, or tag sessions
  ax move (--tag k=v | --run R) [--to NAME]
  ax move <id>... --to NAME
                          move live Sessions to a Location (--to required for explicit IDs)
  ax metrics [--json|--prom]
                          report session cost, tokens, and duration
  ax host register --name N --transport T [--ax PATH]
  ax host deregister --name N
  ax skill show           print this binary's guide for agents
  ax skill setup|status|remove [--json] (setup/remove: --dry-run)
                          manage discovery of the guide for the current user
  ax hook install <harness>
                          install native harness activity hooks
  ax media sync [id] [--json]
                          stage protected local Session media for remote viewing
  ax config stores        show indexed stores and match counts
  ax config status [--host N|--all] [--json]
                          report remote versions and compatibility
  ax adapter list|probe|check ...
                          list, probe, or validate built-in and external adapters
  ax serve [--listen ADDR|--unix PATH] [--read-only]
                          start the authenticated HTTP + SSE API and web UI
  ax connect <server-url> [--name N] [--token-file PATH]
                          connect outbound to an ax serve relay without SSH
  ax mcp [--read-only]    run the Model Context Protocol stdio server
  ax bindings [status|apply tmux|launcher TARGET|on|off]
                          inspect mux shortcuts or configure mux launchers
  ax log                  print the diagnostic log
  ax models update        refresh model prices and context sizes
  ax update [--check | --rollback] [--host NAME | --all-hosts | --all] [--json]
                          update standalone, Homebrew, or SSH releases; ax update --help for details
  ax version [--json]     print the build version and optional installation details
  ax <verb> ...           run an ax-<verb> executable from PATH

Picker keys
  Enter opens a Target, focuses a live Session, or resumes a stopped Session
  v selects a range in Sessions or Locations, j/k or J/K extend, y copies IDs
  c starts a Session, | changes layout, \ selects columns, ? shows keys
Set layout = "stacked" or "side-by-side" in config for the default layout.
Use terminal shortcuts or native tmux bindings to open AgentSwitch.
Manual: https://agentswitch.org
`)
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/dirs"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/muxkeys"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/skill"
	"github.com/agentswitch-org/ax/internal/ternchat"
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
	"inspect":   app.App.Inspect,
	"respond":   app.App.Respond,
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

// Protocol endpoints must never update AX or fall through to a harness.
// Only the read-only Tern observer needs native source discovery.
func managedCommand(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "__ax_supervise":
		if len(args) != 1 {
			return true, fmt.Errorf("invalid supervisor arguments")
		}
		return true, broker.Serve(context.Background())
	case "__ax_feed":
		if len(args) != 1 {
			return true, fmt.Errorf("invalid feed arguments")
		}
		return true, service.ServeAgentFeed(context.Background(), os.Stdin, os.Stdout)
	case "__ax_view", "__ax_terminal":
		if args[0] == "__ax_view" && len(args) == 4 && args[1] != "" && args[2] != "" {
			return true, broker.AttachPopup(context.Background(), args[1], args[2], args[3], app.ManagedViewer{})
		}
		if len(args) != 3 || args[1] == "" || args[2] == "" {
			return true, fmt.Errorf("expected a Session ID and generation")
		}
		if args[0] == "__ax_terminal" {
			return true, service.ServeManagedTerminal(caller.SSHReceiver(context.Background()), args[1], args[2], os.Stdin, os.Stdout)
		}
		return true, ternchat.Attach(context.Background(), args[1], args[2], app.ManagedViewer{})
	case "read":
		// Keep the one-hop protocol behind a known verb: older clients
		// reject the flag instead of invoking a default harness.
		if len(args) == 2 && args[1] == "--history-page" {
			return true, service.ServeHistoryPage(context.Background(), os.Stdin, os.Stdout)
		}
		if len(args) >= 2 && args[1] == "--watch-tern" {
			if len(args) != 3 {
				return true, fmt.Errorf("usage: ax read --watch-tern ID")
			}
			return true, service.WatchTernOMP(context.Background(), args[2])
		}
		if len(args) >= 2 && args[1] == "--observe-tern" {
			return true, service.ServeTernObserver(context.Background(), args[2:], os.Stdout)
		}
	case "__ax_run":
		return true, harness.RunManagedWith(context.Background(), args[1:], app.ManagedViewer{}, ternchat.Attach)
	case "__ax_child":
		return true, app.ExecManagedChild(args[1:])
	case "serve":
		if len(args) >= 2 && (args[1] == "--start-terminal" || args[1] == "--run-control" || args[1] == "--location-action" || args[1] == "--axql" || args[1] == "--upload") {
			if len(args) != 2 {
				return true, service.ErrInvalidInput
			}
			if cfg, err := config.Load(); err == nil {
				harness.SetConfiguredAdapters(cfg.Adapters)
				mux.SetConfiguredAdapters(cfg.Adapters)
			}
			ctx := caller.SSHReceiver(context.Background())
			switch args[1] {
			case "--start-terminal":
				svc := service.New(service.Options{LocalOnly: true, AllowHeadless: true})
				return true, svc.ServeTerminalStart(ctx, os.Stdin, os.Stdout)
			case "--run-control":
				svc := service.New(service.Options{LocalOnly: true, SetPermissions: app.SetSessionPermissions})
				return true, svc.ServeRunControl(ctx, os.Stdin, os.Stdout)
			case "--location-action":
				svc := service.New(service.Options{LocalOnly: true})
				return true, svc.ServeLocationAction(ctx, os.Stdin, os.Stdout)
			case "--axql":
				svc := service.New(service.Options{LocalOnly: true})
				return true, svc.ServeAXQL(ctx, os.Stdin, os.Stdout)
			case "--upload":
				svc := service.New(service.Options{LocalOnly: true})
				return true, svc.ServeAttachmentUpload(ctx, os.Stdin, os.Stdout)
			}
		}
	case "__ax_stage":
		return true, service.ServeDraftStage(caller.SSHReceiver(context.Background()), os.Stdin, os.Stdout)
	case "__ax_handoff_dir":
		if len(args) != 1 {
			return true, fmt.Errorf("invalid handoff arguments")
		}
		dir, err := mux.SplitHandoffDir(true)
		if err != nil {
			return true, err
		}
		_, err = fmt.Println(dir)
		return true, err
	case "__ax_peer_view":
		if len(args) != 6 {
			return true, fmt.Errorf("expected peer host, Session ID, generation, source, and endpoint")
		}
		return true, mux.ExecPeerPopupView(args[1], args[2], args[3], args[4], args[5])
	case "__ax_peer_attach":
		if len(args) != 5 {
			return true, fmt.Errorf("expected peer host, Session ID, mode, and endpoint")
		}
		return true, mux.ExecPeerSplitAttach(args[1], args[2], args[3], args[4])
	}
	return false, nil
}

func exitWithClose(code int) {
	adapter.CloseAll()
	os.Exit(code)
}

func main() {
	defer adapter.CloseAll()
	// Reading or installing the guide needs no AX config, mux, or session store.
	if len(os.Args) > 1 {
		cmd, sub := os.Args[1], ""
		if len(os.Args) > 2 {
			sub = os.Args[2]
		}
		switch {
		case cmd == "skill":
			os.Exit(skill.Run(os.Args[2:], os.Stdout, os.Stderr))
		case cmd == "acp":
			exitWithClose(runACPCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case cmd == "adapter" && (sub == "check" || isHelpArg(sub)):
			os.Exit(runAdapterCommand(config.Config{}, os.Args[2:], os.Stdout, os.Stderr))
		case cmd == "serve" && (sub == "hash-password" || isHelpArg(sub)):
			os.Exit(runServeCommand(os.Args[2:], os.Stdout, os.Stderr))
		case cmd == "connect" && isHelpArg(sub):
			os.Exit(runConnectCommand(os.Args[2:], os.Stdout, os.Stderr))
		case cmd == "mcp" && isHelpArg(sub):
			os.Exit(runMCPCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case cmd == "restore" && isHelpArg(sub):
			printRestoreUsage(os.Stdout)
			return
		case cmd == "backup" && (len(os.Args) == 2 || isHelpArg(sub)):
			printBackupUsage(os.Stdout)
			return
		case cmd == "query" && isHelpArg(sub):
			printQueryUsage(os.Stdout)
			return
		case cmd == "supervisor" && (len(os.Args) == 2 || isHelpArg(sub)):
			printSupervisorUsage(os.Stdout)
			return
		}
	}

	rawArgs := os.Args[1:]
	if handled, err := managedCommand(rawArgs); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax:", err)
			os.Exit(1)
		}
		return
	}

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
	if len(rawArgs) >= 1 && rawArgs[0] == "__ax_mux_refresh" {
		if err := muxkeys.Refresh(rawArgs[1:]...); err != nil {
			axlog.Printf("ax binding refresh: %v", err)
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

	var wrapped harness.ShellRoute
	if len(rawArgs) != 0 && rawArgs[0] == "--wrap" {
		var err error
		wrapped, err = shellCommand(rawArgs[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax --wrap:", err)
			os.Exit(2)
		}
		if wrapped.Native {
			return
		}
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
	if wrapped.Format != "" && err == nil {
		rawArgs, err = wrappedArgs(cfg, rawArgs[1], wrapped)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ax --wrap:", err)
			os.Exit(2)
		}
	}
	action, name, args := classifyCmd(rawArgs, cfg)
	if (action == actionPick || action == actionVerb && (name == "pick" || name == "new")) && os.Getenv("AX_REX_ORIGIN") != "" {
		defer muxkeys.RestoreRexOrigin()
	}
	verbHelp := action == actionVerb && len(args) > 0 && (args[0] == "--help" || args[0] == "-h")
	if err != nil && !verbHelp && name != "help" && name != "--help" && name != "-h" && name != "version" && name != "--version" && name != "log" {
		fmt.Fprintln(os.Stderr, "ax: config:", err)
		os.Exit(1)
	}
	if err == nil {
		if pErr := checkInboundSSHPeerPolicy(cfg, os.Getenv(caller.Env), action, name, args); pErr != nil {
			fmt.Fprintf(os.Stderr, "ax: %v\n", pErr)
			exitWithClose(1)
		}
	}
	needsBindingSync := action == actionPick || (action == actionVerb && (name == "pick" || (name == "bindings" && (len(args) == 0 || args[0] != "off"))))
	if err == nil && needsBindingSync && term.IsTerminal(int(os.Stdin.Fd())) {
		if err := muxkeys.Sync(cfg.MuxBindingHistory == nil || *cfg.MuxBindingHistory); err != nil {
			fmt.Fprintln(os.Stderr, "ax: Client binding history:", err)
		}
	}
	m := mux.NewForConfig(cfg)
	if (action == actionPick || name == "pick" || name == "attach" || name == "new") &&
		len(cfg.Muxes) == 0 && (cfg.Mux == "" || cfg.Mux == "auto") && mux.DetectedName() == "" {
		if probed := mux.ProbeForInventory(m, cfg); slices.Contains(mux.ActiveMembers(probed, cfg), "rex") {
			m = probed
		}
	}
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
			exitWithClose(runDetachedNew(cfg, m, args, os.Stdout, os.Stderr))
		}
		if name == "new" && hasLeadingFlag(args, "--parent") {
			fmt.Fprintln(os.Stderr, "ax new: --parent requires --detach")
			os.Exit(2)
		}
		if name == "attach" && hasAttachFlag(args, "--detach") {
			exitWithClose(runDetachedAttach(cfg, m, args, os.Stdout, os.Stderr))
		}
		if run := appCommands[name]; run != nil {
			run(a, args)
			return
		}
		switch name {
		case "permissions":
			exitWithClose(runPermissionsCommand(cfg, m, args, os.Stdout, os.Stderr))
		case "fork":
			exitWithClose(runForkCommand(cfg, m, args, os.Stdout, os.Stderr))
		case "restore":
			exitWithClose(runRestoreCommand(cfg, m, args, os.Stdout, os.Stderr))
		case "backup":
			exitWithClose(runBackupCommand(cfg, args, os.Stdin, os.Stdout, os.Stderr))
		case "query":
			exitWithClose(runQueryCommand(cfg, args, os.Stdin, os.Stdout, os.Stderr))
		case "supervisor":
			exitWithClose(runSupervisorCommand(cfg, args, os.Stdout, os.Stderr))
		case "pick":
			a.Pick()
		case "serve":
			exitWithClose(runServeCommand(args, os.Stdout, os.Stderr))
		case "connect":
			exitWithClose(runConnectCommand(args, os.Stdout, os.Stderr))
		case "mcp":
			exitWithClose(runMCPCommand(args, os.Stdin, os.Stdout, os.Stderr))
		case "adapter":
			exitWithClose(runAdapterCommand(cfg, args, os.Stdout, os.Stderr))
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

func hasCLIFlagBeforeDash(args []string, flags ...string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		for _, f := range flags {
			if a == f {
				return true
			}
			if val, ok := strings.CutPrefix(a, f+"="); ok {
				if !strings.EqualFold(strings.TrimSpace(val), "false") && strings.TrimSpace(val) != "0" {
					return true
				}
			}
		}
	}
	return false
}

// checkInboundSSHPeerPolicy enforces [peer_policy] on AX-initiated SSH CLI
// mutations identified by AX_ORIGIN_CLIENT=ssh:<ref>. Local human CLI
// invocations (env unset or without the ssh: prefix) are completely unaffected.
func checkInboundSSHPeerPolicy(cfg config.Config, originEnv string, action dispatchAction, name string, args []string) error {
	if !strings.HasPrefix(originEnv, "ssh:") {
		return nil
	}
	if action == actionVerb && len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
		return nil
	}
	caps, err := cfg.PeerPolicy.EffectiveCapabilities()
	if err != nil {
		return fmt.Errorf("%w: invalid peer_policy: %v", service.ErrForbidden, err)
	}
	require := func(scope string) error {
		if !caps.Has(scope) {
			return fmt.Errorf("%w: peer policy denies %s", service.ErrForbidden, scope)
		}
		return nil
	}
	switch action {
	case actionHarness, actionDefault:
		return require(service.ScopeSessionLifecycle)
	case actionVerb:
		switch name {
		case "send":
			if err := require(service.ScopeSessionInteract); err != nil {
				return err
			}
			if hasCLIFlagBeforeDash(args, "--resume", "--resume-if-stopped") {
				return require(service.ScopeSessionLifecycle)
			}
		case "permissions", "respond":
			return require(service.ScopeSessionInteract)
		case "tag", "archive", "unarchive":
			return require(service.ScopeMetadataWrite)
		case "new", "attach", "kill", "fork", "restore", "supervisor":
			return require(service.ScopeSessionLifecycle)
		case "convert":
			if !hasCLIFlagBeforeDash(args, "--export-ir") {
				return require(service.ScopeSessionLifecycle)
			}
		case "move":
			return require(service.ScopeSessionLifecycle)
		}
	}
	return nil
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
		"pick", "new", "list", "current", "attach", "restore", "preview", "search", "query", "kill", "permissions",
		"archive", "unarchive", "tag", "inspect", "respond", "read", "send", "move", "convert", "supervisor",
		"metrics", "host", "config", "hook", "media", "skill", "adapter", "serve", "connect", "mcp", "acp", "bindings",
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
	case "pick", "permissions", "fork", "restore", "backup", "query", "supervisor", "adapter", "serve", "connect", "mcp", "acp", "bindings", "log", "models", "update", "version", "--version", "help", "-h", "--help":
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
                          start a detached Session, with an optional concrete Location
                          --parent: label a delegated worker ax.parent=ID (full Session ID)
                          to disable, set tag_delegates = false under [advanced] in config.toml
  ax <harness> [args...]   launch the native harness in this terminal
  ax --wrap <harness> [args...]
                          for integrations/zsh/ax.zsh: launch, attach verified
                          history or run utilities/pipes directly; ax.zsh also
                          enables idle zsh popup split handoff (AX_SPLIT_HANDOFF=0 off)
  ax "prompt"             use default_harness with the supplied prompt
  ax attach [--host H] <id> [--args FLAGS] [--yolo]
                          stay inline here for a live managed Session (even in a
                          Client or split), focus an unmanaged pane or resume history
  ax attach --detach [--host H] <id> [--args FLAGS] [--yolo] [--restore-target]
                          resume without attaching; leave live managed clients alone
  ax restore [--dry-run] [--here|--session S|--target T] [--snapshot|--dismiss] [--json]
                          restore stopped Sessions in their original Locations
  ax backup create|list|inspect|restore|verify|browse ...
                          back up, discover, explore, and restore normalized sessions (file://, s3://, sftp://, -)

  ax permissions [--host H] <id> on|off
                          toggle YOLO permission mode on a saved session
                          managed restart: save drafts first; reattach to the new run
                          duplicate history: check ax config stores on the agent host
                          OMP: --yolo selects --approval-mode=yolo; off selects --approval-mode=always-ask
                          live OMP requires an idle managed Session with no draft; otherwise save and quit first
  ax current [--last] [--yank] [--json]
                          print the current pane's Session ID; optionally fall back to last opened or copy
                          Tern Ctrl-s y: last opened only at a verified shell prompt
  ax list [--run R] [--json] [--federated|--hosts] [--all|--archived]
                          list sessions; include remote hosts or archived history
  ax search <query> [--json]
                          search transcript content, returning ranked matches
  ax query [QUERY | -f FILE | --saved NAME | --list | --edit NAME] [--host NAME | --local] [--format table|json|csv] [--page-size N] [--cursor TOKEN | --all-pages] [--confirm TOKEN]
                          AXQL: SQLite SELECT or WITH on AX snapshots; guarded actions preview first
  ax preview <id>          print the session preview
  ax convert <id> --to <harness> [--dir <path>] [--allow-loss] [--json]
                          create a native session with the original history
  ax fork [--host SRC] <id> [--to-host DST] [--to HARNESS] [--dir PATH] [--model MODEL] [--name NAME] [--yolo] [--no-launch] [--json]
                          fork a session to any host, harness, directory, and model
  ax inspect [--host H] <id> [--json]
                          inspect a full Session ID, current run, live Locations and capabilities
                          --json includes preferred_location_key for a verified preferred Location
                          and local client history when available
  ax respond <id> --run-id R --prompt-id P --challenge C --choice once|reject [--json]
                          answer only the active permission request from inspect
                          local managed OpenCode v2 only; set AX_OPENCODE_RESPOND=1
                          never changes permission mode; inspect again if uncertain
  ax read [--host H] <id>
                          read turns (--since N, --limit N, --format json|text)
                          --follow streams updates (--active, --from-now,
                          --with-content, --timeout D, --events LIST)
  ax read --watch-tern ID open a read-only Rex window for a journal-only Tern OMP
                          Session (macOS, full local UUID, both Clients enabled)
  ax send [--host H] [--stdin] [--interrupt] [--no-enter] [--no-resume] <id> [--] [TEXT]
                          send input; --no-resume requires an already live Session
  ax kill [--host H] <id>...
                          stop selected sessions
  ax archive [--host H] [--force] <id>...
                          hide sessions without deleting their transcripts
  ax unarchive [--host H] <id>...
                          restore archived sessions
  ax tag <id> [--name N] [--run R|--group R] [--add-label k=v] [--rm-label k=v]
                          rename, group, or tag sessions
  ax move (--tag k=v | --run R) [--to NAME | --location-json JSON]
  ax move <id>... (--to NAME | --location-json JSON)
                          managed: prefer an existing local attachment of this run
                          --to NAME must match one attached concrete Location (tmux: ax-NAME)
                          --location-json: instance, session_id and window_id
                          from ax list --json; no creation, focus or pane movement
                          to add a client, run ax attach ID in the desired terminal
                          unmanaged: --to NAME moves a live pane within its Client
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
  ax serve [--listen ADDR|--unix PATH] [--read-only] [--scopes LIST]
                          start the authenticated HTTP + SSE API and web UI
  ax connect <server-url> [--name N] [--token-file PATH]
                          connect outbound to an ax serve relay without SSH
  ax mcp [--read-only] [--scopes LIST]
                          run the Model Context Protocol stdio server (capability-scoped tools
                          and AXQL; ax_query_schema reports authorized entities, bounds, and scopes)
  ax acp <id>             bridge a live local managed Session to an Agent Client Protocol client over stdio
  ax bindings [status [[FROM] TO]|apply FROM [TO]|launcher TARGET|on|off]
                          inspect Client shortcuts or configure Client launchers
  ax log                  print the diagnostic log
  ax models update        refresh model prices and context sizes
  ax update [--check | --rollback] [--host NAME | --all-hosts | --all] [--json]
                          update standalone, Homebrew, or SSH releases; ax update --help for details
  ax supervisor status [ID] [--json]
                          inspect local managed supervisors, version evidence, and upgrade readiness
  ax supervisor upgrade <ID> --run-id <RUN_ID> [--dry-run] [--confirm TOKEN] [--json]
                          preview or perform a guarded cold-resume upgrade onto the installed supervisor
  ax version [--json]     print the build version and optional installation details
  ax <verb> ...           run an ax-<verb> executable from PATH

Picker keys
  Enter joins a managed run, visits a native Location or resumes history
  L goes to the Location without visiting; M prefers an attached Location on a managed run
  f opens Filters & Presets / AXQL views (and result-mode view controls); t State; b Group; p Panes; Ctrl-R resets
  v selects a range in Sessions or Locations, j/k or J/K extend, y copies IDs
  c starts a Session, | changes layout, \ selects columns, ? shows keys
Set layout = "stacked" or "side-by-side" in config for the default layout.
Use terminal shortcuts or native Client bindings to open AgentSwitch.
Client (X) filters by type, such as tmux, Tern or Rex. The Clients list in
Locations shows visits and activity by connection. AX owns managed Sessions.
For Rex, use a local session / window Location. Set mux = "rex" or mux = "all".
On one live managed Session, Enter or E (popup or direct ax / ax pick) focuses
an already-open verified viewer across reachable parents in this client first,
even from a split; only if unopened does it use the calling split pane or open
a new window/tab in the calling parent (see Managed Sessions below).
Explicit ax attach ID stays inline here. Rex can focus in-session without
Remote Control; cross-session Rex reuse and other app switches need Remote
Control and a verified invoking app (if the app stays on the old tab, select
the destination manually).
After c or C, if Rex reports Viewer created, press q and switch to the
named window manually. Don't launch again.
If the Rex picker loses focus, reopen it in the intended window.
Enter never opens a read-only observer. To migrate a native agent, save and
exit it in the original terminal. Refresh, select the same stopped ID in
All Locations and press Enter again to resume in the calling Client.
Manual: https://agentswitch.org
`)
	managedUsage()
}

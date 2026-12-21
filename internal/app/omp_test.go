package app

import (
	"os"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
)

func TestOMPNewAndNativeLaunch(t *testing.T) {
	home := isolate(t)
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	var id string
	var plan nativeCommand
	execNativeFn = func(key string, p nativeCommand) error { id, plan = key, p; return nil }
	a := App{find: scriptedFinder{chooseItem: "omp", dir: home}, dirs: staticDirs{home}}
	args := []string{"--model", "local/example", "two words"}
	check := func() {
		t.Helper()
		if uuid.Validate(id) != nil || !slices.Equal(plan.Argv, append([]string{"omp", "--session-id", id}, args...)) {
			t.Fatalf("launch %s: %+v", id, plan)
		}
	}
	a.LaunchNative("omp", args)
	check()
	original := id
	if err := a.newLocalSession("", false, args, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	check()
	if id == original || plan.Dir != home {
		t.Fatalf("new Session %s in %q", id, plan.Dir)
	}
	placed := id
	t.Setenv("AX_SESSION_ID", placed)
	if err := ExecOMPLaunch(config.Default(), append([]string{placed}, args...)); err != nil {
		t.Fatal(err)
	}
	check()
	if id != placed {
		t.Fatal("child replaced the placed Session ID")
	}
	if err := ExecOMPLaunch(config.Default(), []string{original}); err == nil {
		t.Fatal("accepted a mismatched launch identity")
	}
	if err := prepareOMPRoute(&plan); err != nil {
		t.Fatal(err)
	}
	if plan.Argv[3] != "--extension" || !slices.Equal(plan.Argv[5:], args) {
		t.Fatalf("extension displaced user arguments: %q", plan.Argv)
	}
	if info, err := os.Stat(plan.Argv[4]); err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("missing or nonprivate extension: %v, %v", info, err)
	}
}

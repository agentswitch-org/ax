package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
)

func TestSampleAdapterPassesConformanceCheck(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ax-adapter-sample")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build sample adapter: %v\n%s", err, out)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := adapter.Check(ctx, adapter.Spec{
		Name:    "sample",
		Exec:    []string{bin},
		Timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("sample adapter failed conformance check: %v (passed: %v)", err, res.Checks)
	}
	if res.Describe.Name != "sample" || len(res.Checks) < 6 {
		t.Fatalf("unexpected conformance check result: %+v", res)
	}
}

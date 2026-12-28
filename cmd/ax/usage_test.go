package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestUsageDocumentsAcceptedFlags(t *testing.T) {
	out := captureUsage(t)

	for _, flag := range []string{
		"--run", "--group", "--name", "--host", "--timeout", "--json",
		"--with-args", "--federated", "--hosts", "--args", "--force",
		"--stdin", "--rm-label", "--prom", "--ax", "--yolo", "--parent",
		"--saved", "--confirm", "--all-pages",
	} {
		if !strings.Contains(out, flag) {
			t.Fatalf("usage does not document %s", flag)
		}
	}
	if !strings.Contains(out, "  ax query ") {
		t.Fatal("usage does not document ax query")
	}
	if strings.Contains(out, "ax xql") {
		t.Fatal("usage must not advertise XQL alias")
	}
	// Discovery stubs and installers check help before invoking a verb that
	// older releases might otherwise interpret as a default-harness prompt.
	for _, hint := range []string{"  ax skill show", "  ax skill setup"} {
		if !strings.Contains(out, hint) {
			t.Fatalf("missing skill discovery hint %q", hint)
		}
	}
	for _, obsolete := range []string{"ax coordinate", "ax run ", "ax ask", "ax prune", "--self-propel", "--headless", "--max-workers", "ax config sync", "ax config rollback", "export-profile", "apply-profile", "<id>|--run", "--exclude-self", "negotiated grid"} {
		if strings.Contains(out, obsolete) {
			t.Fatalf("usage still advertises %s", obsolete)
		}
	}
	for _, want := range []string{
		"  ax --wrap ",
		"AX_SPLIT_HANDOFF=0",
		"focus an already-open verified pane or tab",
		"calling parent is default for creation",
		"always stay inline here",
		"separate from Client shortcut",
		"positioned TUIs stay left-aligned",
		"Tern native rich chat",
		"AX_TERN_NATIVE_CHAT=0",
		"No automatic restart",
		"--target",
		"live Locations",
		"L goes to the Location without visiting",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("usage missing managed placement/sizing hint %q", want)
		}
	}
	for _, legacy := range []string{"mux Target", "mux target", "live Target", "native Target", "attached Target", "preferred Target", "window Target", "on Target", "reveals the Target"} {
		if strings.Contains(out, legacy) {
			t.Fatalf("usage still contains legacy domain Target phrasing %q", legacy)
		}
	}
}

func captureUsage(t *testing.T) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		done <- result{data, err}
	}()
	usage()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	res := <-done
	r.Close()
	if res.err != nil {
		t.Fatal(res.err)
	}
	return string(res.data)
}

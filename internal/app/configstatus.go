package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func capabilityReport(cfg config.Config) *wire.Capability {
	names := make([]string, 0, len(cfg.Harnesses))
	for _, h := range cfg.Harnesses {
		names = append(names, h.Name)
	}
	ver := build.Version
	if build.Commit != "" {
		ver += "+" + build.Commit[:min(7, len(build.Commit))]
	}
	peerCaps, peerErr := cfg.PeerPolicy.EffectiveCapabilities()
	cap := &wire.Capability{
		AxVersion:   ver,
		WireVersion: wire.SchemaVersion,
		AgentFeed:   broker.Available(),
		StageDraft:  broker.Available(),
		Harnesses:   names,
		OS:          runtime.GOOS,
		Shell:       cmp.Or(cfg.Shell, strings.Join(shell.Prefix(), " ")),
		Mux:         mux.EffectiveMuxName(cfg),
		Headless:    mux.EffectiveMuxName(cfg) == "none",
		RemoteAXQL:  true,
		AXQLSchema:  wire.AXQLSchemaVersion,
	}
	if peerErr == nil {
		cap.RemoteLocations = peerCaps.Has(service.ScopeLocationWrite)
		cap.PeerScopes = peerCaps.Scopes()
	}
	return cap
}

var fetchHostReportFn = fetchHostReport

func fetchHostReport(h config.Host) (wire.Report, string, time.Duration) {
	rep, status, latency := fetchReport(h, "list", "--json")
	if status == view.HostOnline {
		recordHostReport(h, rep, time.Now())
	}
	return rep, status, latency
}

func recordHostReport(h config.Host, rep wire.Report, at time.Time) {
	if cfg, err := config.Load(); err == nil {
		_ = service.RecordHostReport(cfg, h, rep, at)
	}
}

func fetchReport(h config.Host, args ...string) (wire.Report, string, time.Duration) {
	if strings.TrimSpace(h.Transport) == "" {
		return wire.Report{}, view.HostOffline, 0
	}
	start := time.Now()
	out, err := remoteOutput(h, fanoutTimeout, args...)
	latency := time.Since(start)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 127 {
			return wire.Report{}, view.HostNoAx, latency
		}
		return wire.Report{}, view.HostOffline, latency
	}
	var rep wire.Report
	if err := json.Unmarshal(out, &rep); err != nil {
		return wire.Report{}, view.HostOffline, latency
	}
	return rep, view.HostOnline, latency
}

type hostStatus struct {
	Host        string   `json:"host"`
	State       string   `json:"state"`
	Reachable   bool     `json:"reachable"`
	LatencyMS   int64    `json:"latency_ms,omitempty"`
	AxVersion   string   `json:"ax_version,omitempty"`
	WireVersion int      `json:"wire_version,omitempty"`
	Compat      string   `json:"compat"`
	OS          string   `json:"os,omitempty"`
	Shell       string   `json:"shell,omitempty"`
	Harnesses   []string `json:"harnesses,omitempty"`
}

type statusReport struct {
	LocalWireVersion int          `json:"local_wire_version"`
	Hosts            []hostStatus `json:"hosts"`
}

func (a App) configStatus(args []string) {
	var hostName string
	var jsonOut bool
	_, err := parseFlags(args, map[string]any{"--host": &hostName, "--json": &jsonOut, "--all": func() {}}, true)
	exitOnError(err, 2, "ax config status:")

	cfg, err := config.Load()
	exitOnError(err, 1, "ax config status:")

	var targets []config.Host
	if hostName != "" {
		targets = []config.Host{lookupHost(hostName)}
	} else {
		targets = append(targets, hostreg.Merge(cfg.Hosts)...)
		if len(targets) == 0 {
			exitf(1, "ax config status: no [[host]] configured (use --host NAME to target one)")
			return
		}
	}

	rows := gatherHostStatus(targets)

	if jsonOut {
		encodeReport(statusReport{
			LocalWireVersion: wire.SchemaVersion,
			Hosts:            rows,
		})
		return
	}
	printStatusTable(rows)
}

func gatherHostStatus(targets []config.Host) []hostStatus {
	rows := make([]hostStatus, len(targets))
	var wg sync.WaitGroup
	for i, h := range targets {
		wg.Go(func() { rows[i] = computeHostStatus(h) })
	}
	wg.Wait()
	return rows
}

func computeHostStatus(h config.Host) hostStatus {
	rep, st, lat := fetchHostReportFn(h)
	row := hostStatus{Host: h.Name, State: st, LatencyMS: max(0, lat.Milliseconds())}
	if st != view.HostOnline {
		row.Compat = "unknown"
		return row
	}
	row.Reachable = true
	row.WireVersion = rep.SchemaVersion
	row.Compat = compatMarker(rep.SchemaVersion)
	capb := rep.Capability
	if capb == nil {
		return row
	}
	row.AxVersion = capb.AxVersion
	row.OS = capb.OS
	row.Shell = capb.Shell
	row.Harnesses = capb.Harnesses

	return row
}

func compatMarker(remoteWire int) string {
	switch {
	case remoteWire == wire.SchemaVersion:
		return "ok"
	case remoteWire > wire.SchemaVersion:
		return "newer"
	default:
		return "older"
	}
}

func printStatusTable(rows []hostStatus) {
	fmt.Printf("local: wire v%d\n", wire.SchemaVersion)
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "HOST\tSTATE\tLATENCY\tVERSION\tOS\tSHELL\tHARNESSES")
	for _, r := range rows {
		lat := "-"
		if r.LatencyMS > 0 {
			lat = fmt.Sprintf("%dms", r.LatencyMS)
		}
		ver := "-"
		if r.Reachable {
			ver = fmt.Sprintf("%s (wire v%d %s)", cmp.Or(r.AxVersion, "unknown"), r.WireVersion, r.Compat)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Host, r.State, lat, ver, cmp.Or(r.OS, "-"), cmp.Or(r.Shell, "-"), cmp.Or(strings.Join(r.Harnesses, ","), "-"))
	}
	w.Flush()
}

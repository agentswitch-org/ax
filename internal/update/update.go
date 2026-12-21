package update

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/hosts"
	"golang.org/x/mod/semver"
)

const usage = `ax update [--check | --rollback] [--host NAME... | --all-hosts | --all] [--json]
          [--version vX.Y.Z] [--require-attestation]
ax update --channel canary --check [--json]

Stable: update a standalone release on this computer (Unix or Windows), a
Homebrew cask installation, or configured SSH hosts (--host, --all-hosts, --all).
The caller downloads and verifies the archive against GitHub SHA-256 digests and
checksums.txt. Never overwrites source builds or Go installs. --rollback restores
the previous standalone binary without downloading. --require-attestation also
verifies GitHub provenance via gh attestation verify.
Canary: compare a development checkout build to master; rebuild from source.
`

const timeout = 2 * time.Minute

type options struct {
	host, channel, tag                       string
	hosts                                    []string
	check, rollback, json, attest, automatic bool
	all, allHosts                            bool
	progress                                 io.Writer
	cache                                    map[string][]byte
}

type hostList []string

func (h *hostList) String() string { return strings.Join(*h, ",") }
func (h *hostList) Set(v string) error {
	*h = append(*h, v)
	return nil
}

func (o options) report(format string, args ...any) {
	if o.progress != nil {
		fmt.Fprintf(o.progress, format+"\n", args...)
	}
}

type result struct {
	Host    string `json:"host"`
	Channel string `json:"channel"`
	Current Info   `json:"current"`
	Latest  string `json:"latest,omitempty"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type batchResult struct {
	OK      bool     `json:"ok"`
	Results []result `json:"results"`
}

func Run(args []string, stdout, stderr io.Writer) int {
	var opt options
	var rawHosts hostList
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	fs.Var(&rawHosts, "host", "")
	fs.BoolVar(&opt.allHosts, "all-hosts", false, "")
	fs.BoolVar(&opt.all, "all", false, "")
	fs.StringVar(&opt.channel, "channel", "stable", "")
	fs.StringVar(&opt.tag, "version", "", "")
	fs.BoolVar(&opt.check, "check", false, "")
	fs.BoolVar(&opt.rollback, "rollback", false, "")
	fs.BoolVar(&opt.json, "json", false, "")
	fs.BoolVar(&opt.attest, "require-attestation", false, "")
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	invalid := false
	hostSet := len(rawHosts) > 0
	seen := map[string]bool{}
	for _, h := range rawHosts {
		if strings.TrimSpace(h) == "" || strings.HasPrefix(h, "-") || hosts.ValidateName(h) != nil {
			invalid = true
			continue
		}
		if !seen[h] {
			seen[h] = true
			opt.hosts = append(opt.hosts, h)
		}
	}
	if len(opt.hosts) == 1 {
		opt.host = opt.hosts[0]
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "version" {
			invalid = invalid || !stable(opt.tag)
		}
	})
	targetCount := 0
	if hostSet {
		targetCount++
	}
	if opt.allHosts {
		targetCount++
	}
	if opt.all {
		targetCount++
	}
	if invalid || fs.NArg() != 0 || targetCount > 1 ||
		opt.check && (opt.rollback || opt.attest) ||
		opt.rollback && (opt.tag != "" || opt.attest) ||
		(opt.channel != "stable" && !(opt.channel == "canary" && opt.check && targetCount == 0 && opt.tag == "" && !opt.attest)) {
		fs.Usage()
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		return emitSingleResult(opt, result{Host: "local", Channel: opt.channel}, err, stdout, stderr)
	}
	if cfg.RequireAttestation && !opt.check && !opt.rollback {
		opt.attest = true
	}
	client := githubClient()
	if !opt.json {
		opt.progress = stderr
	}
	if opt.all || opt.allHosts || len(opt.hosts) > 1 {
		return runBatch(client, cfg, opt, stdout, stderr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	opt.report("Checking installation…")
	r, err := run(ctx, client, cfg, opt)
	return emitSingleResult(opt, r, err, stdout, stderr)
}

func emitSingleResult(opt options, r result, err error, stdout, stderr io.Writer) int {
	if err != nil {
		r.Status, r.Message = "error", err.Error()
	}
	if opt.json {
		if e := json.NewEncoder(stdout).Encode(r); e != nil {
			return 1
		}
	} else if err != nil {
		fmt.Fprintln(stderr, "ax update:", err)
	} else {
		fmt.Fprintf(stdout, "%s: %s\n", r.Host, r.Message)
	}
	if err != nil {
		return 1
	}
	return 0
}

func runBatch(client *http.Client, cfg config.Config, opt options, stdout, stderr io.Writer) int {
	var targets []string
	if len(opt.hosts) > 1 {
		targets = append(targets, opt.hosts...)
	} else {
		if opt.all {
			targets = append(targets, "")
		}
		for _, h := range configuredSSHHosts(cfg) {
			targets = append(targets, h.Name)
		}
	}
	if len(targets) == 0 {
		err := errors.New("no configured SSH hosts found in config.toml")
		if opt.json {
			_ = json.NewEncoder(stdout).Encode(batchResult{OK: false, Results: []result{{Host: "hosts", Channel: opt.channel, Status: "error", Message: err.Error()}}})
		} else {
			fmt.Fprintln(stderr, "ax update:", err)
		}
		return 1
	}
	cache := map[string][]byte{}
	var results []result
	ok := true
	for _, host := range targets {
		label := host
		if label == "" {
			label = "local"
		}
		opt.report("Checking %s…", label)
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		targetOpt := opt
		targetOpt.host = host
		targetOpt.all = false
		targetOpt.allHosts = false
		targetOpt.cache = cache
		r, err := run(ctx, client, cfg, targetOpt)
		cancel()
		if err != nil {
			ok = false
			r.Status, r.Message = "error", err.Error()
		}
		results = append(results, r)
		if !opt.json {
			if err != nil {
				fmt.Fprintf(stderr, "ax update (%s): %v\n", r.Host, err)
			} else {
				fmt.Fprintf(stdout, "%s: %s\n", r.Host, r.Message)
			}
		}
	}
	if opt.json {
		if e := json.NewEncoder(stdout).Encode(batchResult{OK: ok, Results: results}); e != nil {
			return 1
		}
	}
	if !ok {
		return 1
	}
	return 0
}

func offline(cfg config.Config) bool { return cfg.Offline || os.Getenv("AX_OFFLINE") != "" }

func run(ctx context.Context, client *http.Client, cfg config.Config, opt options) (r result, err error) {
	r = result{Host: cmp.Or(opt.host, "local"), Channel: opt.channel}
	if offline(cfg) && (!opt.rollback || opt.host != "") {
		return r, errors.New("offline mode is on; no network request made")
	}
	var h config.Host
	if opt.host == "" {
		r.Current = Current()
		defer func() {
			if opt.channel == "stable" {
				recordLocalResult(r.Current, r, err)
			}
		}()
	} else {
		r.Host = opt.host
		h, err = sshHost(cfg, opt.host)
		if err != nil {
			return r, err
		}
		r.Current, err = probe(ctx, h)
		if err != nil {
			return r, err
		}
	}
	i := r.Current
	if opt.channel == "canary" {
		data, err := get(ctx, client, api+"/commits/master", 4<<20)
		if err != nil {
			return r, err
		}
		var head struct {
			SHA string `json:"sha"`
		}
		if json.Unmarshal(data, &head) != nil || !validHex(head.SHA, 40) {
			return r, errors.New("invalid master revision")
		}
		r.Latest, r.Status = head.SHA, "source"
		r.Message = fmt.Sprintf("%s (%s); master is %s. Build a tested checkout with make build; no canary binary is published.", i.Version, i.Commit, head.SHA[:12])
		if len(i.Commit) >= 7 && strings.HasPrefix(head.SHA, i.Commit) {
			r.Status, r.Message = "current", "already at master "+head.SHA[:12]
		}
		return r, nil
	}
	if opt.host == "" && i.homebrew() {
		return runHomebrew(ctx, client, i, opt)
	}
	if !i.supported() && !opt.check {
		if i.Advice == "" {
			return r, errors.New("unsupported installation; use the original installer")
		}
		return r, fmt.Errorf("%s: %s", r.Host, i.Advice)
	}
	req := transfer{From: i, Rollback: opt.rollback}
	var data []byte
	if !opt.rollback {
		if pin := os.Getenv("AX_RELEASE_TAG"); pin != "" {
			if opt.tag != "" && opt.tag != pin {
				return r, errors.New("version conflicts with AX_RELEASE_TAG")
			}
			opt.tag = pin
		}
		rel, err := getRelease(ctx, client, opt.tag)
		if err != nil {
			return r, err
		}
		r.Latest = rel.Tag
		r.Message = fmt.Sprintf("installed %s; stable %s", i.Version, rel.Tag)
		switch {
		case !i.supported():
			r.Status, r.Message = "unmanaged", r.Message+"; "+i.Advice
			return r, nil
		case semver.Compare(rel.Tag, i.Version) <= 0:
			r.Status = "current"
			if rel.Tag != i.Version {
				r.Status, r.Message = "ahead", r.Message+". Not downgrading."
			}
			return r, nil
		case opt.automatic && semver.Compare(i.Paused, rel.Tag) >= 0:
			r.Status, r.Message = "held", r.Message+". Automatic update held after rollback."
			return r, nil
		case opt.check:
			r.Status = "available"
			return r, nil
		}
		cacheKey := fmt.Sprintf("%s/%s/%s/%t", rel.Tag, i.OS, i.Arch, opt.attest)
		if opt.cache != nil {
			data = opt.cache[cacheKey]
		}
		if len(data) == 0 {
			opt.report("Downloading and verifying %s for %s/%s…", rel.Tag, i.OS, i.Arch)
			data, err = rel.download(ctx, client, i, opt.attest)
			if err != nil {
				return r, err
			}
			if opt.cache != nil {
				opt.cache[cacheKey] = data
			}
		}
		req.To, req.Digest, req.Size = rel.Tag, hash(data), len(data)
	}
	var version string
	if opt.rollback {
		opt.report("Restoring the previous binary on %s…", r.Host)
	} else {
		opt.report("Installing %s on %s…", req.To, r.Host)
	}
	if opt.host == "" {
		version, err = apply(ctx, req, data)
	} else {
		version, err = send(ctx, h, req, data)
	}
	if err != nil {
		return r, err
	}
	r.Status = "updated"
	if opt.rollback {
		r.Status = "rolled_back"
	}
	r.Current.Version = version
	r.Current.Commit = "" // the previous commit no longer describes the installed executable
	if opt.rollback {
		r.Current.Paused = i.Version
	}
	r.Message = fmt.Sprintf("%s → %s. New launches use this version; running processes were not restarted.", i.Version, version)
	return r, nil
}

func runHomebrew(ctx context.Context, client *http.Client, i Info, opt options) (result, error) {
	r := result{Host: "local", Channel: opt.channel, Current: i}
	cask := brewCaskName(i.ManagedBy)
	if opt.rollback {
		return r, fmt.Errorf("Homebrew cask installs do not support --rollback; manage versions via Homebrew")
	}
	if opt.tag != "" || opt.attest {
		return r, fmt.Errorf("Homebrew cask installs upgrade via %q and do not support --version or --require-attestation", "brew upgrade --cask "+cask)
	}
	rel, err := getRelease(ctx, client, "")
	if err != nil {
		return r, err
	}
	r.Latest = rel.Tag
	r.Message = fmt.Sprintf("installed %s; stable %s", i.Version, rel.Tag)
	if stable(i.Version) && semver.Compare(rel.Tag, i.Version) <= 0 {
		r.Status = "current"
		if rel.Tag != i.Version {
			r.Status, r.Message = "ahead", r.Message+". Not downgrading."
		}
		return r, nil
	}
	if opt.check || opt.automatic {
		r.Status = "available"
		r.Message = fmt.Sprintf("installed %s; stable %s; run ax update (or brew upgrade --cask %s)", i.Version, rel.Tag, cask)
		return r, nil
	}
	opt.report("Upgrading Homebrew cask %s…", cask)
	if err := runBrewUpgrade(ctx, cask, opt.progress); err != nil {
		return r, err
	}
	newVersion := rel.Tag
	if updated, probeErr := probeLocalAX(ctx); probeErr == nil && updated.Version != "" {
		newVersion = updated.Version
	}
	r.Status = "updated"
	r.Current.Version = newVersion
	r.Current.Commit = ""
	r.Message = fmt.Sprintf("%s → %s via Homebrew (%s). New launches use this version; running processes were not restarted.", i.Version, newVersion, cask)
	return r, nil
}

// Deliberately use only static [[host]] entries. A temporary registration
// must not become eligible for an unattended installation by reusing a name.
func sshHost(cfg config.Config, name string) (config.Host, error) {
	var found config.Host
	for _, h := range cfg.Hosts {
		if h.Name == name {
			if found.Name != "" {
				return config.Host{}, errors.New("ambiguous host name")
			}
			found = h
		}
	}
	if name == "" || found.Name == "" {
		return config.Host{}, fmt.Errorf("unknown configured SSH host %q", name)
	}
	if _, ssh, err := found.TransportFields(false); err != nil || !ssh {
		return config.Host{}, errors.New("remote updates require a configured SSH transport")
	}
	return found, nil
}

func remote(ctx context.Context, h config.Host, stdin io.Reader, args ...string) ([]byte, error) {
	fields, ssh, err := h.TransportFields(false)
	if err != nil || !ssh {
		return nil, errors.New("not an SSH host")
	}
	fields = config.SSHReadOptions(fields, 6)
	argv := append([]string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes"}, fields[1:]...)
	cmd := exec.CommandContext(ctx, fields[0], append(argv, h.AXShellCommand(args...))...)
	cmd.WaitDelay = time.Second
	var reply replyBuffer
	cmd.Stdin, cmd.Stdout = stdin, &reply
	err = cmd.Run()
	return reply.buf.Bytes(), err
}

type replyBuffer struct{ buf bytes.Buffer }

func (b *replyBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 16<<10 {
		return 0, errors.New("oversized update reply")
	}
	return b.buf.Write(p)
}

// Old versions ignore --json. Report their version for --check, but never
// dispatch an update to them (unknown verbs can become agent prompts).
var legacyVersion = regexp.MustCompile(`^ax (v[0-9][0-9A-Za-z.+-]{0,100}|dev)(?: \([ -~]*\))?$`)

func probe(ctx context.Context, h config.Host) (Info, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	out, err := remote(ctx, h, nil, "version", "--json")
	var i Info
	if err != nil {
		return i, fmt.Errorf("%s: cannot read remote version: %w", h.Name, err)
	}
	if v := legacyVersion.FindSubmatch(bytes.TrimSpace(out)); v != nil {
		return Info{Version: string(v[1]), Distribution: "unknown", Advice: "this version predates self-update. Use the original installer when a newer stable release is available."}, nil
	}
	if json.Unmarshal(out, &i) != nil || i.Protocol != 1 || i.Version == "" || !printable(i.Version+i.Advice) {
		return Info{}, fmt.Errorf("%s: no supported update protocol; check the installation", h.Name)
	}
	return i, nil
}

func printable(s string) bool {
	return len(s) <= 1024 && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r > '~' })
}

func send(ctx context.Context, h config.Host, req transfer, data []byte) (string, error) {
	header, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	in := io.MultiReader(bytes.NewReader(append(header, '\n')), bytes.NewReader(data))
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	if now, err := sshHost(cfg, h.Name); err != nil || now != h || offline(cfg) {
		return "", errors.New("host or update policy changed; check the configuration before retrying")
	}
	// A leading flag cannot be interpreted as a harness prompt if an older
	// binary took over between the probe and the transfer.
	out, err := remote(ctx, h, in, "--receive-update")
	var res receipt
	decodeErr := json.Unmarshal(out, &res)
	if decodeErr == nil && res.Error != "" && printable(res.Error) {
		return "", fmt.Errorf("%s: %s", h.Name, res.Error)
	}
	if err != nil || decodeErr != nil || res.Error != "" || !stable(res.Version) || (!req.Rollback && res.Version != req.To) {
		return "", fmt.Errorf("%s: update not confirmed; check the installed version before retrying", h.Name)
	}
	got, err := probe(ctx, h)
	if err != nil || !got.supported() || got.Version != res.Version {
		return "", fmt.Errorf("%s: could not verify the installed command; check ax config status --host %s", h.Name, h.Name)
	}
	return got.Version, nil
}

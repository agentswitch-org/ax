package broker

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/agentswitch-org/ax/internal/build"
	"golang.org/x/mod/semver"
)

// SupervisorProtocol identifies the local supervisor metadata and guarded
// upgrade protocol version. Older supervisors omit SupervisorMeta entirely.
const SupervisorProtocol = 1

// CapGuardedStop advertises support for atomic pre-stop readiness/draft/input
// verification via Op:"stop_upgrade".
const CapGuardedStop = "guarded_stop"

// SupervisorMeta is self-attested build and capability metadata emitted by a
// running local supervisor. Absent metadata on older supervisors is always
// reported as unknown and never inferred from disk paths or timestamps.
type SupervisorMeta struct {
	Protocol     int      `json:"protocol"`
	Version      string   `json:"version"`
	Commit       string   `json:"commit,omitempty"`
	Date         string   `json:"date,omitempty"`
	Distribution string   `json:"distribution,omitempty"`
	BinarySHA256 string   `json:"binary_sha256,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// HasCapability reports whether m explicitly advertises cap.
func (m *SupervisorMeta) HasCapability(cap string) bool {
	return m != nil && slices.Contains(m.Capabilities, cap)
}

// Clone returns a deep copy of m, or nil when m is nil.
func (m *SupervisorMeta) Clone() *SupervisorMeta {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Capabilities = slices.Clone(m.Capabilities)
	return &cp
}

// VersionEvidence records whether a supervisor's version was self-attested or
// unknown (e.g., an older supervisor predating SupervisorMeta).
type VersionEvidence string

const (
	EvidenceAttested VersionEvidence = "attested"
	EvidenceUnknown  VersionEvidence = "unknown"
)

// VersionStatus compares a running supervisor's build metadata against the
// currently installed ax executable without guessing.
type VersionStatus string

const (
	VersionCurrent   VersionStatus = "current"
	VersionOutdated  VersionStatus = "outdated"
	VersionDifferent VersionStatus = "different"
	VersionAhead     VersionStatus = "ahead"
	VersionUnknown   VersionStatus = "unknown"
)

var cachedSelfBinarySHA256 = sync.OnceValue(computeSelfBinarySHA256)

func computeSelfBinarySHA256() string {
	path := ""
	if runtime.GOOS == "linux" {
		path = "/proc/self/exe"
	} else {
		exe, err := os.Executable()
		if err != nil {
			return ""
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		path = exe
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CurrentSupervisorMeta returns the build metadata and capabilities of this ax
// executable.
func CurrentSupervisorMeta() SupervisorMeta {
	return SupervisorMeta{
		Protocol:     SupervisorProtocol,
		Version:      build.Display(),
		Commit:       build.Commit,
		Date:         build.Date,
		Distribution: build.Distribution,
		BinarySHA256: cachedSelfBinarySHA256(),
		Capabilities: []string{CapGuardedStop},
	}
}

// CurrentSupervisorMetaCopy returns a freshly allocated copy of
// CurrentSupervisorMeta suitable for attaching to broker.Info.
func CurrentSupervisorMetaCopy() *SupervisorMeta {
	m := CurrentSupervisorMeta()
	return m.Clone()
}

// ValidRunID reports whether run is a valid 32-character hex supervisor run ID.
func ValidRunID(run string) bool {
	if len(run) != 32 {
		return false
	}
	_, err := hex.DecodeString(run)
	return err == nil
}

var gitDescribeRe = regexp.MustCompile(`^(.+)-([0-9]+)-g([0-9a-fA-F]{7,40})$`)

type parsedVersion struct {
	base         string
	commitsAhead int
	dirty        bool
	valid        bool
}

// parseAXVersion handles both strict semver tags (v0.10.5, v0.10.5-rc.1) and
// git-describe source versions (v0.10.5-478-gbf398ff9[-dirty]), where commits
// after a tag sort AFTER the tag rather than as semver prereleases before it.
func parseAXVersion(raw string) parsedVersion {
	s := strings.TrimSpace(raw)
	if s == "" || s == "dev" {
		return parsedVersion{}
	}
	var dirty bool
	if trimmed, ok := strings.CutSuffix(s, "-dirty"); ok {
		dirty = true
		s = trimmed
	}
	if m := gitDescribeRe.FindStringSubmatch(s); m != nil && semver.IsValid(m[1]) {
		n, err := strconv.Atoi(m[2])
		if err == nil && n >= 0 {
			return parsedVersion{base: m[1], commitsAhead: n, dirty: dirty, valid: true}
		}
	}
	if semver.IsValid(s) {
		return parsedVersion{base: s, dirty: dirty, valid: true}
	}
	return parsedVersion{}
}

// compareAXVersions compares installed against running:
// +1 means installed is newer than running, -1 means running is newer than installed.
func compareAXVersions(running, installed parsedVersion) (int, bool) {
	if !running.valid || !installed.valid {
		return 0, false
	}
	if c := semver.Compare(installed.base, running.base); c != 0 {
		return c, true
	}
	switch {
	case installed.commitsAhead > running.commitsAhead:
		return 1, true
	case installed.commitsAhead < running.commitsAhead:
		return -1, true
	default:
		return 0, true
	}
}

// CompareSupervisorMeta compares a running supervisor's attested metadata
// against installed without guessing. Legacy or incomplete metadata always
// yields EvidenceUnknown / VersionUnknown.
func CompareSupervisorMeta(running *SupervisorMeta, installed SupervisorMeta) (VersionEvidence, VersionStatus, string) {
	if running == nil || running.Protocol < 1 || strings.TrimSpace(running.Version) == "" {
		return EvidenceUnknown, VersionUnknown, "legacy supervisor does not report version metadata"
	}
	sameFields := running.Protocol == installed.Protocol &&
		running.Version == installed.Version &&
		running.Commit == installed.Commit &&
		running.Date == installed.Date &&
		running.Distribution == installed.Distribution
	if running.BinarySHA256 != "" && installed.BinarySHA256 != "" {
		if sameFields && running.BinarySHA256 == installed.BinarySHA256 {
			return EvidenceAttested, VersionCurrent, fmt.Sprintf("matches installed %s", formatSupervisorLabel(*running))
		}
	} else if sameFields && running.Version != "dev" && !strings.HasSuffix(running.Commit, "-dirty") && !strings.HasSuffix(running.Version, "-dirty") {
		return EvidenceAttested, VersionCurrent, fmt.Sprintf("matches installed %s", formatSupervisorLabel(*running))
	}

	if ord, ok := compareAXVersions(parseAXVersion(running.Version), parseAXVersion(installed.Version)); ok {
		switch {
		case ord > 0:
			return EvidenceAttested, VersionOutdated, fmt.Sprintf("running %s, installed %s", formatSupervisorLabel(*running), formatSupervisorLabel(installed))
		case ord < 0:
			return EvidenceAttested, VersionAhead, fmt.Sprintf("running %s is newer than installed %s", formatSupervisorLabel(*running), formatSupervisorLabel(installed))
		}
	}
	if installed.Protocol > running.Protocol {
		return EvidenceAttested, VersionOutdated, fmt.Sprintf("running protocol %d (%s), installed protocol %d (%s)", running.Protocol, formatSupervisorLabel(*running), installed.Protocol, formatSupervisorLabel(installed))
	}
	if installed.Protocol < running.Protocol {
		return EvidenceAttested, VersionAhead, fmt.Sprintf("running protocol %d (%s) is newer than installed protocol %d (%s)", running.Protocol, formatSupervisorLabel(*running), installed.Protocol, formatSupervisorLabel(installed))
	}
	return EvidenceAttested, VersionDifferent, fmt.Sprintf("running %s differs from installed %s", formatSupervisorLabel(*running), formatSupervisorLabel(installed))
}

func formatSupervisorLabel(m SupervisorMeta) string {
	label := m.Version
	if label == "" {
		label = "unknown"
	}
	var parts []string
	if m.Commit != "" {
		parts = append(parts, m.Commit)
	}
	if len(m.BinarySHA256) >= 12 {
		parts = append(parts, "sha256:"+m.BinarySHA256[:12])
	}
	if len(parts) > 0 {
		return label + " (" + strings.Join(parts, ", ") + ")"
	}
	return label
}

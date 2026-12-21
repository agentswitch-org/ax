// Package update installs official standalone AgentSwitch releases. The caller
// fetches the archive, including when the destination is an offline SSH peer.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/build"
	"golang.org/x/mod/semver"
)

const (
	repo       = "agentswitch-org/ax"
	api        = "https://api.github.com/repos/" + repo
	webBase    = "https://github.com/" + repo
	maxArchive = 64 << 20
	maxBinary  = 128 << 20
)

func stable(v string) bool {
	return v != "" && semver.Canonical(v) == v && semver.Prerelease(v) == ""
}

func hash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

type httpStatusError struct {
	code int
}

func (e httpStatusError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", e.code) }

type release struct {
	Tag          string `json:"tag_name"`
	Draft        bool   `json:"draft"`
	Prerelease   bool   `json:"prerelease"`
	noAPIDigests bool
	Assets       []struct {
		Name   string `json:"name"`
		Size   int    `json:"size"`
		Digest string `json:"digest"`
	} `json:"assets"`
}

func allowedAssetHost(host string) bool {
	return host == "release-assets.githubusercontent.com" || host == "objects.githubusercontent.com"
}

// Construct the URLs rather than following arbitrary URLs in a release body.
// Only GitHub's release asset CDN may receive a redirected download, and any
// API auth token is stripped before following a redirect.
func githubClient() *http.Client {
	return &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 || req.URL.Scheme != "https" || req.URL.User != nil || !allowedAssetHost(req.URL.Host) {
			return errors.New("unexpected GitHub redirect")
		}
		req.Header.Del("Authorization")
		return nil
	}}
}

func githubToken() string {
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("GH_TOKEN"))
}

func get(ctx context.Context, client *http.Client, url string, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ax/"+build.Display())
	if req.URL.Host == "api.github.com" {
		req.Header.Set("Accept", "application/vnd.github+json")
		if tok := githubToken(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Redirect URLs may contain temporary credentials.
		return nil, errors.New("cannot reach GitHub; check connectivity and retry")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, httpStatusError{code: res.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil || len(b) > limit {
		return nil, errors.New("incomplete or oversized GitHub response")
	}
	return b, nil
}

// resolveLatestTagRedirect resolves the latest stable release tag via GitHub's
// unauthenticated web redirect (https://github.com/<repo>/releases/latest ->
// .../releases/tag/vX.Y.Z), which is not subject to the 60 req/hr API limit.
func resolveLatestTagRedirect(ctx context.Context, client *http.Client) (string, error) {
	noRedirect := &http.Client{
		Transport: client.Transport,
		Timeout:   client.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, webBase+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "ax/"+build.Display())
	res, err := noRedirect.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("cannot reach GitHub; check connectivity and retry")
	}
	defer res.Body.Close()
	if res.StatusCode < 300 || res.StatusCode >= 400 {
		return "", httpStatusError{code: res.StatusCode}
	}
	loc := strings.TrimSpace(res.Header.Get("Location"))
	prefix := webBase + "/releases/tag/"
	tag, ok := strings.CutPrefix(loc, prefix)
	if !ok || !stable(tag) {
		return "", errors.New("invalid or non-stable GitHub release")
	}
	return tag, nil
}

func getRelease(ctx context.Context, client *http.Client, tag string) (release, error) {
	path := "/releases/latest"
	if tag != "" {
		if !stable(tag) {
			return release{}, errors.New("expected a stable tag such as v1.2.3")
		}
		path = "/releases/tags/" + tag
	}
	b, err := get(ctx, client, api+path, 2<<20)
	if err != nil {
		var statusErr httpStatusError
		if errors.As(err, &statusErr) && (statusErr.code == http.StatusForbidden || statusErr.code == http.StatusTooManyRequests) {
			resolvedTag := tag
			if resolvedTag == "" {
				resolvedTag, err = resolveLatestTagRedirect(ctx, client)
				if err != nil {
					return release{}, err
				}
			}
			return release{Tag: resolvedTag, noAPIDigests: true}, nil
		}
		return release{}, err
	}
	var r release
	if json.Unmarshal(b, &r) != nil || !stable(r.Tag) || r.Prerelease || r.Draft || (tag != "" && r.Tag != tag) {
		return release{}, errors.New("invalid or non-stable GitHub release")
	}
	return r, nil
}

func (r release) asset(ctx context.Context, client *http.Client, name string, limit int) ([]byte, error) {
	if r.noAPIDigests {
		return get(ctx, client, webBase+"/releases/download/"+r.Tag+"/"+name, limit)
	}
	var digest string
	var size int
	for _, a := range r.Assets {
		if a.Name != name {
			continue
		}
		if size != 0 || a.Size <= 0 || a.Size > limit || !strings.HasPrefix(a.Digest, "sha256:") || !validHex(strings.TrimPrefix(a.Digest, "sha256:"), 64) {
			return nil, fmt.Errorf("invalid or duplicate release asset: %s", name)
		}
		digest, size = a.Digest, a.Size
	}
	if size == 0 {
		return nil, fmt.Errorf("no release asset %s; build from source instead", name)
	}
	data, err := get(ctx, client, webBase+"/releases/download/"+r.Tag+"/"+name, size)
	if err != nil {
		return nil, err
	}
	if len(data) != size || "sha256:"+hash(data) != digest {
		return nil, fmt.Errorf("GitHub digest or size mismatch: %s", name)
	}
	return data, nil
}

func archiveName(tag, goos, goarch string) string {
	ext := "tar.gz"
	if goos == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("ax_%s_%s_%s.%s", strings.TrimPrefix(tag, "v"), goos, goarch, ext)
}

func (r release) download(ctx context.Context, client *http.Client, target Info, attest bool) ([]byte, error) {
	name := archiveName(r.Tag, target.OS, target.Arch)
	sums, err := r.asset(ctx, client, "checksums.txt", 256<<10)
	if err != nil {
		return nil, err
	}
	data, err := r.asset(ctx, client, name, maxArchive)
	if err != nil {
		return nil, err
	}
	matches := 0
	digest := hash(data)
	for line := range strings.SplitSeq(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == name {
			if fields[0] != digest {
				return nil, errors.New("release checksum mismatch")
			}
			matches++
		}
	}
	if matches != 1 {
		return nil, errors.New("missing or ambiguous release checksum")
	}
	if attest {
		if err := verifyAttestation(ctx, name, data); err != nil {
			return nil, err
		}
	}
	return data, nil
}

func verifyAttestation(ctx context.Context, name string, data []byte) error {
	dir, err := os.MkdirTemp("", "ax-update-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "gh", "attestation", "verify", path, "--hostname", "github.com", "--repo", repo,
		"--signer-workflow", repo+"/.github/workflows/release.yml", "--source-ref", "refs/heads/master", "--deny-self-hosted-runners")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	if err := cmd.Run(); err != nil {
		return errors.New("release attestation not verified; check gh auth status and the release workflow")
	}
	return nil
}

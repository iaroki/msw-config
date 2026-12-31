package downloads

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
)

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type release struct {
	Tag    string  `json:"tag_name"`
	Assets []asset `json:"assets"`
}

// resolved is the exact asset an item installs.
type resolved struct {
	Version string
	URL     string
	Asset   string
	// SHA is the expected sha256 of the asset; empty when nothing publishes one.
	SHA string
	// Verified names where SHA came from.
	Verified string
}

var errNotFound = errors.New("not found")

func (m *Mod) apiGet(ctx context.Context, p string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.api()+p, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "msw")
	if tok := m.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := m.client().Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", p, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errNotFound
	case resp.StatusCode != http.StatusOK:
		hint := ""
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			hint = " (rate limited? set MSW_GITHUB_TOKEN or GITHUB_TOKEN)"
		}
		return fmt.Errorf("GET %s: HTTP %s%s", p, resp.Status, hint)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(v)
}

func (m *Mod) release(ctx context.Context, repo, version string) (*release, error) {
	key := repo + "@" + version
	if r, ok := m.releases[key]; ok {
		return r, nil
	}
	if m.offline {
		return nil, fmt.Errorf("github %s: cannot look up %s offline", repo, version)
	}
	var r release
	if version == "" || version == "latest" {
		if err := m.apiGet(ctx, "/repos/"+repo+"/releases/latest", &r); err != nil {
			if errors.Is(err, errNotFound) {
				return nil, fmt.Errorf("github %s has no published release", repo)
			}
			return nil, err
		}
	} else {
		tags := []string{version}
		if alt, ok := strings.CutPrefix(version, "v"); ok {
			tags = append(tags, alt)
		} else {
			tags = append(tags, "v"+version)
		}
		var err error
		for _, t := range tags {
			if err = m.apiGet(ctx, "/repos/"+repo+"/releases/tags/"+url.PathEscape(t), &r); err == nil {
				break
			}
			if !errors.Is(err, errNotFound) {
				return nil, err
			}
		}
		if err != nil {
			return nil, fmt.Errorf("github %s has no release %s", repo, version)
		}
	}
	if m.releases == nil {
		m.releases = map[string]*release{}
	}
	m.releases[key] = &r
	return &r, nil
}

var (
	osAliases = map[string][]string{
		"linux":  {"linux"},
		"darwin": {"darwin", "macos", "apple", "osx", "mac"},
	}
	archAliases = map[string][]string{
		"amd64": {"amd64", "x86_64", "x64", "x86-64"},
		"arm64": {"arm64", "aarch64"},
	}
	skipSuffixes = []string{".sha256", ".sha256sum", ".sha512", ".sig", ".asc", ".pem", ".sbom", ".spdx", ".json", ".txt", ".deb", ".rpm", ".apk", ".msi", ".exe", ".dmg", ".pkg", ".sigstore", ".intoto.jsonl", ".cert", ".crt", ".bundle"}
)

func containsAny(s string, words []string) bool {
	return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(s, w) })
}

func formatRank(name string) int {
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".tar.gz"), strings.HasSuffix(n, ".tgz"):
		return 0
	case strings.HasSuffix(n, ".tar.xz"), strings.HasSuffix(n, ".txz"), strings.HasSuffix(n, ".tar.zst"), strings.HasSuffix(n, ".tar.bz2"):
		return 1
	case strings.HasSuffix(n, ".zip"):
		return 2
	}
	return 3
}

// pickAsset chooses the release asset for this machine: the asset glob, or OS and arch names in the file name.
func pickAsset(r *release, glob, goos, goarch string) (*asset, error) {
	var cands []*asset
	for i := range r.Assets {
		a := &r.Assets[i]
		if glob != "" {
			if ok, _ := path.Match(glob, a.Name); ok {
				cands = append(cands, a)
			}
			continue
		}
		n := strings.ToLower(a.Name)
		if containsAny(n, []string{"checksum", "sha256sums", "sha512sums"}) || slices.ContainsFunc(skipSuffixes, func(s string) bool { return strings.HasSuffix(n, s) }) {
			continue
		}
		if containsAny(n, osAliases[goos]) && containsAny(n, archAliases[goarch]) {
			cands = append(cands, a)
		}
	}
	if glob == "" && len(cands) > 1 {
		best := slices.MinFunc(cands, func(a, b *asset) int { return formatRank(a.Name) - formatRank(b.Name) })
		var top []*asset
		for _, c := range cands {
			if formatRank(c.Name) == formatRank(best.Name) {
				top = append(top, c)
			}
		}
		cands = top
	}
	names := func() string {
		var out []string
		for _, c := range cands {
			out = append(out, c.Name)
		}
		if len(out) == 0 {
			for _, a := range r.Assets {
				out = append(out, a.Name)
			}
		}
		return strings.Join(out, ", ")
	}
	switch {
	case len(cands) == 1:
		return cands[0], nil
	case len(cands) == 0 && glob != "":
		return nil, fmt.Errorf("release %s has no asset matching %q (assets: %s)", r.Tag, glob, names())
	case len(cands) == 0:
		return nil, fmt.Errorf("release %s has no asset for %s/%s; set asset: to one of %s", r.Tag, goos, goarch, names())
	}
	return nil, fmt.Errorf("release %s has several assets for this machine: %s; set asset: to pick one", r.Tag, names())
}

// checksumFor finds a published sha256 of an asset: GitHub's digest, then a checksums file in the release.
func (m *Mod) checksumFor(ctx context.Context, r *release, a *asset) (string, string, error) {
	if sha, ok := strings.CutPrefix(a.Digest, "sha256:"); ok && len(sha) == 64 {
		return strings.ToLower(sha), "github digest", nil
	}
	for i := range r.Assets {
		c := &r.Assets[i]
		n := strings.ToLower(c.Name)
		own := n == strings.ToLower(a.Name)+".sha256" || n == strings.ToLower(a.Name)+".sha256sum"
		list := strings.Contains(n, "checksums") || strings.HasPrefix(n, "sha256sums")
		if !own && !list {
			continue
		}
		body, err := m.fetchSmall(ctx, c.URL)
		if err != nil {
			return "", "", err
		}
		if sha := findSum(body, a.Name, own); sha != "" {
			return sha, c.Name, nil
		}
	}
	return "", "", nil
}

func findSum(body []byte, name string, own bool) string {
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || len(f[0]) != 64 {
			continue
		}
		if own && len(f) == 1 {
			return strings.ToLower(f[0])
		}
		if len(f) >= 2 && strings.TrimPrefix(path.Base(strings.TrimPrefix(f[len(f)-1], "*")), "./") == name {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

func (m *Mod) fetchSmall(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "msw")
	resp, err := m.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %s", u, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// compareVersions orders release tags by their numeric parts; 0 when they cannot be told apart.
func compareVersions(a, b string) int {
	pa, pb := numParts(a), numParts(b)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func numParts(v string) []int {
	var out []int
	n, in := 0, false
	for _, r := range v {
		if r >= '0' && r <= '9' {
			n, in = n*10+int(r-'0'), true
			continue
		}
		if in {
			out = append(out, n)
			n, in = 0, false
		}
	}
	if in {
		out = append(out, n)
	}
	return out
}

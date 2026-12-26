package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

func (r *Resolver) get(ctx context.Context, rawURL string, hdr http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid URL %s", redact(rawURL))
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	req.Header.Set("User-Agent", "msw")
	resp, err := r.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("GET %s: %w", redact(rawURL), err)
	}
	return resp, nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

func statusErr(what string, resp *http.Response) error {
	return fmt.Errorf("%s: HTTP %s", what, resp.Status)
}

func escapeRef(ref string) string {
	segs := strings.Split(ref, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func (r *Resolver) download(ctx context.Context, what, rawURL string, hdr http.Header, dir string) error {
	resp, err := r.get(ctx, rawURL, hdr)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return statusErr(what, resp)
	}
	return extractTarGz(resp.Body, dir, limits{maxBytes: r.opts.MaxArchiveBytes, maxFiles: r.opts.MaxFiles})
}

type githubBackend struct {
	r           *Resolver
	owner, repo string
	token       string
}

func (g *githubBackend) header(accept string) http.Header {
	h := http.Header{}
	if accept != "" {
		h.Set("Accept", accept)
	}
	h.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.token != "" {
		h.Set("Authorization", "Bearer "+g.token)
	}
	return h
}

func (g *githubBackend) repoPath() string {
	return url.PathEscape(g.owner) + "/" + url.PathEscape(g.repo)
}

func (g *githubBackend) resolve(ctx context.Context, ref string) (string, error) {
	what := "github.com/" + g.owner + "/" + g.repo
	resp, err := g.r.get(ctx, g.r.opts.GitHubAPI+"/repos/"+g.repoPath()+"/commits/"+escapeRef(ref), g.header("application/vnd.github.sha"))
	if err != nil {
		return "", err
	}
	defer drain(resp)
	switch {
	case resp.StatusCode == http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if err != nil {
			return "", fmt.Errorf("%s: %w", what, err)
		}
		sha := strings.TrimSpace(string(body))
		if !isSHA(sha) {
			return "", fmt.Errorf("%s: unexpected commit API response for %q", what, ref)
		}
		return sha, nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity:
		return "", errRefNotFound
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0",
		resp.StatusCode == http.StatusTooManyRequests:
		return "", fmt.Errorf("%s: GitHub API rate limit exceeded; %s", what, g.tokenHint())
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", fmt.Errorf("%s: access denied (HTTP %d); %s", what, resp.StatusCode, g.tokenHint())
	}
	return "", statusErr(what, resp)
}

func (g *githubBackend) tokenHint() string {
	if g.token != "" {
		return "check that MSW_GITHUB_TOKEN or GITHUB_TOKEN is valid and can read the repository"
	}
	return "set MSW_GITHUB_TOKEN or GITHUB_TOKEN"
}

func (g *githubBackend) hint() string {
	if g.token == "" {
		return "if the repository is private, set MSW_GITHUB_TOKEN or GITHUB_TOKEN"
	}
	return ""
}

func (g *githubBackend) fetch(ctx context.Context, _, commit, dir string, _ bool) (string, error) {
	what := "github.com/" + g.owner + "/" + g.repo
	// codeload does not accept tokens; the API tarball endpoint redirects to it with a short-lived one.
	u := g.r.opts.GitHubCodeload + "/" + g.repoPath() + "/tar.gz/" + commit
	if g.token != "" {
		u = g.r.opts.GitHubAPI + "/repos/" + g.repoPath() + "/tarball/" + commit
	}
	return commit, g.r.download(ctx, what, u, g.header(""), dir)
}

type gitlabBackend struct {
	r       *Resolver
	what    string
	api     string
	project string
	token   string
}

func (r *Resolver) gitlabBackend(p Ref) *gitlabBackend {
	api, trusted := r.opts.GitLabAPI[p.Host]
	if !trusted {
		api = p.Scheme + "://" + p.Host + "/api/v4"
	}
	host := strings.ToLower(p.Host)
	for _, k := range []string{"MSW_GITLAB_HOST", "GITLAB_HOST"} {
		v := strings.TrimSpace(r.opts.Getenv(k))
		if u, err := url.Parse(v); err == nil && u.Host != "" {
			v = u.Host
		}
		if v != "" && strings.EqualFold(v, host) {
			trusted = true
		}
	}
	b := &gitlabBackend{r: r, what: p.Key(), api: strings.TrimSuffix(api, "/"), project: url.PathEscape(p.Owner + "/" + p.Repo)}
	if trusted || host == "gitlab.com" {
		b.token = r.token("MSW_GITLAB_TOKEN", "GITLAB_TOKEN")
	}
	return b
}

func (g *gitlabBackend) header() http.Header {
	h := http.Header{}
	if g.token != "" {
		h.Set("Private-Token", g.token)
	}
	return h
}

func (g *gitlabBackend) resolve(ctx context.Context, ref string) (string, error) {
	resp, err := g.r.get(ctx, g.api+"/projects/"+g.project+"/repository/commits/"+url.PathEscape(ref), g.header())
	if err != nil {
		return "", err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		var c struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c); err != nil || !isSHA(c.ID) {
			return "", fmt.Errorf("%s: unexpected commit API response for %q", g.what, ref)
		}
		return c.ID, nil
	case http.StatusNotFound:
		return "", errRefNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", fmt.Errorf("%s: access denied (HTTP %d); %s", g.what, resp.StatusCode, g.tokenHint())
	}
	return "", statusErr(g.what, resp)
}

func (g *gitlabBackend) tokenHint() string {
	if g.token != "" {
		return "check that MSW_GITLAB_TOKEN or GITLAB_TOKEN is valid and can read the project"
	}
	return "set MSW_GITLAB_TOKEN or GITLAB_TOKEN (for a self-hosted instance also MSW_GITLAB_HOST)"
}

func (g *gitlabBackend) hint() string {
	if g.token == "" {
		return "if the project is private, " + g.tokenHint()
	}
	return ""
}

func (g *gitlabBackend) fetch(ctx context.Context, _, commit, dir string, _ bool) (string, error) {
	u := g.api + "/projects/" + g.project + "/repository/archive.tar.gz?sha=" + url.QueryEscape(commit)
	return commit, g.r.download(ctx, g.what, u, g.header(), dir)
}

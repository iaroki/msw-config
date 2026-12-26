package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"msw/internal/spec"
)

const (
	defaultRefTTL          = 300 * time.Second // 5m
	defaultMaxArchiveBytes = 200 << 20
	defaultMaxFiles        = 20000
	httpsDir               = "_https"
)

// Options configures a Resolver. Zero values mean the defaults.
type Options struct {
	// CacheDir holds snapshots; default ~/.cache/msw/sources.
	CacheDir string
	// RefTTL is how long a resolved branch or tag is reused; default 5m, negative disables reuse.
	RefTTL time.Duration
	// Refresh re-resolves branch and tag refs.
	Refresh bool
	// Offline uses the newest cached snapshot of a ref instead of the network.
	Offline bool
	// Allow restricts remote sources (sources.allow); empty allows all.
	Allow      []string
	HTTPClient *http.Client
	// GitHubAPI and GitHubCodeload default to https://api.github.com and https://codeload.github.com.
	GitHubAPI      string
	GitHubCodeload string
	// GitLabAPI maps a GitLab host to its API base URL (default https://<host>/api/v4).
	// The GitLab token is sent only to gitlab.com, the hosts listed here and MSW_GITLAB_HOST/GITLAB_HOST.
	GitLabAPI map[string]string
	// Pins maps a snapshot key ("github.com/o/r") or key@ref to the commit to use.
	Pins   map[string]string
	Getenv func(string) string
	GitBin string
	Warn   func(string)
	Now    func() time.Time
	// AllowHTTP permits http:// and file:// sources; for tests only.
	AllowHTTP       bool
	MaxArchiveBytes int64
	MaxFiles        int
	// Base is the directory of a local root reference; empty means the working directory.
	Base string
}

// Resolver resolves local and remote references; it implements spec.Resolver.
type Resolver struct {
	opts   Options
	client *http.Client

	mu      sync.Mutex
	memo    map[string]*snapshot
	snaps   []spec.RemoteInfo
	fetched map[string]bool
	orig    map[string]string
	secrets []string
}

type snapshot struct {
	key, ref, commit, root string
}

var _ spec.Resolver = (*Resolver)(nil)

// New returns a Resolver with defaults filled in.
func New(opts Options) *Resolver {
	if opts.CacheDir == "" {
		opts.CacheDir = "~/.cache/msw/sources"
	}
	opts.CacheDir = spec.ExpandHome(opts.CacheDir)
	if abs, err := filepath.Abs(opts.CacheDir); err == nil {
		opts.CacheDir = abs
	}
	if opts.RefTTL == 0 {
		opts.RefTTL = defaultRefTTL
	}
	if opts.GitHubAPI == "" {
		opts.GitHubAPI = "https://api.github.com"
	}
	if opts.GitHubCodeload == "" {
		opts.GitHubCodeload = "https://codeload.github.com"
	}
	opts.GitHubAPI = strings.TrimSuffix(opts.GitHubAPI, "/")
	opts.GitHubCodeload = strings.TrimSuffix(opts.GitHubCodeload, "/")
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.GitBin == "" {
		opts.GitBin = "git"
	}
	if opts.Warn == nil {
		opts.Warn = func(s string) { fmt.Fprintln(os.Stderr, "warning: "+s) }
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxArchiveBytes <= 0 {
		opts.MaxArchiveBytes = defaultMaxArchiveBytes
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = defaultMaxFiles
	}
	r := &Resolver{
		opts:    opts,
		memo:    map[string]*snapshot{},
		fetched: map[string]bool{},
		orig:    map[string]string{},
	}
	r.client = r.newClient(opts.HTTPClient)
	return r
}

func (r *Resolver) newClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	} else {
		c.Timeout = 600 * time.Second // 10m
	}
	next := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" && !r.opts.AllowHTTP {
			return errors.New("redirect to a non-HTTPS URL refused")
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
			req.Header.Del("Private-Token")
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}

// Resolve implements spec.Resolver.
func (r *Resolver) Resolve(ctx context.Context, from *spec.Loc, ref string) ([]spec.Loc, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	locs, err := r.resolve(ctx, from, ref)
	if err != nil {
		return nil, r.scrub(err)
	}
	return locs, nil
}

func (r *Resolver) resolve(ctx context.Context, from *spec.Loc, ref string) ([]spec.Loc, error) {
	r.addSecrets(urlSecrets(ref)...)
	p, err := parseRef(ref, r.opts.AllowHTTP)
	if err != nil {
		return nil, err
	}
	if p.IsRemote() {
		return r.resolveRemote(ctx, p)
	}
	if from == nil || from.Remote == nil {
		return spec.LocalResolver{Base: r.opts.Base}.Resolve(ctx, from, ref)
	}
	if filepath.IsAbs(ref) || strings.HasPrefix(ref, "~") {
		return nil, fmt.Errorf("%s is remote and cannot reference the local path %q", from.Display, ref)
	}
	if r.isPlainHTTP(from.Remote) {
		return r.resolveHTTPRelative(ctx, from, ref)
	}
	return spec.ResolveInSnapshot(from, ref)
}

func (r *Resolver) resolveRemote(ctx context.Context, p Ref) ([]spec.Loc, error) {
	if err := r.checkAllowed(p.Raw, allowTarget(p)); err != nil {
		return nil, err
	}
	if p.Kind == KindHTTPS {
		loc, err := r.httpLoc(ctx, p.url)
		if err != nil {
			return nil, err
		}
		r.record(*loc.Remote)
		return []spec.Loc{loc}, nil
	}
	s, rel, err := r.snapshot(ctx, p)
	if err != nil {
		return nil, err
	}
	mk := func(rel string) spec.Loc {
		ri := specInfo(p, s, rel)
		return spec.Loc{Path: filepath.Join(s.root, filepath.FromSlash(rel)), Display: spec.DisplayRemote(&ri), Root: s.root, Remote: &ri}
	}
	if hasGlob(rel) {
		matches, err := filepath.Glob(filepath.Join(s.root, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		slices.Sort(matches)
		var out []spec.Loc
		for _, m := range matches {
			if st, err := os.Stat(m); err != nil || st.IsDir() {
				continue
			}
			rr, err := filepath.Rel(s.root, m)
			if err != nil {
				return nil, err
			}
			out = append(out, mk(filepath.ToSlash(rr)))
		}
		return out, nil
	}
	loc := mk(rel)
	if _, err := os.Stat(loc.Path); err != nil {
		return nil, fmt.Errorf("%s: not found in snapshot", loc.Display)
	}
	return []spec.Loc{loc}, nil
}

func specInfo(p Ref, s *snapshot, rel string) spec.RemoteInfo {
	return spec.RemoteInfo{URL: redact(p.Raw), Ref: s.ref, Commit: s.commit, Key: s.key, Rel: rel}
}

func allowTarget(p Ref) string {
	if p.Kind == KindHTTPS {
		return p.Host + "/" + p.Path
	}
	return p.Key()
}

func (r *Resolver) checkAllowed(raw, target string) error {
	if allowed(r.opts.Allow, target) {
		return nil
	}
	return fmt.Errorf("%s is not allowed by sources.allow (%s)", redact(raw), strings.Join(r.opts.Allow, ", "))
}

func hasGlob(s string) bool { return strings.ContainsAny(s, "*?[") }

func (r *Resolver) record(ri spec.RemoteInfo) {
	for _, s := range r.snaps {
		if s.Key == ri.Key && s.Ref == ri.Ref && s.Commit == ri.Commit && (s.Commit != "" || s.Rel == ri.Rel) {
			return
		}
	}
	r.snaps = append(r.snaps, ri)
}

// Snapshots lists the remote sources resolved by this Resolver, in resolution order.
func (r *Resolver) Snapshots() []spec.RemoteInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.snaps)
}

// PinsFor turns recorded snapshots into Options.Pins, to replay a saved plan.
func PinsFor(infos []spec.RemoteInfo) map[string]string {
	pins := map[string]string{}
	byKey := map[string]map[string]bool{}
	for _, ri := range infos {
		if ri.Commit == "" {
			continue
		}
		key := ri.Key
		if key == "" {
			p, err := parseRef(ri.URL, true)
			if err != nil || !p.IsRemote() {
				continue
			}
			key = p.Key()
		}
		pins[key+"@"+ri.Ref] = ri.Commit
		if byKey[key] == nil {
			byKey[key] = map[string]bool{}
		}
		byKey[key][ri.Commit] = true
	}
	for key, commits := range byKey {
		if len(commits) == 1 {
			for c := range commits {
				pins[key] = c
			}
		}
	}
	return pins
}

// Materialize downloads a plain-HTTPS file source to its cache path; it is a
// no-op for local files and repository snapshots.
func (r *Resolver) Materialize(ctx context.Context, loc spec.Loc) error {
	if loc.Remote == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.isPlainHTTP(loc.Remote) {
		return nil
	}
	if strings.HasSuffix(loc.Display, "/") {
		return fmt.Errorf("%s: directory sources are not supported for plain HTTPS sources; reference the repository through GitHub, GitLab or git:: instead", loc.Display)
	}
	if hasGlob(loc.Remote.Rel) {
		return fmt.Errorf("%s: globs are not supported for plain HTTPS sources", loc.Display)
	}
	base, err := url.Parse(r.originalURL(loc.Remote.URL))
	if err != nil {
		return fmt.Errorf("%s: invalid URL", loc.Display)
	}
	u := &url.URL{Scheme: base.Scheme, User: base.User, Host: base.Host, Path: "/" + loc.Remote.Rel}
	_, err = r.httpLoc(ctx, u)
	return r.scrub(err)
}

func (r *Resolver) isPlainHTTP(ri *spec.RemoteInfo) bool {
	p, err := parseRef(ri.URL, true)
	if err != nil {
		return ri.Commit == ""
	}
	return p.Kind == KindHTTPS
}

func (r *Resolver) originalURL(redacted string) string {
	if o, ok := r.orig[redacted]; ok {
		return o
	}
	return redacted
}

func (r *Resolver) addSecrets(s ...string) {
	for _, v := range s {
		if len(v) >= 4 && !slices.Contains(r.secrets, v) {
			r.secrets = append(r.secrets, v)
		}
	}
}

func (r *Resolver) tokens() []string {
	var out []string
	for _, k := range []string{"MSW_GITHUB_TOKEN", "GITHUB_TOKEN", "MSW_GITLAB_TOKEN", "GITLAB_TOKEN"} {
		if v := strings.TrimSpace(r.opts.Getenv(k)); len(v) >= 4 {
			out = append(out, v)
		}
	}
	return append(out, r.secrets...)
}

func (r *Resolver) scrubString(s string) string {
	for _, t := range r.tokens() {
		s = strings.ReplaceAll(s, t, "xxxxx")
	}
	return s
}

func (r *Resolver) scrub(err error) error {
	if err == nil {
		return nil
	}
	if msg := err.Error(); r.scrubString(msg) != msg {
		return errors.New(r.scrubString(msg))
	}
	return err
}

func (r *Resolver) warn(format string, args ...any) {
	r.opts.Warn(r.scrubString(fmt.Sprintf(format, args...)))
}

func (r *Resolver) token(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(r.opts.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func short(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	return c
}

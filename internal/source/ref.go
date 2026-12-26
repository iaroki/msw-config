// Package source resolves local and remote spec references and keeps the
// snapshot cache of remote repositories.
package source

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Kind is the fetch method of a reference.
type Kind string

const (
	KindLocal  Kind = "local"
	KindGitHub Kind = "github"
	KindGitLab Kind = "gitlab"
	KindGit    Kind = "git"
	KindHTTPS  Kind = "https"
)

// ErrInsecure is returned for references that do not use HTTPS.
var ErrInsecure = errors.New("only HTTPS sources are allowed")

// Ref is a parsed spec, layer or include reference.
type Ref struct {
	Kind Kind
	// Raw is the reference as written.
	Raw    string
	Scheme string
	// Host includes the port, if any.
	Host string
	// Owner is the namespace; for GitLab it may contain slashes (group/subgroup).
	Owner string
	Repo  string
	// Ref is the git ref; for ambiguous GitHub and GitLab URLs it is the shortest candidate.
	Ref string
	// Path is the file inside the repository, the URL path for plain HTTPS, or the local path.
	Path string
	// Clone is the repository URL of a git:: reference.
	Clone string
	// tail is everything after blob/ of GitHub and GitLab URLs: "<ref>/<path>".
	tail string
	url  *url.URL
}

// IsRemote reports whether the reference needs a fetch.
func (r Ref) IsRemote() bool { return r.Kind != KindLocal && r.Kind != "" }

// Key identifies the snapshot (or, for plain HTTPS, the host) in the cache.
func (r Ref) Key() string {
	switch r.Kind {
	case KindGitHub, KindGitLab, KindGit:
		return r.Host + "/" + r.Owner + "/" + r.Repo
	case KindHTTPS:
		return r.Host
	}
	return ""
}

type split struct{ Ref, Path string }

func (r Ref) splits() []split {
	if r.tail == "" {
		return []split{{r.Ref, r.Path}}
	}
	segs := strings.Split(r.tail, "/")
	if isSHA(segs[0]) {
		return []split{{segs[0], strings.Join(segs[1:], "/")}}
	}
	out := make([]split, 0, len(segs)-1)
	for i := 1; i < len(segs); i++ {
		out = append(out, split{strings.Join(segs[:i], "/"), strings.Join(segs[i:], "/")})
	}
	return out
}

var (
	shaRe     = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	schemeRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*://`)
	hostRe    = regexp.MustCompile(`^[A-Za-z0-9._\-:\[\]]+$`)
	scpLikeRe = regexp.MustCompile(`^([A-Za-z0-9._\-]+@)?([A-Za-z0-9.\-]+):([A-Za-z0-9._~/\-]+)$`)
)

func isSHA(s string) bool { return shaRe.MatchString(s) }

// ParseRef classifies a reference. Plain http:// is rejected.
func ParseRef(s string) (Ref, error) { return parseRef(s, false) }

func parseRef(s string, allowHTTP bool) (Ref, error) {
	if s == "" {
		return Ref{}, errors.New("empty reference")
	}
	if strings.HasPrefix(s, "git::") {
		return parseGit(s, allowHTTP)
	}
	if !schemeRe.MatchString(s) {
		return Ref{Kind: KindLocal, Raw: s, Path: s}, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return Ref{}, fmt.Errorf("invalid URL %s", redact(s))
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowHTTP {
			return Ref{}, fmt.Errorf("%s: %w", redact(s), ErrInsecure)
		}
	default:
		return Ref{}, fmt.Errorf("%s: unsupported scheme %q (use https://, git:: or a local path)", redact(s), u.Scheme)
	}
	if err := checkHost(u.Host); err != nil {
		return Ref{}, fmt.Errorf("%s: %v", redact(s), err)
	}
	r := Ref{Raw: s, Scheme: u.Scheme, Host: u.Host, url: u}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	host := strings.ToLower(u.Host)
	if host == "github.com" || host == "www.github.com" {
		if len(segs) < 5 || (segs[2] != "blob" && segs[2] != "raw") {
			return Ref{}, fmt.Errorf("%s: expected https://github.com/<owner>/<repo>/blob/<ref>/<path>", redact(s))
		}
		r.Kind, r.Host, r.Owner, r.Repo = KindGitHub, "github.com", segs[0], segs[1]
		if err := r.setTail(segs[3:]); err != nil {
			return Ref{}, err
		}
		return r, nil
	}
	if i := slicesIndexPair(segs, "-", "blob", "raw"); i >= 0 {
		if i < 2 || len(segs) < i+4 {
			return Ref{}, fmt.Errorf("%s: expected https://<host>/<group>/<project>/-/blob/<ref>/<path>", redact(s))
		}
		r.Kind, r.Owner, r.Repo = KindGitLab, strings.Join(segs[:i-1], "/"), segs[i-1]
		if err := checkSegs(segs[:i]); err != nil {
			return Ref{}, fmt.Errorf("%s: %v", redact(s), err)
		}
		if err := r.setTail(segs[i+2:]); err != nil {
			return Ref{}, err
		}
		return r, nil
	}
	if strings.HasSuffix(u.Path, "/") || u.Path == "" {
		return Ref{}, fmt.Errorf("%s: expected a URL of a file", redact(s))
	}
	if err := checkSegs(segs); err != nil {
		return Ref{}, fmt.Errorf("%s: %v", redact(s), err)
	}
	r.Kind, r.Path = KindHTTPS, strings.Join(segs, "/")
	return r, nil
}

func slicesIndexPair(segs []string, first string, second ...string) int {
	for i := 0; i+1 < len(segs); i++ {
		if segs[i] == first {
			for _, s := range second {
				if segs[i+1] == s {
					return i
				}
			}
		}
	}
	return -1
}

func (r *Ref) setTail(segs []string) error {
	if err := checkSegs(append([]string{r.Owner, r.Repo}, segs...)); err != nil {
		return fmt.Errorf("%s: %v", redact(r.Raw), err)
	}
	r.tail = strings.Join(segs, "/")
	sp := r.splits()[0]
	r.Ref, r.Path = sp.Ref, sp.Path
	return nil
}

func checkHost(h string) error {
	if h == "" || h == "." || h == ".." || strings.HasPrefix(h, "-") || !hostRe.MatchString(h) {
		return fmt.Errorf("invalid host %q", h)
	}
	return nil
}

func checkSegs(segs []string) error {
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return fmt.Errorf("invalid path component %q", s)
		}
	}
	return nil
}

func parseGit(s string, allowHTTP bool) (Ref, error) {
	body := strings.TrimPrefix(s, "git::")
	query := ""
	if i := strings.LastIndex(body, "?"); i >= 0 {
		body, query = body[:i], body[i+1:]
	}
	start := 0
	if i := strings.Index(body, "://"); i >= 0 {
		start = i + 3
	}
	j := strings.Index(body[start:], "//")
	if j < 0 {
		return Ref{}, fmt.Errorf("%s: a git:: reference needs //<path> to a file inside the repository", redact(s))
	}
	repo, sub := body[:start+j], strings.Trim(body[start+j+2:], "/")
	r := Ref{Kind: KindGit, Raw: s, Clone: repo}
	q, err := url.ParseQuery(query)
	if err != nil {
		return Ref{}, fmt.Errorf("%s: invalid query", redact(s))
	}
	for k := range q {
		if k != "ref" {
			return Ref{}, fmt.Errorf("%s: unsupported parameter %q (only ref is supported)", redact(s), k)
		}
	}
	r.Ref = q.Get("ref")
	var repoPath string
	if start > 0 {
		u, err := url.Parse(repo)
		if err != nil {
			return Ref{}, fmt.Errorf("invalid URL %s", redact(s))
		}
		r.Scheme = u.Scheme
		switch u.Scheme {
		case "https", "ssh":
		case "http", "file":
			if !allowHTTP {
				return Ref{}, fmt.Errorf("%s: %w", redact(s), ErrInsecure)
			}
		default:
			return Ref{}, fmt.Errorf("%s: unsupported git transport %q (use https:// or ssh://)", redact(s), u.Scheme)
		}
		r.Host, repoPath = u.Host, u.Path
		if u.Scheme == "file" {
			r.Host = "file"
		}
	} else {
		m := scpLikeRe.FindStringSubmatch(repo)
		if m == nil {
			return Ref{}, fmt.Errorf("%s: expected git::https://, git::ssh:// or git::user@host:path", redact(s))
		}
		r.Scheme, r.Host, repoPath = "ssh", m[2], m[3]
	}
	if err := checkHost(r.Host); err != nil {
		return Ref{}, fmt.Errorf("%s: %v", redact(s), err)
	}
	segs := strings.Split(strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git"), "/")
	if len(segs) < 2 {
		return Ref{}, fmt.Errorf("%s: expected <host>/<owner>/<repo>", redact(s))
	}
	r.Owner, r.Repo = strings.Join(segs[:len(segs)-1], "/"), segs[len(segs)-1]
	if sub == "" {
		return Ref{}, fmt.Errorf("%s: a git:: reference needs //<path> to a file inside the repository", redact(s))
	}
	if err := checkSegs(append(segs, strings.Split(sub, "/")...)); err != nil {
		return Ref{}, fmt.Errorf("%s: %v", redact(s), err)
	}
	r.Path = sub
	return r, nil
}

var sensitiveParam = regexp.MustCompile(`(?i)token|secret|passw|sig|key|auth|cred`)

func redact(s string) string {
	prefix := ""
	if strings.HasPrefix(s, "git::") {
		prefix, s = "git::", s[5:]
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return prefix + s
	}
	changed := false
	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.User(u.User.Username())
			changed = true
		} else if httpUserToken(u) {
			u.User = url.User("xxxxx")
			changed = true
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if sensitiveParam.MatchString(k) {
				q[k] = []string{"xxxxx"}
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	if !changed {
		return prefix + s
	}
	return prefix + u.String()
}

func urlSecrets(s string) []string {
	s = strings.TrimPrefix(s, "git::")
	u, err := url.Parse(s)
	if err != nil {
		return nil
	}
	var out []string
	if u.User != nil {
		if p, ok := u.User.Password(); ok {
			out = append(out, p)
		} else if httpUserToken(u) {
			out = append(out, u.User.Username())
		}
	}
	for k, vs := range u.Query() {
		if sensitiveParam.MatchString(k) {
			out = append(out, vs...)
		}
	}
	return out
}

// httpUserToken reports whether u has an HTTP(S) user name without a password, as in https://<token>@host.
func httpUserToken(u *url.URL) bool {
	_, hasPass := u.User.Password()
	return (u.Scheme == "https" || u.Scheme == "http") && u.User.Username() != "" && !hasPass
}

// A pattern also allows everything below what it matches.
func allowed(patterns []string, target string) bool {
	if len(patterns) == 0 {
		return true
	}
	segs := strings.Split(target, "/")
	for _, p := range patterns {
		p = strings.TrimSuffix(schemeRe.ReplaceAllString(strings.TrimSpace(p), ""), "/")
		for i := 1; i <= len(segs); i++ {
			if ok, _ := path.Match(p, strings.Join(segs[:i], "/")); ok {
				return true
			}
		}
	}
	return false
}

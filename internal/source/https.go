package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"msw/internal/spec"
)

func (r *Resolver) resolveHTTPRelative(ctx context.Context, from *spec.Loc, ref string) ([]spec.Loc, error) {
	if hasGlob(ref) {
		return nil, fmt.Errorf("include %q in %s: globs are not supported for plain HTTPS sources; reference the repository through GitHub, GitLab or git:: instead", ref, from.Display)
	}
	if strings.HasSuffix(ref, "/") {
		return nil, fmt.Errorf("include %q in %s: directory sources are not supported for plain HTTPS sources", ref, from.Display)
	}
	base, err := url.Parse(r.originalURL(from.Remote.URL))
	if err != nil {
		return nil, fmt.Errorf("%s: invalid URL", from.Display)
	}
	rel := path.Join(path.Dir(from.Remote.Rel), ref)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, fmt.Errorf("%q escapes the host of %s", ref, from.Display)
	}
	u := &url.URL{Scheme: base.Scheme, User: base.User, Host: base.Host, Path: "/" + rel}
	loc, err := r.httpLoc(ctx, u)
	if err != nil {
		return nil, err
	}
	return []spec.Loc{loc}, nil
}

func (r *Resolver) httpLoc(ctx context.Context, u *url.URL) (spec.Loc, error) {
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if strings.HasSuffix(u.Path, "/") || checkSegs(segs) != nil || checkHost(u.Host) != nil {
		return spec.Loc{}, fmt.Errorf("%s: expected a URL of a file", redact(u.String()))
	}
	if err := r.checkAllowed(u.String(), u.Host+"/"+strings.Join(segs, "/")); err != nil {
		return spec.Loc{}, err
	}
	rel := strings.Join(segs, "/")
	root := filepath.Join(r.opts.CacheDir, httpsDir, u.Host)
	raw := u.String()
	ri := spec.RemoteInfo{URL: redact(raw), Key: u.Host, Rel: rel}
	r.orig[ri.URL] = raw
	r.addSecrets(urlSecrets(raw)...)
	loc := spec.Loc{Path: filepath.Join(root, filepath.FromSlash(rel)), Display: spec.DisplayRemote(&ri), Root: root, Remote: &ri}
	if err := r.fetchFile(ctx, raw, loc.Path, loc.Display); err != nil {
		return spec.Loc{}, err
	}
	return loc, nil
}

func (r *Resolver) fetchFile(ctx context.Context, rawURL, dst, display string) error {
	if r.fetched[dst] {
		return nil
	}
	st, err := os.Stat(dst)
	cached := err == nil && st.Mode().IsRegular()
	now := r.opts.Now()
	switch {
	case r.opts.Offline && cached:
		r.warn("offline: using the copy of %s fetched %s ago", display, now.Sub(st.ModTime()).Round(time.Second))
		r.fetched[dst] = true
		return nil
	case r.opts.Offline:
		return fmt.Errorf("offline: %s is not cached", display)
	case cached && !r.opts.Refresh && r.opts.RefTTL > 0 && now.Sub(st.ModTime()) < r.opts.RefTTL:
		r.fetched[dst] = true
		return nil
	}
	resp, err := r.get(ctx, rawURL, nil)
	if err != nil {
		return err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return fmt.Errorf("%s: not found", display)
	default:
		return statusErr(display, resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, r.opts.MaxArchiveBytes+1))
	if err != nil {
		return fmt.Errorf("%s: %w", display, err)
	}
	if int64(len(data)) > r.opts.MaxArchiveBytes {
		return fmt.Errorf("%s: larger than %d bytes", display, r.opts.MaxArchiveBytes)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(dst, data, 0o644); err != nil {
		return err
	}
	if err := os.Chtimes(dst, now, now); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r.fetched[dst] = true
	return nil
}

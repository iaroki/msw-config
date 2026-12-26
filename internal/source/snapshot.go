package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errRefNotFound = errors.New("ref not found")

type backend interface {
	resolve(ctx context.Context, ref string) (string, error)
	// exact: fetch commit itself; otherwise ref may be fetched and the commit it now points to returned.
	fetch(ctx context.Context, ref, commit, dir string, exact bool) (string, error)
	hint() string
}

func (r *Resolver) backend(p Ref) (backend, error) {
	switch p.Kind {
	case KindGitHub:
		return &githubBackend{r: r, owner: p.Owner, repo: p.Repo, token: r.token("MSW_GITHUB_TOKEN", "GITHUB_TOKEN")}, nil
	case KindGitLab:
		return r.gitlabBackend(p), nil
	case KindGit:
		return &gitBackend{r: r, url: p.Clone}, nil
	}
	return nil, fmt.Errorf("%s: not a repository source", redact(p.Raw))
}

func (r *Resolver) keyDir(key string) string {
	return filepath.Join(r.opts.CacheDir, filepath.FromSlash(key))
}

func refName(ref string) string {
	if ref == "" {
		return "HEAD"
	}
	return ref
}

func refLabel(key, ref string) string {
	if ref == "" {
		return key
	}
	return key + "@" + ref
}

func (r *Resolver) snapshot(ctx context.Context, p Ref) (*snapshot, string, error) {
	key := p.Key()
	cands := p.splits()
	for _, c := range cands {
		if s, ok := r.memo[key+"@"+c.Ref]; ok {
			return s, c.Path, nil
		}
	}
	be, err := r.backend(p)
	if err != nil {
		return nil, "", err
	}
	s, rel, err := r.lookup(ctx, p, be, cands)
	if err != nil {
		return nil, "", err
	}
	r.memo[key+"@"+s.ref] = s
	now := r.opts.Now()
	_ = os.Chtimes(s.root, now, now)
	r.record(specInfo(p, s, rel))
	return s, rel, nil
}

func (r *Resolver) lookup(ctx context.Context, p Ref, be backend, cands []split) (*snapshot, string, error) {
	key := p.Key()
	dir := r.keyDir(key)
	if commit, i, ok := r.pin(key, cands); ok {
		if !isSHA(commit) {
			return nil, "", fmt.Errorf("pin for %s is not a full commit SHA: %q", key, commit)
		}
		ref := cands[0].Ref
		if i >= 0 {
			ref = cands[i].Ref
		}
		s, err := r.ensure(ctx, be, key, ref, commit, true)
		if err != nil {
			return nil, "", err
		}
		if i < 0 {
			i = 0
			for j, c := range cands {
				if _, err := os.Stat(filepath.Join(s.root, filepath.FromSlash(c.Path))); err == nil || hasGlob(c.Path) {
					i = j
					break
				}
			}
			s.ref = cands[i].Ref
		}
		return s, cands[i].Path, nil
	}
	if len(cands) == 1 && isSHA(cands[0].Ref) {
		s, err := r.ensure(ctx, be, key, cands[0].Ref, cands[0].Ref, true)
		return s, cands[0].Path, err
	}
	meta := readMeta(dir)
	now := r.opts.Now()
	if r.opts.Offline {
		for _, c := range cands {
			for _, e := range meta.Refs[refName(c.Ref)] {
				root := filepath.Join(dir, e.Commit)
				if isDir(root) {
					r.warn("offline: using cached snapshot %s of %s resolved %s ago", short(e.Commit), refLabel(key, c.Ref), now.Sub(e.Resolved).Round(time.Second))
					return &snapshot{key: key, ref: c.Ref, commit: e.Commit, root: root}, c.Path, nil
				}
			}
		}
		return nil, "", fmt.Errorf("offline: no cached snapshot of %s (%s)", refLabel(key, cands[0].Ref), redact(p.Raw))
	}
	if !r.opts.Refresh && r.opts.RefTTL > 0 {
		for _, c := range cands {
			if es := meta.Refs[refName(c.Ref)]; len(es) > 0 && now.Sub(es[0].Resolved) < r.opts.RefTTL {
				if root := filepath.Join(dir, es[0].Commit); isDir(root) {
					return &snapshot{key: key, ref: c.Ref, commit: es[0].Commit, root: root}, c.Path, nil
				}
			}
		}
	}
	var tried []string
	for _, c := range cands {
		commit, err := be.resolve(ctx, c.Ref)
		if errors.Is(err, errRefNotFound) {
			tried = append(tried, fmt.Sprintf("%q", refName(c.Ref)))
			continue
		}
		if err != nil {
			return nil, "", err
		}
		s, err := r.ensure(ctx, be, key, c.Ref, commit, false)
		if err != nil {
			return nil, "", err
		}
		meta = readMeta(dir)
		meta.add(refName(c.Ref), s.commit, now)
		if err := writeMeta(dir, meta); err != nil {
			r.warn("cannot write the ref cache of %s: %v", key, err)
		}
		return s, c.Path, nil
	}
	msg := fmt.Sprintf("%s: ref %s not found in %s", redact(p.Raw), strings.Join(tried, ", "), key)
	if h := be.hint(); h != "" {
		msg += "; " + h
	}
	return nil, "", errors.New(msg)
}

func (r *Resolver) pin(key string, cands []split) (string, int, bool) {
	for i, c := range cands {
		if v, ok := r.opts.Pins[key+"@"+c.Ref]; ok {
			return v, i, true
		}
	}
	if v, ok := r.opts.Pins[key]; ok {
		return v, -1, true
	}
	return "", 0, false
}

func (r *Resolver) ensure(ctx context.Context, be backend, key, ref, commit string, exact bool) (*snapshot, error) {
	dir := r.keyDir(key)
	root := filepath.Join(dir, commit)
	if isDir(root) {
		return &snapshot{key: key, ref: ref, commit: commit, root: root}, nil
	}
	if r.opts.Offline {
		return nil, fmt.Errorf("offline: snapshot %s of %s is not cached", short(commit), key)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(dir, ".tmp-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	got, err := be.fetch(ctx, ref, commit, tmp, exact)
	if err != nil {
		return nil, fmt.Errorf("%s@%s: %w", key, short(commit), err)
	}
	if !isSHA(got) || (exact && got != commit) {
		return nil, fmt.Errorf("%s: fetched commit %q, want %s", key, got, commit)
	}
	root = filepath.Join(dir, got)
	if err := os.Rename(tmp, root); err != nil && !isDir(root) {
		return nil, err
	}
	return &snapshot{key: key, ref: ref, commit: got, root: root}, nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

const metaFile = ".refs.json"

type refMeta struct {
	Refs map[string][]refEntry `json:"refs"`
}

type refEntry struct {
	Commit   string    `json:"commit"`
	Resolved time.Time `json:"resolved"`
}

func readMeta(dir string) refMeta {
	var m refMeta
	if data, err := os.ReadFile(filepath.Join(dir, metaFile)); err == nil {
		_ = json.Unmarshal(data, &m)
	}
	for ref, es := range m.Refs {
		kept := es[:0]
		for _, e := range es {
			if isSHA(e.Commit) {
				kept = append(kept, e)
			}
		}
		m.Refs[ref] = kept
	}
	if m.Refs == nil {
		m.Refs = map[string][]refEntry{}
	}
	return m
}

func (m *refMeta) add(ref, commit string, at time.Time) {
	es := []refEntry{{Commit: commit, Resolved: at.UTC()}}
	for _, e := range m.Refs[ref] {
		if e.Commit != commit && len(es) < 10 {
			es = append(es, e)
		}
	}
	m.Refs[ref] = es
}

func writeMeta(dir string, m refMeta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, metaFile), data, 0o644)
}

func writeFileAtomic(p string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

package source

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"msw/internal/spec"
)

// CacheEntry is one cached snapshot, or the cached plain-HTTPS files of one host (Commit empty).
type CacheEntry struct {
	Key     string
	Commit  string
	Path    string
	Size    int64
	ModTime time.Time
}

// ListCache lists the snapshots in a cache directory; ModTime is the last use.
func ListCache(dir string) ([]CacheEntry, error) {
	dir = spec.ExpandHome(dir)
	var out []CacheEntry
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if p == dir || !d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return fs.SkipDir
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if parent, host := path.Split(rel); parent == httpsDir+"/" {
			e, err := dirEntry(p, false)
			if err != nil {
				return err
			}
			e.Key = host
			out = append(out, e)
			return fs.SkipDir
		}
		if isSHA(d.Name()) {
			e, err := dirEntry(p, true)
			if err != nil {
				return err
			}
			e.Key, e.Commit = path.Dir(rel), d.Name()
			out = append(out, e)
			return fs.SkipDir
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].ModTime.After(out[j].ModTime)
	})
	return out, err
}

func dirEntry(p string, ownTime bool) (CacheEntry, error) {
	e := CacheEntry{Path: p}
	if ownTime {
		st, err := os.Stat(p)
		if err != nil {
			return e, err
		}
		e.ModTime = st.ModTime()
	}
	err := filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			e.Size += info.Size()
			if !ownTime && info.ModTime().After(e.ModTime) {
				e.ModTime = info.ModTime()
			}
		}
		return nil
	})
	return e, err
}

// CleanCache removes snapshots not used for olderThan, plus stale temporary
// directories, and returns the removed entries.
func CleanCache(dir string, olderThan time.Duration) ([]CacheEntry, error) {
	dir = spec.ExpandHome(dir)
	entries, err := ListCache(dir)
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-olderThan)
	var removed []CacheEntry
	parents := map[string]bool{}
	for _, e := range entries {
		if !e.ModTime.Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(e.Path); err != nil {
			return removed, err
		}
		removed = append(removed, e)
		parents[filepath.Dir(e.Path)] = true
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == dir {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			if st, err := os.Stat(p); err == nil && st.ModTime().Before(cutoff) {
				_ = os.RemoveAll(p)
			}
			return fs.SkipDir
		}
		if isSHA(d.Name()) {
			return fs.SkipDir
		}
		return nil
	})
	for p := range parents {
		prune(dir, p)
	}
	return removed, nil
}

func prune(root, p string) {
	for p != root && strings.HasPrefix(p, root+string(filepath.Separator)) {
		ents, err := os.ReadDir(p)
		if err != nil {
			return
		}
		for _, e := range ents {
			if e.Name() != metaFile {
				return
			}
		}
		if os.RemoveAll(p) != nil {
			return
		}
		p = filepath.Dir(p)
	}
}

// StatePath is where the state of a remote spec lives:
// <stateDir>/remote/<host>/<owner>/<repo>/<path>.state.yaml.
func StatePath(stateDir string, ri spec.RemoteInfo) string {
	if stateDir == "" {
		stateDir = "~/.local/state/msw"
	}
	key, rel := ri.Key, ri.Rel
	if key == "" {
		if p, err := parseRef(ri.URL, true); err == nil && p.IsRemote() {
			key = p.Key()
			if rel == "" {
				rel = p.Path
			}
		}
	}
	for _, ext := range []string{".yaml", ".yml", ".sops"} {
		rel = strings.TrimSuffix(rel, ext)
	}
	parts := []string{spec.ExpandHome(stateDir), "remote"}
	for _, s := range strings.Split(key+"/"+rel, "/") {
		if s != "" && s != "." && s != ".." {
			parts = append(parts, s)
		}
	}
	return filepath.Join(parts...) + ".state.yaml"
}

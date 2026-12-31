// Package downloads installs release assets from GitHub or plain https URLs as files or directory trees.
package downloads

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"msw/internal/archive"
	"msw/internal/modules"
	"msw/internal/modules/fsx"
	"msw/internal/resource"
	"msw/internal/spec"
	"msw/internal/state"
	"msw/internal/yamlout"
	"msw/internal/ytree"
)

const (
	Module = "downloads"

	// BackupSuffix names the file a download replaced.
	BackupSuffix = ".msw-orig"

	maxArchiveBytes = 4 << 30
	maxArchiveFiles = 200000
)

// Data is one desired download.
type Data struct {
	Name   string
	D      spec.Download
	Dest   string
	Path   string
	Dir    bool
	System bool

	res *resolved
}

type Mod struct {
	modules.Base
	// API is the GitHub API base; defaults to https://api.github.com.
	API string
	// Client downloads assets; defaults to a client without a total timeout, so large assets finish on slow links.
	Client *http.Client
	// CacheDir overrides downloads.cache_dir.
	CacheDir string
	Getenv   func(string) string

	releases map[string]*release
	offline  bool
}

func New() *Mod { return &Mod{} }

func (m *Mod) Name() string   { return Module }
func (m *Mod) Owns() []string { return []string{Module} }
func (m *Mod) Rank() int      { return modules.RankDownloads }

func (m *Mod) api() string {
	if m.API != "" {
		return strings.TrimSuffix(m.API, "/")
	}
	return "https://api.github.com"
}

func (m *Mod) getenv(k string) string {
	if m.Getenv != nil {
		return m.Getenv(k)
	}
	return os.Getenv(k)
}

func (m *Mod) token() string {
	for _, k := range []string{"MSW_GITHUB_TOKEN", "GITHUB_TOKEN"} {
		if v := m.getenv(k); v != "" {
			return v
		}
	}
	return ""
}

func (m *Mod) client() *http.Client {
	if m.Client == nil {
		m.Client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second}).DialContext, // 30s
			TLSHandshakeTimeout:   30 * time.Second,                                     // 30s
			ResponseHeaderTimeout: 60 * time.Second,                                     // 1m
			ForceAttemptHTTP2:     true,
		}}
	}
	return m.Client
}

func (m *Mod) cacheDir(rt *modules.Runtime) string {
	switch {
	case m.CacheDir != "":
		return m.CacheDir
	case rt.Config != nil && rt.Config.Downloads.CacheDir != "":
		return fsx.ExpandHome(rt, rt.Config.Downloads.CacheDir)
	}
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "msw", "downloads")
}

func requireChecksum(rt *modules.Runtime) bool {
	return rt.Config != nil && rt.Config.Downloads.RequireChecksum
}

func isSystem(rt *modules.Runtime, dest string) bool {
	if fsx.IsUserDest(dest) {
		return false
	}
	home := rt.Facts.Home
	return home == "" || !strings.HasPrefix(filepath.Clean(dest)+"/", filepath.Clean(home)+"/")
}

func scopeOf(system bool) string {
	if system {
		return "system"
	}
	return "user"
}

func (m *Mod) NeedsPrivilege(_ *modules.Runtime, d *resource.Desired, st resource.Attrs) bool {
	if d != nil {
		return d.Data.(*Data).System
	}
	return st.String("scope") == "system"
}

func (m *Mod) UpgradeNeedsPrivilege(rt *modules.Runtime, names []string) bool {
	if rt.Spec == nil {
		return false
	}
	for name, d := range rt.Spec.Downloads {
		if (len(names) == 0 || slices.Contains(names, name)) && isSystem(rt, spec.DownloadDest(name, d)) {
			return true
		}
	}
	return false
}

func (m *Mod) data(rt *modules.Runtime, name string, d spec.Download) *Data {
	dest := spec.DownloadDest(name, d)
	return &Data{Name: name, D: d, Dest: dest, Path: fsx.ExpandHome(rt, strings.TrimSuffix(dest, "/")), Dir: strings.HasSuffix(dest, "/"), System: isSystem(rt, dest)}
}

func (m *Mod) Desired(rt *modules.Runtime) (*modules.DesiredSet, error) {
	ds := &modules.DesiredSet{}
	if rt.Spec == nil {
		return ds, nil
	}
	m.offline = rt.Opts.Offline
	for _, name := range slices.Sorted(maps.Keys(rt.Spec.Downloads)) {
		dl := rt.Spec.Downloads[name]
		reqs, err := modules.ParseRequires(dl.Requires)
		if err != nil {
			return nil, fmt.Errorf("downloads.%s: %w", name, err)
		}
		d := m.data(rt, name, dl)
		ds.Resources = append(ds.Resources, &resource.Desired{
			Addr:     resource.Addr(Module, name),
			Attrs:    resource.Attrs{"scope": scopeOf(d.System), "dest": d.Dest},
			Data:     d,
			Requires: reqs,
			Pos:      dl.Pos,
		})
	}
	return ds, nil
}

// manifest lists what an install put on disk; it lives outside the repo so state stays small.
type manifest struct {
	Kind    string            `json:"kind"`
	Files   map[string]string `json:"files"`
	Created []string          `json:"created,omitempty"`
	Links   []string          `json:"links,omitempty"`
}

func manifestPath(rt *modules.Runtime, name string) string {
	if rt.StateDir == "" || rt.StatePath == "" {
		return ""
	}
	return filepath.Join(rt.StateDir, "downloads", state.Base(rt.StatePath), name+".yaml")
}

func readManifest(rt *modules.Runtime, name string) (*manifest, error) {
	p := manifestPath(rt, name)
	if p == "" {
		return nil, nil
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := ytree.Parse(p, data)
	if err != nil {
		return nil, err
	}
	var mf manifest
	if err := ytree.Decode(t, &mf); err != nil {
		return nil, err
	}
	return &mf, nil
}

func writeManifest(rt *modules.Runtime, name string, mf *manifest) error {
	p := manifestPath(rt, name)
	if p == "" {
		return nil
	}
	mf.Kind = "download"
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return state.WriteAtomic(p, yamlout.Marshal(ytree.FromValue(mf)), 0o600)
}

func removeManifest(rt *modules.Runtime, name string) {
	if p := manifestPath(rt, name); p != "" {
		_ = os.Remove(p)
	}
}

func treeSHA(files map[string]string) string {
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(h, "%s=%s\n", k, files[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// observed is what the dest holds, compared with the last install.
type observed struct {
	DestExists bool
	DestDir    bool
	NonEmpty   bool
	Intact     bool
	Missing    string
	// BackupExists is set when <dest>.msw-orig is already there, so a take-over would overwrite it.
	BackupExists bool
}

func (m *Mod) Observe(ctx context.Context, rt *modules.Runtime, q *modules.Query) (*modules.Observation, error) {
	obs := &modules.Observation{Live: map[resource.Address]*resource.Live{}}
	for _, a := range q.Addrs {
		st, inState := rt.State.Get(a)
		dest := st.String("dest")
		if rt.Spec != nil {
			if dl, ok := rt.Spec.Downloads[a.ID]; ok {
				dest = spec.DownloadDest(a.ID, dl)
			}
		}
		o := &observed{}
		p := fsx.ExpandHome(rt, strings.TrimSuffix(dest, "/"))
		if fi, err := os.Lstat(p); err == nil {
			o.DestExists, o.DestDir = true, fi.IsDir()
			if o.DestDir {
				ents, _ := os.ReadDir(p)
				o.NonEmpty = len(ents) > 0
			}
		}
		if _, err := os.Lstat(p + BackupSuffix); err == nil {
			o.BackupExists = true
		}
		l := &resource.Live{Exists: o.DestExists, Data: o}
		if inState {
			files, missing, err := installed(ctx, rt, a.ID, st, p)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", a, err)
			}
			o.Missing = missing
			o.Intact = missing == "" && treeSHA(files) == st.String("tree_sha256")
			if o.Intact {
				l.Attrs = resource.Attrs{"version": st.String("version")}
			}
		}
		obs.Live[a] = l
	}
	return obs, nil
}

// installed hashes the files the last install wrote.
func installed(ctx context.Context, rt *modules.Runtime, name string, st resource.Attrs, p string) (map[string]string, string, error) {
	mf, err := readManifest(rt, name)
	if err != nil {
		return nil, "", err
	}
	rels := []string{""}
	dir := strings.HasSuffix(st.String("dest"), "/")
	if mf != nil {
		rels = slices.Sorted(maps.Keys(mf.Files))
	} else if dir {
		return nil, "the install record is missing", nil
	}
	files := map[string]string{}
	for _, rel := range rels {
		fp := p
		if dir {
			fp = filepath.Join(p, filepath.FromSlash(rel))
		}
		if fi, err := os.Lstat(fp); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			t, _ := os.Readlink(fp)
			files[rel] = linkSHA(t)
			continue
		}
		b, err := os.ReadFile(fp)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, displayRel(st.String("dest"), rel) + " is missing", nil
		}
		if errors.Is(err, fs.ErrPermission) {
			if b, err = fsx.SudoOut(ctx, rt, "cat", fp); err != nil {
				return nil, "", err
			}
		} else if err != nil {
			return nil, "", err
		}
		files[rel] = fsx.SHA(b)
	}
	for l, t := range linksOf(st) {
		lp := fsx.ExpandHome(rt, l)
		got, err := os.Readlink(lp)
		if err != nil || got != filepath.Join(p, filepath.FromSlash(t)) {
			return files, l + " no longer links into the download", nil
		}
	}
	return files, "", nil
}

func displayRel(dest, rel string) string {
	if rel == "" {
		return dest
	}
	return strings.TrimSuffix(dest, "/") + "/" + rel
}

func linksOf(st resource.Attrs) map[string]string {
	out := map[string]string{}
	if m, ok := st["links"].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	if m, ok := st["links"].(resource.Attrs); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

func observedOf(l *resource.Live) *observed {
	if l != nil {
		if o, ok := l.Data.(*observed); ok && o != nil {
			return o
		}
	}
	return &observed{}
}

// wantVersion is the version a plan converges to without a network call where it can be avoided.
func (m *Mod) wantVersion(rt *modules.Runtime, it *modules.PlanItem, d *Data) string {
	v := d.D.Version
	if d.D.URL != "" {
		return ""
	}
	if v == "" || v == "latest" {
		if g, ok := rt.Generation[it.Addr]; ok && g.String("github") == d.D.GitHub && g.String("version") != "" {
			return g.String("version")
		}
		if it.InState && it.State.String("github") == d.D.GitHub && it.State.String("version") != "" {
			return it.State.String("version")
		}
		return "latest"
	}
	return v
}

// same reports whether the recorded install matches the spec, so no asset needs resolving.
func same(st resource.Attrs, d *Data, version string) bool {
	return st.String("github") == d.D.GitHub && st.String("url_spec") == d.D.URL && st.String("asset_glob") == d.D.Asset &&
		st.String("extract") == d.D.Extract && st.String("dest") == d.Dest && st.String("mode") == d.D.Mode &&
		(d.D.URL != "" || sameTag(st.String("version"), version)) && fmt.Sprint(linksOf(st)) == fmt.Sprint(normLinks(d.D.Links))
}

func sameTag(a, b string) bool { return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v") }

func normLinks(l map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range l {
		out[k] = v
	}
	return out
}

func (m *Mod) resolve(ctx context.Context, rt *modules.Runtime, d *Data, version string) (*resolved, error) {
	if d.res != nil {
		return d.res, nil
	}
	if d.D.URL != "" {
		r := &resolved{URL: d.D.URL, Asset: path.Base(d.D.URL), SHA: strings.ToLower(d.D.Sha256)}
		if r.SHA != "" {
			r.Verified = "sha256 in the spec"
		}
		d.res = r
		return r, nil
	}
	rel, err := m.release(ctx, d.D.GitHub, version)
	if err != nil {
		return nil, err
	}
	a, err := pickAsset(rel, d.D.Asset, rt.Facts.OS, rt.Facts.Arch)
	if err != nil {
		return nil, fmt.Errorf("github %s: %w", d.D.GitHub, err)
	}
	r := &resolved{Version: rel.Tag, URL: a.URL, Asset: a.Name}
	switch {
	case d.D.Sha256 != "":
		r.SHA, r.Verified = strings.ToLower(d.D.Sha256), "sha256 in the spec"
	default:
		if r.SHA, r.Verified, err = m.checksumFor(ctx, rel, a); err != nil {
			return nil, err
		}
	}
	d.res = r
	return r, nil
}

func (m *Mod) Plan(ctx context.Context, rt *modules.Runtime, it *modules.PlanItem) (*resource.Change, error) {
	if it.Desired == nil {
		return planRemoval(it), nil
	}
	d := it.Desired.Data.(*Data)
	o := observedOf(it.Live)
	c := &resource.Change{Addr: it.Addr, Desired: it.Desired, Live: it.Live, State: it.State}
	version := m.wantVersion(rt, it, d)
	if it.InState && same(it.State, d, version) {
		if o.Intact {
			c.Action = resource.Noop
			return c, nil
		}
		c.Action, c.Label, c.Drift, c.Detail = resource.Update, "repair", true, o.Missing
		if c.Detail == "" {
			c.Detail = "installed files changed"
		}
		return c, nil
	}
	r, err := m.resolve(ctx, rt, d, version)
	if err != nil {
		return nil, err
	}
	label := r.Version
	if label == "" {
		label = r.Asset
	}
	moved := it.InState && (it.State.String("dest") != d.Dest || it.State.String("scope") != scopeOf(d.System))
	if !it.InState || moved {
		switch {
		case o.DestExists && d.Dir && o.NonEmpty && !d.D.Force:
			c.Action, c.Label = resource.Create, "install"
			c.Blocked = d.Dest + " already has files; empty it or set force: true"
		case o.DestExists && !d.Dir && o.DestDir:
			c.Action, c.Label = resource.Create, "install"
			c.Blocked = d.Dest + " is a directory"
		case o.DestExists && !d.Dir && o.BackupExists:
			c.Action, c.Label = resource.Update, "take over"
			c.Blocked = d.Dest + BackupSuffix + " already exists; move it away first"
		case o.DestExists && !d.Dir:
			c.Action, c.Label, c.Detail = resource.Update, "take over", label+" (the existing file is kept as "+d.Dest+BackupSuffix+")"
		default:
			c.Action, c.Label, c.Detail = resource.Create, "install", label
		}
		if moved {
			c.Action, c.Label = resource.Update, "move"
			c.Detail = it.State.String("dest") + " -> " + d.Dest + ", " + label
		}
		return c, nil
	}
	old := it.State.String("version")
	if old == "" {
		old = it.State.String("asset")
	}
	c.Action, c.Label, c.Detail = resource.Update, "upgrade", old+" -> "+label
	if r.Version != "" && old != "" && compareVersions(r.Version, it.State.String("version")) < 0 {
		c.Label, c.Downgrade = "downgrade", true
	}
	if old == label {
		c.Label, c.Detail = "update", "settings changed"
	}
	return c, nil
}

func planRemoval(it *modules.PlanItem) *resource.Change {
	c := &resource.Change{Addr: it.Addr, Live: it.Live, State: it.State, Action: resource.Delete, Label: "remove"}
	c.Detail = it.State.String("dest")
	if v := it.State.String("version"); v != "" {
		c.Detail += " (" + v + ")"
	}
	return c
}

func (m *Mod) Apply(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) []resource.Result {
	out := make([]resource.Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, m.apply(ctx, rt, c))
	}
	return out
}

func (m *Mod) apply(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	switch c.Action {
	case resource.Delete:
		if err := m.remove(ctx, rt, c.Addr.ID, c.State); err != nil {
			return resource.Result{Addr: c.Addr, Err: err, State: c.State}
		}
		if oc := c.State.String("on_change"); oc != "" {
			rt.AddHandler(modules.Handler{Cmd: oc, Sudo: c.State.String("scope") == "system", Source: c.Addr})
		}
		return modules.Forgotten(c)
	case resource.Create, resource.Update:
		d := c.Desired.Data.(*Data)
		version := m.wantVersion(rt, &modules.PlanItem{Addr: c.Addr, State: c.State, InState: c.State != nil}, d)
		if c.Label == "repair" {
			st, err := m.repair(ctx, rt, d, c.State)
			if err != nil {
				return resource.Result{Addr: c.Addr, Err: err, State: c.State}
			}
			return modules.OK(c, st)
		}
		r, err := m.resolve(ctx, rt, d, version)
		if err != nil {
			return resource.Result{Addr: c.Addr, Err: err, State: c.State}
		}
		prev := c.State
		if c.Label == "move" {
			if err := m.remove(ctx, rt, c.Addr.ID, c.State); err != nil {
				return resource.Result{Addr: c.Addr, Err: err, State: c.State}
			}
			prev = nil
		}
		st, err := m.install(ctx, rt, d, r, prev)
		if err != nil {
			return resource.Result{Addr: c.Addr, Err: err, State: prev}
		}
		if d.D.OnChange != "" {
			rt.AddHandler(modules.Handler{Cmd: d.D.OnChange, Sudo: d.System, Source: c.Addr})
		}
		return modules.OK(c, st)
	}
	return resource.Result{Addr: c.Addr}
}

func (m *Mod) repair(ctx context.Context, rt *modules.Runtime, d *Data, st resource.Attrs) (resource.Attrs, error) {
	r := &resolved{Version: st.String("version"), URL: st.String("url"), Asset: st.String("asset"), SHA: st.String("asset_sha256"), Verified: "recorded sha256"}
	return m.install(ctx, rt, d, r, st)
}

// fetch returns the cached asset, downloading and verifying it first when needed.
func (m *Mod) fetch(ctx context.Context, rt *modules.Runtime, d *Data, r *resolved, prev resource.Attrs) (string, string, error) {
	if r.SHA == "" && prev.String("url") == r.URL {
		r.SHA, r.Verified = prev.String("asset_sha256"), "recorded sha256"
	}
	dir := m.cacheDir(rt)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	key := sha256.Sum256([]byte(r.URL))
	p := filepath.Join(dir, hex.EncodeToString(key[:]))
	if r.SHA == "" && requireChecksum(rt) {
		return "", "", fmt.Errorf("downloads.%s: %s publishes no checksum; set sha256: after checking the file, or downloads.require_checksum: false", d.Name, r.Asset)
	}
	if sum, err := fileSHA(p); err == nil && (r.SHA == "" || sum == r.SHA) {
		return p, sum, nil
	}
	if m.offline {
		return "", "", fmt.Errorf("%s is not in the download cache and --offline is set", r.URL)
	}
	if rt.Opts.DryRun {
		return "", r.SHA, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "msw")
	resp, err := m.client().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download %s: %w", r.URL, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download %s: HTTP %s", r.URL, resp.Status)
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxArchiveBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", "", fmt.Errorf("download %s: %w", r.URL, err)
	}
	if n > maxArchiveBytes {
		return "", "", fmt.Errorf("download %s: larger than %d bytes", r.URL, maxArchiveBytes)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if r.SHA != "" && sum != r.SHA {
		return "", "", fmt.Errorf("download %s: sha256 %s does not match %s (%s)", r.URL, sum, r.SHA, r.Verified)
	}
	if r.SHA == "" {
		rt.Notice("downloads.%s: %s publishes no checksum; recorded sha256 %s (set sha256: to pin it)", d.Name, r.Asset, sum)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return "", "", err
	}
	return p, sum, nil
}

func fileSHA(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// file is one file to install: its path relative to the dest, content and mode.
type file struct {
	rel  string
	data []byte
	mode uint32
	// link is the relative target of a symlink inside the archive; only kept in directory mode.
	link string
}

func linkSHA(target string) string { return fsx.SHA([]byte("symlink:" + target)) }

// selectFiles extracts the asset and picks what to install.
func (m *Mod) selectFiles(d *Data, r *resolved, asset string) ([]file, error) {
	tmp, err := os.MkdirTemp(filepath.Dir(asset), ".x-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck
	root := filepath.Join(tmp, "root")
	f, err := os.Open(asset)
	if err != nil {
		return nil, err
	}
	err = archive.Extract(f, r.Asset, root, archive.Options{MaxBytes: maxArchiveBytes, MaxFiles: maxArchiveFiles})
	f.Close() //nolint:errcheck
	if err != nil {
		return nil, fmt.Errorf("extract %s: %w", r.Asset, err)
	}
	if ents, err := os.ReadDir(root); err == nil && len(ents) == 1 && ents[0].IsDir() && (d.Dir || d.D.Extract != "") {
		root = filepath.Join(root, ents[0].Name())
	}
	var all []file
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if e.Type()&fs.ModeSymlink != 0 {
			// archive.Extract has checked that links stay inside the archive.
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if d.Dir && d.D.Extract == "" {
				all = append(all, file{rel: filepath.ToSlash(rel), link: t})
				return nil
			}
			fi, err := os.Stat(p)
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			all = append(all, file{rel: filepath.ToSlash(rel), data: data, mode: uint32(fi.Mode().Perm())})
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		all = append(all, file{rel: filepath.ToSlash(rel), data: data, mode: uint32(fi.Mode().Perm())})
		return nil
	})
	if err != nil {
		return nil, err
	}
	match := func(f file, glob string) bool {
		if strings.Contains(glob, "/") {
			ok, _ := path.Match(glob, f.rel)
			return ok
		}
		ok, _ := path.Match(glob, path.Base(f.rel))
		return ok
	}
	if d.Dir {
		if d.D.Extract == "" {
			return all, nil
		}
		var out []file
		for _, f := range all {
			if match(f, d.D.Extract) {
				f.rel = path.Base(f.rel)
				out = append(out, f)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("%s has no file matching %q", r.Asset, d.D.Extract)
		}
		return out, nil
	}
	if len(all) == 1 && d.D.Extract == "" {
		return []file{{data: all[0].data, mode: all[0].mode}}, nil
	}
	glob := d.D.Extract
	if glob == "" {
		glob = d.Name
	}
	var hits []file
	for _, f := range all {
		if match(f, glob) {
			hits = append(hits, f)
		}
	}
	if len(hits) != 1 {
		var names []string
		for _, f := range hits {
			names = append(names, f.rel)
		}
		if len(hits) == 0 {
			return nil, fmt.Errorf("%s has no file matching %q; set extract:", r.Asset, glob)
		}
		return nil, fmt.Errorf("%s has several files matching %q (%s); set extract:", r.Asset, glob, strings.Join(names, ", "))
	}
	return []file{{data: hits[0].data, mode: hits[0].mode}}, nil
}

func (m *Mod) install(ctx context.Context, rt *modules.Runtime, d *Data, r *resolved, prev resource.Attrs) (resource.Attrs, error) {
	asset, sum, err := m.fetch(ctx, rt, d, r, prev)
	if err != nil {
		return nil, err
	}
	if rt.Opts.DryRun {
		return prev, nil
	}
	files, err := m.selectFiles(d, r, asset)
	if err != nil {
		return nil, err
	}
	old, err := readManifest(rt, d.Name)
	if err != nil {
		return nil, err
	}
	w := &writer{rt: rt, ctx: ctx, system: d.System}
	st := resource.Attrs{
		"github": d.D.GitHub, "url_spec": d.D.URL, "asset_glob": d.D.Asset, "extract": d.D.Extract, "mode": d.D.Mode,
		"version": r.Version, "url": r.URL, "asset": r.Asset, "asset_sha256": sum, "dest": d.Dest, "scope": scopeOf(d.System),
	}
	for k, v := range st {
		if v == "" {
			delete(st, k)
		}
	}
	if d.D.OnChange != "" {
		st["on_change"] = d.D.OnChange
	}
	if b := prev.String("backup"); b != "" {
		st["backup"] = b
	}
	mf := &manifest{Files: map[string]string{}}
	if old != nil {
		mf.Created = old.Created
	}
	if !d.Dir {
		if prev == nil {
			if fi, err := os.Lstat(d.Path); err == nil && !fi.IsDir() {
				if _, err := os.Lstat(d.Path + BackupSuffix); err == nil {
					return nil, fmt.Errorf("%s already exists; move it away first", d.Dest+BackupSuffix)
				}
				if err := w.move(d.Path, d.Path+BackupSuffix); err != nil {
					return nil, err
				}
				st["backup"] = d.Dest + BackupSuffix
			}
		}
		mode := uint32(0o755)
		if v, ok := fsx.ParseMode(d.D.Mode); ok {
			mode = v
		}
		created, err := w.mkdirs(filepath.Dir(d.Path))
		if err != nil {
			return nil, err
		}
		mf.Created = appendNew(mf.Created, created...)
		if err := w.write(d.Path, files[0].data, mode); err != nil {
			return nil, err
		}
		mf.Files[""] = fsx.SHA(files[0].data)
	} else {
		created, err := w.mkdirs(d.Path)
		if err != nil {
			return nil, err
		}
		mf.Created = appendNew(mf.Created, created...)
		for _, f := range files {
			p := filepath.Join(d.Path, filepath.FromSlash(f.rel))
			created, err := w.mkdirs(filepath.Dir(p))
			if err != nil {
				return nil, err
			}
			mf.Created = appendNew(mf.Created, created...)
			if f.link != "" {
				if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink == 0 {
					if err := w.remove(p); err != nil {
						return nil, err
					}
				}
				if err := w.link(f.link, p); err != nil {
					return nil, err
				}
				mf.Files[f.rel] = linkSHA(f.link)
				continue
			}
			if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				if err := w.unlink(p); err != nil {
					return nil, err
				}
			}
			mode := f.mode | 0o644
			if v, ok := fsx.ParseMode(d.D.Mode); ok {
				mode = v
			}
			if err := w.write(p, f.data, mode); err != nil {
				return nil, err
			}
			mf.Files[f.rel] = fsx.SHA(f.data)
		}
		if old != nil {
			for rel := range old.Files {
				if _, ok := mf.Files[rel]; !ok {
					if err := w.remove(filepath.Join(d.Path, filepath.FromSlash(rel))); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	links := resource.Attrs{}
	for _, l := range slices.Sorted(maps.Keys(d.D.Links)) {
		t := d.D.Links[l]
		lp := fsx.ExpandHome(rt, l)
		created, err := w.mkdirs(filepath.Dir(lp))
		if err != nil {
			return nil, err
		}
		mf.Created = appendNew(mf.Created, created...)
		if err := w.link(filepath.Join(d.Path, filepath.FromSlash(t)), lp); err != nil {
			return nil, err
		}
		links[l] = t
		mf.Links = append(mf.Links, l)
	}
	for l := range linksOf(prev) {
		if _, ok := d.D.Links[l]; !ok {
			if err := w.unlink(fsx.ExpandHome(rt, l)); err != nil {
				return nil, err
			}
		}
	}
	if len(links) > 0 {
		st["links"] = links
	}
	st["tree_sha256"] = treeSHA(mf.Files)
	st["file_count"] = len(mf.Files)
	if err := writeManifest(rt, d.Name, mf); err != nil {
		return nil, err
	}
	return st, nil
}

func appendNew(list []string, items ...string) []string {
	for _, it := range items {
		if !slices.Contains(list, it) {
			list = append(list, it)
		}
	}
	return list
}

func (m *Mod) remove(ctx context.Context, rt *modules.Runtime, name string, st resource.Attrs) error {
	if rt.Opts.DryRun {
		return nil
	}
	w := &writer{rt: rt, ctx: ctx, system: st.String("scope") == "system"}
	dest := st.String("dest")
	p := fsx.ExpandHome(rt, strings.TrimSuffix(dest, "/"))
	mf, err := readManifest(rt, name)
	if err != nil {
		return err
	}
	for l, t := range linksOf(st) {
		lp := fsx.ExpandHome(rt, l)
		if got, err := os.Readlink(lp); err == nil && got == filepath.Join(p, filepath.FromSlash(t)) {
			if err := w.unlink(lp); err != nil {
				return err
			}
		}
	}
	switch {
	case !strings.HasSuffix(dest, "/"):
		if err := w.remove(p); err != nil {
			return err
		}
		if b := st.String("backup"); b != "" {
			bp := fsx.ExpandHome(rt, b)
			if _, err := os.Lstat(bp); err != nil {
				rt.Notice("downloads.%s: %s is gone, so the original file was not restored", name, b)
			} else if err := w.move(bp, p); err != nil {
				return err
			}
		}
	case mf != nil:
		for rel := range mf.Files {
			if err := w.remove(filepath.Join(p, filepath.FromSlash(rel))); err != nil {
				return err
			}
		}
		for _, dir := range dirsUnder(p, mf.Files) {
			w.rmdir(dir)
		}
	default:
		rt.Notice("downloads.%s: the install record is missing; %s was left in place", name, dest)
	}
	if mf != nil {
		created := append([]string(nil), mf.Created...)
		sort.Sort(sort.Reverse(sort.StringSlice(created)))
		for _, dir := range created {
			w.rmdir(dir)
		}
	}
	removeManifest(rt, name)
	return nil
}

// dirsUnder lists the directories inside root that hold installed files, deepest first.
func dirsUnder(root string, files map[string]string) []string {
	seen := map[string]bool{}
	for rel := range files {
		for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
			seen[filepath.Join(root, filepath.FromSlash(d))] = true
		}
	}
	out := slices.Collect(maps.Keys(seen))
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out
}

// Upgrade installs newer releases of downloads that follow latest, and records them in state.
func (m *Mod) Upgrade(ctx context.Context, rt *modules.Runtime, names []string) error {
	if rt.Spec == nil {
		return nil
	}
	m.offline = rt.Opts.Offline
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(rt.Spec.Downloads)) {
		dl := rt.Spec.Downloads[name]
		if len(names) > 0 && !slices.Contains(names, name) || dl.GitHub == "" || dl.Version != "" && dl.Version != "latest" {
			continue
		}
		a := resource.Addr(Module, name)
		prev, ok := rt.State.Get(a)
		if !ok {
			continue
		}
		d := m.data(rt, name, dl)
		r, err := m.resolve(ctx, rt, d, "latest")
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if sameTag(r.Version, prev.String("version")) {
			continue
		}
		st, err := m.install(ctx, rt, d, r, prev)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if !rt.Opts.DryRun {
			rt.State.Set(a, st)
		}
		if d.D.OnChange != "" {
			rt.AddHandler(modules.Handler{Cmd: d.D.OnChange, Sudo: d.System, Source: a})
		}
	}
	return errors.Join(errs...)
}

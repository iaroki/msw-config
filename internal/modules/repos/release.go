package repos

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"

	"msw/internal/keys"
	"msw/internal/modules"
	"msw/internal/modules/pkgsystem"
	"msw/internal/resource"
	"msw/internal/rpmpkg"
	"msw/internal/runner"
	"msw/internal/spec"
)

// releaseMaxSize bounds a downloaded release package.
const releaseMaxSize = 64 << 20

// noCleanDeps keeps dnf remove from also removing unused dependencies, as packages.system does.
const noCleanDeps = "--setopt=clean_requirements_on_remove=0"

type releaseWant struct {
	name string
	repo spec.ReleaseRepo
}

// releaseLive is an installed release package and the repos its .repo files define.
type releaseLive struct {
	installed bool
	version   string
	// on are the repo ids shipped enabled; disabled are those of them dnf has disabled.
	on, disabled []string
}

func releaseDesired(name string, r spec.ReleaseRepo) (*resource.Desired, error) {
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("repos.release: %q is not a valid repo name", name)
	}
	reqs, err := parseRequires(r.Requires)
	if err != nil {
		return nil, fmt.Errorf("repos.release.%s: %w", name, err)
	}
	return &resource.Desired{
		Addr:     resource.Addr(Release, name),
		Data:     &releaseWant{name: name, repo: r},
		Pos:      r.Pos,
		Requires: reqs,
		Attrs:    resource.Attrs{"package": r.Package},
	}, nil
}

// releasePackage is the package behind a release address, from the spec or, once dropped, from state.
func releasePackage(rt *modules.Runtime, a resource.Address) string {
	if rt.Spec != nil {
		if r, ok := rt.Spec.Repos.Release[a.ID]; ok {
			return r.Package
		}
	}
	if rt.State != nil {
		if st, ok := rt.State.Get(a); ok {
			return st.String("package")
		}
	}
	return ""
}

// repolist returns the enabled repo ids, read once per observation.
func (m *Mod) repolist(ctx context.Context, rt *modules.Runtime) (map[string]bool, error) {
	if m.enabled == nil {
		out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "repolist", "--enabled", "-q"}})
		if err != nil {
			return nil, err
		}
		m.enabled = parseRepolist(out.Stdout)
	}
	return m.enabled, nil
}

// observeRelease finds the release package by its exact name and the repos of its .repo files, wherever rpm
// put them (/etc/yum.repos.d, /usr/share/dnf5/repos.d).
func (m *Mod) observeRelease(ctx context.Context, rt *modules.Runtime, a resource.Address) (*resource.Live, error) {
	pkg := releasePackage(rt, a)
	if pkg == "" {
		return &resource.Live{}, nil
	}
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"rpm", "-q", "--qf", "%{NAME}\t%{EPOCHNUM}:%{VERSION}-%{RELEASE}\n", pkg}})
	if err != nil {
		if strings.Contains(string(out.Stdout)+string(out.Stderr), "is not installed") {
			return &resource.Live{}, nil
		}
		return nil, err
	}
	lv := releaseLive{}
	for l := range strings.SplitSeq(string(out.Stdout), "\n") {
		if name, ver, ok := strings.Cut(strings.TrimSpace(l), "\t"); ok && name == pkg {
			lv.installed, lv.version = true, strings.TrimPrefix(ver, "0:")
		}
	}
	if !lv.installed {
		return &resource.Live{}, nil
	}
	files, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"rpm", "-ql", pkg}})
	if err != nil {
		return nil, err
	}
	for f := range strings.SplitSeq(string(files.Stdout), "\n") {
		if f = strings.TrimSpace(f); !strings.HasSuffix(f, ".repo") {
			continue
		}
		lf, err := m.read(f)
		if err != nil {
			return nil, err
		}
		for _, sec := range parseINI(strings.Split(string(lf.content), "\n")) {
			if sec.keys["enabled"] != "0" && !slices.Contains(lv.on, sec.id) {
				lv.on = append(lv.on, sec.id)
			}
		}
	}
	sort.Strings(lv.on)
	enabled, err := m.repolist(ctx, rt)
	if err != nil {
		return nil, err
	}
	for _, id := range lv.on {
		if !enabled[id] {
			lv.disabled = append(lv.disabled, id)
		}
	}
	return &resource.Live{Exists: true, Attrs: resource.Attrs{"version": lv.version}, Data: lv}, nil
}

func (w *releaseWant) state(lv releaseLive) resource.Attrs {
	st := resource.Attrs{"package": w.repo.Package, "key_fingerprint": normFP(w.repo.KeyFingerprint)}
	if lv.version != "" {
		st["version"] = lv.version
	}
	if len(lv.on) > 0 {
		st["repos"] = strings.Join(lv.on, ",")
	}
	return st
}

func (m *Mod) planRelease(it *modules.PlanItem) (*resource.Change, error) {
	lv, _ := it.Live.Data.(releaseLive)
	if it.Desired == nil {
		c := modules.ThreeWay(it, true, nil)
		if c.Action == resource.Delete {
			c.Label, c.Detail = "uninstall", it.State.String("package")
		}
		return c, nil
	}
	w := it.Desired.Data.(*releaseWant)
	var diff []resource.AttrDiff
	if len(lv.disabled) > 0 {
		diff = append(diff, resource.AttrDiff{Name: "enabled", Old: "false", New: "true"})
	}
	c := modules.ThreeWay(it, len(lv.disabled) == 0, diff)
	fp := normFP(w.repo.KeyFingerprint)
	switch c.Action {
	case resource.Create:
		c.Label = "install"
		c.Detail = w.repo.Package + ", signed by key ..." + fp[max(0, len(fp)-16):]
	case resource.Recreate:
		c.Label, c.Detail = "install", "drift: "+w.repo.Package+" is not installed"
	case resource.Update:
		c.Label = "enable"
		if !it.InState {
			c.Label = "adopt+enable"
		}
		c.Detail = "repair: enable " + strings.Join(lv.disabled, ", ")
		c.Drift = it.InState
	case resource.Adopt:
		c.Detail = "already installed"
		c.NewState = w.state(lv)
	case resource.Noop:
		if it.InState {
			c.NewState = w.state(lv)
		}
	}
	return c, nil
}

// Preflight checks release package removals: a repo that packages the spec installs came from stays, and what
// the removal would also take follows the collateral rules.
func (m *Mod) Preflight(ctx context.Context, rt *modules.Runtime, cs []*resource.Change) error {
	removing := map[string]bool{}
	for _, c := range cs {
		if c.Addr.Module == Release && c.Action.IsRemoval() {
			removing[c.State.String("package")] = true
		}
	}
	for _, c := range cs {
		if c.Addr.Module == Release && c.Action.IsRemoval() && c.Blocked == "" {
			if err := m.checkReleaseRemoval(ctx, rt, c, removing); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Mod) checkReleaseRemoval(ctx context.Context, rt *modules.Runtime, c *resource.Change, removing map[string]bool) error {
	pkg := c.State.String("package")
	repos := strings.Split(c.State.String("repos"), ",")
	var wanted []string
	if rt.Spec != nil && rt.Spec.Packages.System != nil {
		for _, it := range rt.Spec.Packages.System.Install {
			wanted = append(wanted, it.Name)
		}
	}
	from, err := installedFrom(ctx, rt)
	if err != nil {
		c.Notes = append(c.Notes, "not checked which installed packages come from it: "+err.Error())
	}
	var needed []string
	for _, n := range wanted {
		if r, ok := from[n]; ok && slices.Contains(repos, r) {
			needed = append(needed, "packages.system:"+n+" (from "+r+")")
		}
	}
	if len(needed) > 0 {
		c.Blocked = "still needed by " + strings.Join(needed, ", ")
		return nil
	}
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "remove", "--assumeno", noCleanDeps, pkg}, Sudo: true})
	text := append(append([]byte(nil), out.Stdout...), out.Stderr...)
	removed := pkgsystem.ParseDnfTransaction(text)
	if err != nil && len(removed) == 0 {
		return fmt.Errorf("simulate removal of %s: %w", pkg, err)
	}
	staying := map[string]string{}
	if rt.Spec != nil {
		for n, r := range rt.Spec.Repos.Release {
			staying[r.Package] = n
		}
	}
	var collateral, blockers []string
	for _, p := range removed {
		if removing[p.Name] {
			continue
		}
		collateral = append(collateral, p.Name)
		if n, ok := staying[p.Name]; ok {
			blockers = append(blockers, p.Name+" is managed by repos.release."+n)
		}
		if slices.Contains(wanted, p.Name) {
			blockers = append(blockers, p.Name+" is installed by the spec")
		}
	}
	if len(collateral) == 0 {
		return nil
	}
	c.Collateral = collateral
	c.Notes = append(c.Notes, "also removes: "+strings.Join(collateral, ", "))
	switch {
	case len(blockers) > 0:
		c.Blocked = "collateral removal: " + strings.Join(blockers, ", ")
	case !rt.Opts.AllowCollateral && !rt.Opts.Interactive:
		c.Blocked = "removal also takes other packages; use --allow-collateral"
	}
	return nil
}

// installedFrom maps installed packages to the repo id they were installed from.
func installedFrom(ctx context.Context, rt *modules.Runtime) (map[string]string, error) {
	out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "repoquery", "--installed", "-q", "--qf", "%{name}\t%{from_repo}\n"}})
	if err != nil {
		return nil, err
	}
	from := map[string]string{}
	for l := range strings.SplitSeq(string(out.Stdout), "\n") {
		if n, r, ok := strings.Cut(strings.TrimSpace(l), "\t"); ok {
			from[n] = r
		}
	}
	return from, nil
}

func (m *Mod) applyRelease(ctx context.Context, rt *modules.Runtime, c *resource.Change) resource.Result {
	if c.Action.IsRemoval() {
		if lv, err := m.observeRelease(ctx, rt, c.Addr); err == nil && !lv.Exists {
			return resource.Result{Addr: c.Addr}
		}
		argv := []string{dnfBin(rt), "remove", "-y", "-q", noCleanDeps, c.State.String("package")}
		if _, err := rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true}); err != nil {
			return failed(c, err)
		}
		rt.SetShared(SharedChanged, true)
		return resource.Result{Addr: c.Addr}
	}
	w := c.Desired.Data.(*releaseWant)
	lv, _ := c.Live.Data.(releaseLive)
	if !lv.installed {
		if err := m.installRelease(ctx, rt, w); err != nil {
			return failed(c, err)
		}
		rt.SetShared(SharedChanged, true)
		if rt.Opts.DryRun {
			return modules.OK(c, w.state(lv))
		}
		m.enabled = nil
		l, err := m.observeRelease(ctx, rt, c.Addr)
		if err != nil {
			return failed(c, err)
		}
		if !l.Exists {
			return failed(c, fmt.Errorf("%s is not installed after the transaction", w.repo.Package))
		}
		lv = l.Data.(releaseLive)
	}
	for _, id := range lv.disabled {
		if _, err := rt.Cmd(ctx, runner.Cmd{Argv: enableArgv(rt, id, true), Sudo: true, Mutates: true}); err != nil {
			return failed(c, err)
		}
		rt.SetShared(SharedChanged, true)
	}
	if len(lv.on) > 0 {
		argv := []string{dnfBin(rt), "makecache"}
		for _, id := range lv.on {
			argv = append(argv, "--repo", id)
		}
		if _, err := rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true}); err != nil {
			return failed(c, err)
		}
	}
	return modules.OK(c, w.state(lv))
}

func releaseFile(w *releaseWant) string {
	if u, err := url.Parse(w.repo.URL); err == nil && strings.HasSuffix(u.Path, ".rpm") {
		return path.Base(u.Path)
	}
	return w.repo.Package + ".rpm"
}

// installRelease downloads the release package, checks its name and its signature against the pinned key,
// imports that key so dnf trusts the repo without asking, and installs the package file with dnf.
func (m *Mod) installRelease(ctx context.Context, rt *modules.Runtime, w *releaseWant) error {
	file := releaseFile(w)
	if rt.Opts.DryRun {
		for _, argv := range [][]string{{"rpm", "--import", "./msw-" + w.name + ".asc"}, {dnfBin(rt), "install", "-y", "-q", "./" + file}} {
			if _, err := rt.Cmd(ctx, runner.Cmd{Argv: argv, Sudo: true, Mutates: true}); err != nil {
				return err
			}
		}
		return nil
	}
	dir, err := os.MkdirTemp("", "msw-release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	// dnf reads the package file as root; the directory only needs to be traversable.
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	f := m.fetcher(rt)
	f.Limit = releaseMaxSize
	data, err := f.Fetch(ctx, w.repo.URL)
	if err != nil {
		return fmt.Errorf("download %s: %w", w.repo.URL, err)
	}
	pkgPath := filepath.Join(dir, file)
	if err := os.WriteFile(pkgPath, data, 0o644); err != nil {
		return err
	}
	pkg, err := rpmpkg.Parse(data)
	if err != nil {
		return fmt.Errorf("%s: %w", w.repo.URL, err)
	}
	if pkg.Name() != w.repo.Package {
		return fmt.Errorf("%s is package %q, not %q", w.repo.URL, pkg.Name(), w.repo.Package)
	}
	key, err := m.releaseKey(ctx, rt, w, pkgPath)
	if err != nil {
		return err
	}
	if err := pkg.Verify(key); err != nil {
		return fmt.Errorf("%s: signature check against %s failed: %w", w.repo.URL, normFP(w.repo.KeyFingerprint), err)
	}
	armored, err := keys.Armor(key)
	if err != nil {
		return err
	}
	keyPath := filepath.Join(dir, "msw-"+w.name+".asc")
	if err := os.WriteFile(keyPath, armored, 0o644); err != nil {
		return err
	}
	if _, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"rpm", "--import", keyPath}, Sudo: true, Mutates: true}); err != nil {
		return err
	}
	_, err = rt.Cmd(ctx, runner.Cmd{Argv: []string{dnfBin(rt), "install", "-y", "-q", pkgPath}, Sudo: true, Mutates: true})
	return err
}

func (m *Mod) fetcher(rt *modules.Runtime) keys.Fetcher {
	if m.Fetcher != nil {
		return *m.Fetcher
	}
	return keys.Fetcher{Client: rt.HTTP}
}

// releaseKey returns the key with the pinned fingerprint, from key_url or else from the package's own key files:
// the fingerprint is what makes it trusted, wherever it comes from.
func (m *Mod) releaseKey(ctx context.Context, rt *modules.Runtime, w *releaseWant, pkgPath string) (openpgp.EntityList, error) {
	var found openpgp.EntityList
	where := "key_url " + w.repo.KeyURL
	if w.repo.KeyURL != "" {
		data, err := m.fetchKey(ctx, rt, w.repo.KeyURL)
		if err != nil {
			return nil, err
		}
		if found, err = keys.Parse(data); err != nil {
			return nil, fmt.Errorf("key_url %s: %w", w.repo.KeyURL, err)
		}
	} else {
		where = "the key files of " + w.repo.Package
		out, err := rt.Cmd(ctx, runner.Cmd{Argv: []string{"rpm2cpio", pkgPath}})
		if err != nil {
			return nil, err
		}
		files, err := rpmpkg.CPIOFiles(out.Stdout)
		if err != nil {
			return nil, fmt.Errorf("%s payload: %w", w.repo.Package, err)
		}
		names := make([]string, 0, len(files))
		for n := range files {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if bytes.Contains(files[n], []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) {
				if el, err := keys.Parse(files[n]); err == nil {
					found = append(found, el...)
				}
			}
		}
	}
	key, err := keys.Select(found, w.repo.KeyFingerprint)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	return key, nil
}
